// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/secret"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type configuration struct {
	Endpoint  types.String `tfsdk:"endpoint"`
	Authority types.String `tfsdk:"authority"`
	Username  types.String `tfsdk:"username"`
	Journal   types.String `tfsdk:"journal"`
	Audit     types.String `tfsdk:"audit"`
	CAFile    types.String `tfsdk:"ca_file"`
	Peers     types.Map    `tfsdk:"peers"`
}

type peerConfiguration struct {
	Endpoint    types.String `tfsdk:"endpoint"`
	Username    types.String `tfsdk:"username"`
	PasswordEnv types.String `tfsdk:"password_env"`
	CAFile      types.String `tfsdk:"ca_file"`
}

type managementConnection struct {
	endpoint    string
	account     string
	passwordEnv string
	caFile      string
}

type controller struct {
	open func(context.Context, configuration) (*client, error)
}

type client struct {
	adaptor     *native.Adaptor
	authority   string
	endpoint    string
	account     string
	journal     string
	audit       string
	connections map[string]managementConnection
}

func New() provider.Provider { return &controller{open: openDevice} }

func (*controller) Metadata(_ context.Context, _ provider.MetadataRequest, out *provider.MetadataResponse) {
	out.TypeName = "bigipcontrol"
	out.Version = "0.1.0"
}

func (*controller) Schema(_ context.Context, _ provider.SchemaRequest, out *provider.SchemaResponse) {
	out.Schema = schema.Schema{Description: "Previews and changes BIG-IP systems through the bigip-control library.", Attributes: map[string]schema.Attribute{
		"endpoint":  schema.StringAttribute{Required: true, Description: "Management host and HTTPS port."},
		"authority": schema.StringAttribute{Required: true, Description: "Authority name used for workload placement."},
		"username":  schema.StringAttribute{Required: true, Description: "Management account. Its password comes from the environment variable BIGIP_PASSWORD."},
		"journal":   schema.StringAttribute{Required: true, Description: "Durable journal directory retained across Terraform processes."},
		"ca_file": schema.StringAttribute{Optional: true, Description: "PEM file of the certificate authorities to trust in place of " +
			"the public ones. The device certificate must have the endpoint in its subject alternative name."},
		"peers": schema.MapNestedAttribute{
			Optional:    true,
			Description: "Additional management endpoints keyed by stable journal authority.",
			NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"endpoint":     schema.StringAttribute{Required: true, Description: "Management host and HTTPS port."},
				"username":     schema.StringAttribute{Required: true, Description: "Management account of this endpoint."},
				"password_env": schema.StringAttribute{Required: true, Description: "Environment variable holding this endpoint's management password."},
				"ca_file":      schema.StringAttribute{Optional: true, Description: "As ca_file of the provider, which is the default. An empty string trusts the public authorities."},
			}},
		},
		"audit": schema.StringAttribute{Optional: true, Description: "on-recovery (default) or always."},
	}}
}

func (p *controller) Configure(ctx context.Context, in provider.ConfigureRequest, out *provider.ConfigureResponse) {
	var settings configuration
	out.Diagnostics.Append(in.Config.Get(ctx, &settings)...)
	if out.Diagnostics.HasError() {
		return
	}
	for name, value := range map[string]types.String{
		"endpoint": settings.Endpoint, "authority": settings.Authority, "username": settings.Username, "journal": settings.Journal,
	} {
		if value.IsUnknown() || value.IsNull() || value.ValueString() == "" {
			out.Diagnostics.AddError("Incomplete BIG-IP provider configuration", name+" must be known and nonempty.")
		}
	}
	if settings.Audit.IsUnknown() ||
		(!settings.Audit.IsNull() && settings.Audit.ValueString() != "on-recovery" && settings.Audit.ValueString() != "always") {
		out.Diagnostics.AddError("Invalid audit policy", "Use on-recovery or always.")
	}
	if out.Diagnostics.HasError() {
		return
	}

	connections, err := managementConnections(ctx, settings)
	if err != nil {
		out.Diagnostics.AddError("Configure BIG-IP management scope", err.Error())
		return
	}
	device, err := p.open(ctx, settings)
	if err != nil {
		out.Diagnostics.AddError("Open BIG-IP provider", err.Error())
		return
	}
	device.connections = connections
	out.ResourceData = device
	out.DataSourceData = device
}

// openDevice opens the configured devices. A connection has the endpoint and
// the account, and gets its password from the environment for each request.
func openDevice(ctx context.Context, settings configuration) (*client, error) {
	journal, err := filepath.Abs(settings.Journal.ValueString())
	if err != nil {
		return nil, err
	}
	authority := settings.Authority.ValueString()
	endpoint := settings.Endpoint.ValueString()
	connections, err := managementConnections(ctx, settings)
	if err != nil {
		return nil, err
	}
	type login struct{ endpoint, account string }
	passwords := make(map[login]string, len(connections))
	drivers := make(native.Drivers, len(connections))
	for name, connection := range connections {
		https, err := native.HTTPS(connection.endpoint, connection.account, native.TLSOptions{CAFile: connection.caFile})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		defer https.Close()
		tmsh, err := native.ShellOverREST(https)
		if err != nil {
			return nil, err
		}
		defer tmsh.Close()
		passwords[login{connection.endpoint, connection.account}] = connection.passwordEnv
		drivers[name] = []native.Driver{
			native.RestDriver{Connection: https}, native.TmshDriver{Connection: tmsh},
		}
	}
	adaptor, err := native.Open(ctx, drivers, native.Providers{
		Journal: journal,
		Credentials: func(_ context.Context, endpoint, account string) ([]byte, error) {
			name, found := passwords[login{endpoint, account}]
			if !found {
				return nil, fmt.Errorf("no credential reference for the management endpoint")
			}
			if value := os.Getenv(name); value != "" {
				return []byte(value), nil
			}
			return nil, fmt.Errorf("the management credential environment variable is empty")
		},
		Secrets: secret.SecretResolverFunc(func(_ context.Context, lookup secret.SecretLookup) ([]byte, error) {
			if lookup.Source != "terraform-env" || lookup.Version == "" {
				return nil, fmt.Errorf("the protected input needs an environment source and a version")
			}
			return environmentDocument(lookup.Location)
		}),
	})
	if err != nil {
		return nil, err
	}
	audit := settings.Audit.ValueString()
	if audit == "" {
		audit = "on-recovery"
	}
	return &client{
		adaptor: adaptor, authority: authority, endpoint: endpoint,
		account: settings.Username.ValueString(), journal: journal, audit: audit,
	}, nil
}

func managementConnections(ctx context.Context, settings configuration) (map[string]managementConnection, error) {
	authority, endpoint := settings.Authority.ValueString(), settings.Endpoint.ValueString()
	if settings.CAFile.IsUnknown() {
		return nil, fmt.Errorf("ca_file must be known")
	}
	connections := map[string]managementConnection{
		authority: {endpoint, settings.Username.ValueString(), "BIGIP_PASSWORD", settings.CAFile.ValueString()},
	}
	if settings.Peers.IsNull() {
		return connections, nil
	}
	var peers map[string]peerConfiguration
	if diagnostics := settings.Peers.ElementsAs(ctx, &peers, false); diagnostics.HasError() {
		return nil, fmt.Errorf("all peer management settings must be known")
	}
	endpoints := map[string]bool{endpoint: true}
	for name, peer := range peers {
		address, user, password := peer.Endpoint.ValueString(), peer.Username.ValueString(), peer.PasswordEnv.ValueString()
		if name == "" || name == authority || address == "" || user == "" || password == "" {
			return nil, fmt.Errorf("each peer needs a separate authority, endpoint, username and password_env")
		}
		if endpoints[address] {
			return nil, fmt.Errorf("each configured authority needs a separate management endpoint")
		}
		endpoints[address] = true
		if peer.CAFile.IsUnknown() {
			return nil, fmt.Errorf("ca_file of peer %s must be known", name)
		}
		trusted := settings.CAFile
		if !peer.CAFile.IsNull() {
			trusted = peer.CAFile
		}
		connections[name] = managementConnection{address, user, password, trusted.ValueString()}
	}
	return connections, nil
}

func environmentDocument(name string) ([]byte, error) {
	if name == "BIGIP_PASSWORD" {
		return nil, fmt.Errorf("choose a separate environment variable for the protected input")
	}
	if value := os.Getenv(name); value != "" {
		return []byte(value), nil
	}
	return nil, fmt.Errorf("the environment variable for the protected input is empty")
}

func (*controller) Resources(context.Context) []func() resource.Resource {
	resources := []func() resource.Resource{newOnboarding, newWorkload, newWorkloadStage, newConfigSync}
	for _, spec := range catalogue.Resources {
		resources = append(resources, func() resource.Resource { return &objectResource{spec: spec} })
	}
	return resources
}

func (*controller) DataSources(context.Context) []func() datasource.DataSource {
	readers := []func() datasource.DataSource{
		func() datasource.DataSource { return &licenseReader{} },
		func() datasource.DataSource { return &configSyncReader{} },
		func() datasource.DataSource { return &workloadStagePreviewReader{} },
	}
	for _, spec := range catalogue.Resources {
		readers = append(readers, func() datasource.DataSource { return &objectReader{spec: spec} })
	}
	return readers
}
