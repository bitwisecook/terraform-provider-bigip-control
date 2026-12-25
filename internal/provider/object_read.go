// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type objectReader struct {
	spec   catalogue.Resource
	client *client
}

func (r *objectReader) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.spec.Name
}

func (r *objectReader) Schema(ctx context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	shape := objectType(r.spec)
	attributes := map[string]schema.Attribute{
		"name": schema.StringAttribute{Required: true, Description: "Full path of the object."},
		"id":   schema.StringAttribute{Computed: true, Description: "Authority and full object path."},
	}
	resource := r.spec.Schema()
	for name := range r.spec.Fields {
		var description string
		if field, ok := resource.Attributes[name]; ok {
			description = field.GetDescription()
		} else if block, ok := resource.Blocks[name]; ok {
			description = block.GetDescription()
		}
		switch t := shape.AttrTypes[name].(type) {
		case basetypes.StringType:
			attributes[name] = schema.StringAttribute{Computed: true, Description: description}
		case basetypes.Int64Type:
			attributes[name] = schema.Int64Attribute{Computed: true, Description: description}
		case basetypes.BoolType:
			attributes[name] = schema.BoolAttribute{Computed: true, Description: description}
		case basetypes.ListType:
			attributes[name] = schema.ListAttribute{Computed: true, ElementType: t.ElemType, Description: description}
		case basetypes.SetType:
			attributes[name] = schema.SetAttribute{Computed: true, ElementType: t.ElemType, Description: description}
		default:
			resp.Diagnostics.AddError("Unsupported catalogue field", fmt.Sprintf("%s.%s has type %T", r.spec.Kind, name, t))
		}
	}
	resp.Schema = schema.Schema{Description: resource.Description, Attributes: attributes}
}

func (r *objectReader) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*client)
	if !ok {
		resp.Diagnostics.AddError("Configure BIG-IP data source", "Expected a BIG-IP provider client.")
		return
	}
	r.client = data
}

func (r *objectReader) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var name types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("name"), &name)...)
	if resp.Diagnostics.HasError() || name.IsUnknown() {
		return
	}
	if r.client == nil {
		resp.Diagnostics.AddError("Read BIG-IP object", "The BIG-IP provider is not configured.")
		return
	}
	observed, view, err := r.client.readObject(ctx, r.spec.Kind, name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP object", err.Error())
		return
	}
	if observed == nil {
		resp.Diagnostics.AddError("Read BIG-IP object", fmt.Sprintf("%s %s is absent.", r.spec.Kind, name.ValueString()))
		return
	}
	defer view.Close()
	shape := objectType(r.spec)
	values := project(ctx, shape, r.spec.Fields, observed, &resp.Diagnostics)
	values["name"] = name
	values["id"] = types.StringValue(r.client.objectID(name.ValueString()))
	result, diags := types.ObjectValue(shape.AttrTypes, values)
	resp.Diagnostics.Append(diags...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, result)...)
	}
}

func (c *client) objectID(name string) string { return c.authority + ":" + name }

func (c *client) readObject(ctx context.Context, kind, name string) (*native.Observation, *native.View, error) {
	device, err := c.adaptor.Device(c.authority)
	if err != nil {
		return nil, nil, err
	}
	defer device.Close()
	key, err := device.Key(kind, name)
	if err != nil {
		return nil, nil, err
	}
	view, err := device.Load(ctx, native.LoadOptions{Keys: []native.Key{key}})
	if err != nil {
		return nil, nil, err
	}
	observation, found := view.Get(key)
	if !found || observation.Presence() == native.PresenceUnknown {
		view.Close()
		return nil, nil, fmt.Errorf("the source did not establish whether %s exists", key)
	}
	if observation.Presence() == native.Absent {
		view.Close()
		return nil, nil, nil
	}
	return observation, view, nil
}

// hasCopies reports a kind that the library can change through a copy.
func hasCopies(kind string) bool { return kind == "asm/policy" || kind == "apm/profile/access" }

// copiesOf returns the copies of a policy or profile that the device has.
func (c *client) copiesOf(ctx context.Context, kind, name string) ([]*native.Observation, *native.View, error) {
	device, err := c.adaptor.Device(c.authority)
	if err != nil {
		return nil, nil, err
	}
	defer device.Close()
	view, err := device.Load(ctx, native.LoadOptions{Kinds: []string{kind}})
	if err != nil {
		return nil, nil, fmt.Errorf("look for a copy of %s: %w", name, err)
	}
	var copies []*native.Observation
	for _, key := range view.Keys() {
		suffix, ok := strings.CutPrefix(key.Name, name)
		if key.Kind != kind || !ok || !copySuffix.MatchString(suffix) {
			continue
		}
		if found, ok := view.Get(key); ok && found.Presence() == native.Present {
			copies = append(copies, found)
		}
	}
	return copies, view, nil
}

// refuseDeleteWithCopy stops the delete of a policy or profile that has a copy.
// The delete names only the original, so traffic would keep the copy, and
// Terraform would no longer know about it.
func (c *client) refuseDeleteWithCopy(ctx context.Context, kind, name string) error {
	if !hasCopies(kind) {
		return nil
	}
	copies, view, err := c.copiesOf(ctx, kind, name)
	if err != nil {
		return err
	}
	defer view.Close()
	if len(copies) == 0 {
		return nil
	}
	var names []string
	for _, one := range copies {
		names = append(names, one.Key().Name)
	}
	slices.Sort(names)
	return fmt.Errorf("the device has %s, a copy of %s %s that an earlier change made, and traffic can use it. "+
		"A delete of the original does not remove the copy. First take the copy out of each virtual server and "+
		"LTM policy that names it, and delete the copy. Then plan again",
		strings.Join(names, ", "), kind, name)
}

// refuseEntriesOfCopy stops the removal of an entry that only a copy has. The
// original has nothing to remove, so the library would report no change.
func (c *client) refuseEntriesOfCopy(ctx context.Context, observed *native.Observation, config objectConfig) error {
	removed := make(map[string]string)
	for _, entries := range config.parts {
		for name, part := range entries {
			if part.fields == nil && entryOf(observed, part.kind, name) == nil {
				removed[name] = part.kind
			}
		}
	}
	if len(removed) == 0 {
		return nil
	}
	copies, view, err := c.copiesOf(ctx, observed.Key().Kind, observed.Key().Name)
	if err != nil {
		return err
	}
	defer view.Close()
	for _, one := range copies {
		for name, kind := range removed {
			if entryOf(one, kind, name) != nil {
				return fmt.Errorf("%s has the entry %s, and %s does not. Traffic can use the copy, so remove the entry there",
					one.Key().Name, name, observed.Key().Name)
			}
		}
	}
	return nil
}

func objectType(spec catalogue.Resource) basetypes.ObjectType {
	return spec.Schema().Type().(basetypes.ObjectType)
}

func project(ctx context.Context, shape basetypes.ObjectType, fields map[string]catalogue.Field,
	observation *native.Observation, diags *diag.Diagnostics) map[string]attr.Value {
	values := make(map[string]attr.Value, len(shape.AttrTypes))
	for name, typ := range shape.AttrTypes {
		field, ok := fields[name]
		if ok {
			values[name] = projectField(ctx, typ, field, observation, diags)
		} else if name == "name" {
			values[name] = types.StringValue(observation.Key().Name)
		} else {
			values[name] = nullValue(ctx, typ, diags)
		}
	}
	return values
}

func projectField(ctx context.Context, typ attr.Type, field catalogue.Field, observation *native.Observation,
	diags *diag.Diagnostics) attr.Value {
	if set, ok := typ.(basetypes.SetType); ok {
		element, ok := set.ElemType.(basetypes.ObjectType)
		if !ok {
			diags.AddError("Read BIG-IP parts", fmt.Sprintf("%s has unsupported element type %T", field.ID, set.ElemType))
			return nullValue(ctx, typ, diags)
		}
		var entries []attr.Value
		for _, part := range observation.Parts() {
			if part.Observation.Key().Kind != field.Kind || part.Observation.Presence() != native.Present {
				continue
			}
			values := project(ctx, element, field.Parts, part.Observation, diags)
			values["name"] = types.StringValue(entryName(part))
			item, itemDiags := types.ObjectValue(element.AttrTypes, values)
			diags.Append(itemDiags...)
			entries = append(entries, item)
		}
		if len(entries) == 0 {
			if known, ok := observation.Field(field.ID); !ok || known.State == native.Unread || known.State == native.Opaque {
				return types.SetNull(set.ElemType)
			}
		}
		value, valueDiags := types.SetValue(set.ElemType, entries)
		diags.Append(valueDiags...)
		return value
	}

	value, ok := observation.Field(field.ID)
	if !ok || value.State != native.Known {
		return nullValue(ctx, typ, diags)
	}
	switch t := typ.(type) {
	case basetypes.StringType:
		if text, ok := value.Value.Text(); ok {
			return types.StringValue(text)
		}
		if number, ok := value.Value.Integer(); ok {
			return types.StringValue(strconv.FormatInt(number, 10))
		}
	case basetypes.Int64Type:
		if n, ok := value.Value.Integer(); ok {
			return types.Int64Value(n)
		}
	case basetypes.BoolType:
		if flag, ok := value.Value.Flag(); ok {
			return types.BoolValue(flag)
		}
	case basetypes.ListType:
		if value.Value.Kind() != native.ListValue {
			break
		}
		items := value.Value.Items()
		text := make([]attr.Value, 0, len(items))
		for _, item := range items {
			if name, ok := item.Text(); ok {
				text = append(text, types.StringValue(name))
			} else {
				diags.AddError("Read BIG-IP links", fmt.Sprintf("%s has an item that is not a link name", field.ID))
				return types.ListNull(t.ElemType)
			}
		}
		result, resultDiags := types.ListValue(t.ElemType, text)
		diags.Append(resultDiags...)
		return result
	}
	// One such field must not stop the read or the import of the object. A plan
	// shows a difference if the configuration has the field.
	diags.AddWarning("Read BIG-IP field", fmt.Sprintf("%s has a %s value that this version of the provider cannot show, "+
		"because it expects %s. The field stays unset in the state.", field.ID, value.Value.Kind(), typ))
	return nullValue(ctx, typ, diags)
}

func nullValue(ctx context.Context, typ attr.Type, diags *diag.Diagnostics) attr.Value {
	value, err := typ.ValueFromTerraform(ctx, tftypes.NewValue(typ.TerraformType(ctx), nil))
	if err != nil {
		diags.AddError("Build BIG-IP state", err.Error())
	}
	return value
}
