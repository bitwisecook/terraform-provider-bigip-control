// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type workloadStagePreviewReader struct{ client *client }

func (*workloadStagePreviewReader) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_workload_stage_preview"
}

func (*workloadStagePreviewReader) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reviews a native workload stage without device writes.",
		Attributes: map[string]schema.Attribute{
			"release":             schema.StringAttribute{Required: true, Description: "Stable release name."},
			"stage":               schema.StringAttribute{Required: true, Description: "Stable stage name within the release."},
			"authorities":         schema.ListAttribute{Required: true, ElementType: types.StringType, Description: "Management authorities in switch order."},
			"document":            schema.StringAttribute{Required: true, Sensitive: true, Description: "Native workload YAML or JSON."},
			"placement":           schema.MapAttribute{Required: true, ElementType: types.StringType, Description: "Role-to-authority bindings."},
			"policy":              schema.StringAttribute{Optional: true, Description: "revert (default), hold or retry."},
			"accept_irreversible": schema.BoolAttribute{Optional: true, Description: "Include acceptance of irreversible steps in the approval."},
			"config_sync":         schema.StringAttribute{Optional: true, Description: "Reviewed manual ConfigSync groups as JSON. Requires the hold policy."},
			"preview":             schema.StringAttribute{Computed: true, Sensitive: true, Description: "Participant previews or the existing stage's journal status, as JSON."},
			"approval":            schema.StringAttribute{Computed: true, Description: "Digest binding the stage to its participant previews."},
			"stage_id":            schema.StringAttribute{Computed: true, Description: "Durable estate journal ID."},
		},
	}
}

func (r *workloadStagePreviewReader) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*client)
	if !ok {
		resp.Diagnostics.AddError("Configure BIG-IP workload stage preview", "Expected a BIG-IP provider client.")
		return
	}
	r.client = client
}

type workloadStagePreviewState struct {
	workloadStageInputs
	Preview  types.String `tfsdk:"preview"`
	Approval types.String `tfsdk:"approval"`
	StageID  types.String `tfsdk:"stage_id"`
}

func (r *workloadStagePreviewReader) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Review BIG-IP workload stage", "The BIG-IP provider is not configured.")
		return
	}
	var state workloadStagePreviewState
	resp.Diagnostics.Append(req.Config.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	options := state.options(ctx, &resp.Diagnostics)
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
	status, err := stage.Status()
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP workload stage", err.Error())
		return
	}
	var preview []byte
	var approval string
	if status == nil {
		preview, err = stage.Preview(ctx)
		if err == nil {
			approval, err = readStageApproval(preview, options.AcceptIrreversible, &resp.Diagnostics)
		}
	} else {
		if status.State == "aborted" || status.State == "partial" {
			resp.Diagnostics.AddError("Review BIG-IP workload stage", stageFailed(status))
			return
		}
		if status.Approval == "" {
			resp.Diagnostics.AddError("Review BIG-IP workload stage", "The recorded stage has no Terraform workload approval.")
			return
		}
		approval = status.Approval
		preview, err = json.Marshal(status)
	}
	if err != nil {
		resp.Diagnostics.AddError("Review BIG-IP workload stage", err.Error())
		return
	}
	state.StageID = types.StringValue(stage.ID())
	state.Approval = types.StringValue(approval)
	state.Preview = types.StringValue(string(preview))
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
