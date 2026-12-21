// SPDX-License-Identifier: MIT

package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type licenseReader struct {
	client *client
}

func (*licenseReader) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_license_status"
}

func (*licenseReader) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Selected fields from the running BIG-IP licence report.",
		Attributes: map[string]schema.Attribute{
			"id":                 schema.StringAttribute{Computed: true, Description: "Authority and report name."},
			"licensed_version":   schema.StringAttribute{Computed: true, Description: "Software version covered by the reported licence."},
			"platform_id":        schema.StringAttribute{Computed: true, Description: "Platform identifier reported by the licence."},
			"license_end_date":   schema.StringAttribute{Computed: true, Description: "End date in the device's format, when reported."},
			"service_check_date": schema.StringAttribute{Computed: true, Description: "Service-check date in the device's format, when reported."},
		},
	}
}

func (r *licenseReader) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

type licenseState struct {
	ID               types.String `tfsdk:"id"`
	LicensedVersion  types.String `tfsdk:"licensed_version"`
	PlatformID       types.String `tfsdk:"platform_id"`
	LicenseEndDate   types.String `tfsdk:"license_end_date"`
	ServiceCheckDate types.String `tfsdk:"service_check_date"`
}

func (r *licenseReader) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	const summary = "Read BIG-IP licence status"
	if r.client == nil {
		resp.Diagnostics.AddError(summary, "The BIG-IP provider is not configured.")
		return
	}
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		resp.Diagnostics.AddError(summary, err.Error())
		return
	}
	defer device.Close()
	report, err := device.LicenseStatus(ctx)
	if err != nil {
		resp.Diagnostics.AddError(summary, err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, licenseState{
		ID:               types.StringValue(r.client.objectID("license-status")),
		LicensedVersion:  types.StringPointerValue(report.LicensedVersion),
		PlatformID:       types.StringPointerValue(report.PlatformID),
		LicenseEndDate:   types.StringPointerValue(report.LicenseEndDate),
		ServiceCheckDate: types.StringPointerValue(report.ServiceCheckDate),
	})...)
}
