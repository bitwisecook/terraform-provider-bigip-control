// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type configSyncReader struct {
	client *client
}

func (*configSyncReader) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_config_sync_group"
}

func (*configSyncReader) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads one BIG-IP management endpoint's view of a ConfigSync group.",
		Attributes: map[string]schema.Attribute{
			"id":                schema.StringAttribute{Computed: true, Description: "Authority and group path."},
			"group":             schema.StringAttribute{Required: true, Description: "Full path of the ConfigSync group."},
			"local_device":      schema.StringAttribute{Computed: true, Description: "Full CM device path of this management endpoint."},
			"auto_sync":         schema.BoolAttribute{Computed: true, Description: "Whether the group automatically synchronises configuration."},
			"full_load_on_sync": schema.BoolAttribute{Computed: true, Description: "Whether the group requests a full load for every sync."},
			"group_type":        schema.StringAttribute{Computed: true, Description: "Configured device-group kind."},
			"members_json":      schema.StringAttribute{Computed: true, Description: "Member revision map as JSON. Each revision has originator, id, device_data_id and timestamp. An uninitialised member maps to null."},
		},
	}
}

func (r *configSyncReader) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

type configSyncState struct {
	ID             types.String `tfsdk:"id"`
	Group          types.String `tfsdk:"group"`
	LocalDevice    types.String `tfsdk:"local_device"`
	AutoSync       types.Bool   `tfsdk:"auto_sync"`
	FullLoadOnSync types.Bool   `tfsdk:"full_load_on_sync"`
	GroupType      types.String `tfsdk:"group_type"`
	MembersJSON    types.String `tfsdk:"members_json"`
}

func (r *configSyncReader) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	const summary = "Read BIG-IP ConfigSync group"
	if r.client == nil {
		resp.Diagnostics.AddError(summary, "The BIG-IP provider is not configured.")
		return
	}
	var state configSyncState
	resp.Diagnostics.Append(req.Config.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		resp.Diagnostics.AddError(summary, err.Error())
		return
	}
	defer device.Close()
	report, err := device.ConfigSyncGroup(ctx, state.Group.ValueString())
	if err != nil {
		resp.Diagnostics.AddError(summary, err.Error())
		return
	}
	members, err := json.Marshal(report.Members)
	if err != nil {
		resp.Diagnostics.AddError(summary, err.Error())
		return
	}
	state.ID = types.StringValue(r.client.objectID(report.Group))
	state.LocalDevice = types.StringValue(report.Local)
	state.AutoSync = types.BoolPointerValue(report.AutoSync)
	state.FullLoadOnSync = types.BoolPointerValue(report.FullLoadOnSync)
	state.GroupType = types.StringPointerValue(report.Kind)
	state.MembersJSON = types.StringValue(string(members))
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
