// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type workloadStageResource struct{ client *client }

func newWorkloadStage() resource.Resource { return &workloadStageResource{} }

func (*workloadStageResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_workload_stage"
}

func (*workloadStageResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A reviewed native workload across an ordered estate stage. Removal releases the Terraform state entry.",
		Attributes: map[string]schema.Attribute{
			"release":             schema.StringAttribute{Required: true, Description: "Stable release name."},
			"stage":               schema.StringAttribute{Required: true, Description: "Stable stage name within the release."},
			"authorities":         schema.ListAttribute{Required: true, ElementType: types.StringType, Description: "Configured management authorities in switch order."},
			"document":            schema.StringAttribute{Required: true, Sensitive: true, Description: "Native workload YAML or JSON."},
			"placement":           schema.MapAttribute{Required: true, ElementType: types.StringType, Description: "Role-to-authority bindings."},
			"policy":              schema.StringAttribute{Optional: true, Description: "revert (default), hold or retry."},
			"accept_irreversible": schema.BoolAttribute{Optional: true, Description: "Accept irreversible steps shown in this preview."},
			"config_sync":         schema.StringAttribute{Optional: true, Description: "Reviewed manual ConfigSync groups as JSON. Requires the hold policy."},
			"approval":            schema.StringAttribute{Required: true, Description: "Reviewed digest from the workload stage preview data source."},
			"management_scope":    schema.StringAttribute{Computed: true, Description: "Fingerprint of the reviewed management endpoints."},
			"stage_id":            schema.StringAttribute{Computed: true, Description: "Durable estate journal ID."},
			"in_sync":             schema.BoolAttribute{Computed: true, Description: "Whether the journal confirms the stage has committed."},
		},
	}
}

func (r *workloadStageResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*client)
	if !ok {
		resp.Diagnostics.AddError("Configure BIG-IP workload stage", "Expected a BIG-IP provider client.")
		return
	}
	r.client = client
}

type workloadStageInputs struct {
	Release      types.String `tfsdk:"release"`
	Stage        types.String `tfsdk:"stage"`
	Authorities  types.List   `tfsdk:"authorities"`
	Document     types.String `tfsdk:"document"`
	Placement    types.Map    `tfsdk:"placement"`
	Policy       types.String `tfsdk:"policy"`
	Irreversible types.Bool   `tfsdk:"accept_irreversible"`
	ConfigSync   types.String `tfsdk:"config_sync"`
}

type workloadStagePlan struct {
	workloadStageInputs
	Approval types.String `tfsdk:"approval"`
	Scope    types.String `tfsdk:"management_scope"`
	StageID  types.String `tfsdk:"stage_id"`
	InSync   types.Bool   `tfsdk:"in_sync"`
}

func (p workloadStageInputs) known() bool {
	if p.Release.IsUnknown() || p.Stage.IsUnknown() || p.Document.IsUnknown() ||
		p.Authorities.IsUnknown() || p.Placement.IsUnknown() || p.Policy.IsUnknown() || p.Irreversible.IsUnknown() || p.ConfigSync.IsUnknown() {
		return false
	}
	for _, authority := range p.Authorities.Elements() {
		if authority.IsUnknown() {
			return false
		}
	}
	for _, authority := range p.Placement.Elements() {
		if authority.IsUnknown() {
			return false
		}
	}
	return true
}

func (p workloadStageInputs) options(ctx context.Context, diagnostics *diag.Diagnostics) native.WorkloadStageOptions {
	options := native.WorkloadStageOptions{
		Release: p.Release.ValueString(), Stage: p.Stage.ValueString(), Policy: p.Policy.ValueString(),
		Document: []byte(p.Document.ValueString()), AcceptIrreversible: p.Irreversible.ValueBool(),
	}
	diagnostics.Append(p.Authorities.ElementsAs(ctx, &options.Authorities, false)...)
	diagnostics.Append(p.Placement.ElementsAs(ctx, &options.Placement, false)...)
	if strings.TrimSpace(options.Release) == "" || strings.TrimSpace(options.Stage) == "" || len(options.Authorities) == 0 {
		diagnostics.AddError("Invalid BIG-IP workload stage", "Use a release and stage name and at least one authority.")
	}
	if !p.ConfigSync.IsNull() {
		groups, err := workloadStageGroups(p.ConfigSync.ValueString())
		if err != nil {
			diagnostics.AddError("Invalid BIG-IP workload stage ConfigSync groups", err.Error())
		}
		if len(groups) != 0 && options.Policy != "hold" {
			diagnostics.AddError("Invalid BIG-IP workload stage ConfigSync policy", "Set policy to hold when attaching ConfigSync groups.")
		}
		options.ConfigSync = groups
	}
	return options
}

func workloadStageGroups(input string) ([]native.WorkloadStageSyncGroup, error) {
	var reviewed []struct {
		native.ConfigSyncTarget
		Writer              string `json:"writer"`
		TrafficGroup        string `json:"traffic_group"`
		AcceptReceivingSave bool   `json:"accept_receiving_save"`
	}
	decoder := json.NewDecoder(strings.NewReader(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&reviewed); err != nil {
		return nil, fmt.Errorf("decode config_sync: %w", err)
	}
	if reviewed == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("config_sync must contain one JSON array of reviewed groups")
	}
	groups := make([]native.WorkloadStageSyncGroup, 0, len(reviewed))
	for _, group := range reviewed {
		groups = append(groups, native.WorkloadStageSyncGroup{
			Writer: group.Writer, Before: group.ConfigSyncTarget, TrafficGroup: group.TrafficGroup,
			AcceptReceivingSave: group.AcceptReceivingSave,
		})
	}
	return groups, nil
}

func (c *client) workloadStageScope(options native.WorkloadStageOptions) (string, error) {
	authorities := append([]string(nil), options.Authorities...)
	for _, group := range options.ConfigSync {
		for authority := range group.Before.Peers {
			authorities = append(authorities, authority)
		}
	}
	endpoints := make(map[string][2]string, len(authorities))
	for _, name := range authorities {
		connection, ok := c.connections[name]
		if !ok {
			return "", fmt.Errorf("management authority %q is not configured in the provider", name)
		}
		endpoints[name] = [2]string{connection.endpoint, connection.account}
	}
	encoded, err := json.Marshal(endpoints)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func (c *client) openWorkloadStage(options native.WorkloadStageOptions) (*native.WorkloadStage, error) {
	estate, err := c.adaptor.Estate()
	if err != nil {
		return nil, err
	}
	defer estate.Close()
	return estate.WorkloadStage(options)
}

func (r *workloadStageResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	var plan workloadStagePlan
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.known() || plan.Approval.IsUnknown() || plan.Approval.ValueString() == "" {
		resp.Diagnostics.AddError("Review BIG-IP workload stage", "All stage inputs and the preview data source approval must be known during plan.")
		return
	}
	options := plan.options(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	scope, err := r.client.workloadStageScope(options)
	if err != nil {
		resp.Diagnostics.AddError("Bind BIG-IP management scope", err.Error())
		return
	}
	options.Scope = scope
	stage, err := r.client.openWorkloadStage(options)
	if err != nil {
		resp.Diagnostics.AddError("Draft BIG-IP workload stage", err.Error())
		return
	}
	defer stage.Close()
	plan.Scope = types.StringValue(scope)
	plan.StageID = types.StringValue(stage.ID())
	plan.InSync = types.BoolValue(true)
	resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
}

func readStageApproval(raw []byte, acceptIrreversible bool, diags *diag.Diagnostics) (string, error) {
	var review struct {
		Approval     string `json:"approval"`
		Participants []struct {
			Name    string `json:"name"`
			Preview struct {
				Blockers     []string      `json:"blockers"`
				Irreversible []previewNote `json:"irreversible"`
				Warnings     []previewNote `json:"warnings"`
			} `json:"preview"`
		} `json:"participants"`
	}
	if err := json.Unmarshal(raw, &review); err != nil {
		return "", err
	}
	if review.Approval == "" {
		return "", fmt.Errorf("the native stage did not supply a preview digest")
	}
	for _, participant := range review.Participants {
		if len(participant.Preview.Blockers) != 0 {
			return "", fmt.Errorf("%s: %s", participant.Name, strings.Join(participant.Preview.Blockers, ", "))
		}
		if len(participant.Preview.Irreversible) != 0 && !acceptIrreversible {
			return "", fmt.Errorf("%s has irreversible steps. Set accept_irreversible to approve them:\n%s",
				participant.Name, listNotes(participant.Preview.Irreversible))
		}
		// The preview attribute is sensitive, so the plan does not show it.
		warnIrreversible(participant.Preview.Irreversible, "workload stage on "+participant.Name, diags)
		warnUnchecked(participant.Preview.Warnings, "workload stage on "+participant.Name, diags)
	}
	return review.Approval, nil
}

func stageFailed(status *native.WorkloadStageStatus) string {
	message := fmt.Sprintf("Stage %s is %s.", status.ID, status.State)
	if status.FirstFailure != nil {
		message += fmt.Sprintf(" %s: %s (%s).", status.FirstFailure.Name, status.FirstFailure.Message, status.FirstFailure.Code)
	}
	if status.State == "aborted" || status.State == "partial" {
		return message + " Use a new release or stage for another attempt."
	}
	return message + " Apply again with the same configuration to recover the existing stage."
}

func (r *workloadStageResource) apply(ctx context.Context, plan *workloadStagePlan, diagnostics *diag.Diagnostics) {
	if r.client == nil || !plan.known() {
		diagnostics.AddError("Apply BIG-IP workload stage", "Review the stage with known provider configuration and inputs before applying.")
		return
	}
	approval := plan.Approval.ValueString()
	if approval == "" || plan.StageID.ValueString() == "" || plan.Scope.ValueString() == "" {
		diagnostics.AddError("Apply BIG-IP workload stage", "The reviewed stage plan is missing. Run Terraform plan again.")
		return
	}
	options := plan.options(ctx, diagnostics)
	if diagnostics.HasError() {
		return
	}
	scope, err := r.client.workloadStageScope(options)
	if err != nil || scope != plan.Scope.ValueString() {
		diagnostics.AddError("Apply BIG-IP workload stage", "The management endpoints changed after the plan. Run Terraform plan again.")
		return
	}
	options.Scope = scope
	stage, err := r.client.openWorkloadStage(options)
	if err != nil {
		diagnostics.AddError("Draft BIG-IP workload stage", err.Error())
		return
	}
	defer stage.Close()
	status, err := stage.Status()
	if err != nil {
		diagnostics.AddError("Read BIG-IP workload stage", err.Error())
		return
	}
	if stage.ID() != plan.StageID.ValueString() {
		diagnostics.AddError("Apply BIG-IP workload stage", "The stage identity changed after the plan.")
		return
	}
	if status != nil && status.Approval != approval {
		diagnostics.AddError("Apply BIG-IP workload stage", "The journal has a stage admitted under another preview. Run Terraform plan again to review the recorded stage.")
		return
	}
	if status == nil {
		if _, err = stage.CommitApproved(ctx, approval); err == nil {
			status, err = stage.Status()
		}
	} else if status.State != "committed" && status.State != "aborted" && status.State != "partial" {
		status, err = stage.Recover(ctx)
	}
	if err != nil {
		diagnostics.AddError("Apply BIG-IP workload stage", fmt.Sprintf("Stage %s: %v", stage.ID(), err))
		return
	}
	if status == nil {
		diagnostics.AddError("Apply BIG-IP workload stage", "The journal has no record of the stage.")
		return
	}
	if status.State != "committed" {
		diagnostics.AddError("Apply BIG-IP workload stage", stageFailed(status))
		return
	}
	plan.InSync = types.BoolValue(true)
}

func (r *workloadStageResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan workloadStagePlan
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !resp.Diagnostics.HasError() {
		r.apply(ctx, &plan, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	}
}

func (r *workloadStageResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan workloadStagePlan
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !resp.Diagnostics.HasError() {
		r.apply(ctx, &plan, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	}
}

func (r *workloadStageResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state workloadStagePlan
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || r.client == nil {
		return
	}
	if state.Scope.ValueString() == "" || state.Approval.ValueString() == "" {
		resp.Diagnostics.AddError("Read BIG-IP workload stage", "The state is missing its review and management scope.")
		return
	}
	options := state.options(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	options.Scope = state.Scope.ValueString()
	stage, err := r.client.openWorkloadStage(options)
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP workload stage", err.Error())
		return
	}
	defer stage.Close()
	status, err := stage.Status()
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP workload stage", err.Error())
		return
	}
	if status == nil || status.ID != state.StageID.ValueString() || status.Approval != state.Approval.ValueString() || status.State != "committed" {
		resp.Diagnostics.AddError("Read BIG-IP workload stage", "Restore the journal containing the completed stage before managing this state.")
	}
}

func (*workloadStageResource) Delete(ctx context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.State.RemoveResource(ctx)
}
