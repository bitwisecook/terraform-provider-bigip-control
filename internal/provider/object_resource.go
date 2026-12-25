// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The keys of the private state.
const (
	deletePreview = "delete_preview"
	managedObject = "managed_object"
)

// managed is what the last apply of a resource managed. Terraform gives it to
// the plan of a replacement too, where the prior state is null.
type managed struct {
	Name   string   `json:"name"`
	Accept bool     `json:"accept_irreversible"`
	Fields []string `json:"fields"`
}

type privateReader interface {
	GetKey(context.Context, string) ([]byte, diag.Diagnostics)
}

func managedOf(ctx context.Context, private privateReader, diags *diag.Diagnostics) managed {
	var last managed
	raw, ds := private.GetKey(ctx, managedObject)
	diags.Append(ds...)
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &last); err != nil {
			diags.AddError("Read BIG-IP private state", err.Error())
		}
	}
	return last
}

type objectResource struct {
	spec   catalogue.Resource
	client *client
}

func (r *objectResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.spec.Name
}

func (r *objectResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = r.schema()
}

func (r *objectResource) schema() schema.Schema {
	shape := r.spec.Schema()
	shape.Attributes["accept_irreversible"] = schema.BoolAttribute{Optional: true, Description: acceptText}
	shape.Attributes["preview"] = schema.StringAttribute{Computed: true, Description: "JSON preview from the checked transaction."}
	shape.Attributes["in_sync"] = schema.BoolAttribute{Computed: true, Description: "Whether the device has the configured values."}
	shape.Attributes["run_id"] = schema.StringAttribute{Computed: true, Description: runText}
	shape.Attributes[approvedPlan] = schema.StringAttribute{Computed: true, Sensitive: true, Description: approvedText}
	return shape
}

func (r *objectResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*client)
	if !ok {
		resp.Diagnostics.AddError("Configure BIG-IP object", "Expected a BIG-IP provider client.")
		return
	}
	r.client = data
}

func (r *objectResource) execution() *layer {
	return &layer{kind: "object/" + r.spec.Kind, client: r.client}
}

func (r *objectResource) owner(name string) string {
	return "terraform-" + r.execution().identity(input{Name: name})
}

func objectInput(desired types.Object, deleting bool) (input, bool) {
	fields := desired.Attributes()
	name, ok := fields["name"].(types.String)
	if !ok || name.IsUnknown() || name.IsNull() {
		return input{}, false
	}
	accept, _ := fields["accept_irreversible"].(types.Bool)
	if accept.IsUnknown() {
		return input{}, false
	}
	in := input{Name: name.ValueString(), Engine: "object", Irreversible: accept.ValueBool()}
	if deleting {
		in.Document = "delete"
		return in, true
	}
	for _, key := range []string{"id", "run_id", "preview", approvedPlan, "in_sync"} {
		delete(fields, key)
	}
	payload, _ := json.Marshal(intent(fields))
	in.Document = fingerprint(string(payload))
	return in, true
}

// Canonicalizes unordered blocks to identify the same configuration after a
// provider restart. Computed state and the stored plan are not part of it.
func intent(fields map[string]attr.Value) map[string]any {
	result := make(map[string]any, len(fields))
	for name, value := range fields {
		result[name] = intentValue(value)
	}
	return result
}

func intentValue(value attr.Value) any {
	if value.IsNull() || value.IsUnknown() {
		return value.String()
	}
	switch value := value.(type) {
	case types.Object:
		return intent(value.Attributes())
	case types.Set:
		var keys []string
		for _, element := range value.Elements() {
			encoded, _ := json.Marshal(intentValue(element))
			keys = append(keys, string(encoded))
		}
		slices.Sort(keys)
		return keys
	default:
		return value.String()
	}
}

func (r *objectResource) draft(ctx context.Context, in input, deleting, creating bool, config objectConfig) (proposal, bool, error) {
	engine := r.execution()
	pending, err := engine.pending(in)
	if err != nil {
		return proposal{}, false, err
	}
	if pending.Request != "" {
		if pending.Input != engine.inputKey(in) {
			return proposal{}, false, fmt.Errorf("the earlier apply must settle using its original configuration")
		}
		return pending, true, nil
	}
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		return proposal{}, false, err
	}
	defer device.Close()
	key, err := device.Key(r.spec.Kind, in.Name)
	if err != nil {
		return proposal{}, false, err
	}
	observed, view, err := r.client.readObject(ctx, r.spec.Kind, in.Name)
	if err != nil {
		return proposal{}, false, err
	}
	if view != nil {
		defer view.Close()
	}
	if deleting && observed == nil {
		return proposal{Input: engine.inputKey(in)}, false, nil
	}
	if observed != nil {
		if creating {
			last, err := engine.locator(in)
			if err != nil {
				return proposal{}, false, err
			}
			if last.Completed == "" || last.Input != engine.inputKey(in) {
				return proposal{}, false, fmt.Errorf("%s exists. Import it into Terraform before managing it. "+
					"To replace a tainted resource, run terraform untaint, then plan with -replace", key)
			}
			// Resume the already completed create so apply can finish its claim.
			return last, true, nil
		}
		claims, err := device.Claims([]native.Key{key})
		if err != nil {
			return proposal{}, false, err
		}
		if len(claims) != 1 || claims[0] == nil || claims[0].Owner != r.owner(in.Name) {
			return proposal{}, false, fmt.Errorf("import %s to adopt it before managing its fields", key)
		}
	}

	if !deleting && observed != nil && hasCopies(r.spec.Kind) {
		if err := r.client.refuseEntriesOfCopy(ctx, observed, config); err != nil {
			return proposal{}, false, err
		}
	}

	tx, err := device.Transaction("")
	if err != nil {
		return proposal{}, false, err
	}
	defer tx.Close()
	if err := tx.SetOwner(r.owner(in.Name)); err != nil {
		return proposal{}, false, err
	}
	if deleting {
		err = tx.Delete(key)
	} else {
		err = config.draft(tx, key, observed)
	}
	if err != nil {
		return proposal{}, false, err
	}
	if err := tx.Load(ctx); err != nil {
		return proposal{}, false, err
	}
	preview, err := tx.Preview()
	if err != nil {
		return proposal{}, false, err
	}
	if !preview.Ready() {
		if blocks := preview.Blockers(); len(blocks) > 0 {
			return proposal{}, false, blocks[0]
		}
		return proposal{}, false, fmt.Errorf("the object preview is incomplete")
	}
	if len(config.deferred) != 0 {
		// The apply drafts the change again when Terraform knows each value.
		return proposal{Preview: string(preview.JSON())}, true, nil
	}
	return engine.proposalOf(ctx, tx, preview, in)
}

// draftDelete reviews the removal of an object and keeps it in the private
// part of the plan, where Delete finds it.
func (r *objectResource) draftDelete(ctx context.Context, name string, accept bool, resp *resource.ModifyPlanResponse) {
	if err := r.client.refuseDeleteWithCopy(ctx, r.spec.Kind, name); err != nil {
		resp.Diagnostics.AddError("Delete BIG-IP object", err.Error())
		return
	}
	in := input{Name: name, Engine: "object", Irreversible: accept, Document: "delete"}
	reviewed, _, err := r.draft(ctx, in, true, false, objectConfig{})
	if err != nil {
		resp.Diagnostics.AddError("Preview BIG-IP object", err.Error())
		return
	}
	showPreview(reviewed.Preview, r.spec.Kind+" "+name, &resp.Diagnostics)
	packet, err := json.Marshal(reviewed)
	if err != nil {
		resp.Diagnostics.AddError("Save BIG-IP delete preview", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, deletePreview, packet)...)
}

type privateWriter interface {
	SetKey(context.Context, string, []byte) diag.Diagnostics
}

func manage(ctx context.Context, object managed, private privateWriter, diags *diag.Diagnostics) {
	packet, err := json.Marshal(object)
	if err != nil {
		diags.AddError("Save BIG-IP private state", err.Error())
		return
	}
	diags.Append(private.SetKey(ctx, managedObject, packet)...)
}

// remember keeps what an apply managed for the next plan. A failed apply keeps
// the earlier record, because its change can still be unsettled.
func (r *objectResource) remember(ctx context.Context, config tfsdk.Config, private privateWriter, diags *diag.Diagnostics) {
	if diags.HasError() {
		return
	}
	var desired types.Object
	diags.Append(config.Get(ctx, &desired)...)
	if name, ok := desired.Attributes()["name"].(types.String); ok {
		manage(ctx, managed{Name: name.ValueString(), Fields: configuredFields(r.spec, desired.Attributes())}, private, diags)
		diags.Append(private.SetKey(ctx, deletePreview, nil)...)
	}
}

// deferPlan leaves the computed attributes unknown. Terraform plans the resource
// again during apply, when it knows each input, and that plan has the preview.
// keepEntries keeps the entries of the state that the SDK finds equal. After a
// change through a copy, the original on the device still has the old entries.
func (r *objectResource) keepEntries(ctx context.Context, state *tfsdk.State, previous, current types.Object,
	observed *native.Observation, diags *diag.Diagnostics) {
	for name, field := range r.spec.Fields {
		before, after := previous.Attributes()[name], current.Attributes()[name]
		if field.Kind == "" || !hasValue(before) || after == nil || before.Equal(after) {
			continue
		}
		only := map[string]attr.Value{name: before}
		config, err := objectEdits(r.spec, only, only, nil, nil)
		if err != nil {
			continue
		}
		// An error leaves the entries of the device, and the plan shows the difference.
		different, err := r.differences(ctx, observed, config)
		if err != nil {
			diags.AddWarning("Compare BIG-IP entries with the copy", fmt.Sprintf("The state has the entries of the original for %s, "+
				"because the comparison with the copy failed: %v", name, err))
		} else if len(different) == 0 {
			diags.Append(state.SetAttribute(ctx, path.Root(name), before)...)
		}
	}
}

// refuseReplacement stops a replacement that can break traffic. An iRule that
// uses an external data group still names it between the delete and the create,
// and no device check has shown what happens then.
func refuseReplacement(kind, before, after string) error {
	if kind == "ltm/data-group/external" && before == after {
		return fmt.Errorf("an external data group takes its file only at creation, and an iRule can still use %s. "+
			"Give the group with the new file another name, set create_before_destroy, and let the iRule use the new name", before)
	}
	return nil
}

func deferPlan(ctx context.Context, summary, detail string, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.AddWarning(summary, detail)
	for _, name := range []string{"preview", "run_id", approvedPlan} {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), types.StringUnknown())...)
	}
}

func (r *objectResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if r.client == nil {
		return
	}
	var config, planned, previous types.Object
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &planned)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &previous)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if planned.IsNull() {
		if in, known := objectInput(previous, true); known {
			r.draftDelete(ctx, in.Name, in.Irreversible, resp)
		}
		return
	}
	last := managedOf(ctx, req.Private, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if before, ok := objectInput(previous, true); ok && !previous.IsNull() {
		last.Name, last.Accept = before.Name, before.Irreversible
	}
	in, known := objectInput(config, false)
	if previous.IsNull() && last.Name != "" {
		// Terraform plans the second half of a replacement as a create, and
		// deletes the earlier object with the private part of this plan.
		if known {
			if err := refuseReplacement(r.spec.Kind, last.Name, in.Name); err != nil {
				resp.Diagnostics.AddError("Replace BIG-IP object", err.Error())
				return
			}
		}
		r.draftDelete(ctx, last.Name, last.Accept, resp)
		if resp.Diagnostics.HasError() {
			return
		}
		if known && last.Name == in.Name {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), types.StringValue(r.client.objectID(in.Name)))...)
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("in_sync"), types.BoolValue(true))...)
			deferPlan(ctx, "Preview of a replacement", fmt.Sprintf("This plan deletes %s %s and makes it again. The preview "+
				"of the new object is known after the delete. Do not use create_before_destroy, because both objects have the same name.",
				r.spec.Kind, in.Name), resp)
			return
		}
		last = managed{}
	}
	if !known {
		if last.Name != "" {
			manage(ctx, last, resp.Private, &resp.Diagnostics)
		}
		deferPlan(ctx, "Preview deferred to apply", fmt.Sprintf("The name or accept_irreversible of this %s is known "+
			"after apply. Apply previews the change then, and refuses an object that exists and is not in the state.", r.spec.Kind), resp)
		return
	}
	if !previous.IsNull() && replaces(ctx, r.spec.Schema().Attributes, config.Attributes(), previous.Attributes(), planned.Attributes()) {
		// Terraform discards this half and plans the create next.
		manage(ctx, last, resp.Private, &resp.Diagnostics)
		return
	}
	configured := configuredFields(r.spec, config.Attributes())
	var released []string
	attributes := r.spec.Schema().Attributes
	for _, name := range last.Fields {
		// No change clears a field that only a new object can have, so the device keeps it.
		if _, current := r.spec.Fields[name]; current && !slices.Contains(configured, name) && !replaceOnly(ctx, attributes[name]) {
			released = append(released, name)
		}
	}
	if !previous.IsNull() {
		r.keepUnmanaged(ctx, configured, released, previous, resp)
		r.keepUnmanagedEntries(ctx, config, planned, previous, resp)
		// A forced replacement plans the create next, and needs this record.
		manage(ctx, last, resp.Private, &resp.Diagnostics)
	}
	edits, err := objectEdits(r.spec, config.Attributes(), planned.Attributes(), previous.Attributes(), released)
	if err != nil {
		resp.Diagnostics.AddError("Compile BIG-IP object", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), types.StringValue(r.client.objectID(in.Name)))...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("in_sync"), types.BoolValue(true))...)
	if edits.opaque {
		deferPlan(ctx, "Preview deferred to apply", fmt.Sprintf("These inputs of %s %s are known after apply: %s. "+
			"Apply previews the change then.", r.spec.Kind, in.Name, strings.Join(edits.deferred, ", ")), resp)
		return
	}
	proposal, changed, err := r.draft(ctx, in, false, previous.IsNull(), edits)
	if err != nil {
		resp.Diagnostics.AddError("Preview BIG-IP object", err.Error())
		return
	}
	if changed {
		showPreview(proposal.Preview, r.spec.Kind+" "+in.Name, &resp.Diagnostics)
	}
	if len(edits.deferred) != 0 && proposal.Request == "" {
		deferPlan(ctx, "Preview with inputs known after apply", fmt.Sprintf("These inputs of %s %s are known after apply: %s. "+
			"Apply previews the change again with their values. The preview without them is:\n%s",
			r.spec.Kind, in.Name, strings.Join(edits.deferred, ", "), proposal.Preview), resp)
		return
	}
	if !changed && !previous.IsNull() {
		for _, name := range []string{"preview", "run_id", approvedPlan} {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), previous.Attributes()[name])...)
		}
		// A changed configuration that has no effects still needs its own approval.
		if approved, ok := previous.Attributes()[approvedPlan].(types.String); ok {
			var old struct{ Input string }
			if json.Unmarshal([]byte(approved.ValueString()), &old) == nil && old.Input == proposal.Input {
				return
			}
		}
	}
	packet, err := json.Marshal(proposal)
	if err != nil {
		resp.Diagnostics.AddError("Save BIG-IP object preview", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(approvedPlan), types.StringValue(string(packet)))...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("preview"), types.StringValue(proposal.Preview))...)
	if changed {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("run_id"), types.StringUnknown())...)
	} else if previous.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("run_id"), types.StringValue(""))...)
	}
}

// keepUnmanaged plans the value of the device for an attribute that the
// configuration does not give, in place of the default of the schema.
func (r *objectResource) keepUnmanaged(ctx context.Context, configured, released []string,
	previous types.Object, resp *resource.ModifyPlanResponse) {
	shape := r.spec.Schema()
	for name, attribute := range shape.Attributes {
		field, ok := r.spec.Fields[name]
		if !ok || field.Kind != "" || !attribute.IsComputed() ||
			slices.Contains(configured, name) || slices.Contains(released, name) {
			continue
		}
		if value := previous.Attributes()[name]; hasValue(value) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), value)...)
		}
	}
}

// keepUnmanagedEntries does the same for the entries that the state has. The
// plugin framework makes each computed attribute unknown when an attribute of
// the object goes to its default, and a set with an unknown value is a change.
func (r *objectResource) keepUnmanagedEntries(ctx context.Context, config, planned, previous types.Object,
	resp *resource.ModifyPlanResponse) {
	for name, definition := range r.spec.Schema().Blocks {
		block, ok := definition.(schema.SetNestedBlock)
		if !ok {
			continue
		}
		wanted, ok := planned.Attributes()[name].(types.Set)
		before, had := previous.Attributes()[name].(types.Set)
		if !ok || !had || wanted.IsUnknown() || deferredEntries(wanted) {
			continue
		}
		ours, err := collection(before)
		if err != nil {
			resp.Diagnostics.AddError("Plan BIG-IP parts", err.Error())
			return
		}
		given, err := collection(config.Attributes()[name])
		if err != nil {
			resp.Diagnostics.AddError("Plan BIG-IP parts", err.Error())
			return
		}
		elements := wanted.Elements()
		for index, raw := range elements {
			entry := raw.(types.Object)
			fields := entry.Attributes()
			key := fields["name"].(types.String).ValueString()
			earlier, exists := ours[key]
			if !exists {
				continue
			}
			for field, value := range fields {
				if value.IsUnknown() && block.NestedObject.Attributes[field].IsComputed() &&
					!hasValue(given[key][field]) && earlier[field] != nil {
					fields[field] = earlier[field]
				}
			}
			value, ds := types.ObjectValue(entry.AttributeTypes(ctx), fields)
			resp.Diagnostics.Append(ds...)
			elements[index] = value
		}
		value, ds := types.SetValue(wanted.ElementType(ctx), elements)
		resp.Diagnostics.Append(ds...)
		if !value.Equal(wanted) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), value)...)
		}
	}
}

func (r *objectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state types.Object
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	in, known := objectInput(state, false)
	if !known || resp.Diagnostics.HasError() || r.client == nil {
		return
	}
	pending, err := r.execution().pending(in)
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP run locator", err.Error())
		return
	}
	if pending.Request != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("in_sync"), types.BoolValue(false))...)
		return
	}
	observed, view, err := r.client.readObject(ctx, r.spec.Kind, in.Name)
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP object", err.Error())
		return
	}
	if observed == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	defer view.Close()
	r.refresh(ctx, &resp.State, state, observed, false, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		r.keepSpelling(ctx, &resp.State, state, observed, &resp.Diagnostics)
	}
}

// keepSpelling keeps the text that the configuration gave when the device
// writes the same value in another way, such as 192.0.2.10:443 for
// /Common/192.0.2.10:443, or no value for none. Terraform compares the text, so it would plan a change
// with no effect each time, or a replacement. The library compares the values.
func (r *objectResource) keepSpelling(ctx context.Context, state *tfsdk.State, previous types.Object,
	observed *native.Observation, diags *diag.Diagnostics) {
	var current types.Object
	diags.Append(state.Get(ctx, &current)...)
	if diags.HasError() {
		return
	}
	attributes := r.spec.Schema().Attributes
	kept := make(map[string]attr.Value)
	for name, field := range r.spec.Fields {
		before, after := previous.Attributes()[name], current.Attributes()[name]
		if field.Kind == "" && hasValue(before) && after != nil && !before.Equal(after) {
			kept[name] = before
		}
	}
	if hasCopies(r.spec.Kind) {
		r.keepEntries(ctx, state, previous, current, observed, diags)
	}
	fields, managed, _, err := editFields(r.spec.Fields, attributes, kept, kept)
	if err != nil || len(fields) == 0 {
		return
	}
	different, err := r.differences(ctx, observed, objectConfig{fields: fields, managed: managed})
	if err != nil {
		// The value of the device stays, and the plan shows the difference.
		return
	}
	for name, value := range kept {
		if _, compared := fields[r.spec.Fields[name].ID]; compared && !different[r.spec.Fields[name].ID] {
			diags.Append(state.SetAttribute(ctx, path.Root(name), value)...)
		}
	}
}

// differences names the fields whose configured value is not that of the device.
func (r *objectResource) differences(ctx context.Context, observed *native.Observation, config objectConfig) (map[string]bool, error) {
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		return nil, err
	}
	defer device.Close()
	tx, err := device.Transaction("")
	if err != nil {
		return nil, err
	}
	defer tx.Close()
	if err := config.draft(tx, observed.Key(), observed); err != nil {
		return nil, err
	}
	if err := tx.Load(ctx); err != nil {
		return nil, err
	}
	preview, err := tx.Preview()
	if err != nil {
		return nil, err
	}
	var review struct {
		Differences []struct {
			Path           []string
			Classification string
		}
	}
	if err := json.Unmarshal(preview.JSON(), &review); err != nil {
		return nil, err
	}
	different := make(map[string]bool)
	for _, difference := range review.Differences {
		if difference.Classification == "no_change" {
			continue
		}
		if len(difference.Path) == 0 {
			return nil, fmt.Errorf("the preview has a difference without a field")
		}
		different[difference.Path[0]] = true
	}
	return different, nil
}

func (r *objectResource) refresh(ctx context.Context, state *tfsdk.State, base types.Object,
	observed *native.Observation, apply bool, diags *diag.Diagnostics) {
	values := base.Attributes()
	spec := r.schema()
	shape := spec.Type().(types.ObjectType)
	for name, field := range r.spec.Fields {
		previous := values[name]
		if apply && !previous.IsUnknown() {
			if wanted, ok := previous.(types.Set); ok && len(wanted.Elements()) != 0 {
				value := projectField(ctx, shape.AttrTypes[name], field, observed, diags)
				actual := withOriginalNames(ctx, field.Kind, wanted, value.(types.Set), diags)
				values[name] = fillPartReadback(ctx, wanted, actual, diags)
			}
			continue
		}
		if !apply && previous.IsNull() {
			if definition := spec.Attributes[name]; definition == nil || !definition.IsComputed() {
				continue
			}
		}
		value := projectField(ctx, shape.AttrTypes[name], field, observed, diags)
		if value == nil {
			continue
		}
		if entries, ok := value.(types.Set); ok {
			// A collection without a block is read-only, so all its entries are the device's.
			if block, ok := spec.Blocks[name].(schema.SetNestedBlock); ok {
				entries = withOriginalNames(ctx, field.Kind, previous, entries, diags)
				value = onlyEntriesOf(ctx, previous, entries, block.NestedObject.Attributes, diags)
			}
		}
		if value.IsNull() && !apply {
			fieldState, supplied := observed.Field(field.ID)
			if !supplied || fieldState.State == native.Unread || fieldState.State == native.Opaque {
				continue
			}
		}
		values[name] = value
	}
	result, diagnostics := types.ObjectValue(shape.AttrTypes, values)
	diags.Append(diagnostics...)
	if !diags.HasError() {
		diags.Append(state.Set(ctx, result)...)
	}
}

// onlyEntriesOf keeps the entries that the state has. The state has the entries
// that the resource configured, and an entry that somebody else made is theirs:
// Terraform must not plan its removal. As for the object, an attribute that the
// configuration does not give stays null, unless it is computed.
func onlyEntriesOf(ctx context.Context, state attr.Value, entries types.Set,
	definitions map[string]schema.Attribute, diags *diag.Diagnostics) types.Set {
	ours, err := collection(state)
	if err != nil {
		diags.AddError("Read BIG-IP parts", err.Error())
		return entries
	}
	kept := []attr.Value{}
	for _, entry := range entries.Elements() {
		item := entry.(types.Object)
		fields := item.Attributes()
		before, ok := ours[fields["name"].(types.String).ValueString()]
		if !ok {
			continue
		}
		for name, definition := range definitions {
			if before[name] != nil && before[name].IsNull() && !definition.IsComputed() {
				fields[name] = before[name]
			}
		}
		value, ds := types.ObjectValue(item.AttributeTypes(ctx), fields)
		diags.Append(ds...)
		kept = append(kept, value)
	}
	result, ds := types.SetValue(entries.ElementType(ctx), kept)
	diags.Append(ds...)
	return result
}

// withOriginalNames gives an entry that is the copy of a configured one the name
// of the configuration. Without that, each plan would add the original again.
func withOriginalNames(ctx context.Context, kind string, configured attr.Value, entries types.Set, diags *diag.Diagnostics) types.Set {
	ours, err := collection(configured)
	if err != nil {
		diags.AddError("Read BIG-IP parts", err.Error())
		return entries
	}
	actual, err := collection(entries)
	if err != nil {
		diags.AddError("Read BIG-IP parts", err.Error())
		return entries
	}
	names := slices.Collect(maps.Keys(actual))
	originals := make(map[string]string)
	for name := range ours {
		if copied := copyOf(kind, name, names); copied != "" {
			originals[copied] = name
		}
	}
	if len(originals) == 0 {
		return entries
	}
	elements := entries.Elements()
	for index, raw := range elements {
		item := raw.(types.Object)
		fields := item.Attributes()
		original, ok := originals[fields["name"].(types.String).ValueString()]
		if !ok {
			continue
		}
		fields["name"] = types.StringValue(original)
		value, ds := types.ObjectValue(item.AttributeTypes(ctx), fields)
		diags.Append(ds...)
		elements[index] = value
	}
	result, ds := types.SetValue(entries.ElementType(ctx), elements)
	diags.Append(ds...)
	return result
}

// Preserve planned part values and resolve only computed attributes from
// readback. Terraform identifies the parts by name rather than their order.
func fillPartReadback(ctx context.Context, wanted, actual types.Set, diags *diag.Diagnostics) types.Set {
	byName, err := collection(actual)
	if err != nil {
		diags.AddError("Read BIG-IP parts", err.Error())
		return wanted
	}
	elements := wanted.Elements()
	for index, raw := range elements {
		part := raw.(types.Object)
		fields := part.Attributes()
		name := fields["name"].(types.String).ValueString()
		typesByName := part.AttributeTypes(ctx)
		for field, value := range fields {
			if !value.IsUnknown() {
				continue
			}
			readback := byName[name][field]
			if readback == nil {
				readback = nullValue(ctx, typesByName[field], diags)
			}
			fields[field] = readback
		}
		value, ds := types.ObjectValue(typesByName, fields)
		diags.Append(ds...)
		elements[index] = value
	}
	result, ds := types.SetValue(wanted.ElementType(ctx), elements)
	diags.Append(ds...)
	return result
}

func (r *objectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Import BIG-IP object", "The BIG-IP provider is not configured.")
		return
	}
	observed, view, err := r.client.readObject(ctx, r.spec.Kind, req.ID)
	if err != nil || observed == nil {
		resp.Diagnostics.AddError("Import BIG-IP object", fmt.Sprintf("Could not observe %s: %v", req.ID, err))
		return
	}
	defer view.Close()
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		resp.Diagnostics.AddError("Open BIG-IP device", err.Error())
		return
	}
	defer device.Close()
	// Convert the full state before committing the ownership claim.
	shape := r.schema().Type().(types.ObjectType)
	values := project(ctx, shape, r.spec.Fields, observed, &resp.Diagnostics)
	var left []string
	for name, value := range values {
		// No configuration of this resource has the entries yet.
		if entries, ok := value.(types.Set); ok {
			values[name] = onlyEntriesOf(ctx, nil, entries, nil, &resp.Diagnostics)
			if _, block := r.schema().Blocks[name]; block && len(entries.Elements()) != 0 {
				left = append(left, name)
			}
		}
	}
	if len(left) != 0 {
		slices.Sort(left)
		resp.Diagnostics.AddWarning("Entries that the import leaves out", fmt.Sprintf("%s has entries in: %s. The import does not "+
			"put them in the state, because no configuration has them yet. Terraform manages an entry after an apply with the entry in "+
			"the configuration. An entry that you leave out stays on the device, and the plan does not show it.",
			req.ID, strings.Join(left, ", ")))
	}
	values["id"] = types.StringValue(r.client.objectID(req.ID))
	values["in_sync"] = types.BoolValue(true)
	result, diags := types.ObjectValue(shape.AttrTypes, values)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if _, err := device.Adopt(ctx, []native.Key{observed.Key()}, native.Adoption{
		Owner: r.owner(req.ID), Actor: "terraform", Approval: "terraform import", Expected: view,
	}); err != nil {
		resp.Diagnostics.AddError("Adopt BIG-IP object", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, result)...)
}

func (r *objectResource) apply(ctx context.Context, config tfsdk.Config, plan tfsdk.Plan, state *tfsdk.State, creating bool, diags *diag.Diagnostics) {
	var desired, planned types.Object
	diags.Append(config.Get(ctx, &desired)...)
	diags.Append(plan.Get(ctx, &planned)...)
	in, known := objectInput(desired, false)
	if !known || diags.HasError() || r.client == nil {
		return
	}
	packet := planned.Attributes()[approvedPlan].(types.String).ValueString()
	id, err := r.execution().apply(ctx, in, []byte(packet))
	if err != nil {
		diags.AddError("Apply BIG-IP object", applyError(id, err))
		return
	}
	observed, view, err := r.client.readObject(ctx, r.spec.Kind, in.Name)
	if err != nil || observed == nil {
		diags.AddError("Read BIG-IP object after apply", fmt.Sprintf("Could not observe %s: %v", in.Name, err))
		return
	}
	defer view.Close()
	if creating {
		if err := r.adoptCreated(ctx, observed.Key(), view, id); err != nil {
			diags.AddError("Claim the created BIG-IP object", err.Error())
			return
		}
	}
	state.Raw = plan.Raw
	if id != "" {
		diags.Append(state.SetAttribute(ctx, path.Root("run_id"), types.StringValue(id))...)
	}
	var loaded types.Object
	diags.Append(state.Get(ctx, &loaded)...)
	if !diags.HasError() {
		r.refresh(ctx, state, loaded, observed, true, diags)
	}
}

func (r *objectResource) adoptCreated(ctx context.Context, key native.Key, view *native.View, id string) error {
	if id == "" {
		return fmt.Errorf("import %s before claiming it", key)
	}
	run, err := r.client.adaptor.Run(ctx, id)
	if err != nil {
		return err
	}
	defer run.Close()
	status, err := run.Status(ctx)
	if err != nil {
		return err
	}
	if status.State != "committed" {
		return fmt.Errorf("run %s did not create %s; import the existing object before claiming it", id, key)
	}
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		return err
	}
	defer device.Close()
	claims, err := device.Claims([]native.Key{key})
	if err != nil {
		return err
	}
	if len(claims) == 1 && claims[0] != nil && claims[0].Owner == r.owner(key.Name) {
		return nil
	}
	_, err = device.Adopt(ctx, []native.Key{key}, native.Adoption{
		Owner: r.owner(key.Name), Actor: "terraform", Approval: "checked Terraform create", Expected: view,
	})
	return err
}

func (r *objectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, true, &resp.Diagnostics)
	r.remember(ctx, req.Config, resp.Private, &resp.Diagnostics)
}

func (r *objectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, false, &resp.Diagnostics)
	r.remember(ctx, req.Config, resp.Private, &resp.Diagnostics)
}

func (r *objectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var old types.Object
	resp.Diagnostics.Append(req.State.Get(ctx, &old)...)
	in, known := objectInput(old, true)
	if !known || resp.Diagnostics.HasError() || r.client == nil {
		return
	}
	packet, diags := req.Private.GetKey(ctx, deletePreview)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := r.execution().apply(ctx, in, packet)
	if err != nil {
		resp.Diagnostics.AddError("Delete BIG-IP object", applyError(id, err))
		return
	}
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		resp.Diagnostics.AddError("Open BIG-IP device", err.Error())
		return
	}
	defer device.Close()
	key, err := device.Key(r.spec.Kind, in.Name)
	if err == nil {
		var claims []*native.Claim
		claims, err = device.Claims([]native.Key{key})
		if err == nil && len(claims) == 1 && claims[0] != nil && claims[0].Owner == r.owner(in.Name) {
			_, err = device.Relinquish(ctx, []native.Key{key}, r.owner(in.Name), "terraform", "checked Terraform delete")
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Release BIG-IP object claim after delete", err.Error())
		return
	}
	resp.State.RemoveResource(ctx)
}
