// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	bigip "github.com/bitwisecook/bigip-control-rs/bindings/go"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type configSyncResource struct{ client *client }

func newConfigSync() resource.Resource { return &configSyncResource{} }

func (*configSyncResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_config_sync"
}

func (*configSyncResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A reviewed manual device-group ConfigSync request. Removal releases the Terraform state entry.",
		Attributes: map[string]schema.Attribute{
			"request_id":            schema.StringAttribute{Required: true, Description: "Stable request ID shared with recovery of this push."},
			"intent":                schema.StringAttribute{Required: true, Description: "Reviewed ConfigSync JSON containing writer, previous revision, target group, peer identities and expected revision."},
			"accept_receiving_save": schema.BoolAttribute{Optional: true, Description: "Accept that receiving devices can save their configuration."},
			"preview":               schema.StringAttribute{Computed: true, Description: "Peer evidence reviewed during the Terraform plan, or the request being recovered."},
			"run_id":                schema.StringAttribute{Computed: true, Description: "Durable run ID of the ConfigSync request."},
			"acknowledged":          schema.BoolAttribute{Computed: true, Description: "Whether the writer's push acknowledgement was recorded."},
		},
	}
}

func (r *configSyncResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*client)
	if !ok {
		resp.Diagnostics.AddError("Configure ConfigSync", "Expected a BIG-IP provider client.")
		return
	}
	r.client = client
}

type configSyncPlan struct {
	RequestID           types.String `tfsdk:"request_id"`
	Intent              types.String `tfsdk:"intent"`
	AcceptReceivingSave types.Bool   `tfsdk:"accept_receiving_save"`
	Preview             types.String `tfsdk:"preview"`
	RunID               types.String `tfsdk:"run_id"`
	Acknowledged        types.Bool   `tfsdk:"acknowledged"`
}

func (p configSyncPlan) reviewedIntent() (native.ConfigSyncIntent, error) {
	var intent native.ConfigSyncIntent
	if strings.TrimSpace(p.RequestID.ValueString()) == "" {
		return intent, fmt.Errorf("request_id must be nonempty")
	}
	decoder := json.NewDecoder(strings.NewReader(p.Intent.ValueString()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil {
		return intent, fmt.Errorf("invalid reviewed ConfigSync intent: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return intent, fmt.Errorf("intent must contain one ConfigSync JSON object")
	}
	if intent.Writer == "" || intent.Target.Group == "" || len(intent.Target.Peers) < 2 {
		return intent, fmt.Errorf("the intent must identify a writer, group and all peers")
	}
	return intent, nil
}

func (r *configSyncResource) estate() (*native.Estate, error) {
	if r.client == nil {
		return nil, fmt.Errorf("the BIG-IP provider is not configured")
	}
	return r.client.adaptor.Estate()
}

type configSyncReview struct {
	Intent   native.ConfigSyncIntent   `json:"intent"`
	Preview  *native.ConfigSyncPreview `json:"preview,omitempty"`
	Recovery string                    `json:"recovery,omitempty"`
}

func (r *configSyncResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	var plan, state configSyncPlan
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Intent.IsUnknown() || plan.RequestID.IsUnknown() {
		deferReview(ctx, req.Plan, "accept_receiving_save", &resp.Diagnostics)
		return
	}
	intent, err := plan.reviewedIntent()
	if err != nil {
		resp.Diagnostics.AddError("Review BIG-IP ConfigSync", err.Error())
		return
	}
	estate, err := r.estate()
	if err != nil {
		resp.Diagnostics.AddError("Open BIG-IP estate", err.Error())
		return
	}
	defer estate.Close()
	record, err := estate.ConfigSyncStatus(ctx, plan.RequestID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP ConfigSync request", err.Error())
		return
	}

	review := configSyncReview{Intent: intent}
	if record == nil {
		plan.RunID, plan.Acknowledged = types.StringUnknown(), types.BoolUnknown()
		pending, err := estate.PreviewConfigSync(ctx, intent)
		if err != nil {
			resp.Diagnostics.AddError("Preview BIG-IP ConfigSync", err.Error())
			return
		}
		review.Preview = &pending
	} else {
		if !reflect.DeepEqual(record.Intent, intent) {
			resp.Diagnostics.AddError("Review BIG-IP ConfigSync", "The request_id is already bound to another reviewed intent.")
			return
		}
		review.Recovery = record.ID
		if record.State == "satisfied" {
			plan.RunID = types.StringValue(record.ID)
			plan.Acknowledged = types.BoolValue(record.Acknowledged)
			if state.RequestID.Equal(plan.RequestID) && state.Intent.Equal(plan.Intent) {
				plan.Preview = state.Preview
				resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
				return
			}
		}
	}
	preview, err := json.Marshal(review)
	if err != nil {
		resp.Diagnostics.AddError("Store BIG-IP ConfigSync preview", err.Error())
		return
	}
	plan.Preview = types.StringValue(string(preview))
	resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
}

func (r *configSyncResource) apply(ctx context.Context, plan *configSyncPlan, diagnostics *diag.Diagnostics) {
	intent, err := plan.reviewedIntent()
	if err != nil {
		diagnostics.AddError("Apply BIG-IP ConfigSync", err.Error())
		return
	}
	var review configSyncReview
	if plan.Preview.IsUnknown() || json.Unmarshal([]byte(plan.Preview.ValueString()), &review) != nil ||
		!reflect.DeepEqual(review.Intent, intent) {
		diagnostics.AddError("Apply BIG-IP ConfigSync", "The reviewed ConfigSync preview is missing. Plan with the exact peer revisions available.")
		return
	}
	if review.Preview != nil && !review.Preview.Ready && !review.Preview.Evidence.Converged {
		diagnostics.AddError("Apply BIG-IP ConfigSync", "The reviewed preview reported blocked peers.")
		return
	}
	estate, err := r.estate()
	if err != nil {
		diagnostics.AddError("Open BIG-IP estate", err.Error())
		return
	}
	defer estate.Close()
	requiredRun := review.Recovery
	if requiredRun == "" {
		requiredRun = plan.RunID.ValueString()
	}
	if requiredRun == "" && review.Preview == nil {
		diagnostics.AddError("Apply BIG-IP ConfigSync", "The plan has neither a reviewed preview nor a journalled request.")
		return
	}
	if requiredRun != "" {
		record, err := estate.ConfigSyncStatus(ctx, plan.RequestID.ValueString())
		if err != nil {
			diagnostics.AddError("Read BIG-IP ConfigSync request", err.Error())
			return
		}
		if record == nil || record.ID != requiredRun {
			diagnostics.AddError("Recover BIG-IP ConfigSync", "The journal no longer has the request found during planning.")
			return
		}
	}
	accept := requiredRun == "" && review.Preview.Ready && plan.AcceptReceivingSave.ValueBool()
	result, err := estate.ApplyConfigSync(ctx, plan.RequestID.ValueString(), intent, accept)
	if err != nil {
		var problem *bigip.Error
		var stopped *native.WaitError
		id := requiredRun
		if errors.As(err, &problem) && problem.Run != "" {
			id = problem.Run
		} else if errors.As(err, &stopped) && stopped.Run != "" {
			id = stopped.Run
		}
		diagnostics.AddError("Apply BIG-IP ConfigSync", applyError(id, err))
		return
	}
	plan.RunID = types.StringValue(result.ID)
	plan.Acknowledged = types.BoolValue(result.Acknowledged)
}

func (r *configSyncResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan configSyncPlan
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !resp.Diagnostics.HasError() {
		r.apply(ctx, &plan, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	}
}

func (r *configSyncResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan configSyncPlan
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !resp.Diagnostics.HasError() {
		r.apply(ctx, &plan, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	}
}

func (r *configSyncResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state configSyncPlan
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || r.client == nil {
		return
	}
	estate, err := r.estate()
	if err != nil {
		resp.Diagnostics.AddError("Open BIG-IP estate", err.Error())
		return
	}
	defer estate.Close()
	record, err := estate.ConfigSyncStatus(ctx, state.RequestID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP ConfigSync request", err.Error())
		return
	}
	intent, err := state.reviewedIntent()
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP ConfigSync request", err.Error())
		return
	}
	if record == nil || record.ID != state.RunID.ValueString() || record.State != "satisfied" || !reflect.DeepEqual(record.Intent, intent) {
		resp.Diagnostics.AddError("Read BIG-IP ConfigSync request", "The journal no longer has this completed request. Restore the matching journal before managing the resource.")
	}
}

func (*configSyncResource) Delete(ctx context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.State.RemoveResource(ctx)
}
