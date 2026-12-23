// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	bigip "github.com/bitwisecook/bigip-control-rs/bindings/go"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/secret"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const approvedPlan = "approved_plan"

// The texts of the attributes that every resource has.
const (
	acceptText   = "Accepts the effects that the plan shows as not possible to undo. Without it, the apply refuses such a change."
	runText      = "ID in the journal of the run that made the last change."
	approvedText = "Checked transaction that the apply restores. It has no protected input, but it can have the names of objects on the device, so protect the state and the plan file."
)

type layer struct {
	kind   string
	client *client
}

func newOnboarding() resource.Resource { return &layer{kind: "onboarding"} }
func newWorkload() resource.Resource   { return &layer{kind: "workload"} }

func (r *layer) Metadata(_ context.Context, request resource.MetadataRequest, out *resource.MetadataResponse) {
	out.TypeName = request.ProviderTypeName + "_" + r.kind
}

func (r *layer) Schema(_ context.Context, _ resource.SchemaRequest, out *resource.SchemaResponse) {
	attrs := map[string]schema.Attribute{
		"name": schema.StringAttribute{Required: true, Description: "Stable name, unique per authority and resource type.",
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
		"accept_irreversible": schema.BoolAttribute{Optional: true, Description: acceptText},
		"preview":             schema.StringAttribute{Computed: true, Description: "JSON preview from the checked transaction."},
		"in_sync":             schema.BoolAttribute{Computed: true, Description: "Whether the desired configuration or DO revision has been applied."},
		"run_id":              schema.StringAttribute{Computed: true, Description: runText},
	}
	attrs[approvedPlan] = schema.StringAttribute{Computed: true, Sensitive: true,
		Description: approvedText}
	if r.kind == "onboarding" {
		attrs["engine"] = schema.StringAttribute{Required: true, Description: "native, do, extension, first_contact, software, dns or ntp."}
		attrs["module"] = schema.StringAttribute{Optional: true, Description: "BIG-IP module to provision with the native engine, such as ltm."}
		attrs["level"] = schema.StringAttribute{Optional: true, Description: "Level of the module: none, minimum, nominal or dedicated."}
		attrs["document_env"] = schema.StringAttribute{Optional: true, Description: "Environment variable holding the DO JSON declaration."}
		attrs["document_version"] = schema.StringAttribute{Optional: true, Description: "Immutable version of the DO document."}
		attrs["package_action"] = schema.StringAttribute{Optional: true, Description: "install, upgrade or uninstall an extension RPM."}
		attrs["package_sha256"] = schema.StringAttribute{Optional: true, Description: "Expected SHA-256 of the staged RPM for install or upgrade."}
		attrs["package_from"] = schema.StringAttribute{Optional: true, Description: "Exact installed RPM identity expected before an upgrade."}

		attrs["package_name"] = schema.StringAttribute{Optional: true, Description: "Exact RPM identity without .rpm."}
		attrs["image"] = schema.StringAttribute{Optional: true, Description: "Name of the software ISO already staged on the device."}
		attrs["image_sha256"] = schema.StringAttribute{Optional: true, Description: "Reviewed SHA-256 digest of the staged ISO."}
		attrs["volume"] = schema.StringAttribute{Optional: true, Description: "Inactive boot volume for the installation."}
		attrs["name_servers"] = schema.ListAttribute{Optional: true, ElementType: types.StringType, Description: "Ordered management DNS resolver addresses."}
		attrs["search"] = schema.ListAttribute{Optional: true, ElementType: types.StringType, Description: "Ordered management DNS search domains."}
		attrs["servers"] = schema.ListAttribute{Optional: true, ElementType: types.StringType, Description: "Management NTP sources."}
		attrs["bootstrap_env"] = schema.StringAttribute{Optional: true, Description: "Environment variable holding the expired management password."}
		attrs["replacement_env"] = schema.StringAttribute{Optional: true, Description: "Environment variable holding its replacement."}
		attrs["password_version"] = schema.StringAttribute{Optional: true, Description: "Immutable version of the bootstrap and replacement password pair."}

	} else {
		attrs["engine"] = schema.StringAttribute{Optional: true, Description: "native (default), declared, iapp or iapps_lx.",
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
		attrs["owner"] = schema.StringAttribute{Optional: true, Description: "Workload owner for a Declarative API, classic iApp or iApps LX operation."}
		attrs["document"] = schema.StringAttribute{Optional: true, Description: "Native workload YAML or JSON, or Declarative API JSON."}
		attrs["retire_application"] = schema.StringAttribute{Optional: true, Description: "Fully qualified Declarative API application path to retire. Replaces document for the declared engine."}
		attrs["iapp"] = schema.SingleNestedAttribute{
			Optional: true, Description: "Lifecycle of a classic iApp service.",
			Attributes: classicIAppSchema(),
		}
		attrs["iapps_lx"] = schema.SingleNestedAttribute{
			Optional: true, Description: "Creation or transition of an iApps LX workload block.",
			Attributes: map[string]schema.Attribute{
				"block_id": schema.StringAttribute{Optional: true, Description: "UUID of the instance."},
				"action":   schema.StringAttribute{Required: true, Description: "create, update_inputs, activate, deactivate or delete."},
				"creation": schema.SingleNestedAttribute{Optional: true, Description: "Template and inputs of a new block, for the action create.",
					Attributes: reviewedTemplateSchema("Installed template UUID.")},
				"input_update": schema.SingleNestedAttribute{
					Optional: true, Description: "Replacement inputs, for the action update_inputs.", Attributes: map[string]schema.Attribute{
						"parameters_env":     schema.StringAttribute{Required: true, Description: "Environment variable containing the replacement input mapping."},
						"parameters_version": schema.StringAttribute{Required: true, Description: "Immutable version of the replacement inputs."},
					},
				},
			},
		}

		attrs["created_block_id"] = schema.StringAttribute{Computed: true, Description: "Device-assigned UUID of an acknowledged iApps LX creation."}

		attrs["placement"] = schema.MapAttribute{Optional: true, ElementType: types.StringType,
			Description: "Workload roles mapped to authorities."}
	}
	description := "Changes the device before its applications: module provisioning, a Declarative Onboarding document, an extension package, " +
		"the expired password of a new device, a software image, or the DNS and NTP servers of the management plane. " +
		"The engine selects one of them. Destroying the resource only releases the Terraform state."
	if r.kind == "workload" {
		description = "Applies the objects of one application: a native workload document, a Declarative API document, a classic iApp service or an " +
			"iApps LX block. Destroying the resource only releases the Terraform state."
	}
	out.Schema = schema.Schema{Description: description, Attributes: attrs}
}

func reviewedTemplateSchema(description string) map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"name":               schema.StringAttribute{Required: true, Description: "Name of the workload instance."},
		"template":           schema.StringAttribute{Required: true, Description: description},
		"generation":         schema.Int64Attribute{Required: true, Description: "Reviewed template generation."},
		"parameters_env":     schema.StringAttribute{Required: true, Description: "Environment variable containing JSON template parameters. The keys are variables, tables and lists, as in iControl REST. Each one is a list of entries with a name."},
		"parameters_version": schema.StringAttribute{Required: true, Description: "Immutable version of the template parameters."},
	}
}

func classicIAppSchema() map[string]schema.Attribute {
	attrs := reviewedTemplateSchema("Installed template path for creation or reconfiguration.")
	attrs["action"] = schema.StringAttribute{Optional: true, Description: "create (default), reconfigure, or retire."}
	for _, key := range []string{"template", "parameters_env", "parameters_version"} {
		field := attrs[key].(schema.StringAttribute)
		field.Required, field.Optional = false, true
		attrs[key] = field
	}
	attrs["generation"] = schema.Int64Attribute{Optional: true, Description: "Reviewed template generation for creation or reconfiguration."}
	return attrs
}

func (r *layer) Configure(_ context.Context, request resource.ConfigureRequest, out *resource.ConfigureResponse) {
	if request.ProviderData == nil {
		return
	}
	data, ok := request.ProviderData.(*client)
	if !ok {
		out.Diagnostics.AddError("Configure BIG-IP resource", "Expected a BIG-IP provider client.")
		return
	}
	r.client = data
}

type attributeReader interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}

type iappInput struct {
	Name, Template, Environment, Version string
	Generation                           uint64
}

type lxUpdateInput struct {
	Environment, Version string
}

type lxInput struct {
	BlockID, Action string
	Creation        *iappInput     `json:",omitempty"`
	Update          *lxUpdateInput `json:",omitempty"`
}

type passwordInput struct {
	Bootstrap, Replacement, Version string
}

type softwareInput struct {
	Image, SHA256, Volume string
}

type networkInput struct {
	NameServers *[]string `json:"name_servers,omitempty"`
	Search      *[]string `json:"search,omitempty"`
	Servers     *[]string `json:"servers,omitempty"`
}

func (p passwordInput) token(environment string) secret.SecretToken {
	return secret.SecretToken{Secret: environment, Source: "terraform-env", Version: p.Version}
}

type input struct {
	Name, Engine, Module, Level, Document, Environment, Version string
	PackageAction                                               string         `json:",omitempty"`
	PackageSHA256                                               string         `json:",omitempty"`
	PackageFrom                                                 string         `json:",omitempty"`
	PackageName                                                 string         `json:",omitempty"`
	Password                                                    *passwordInput `json:",omitempty"`
	Software                                                    *softwareInput `json:",omitempty"`
	Network                                                     *networkInput  `json:",omitempty"`

	Owner             string     `json:",omitempty"`
	RetireApplication string     `json:",omitempty"`
	IApp              *iappInput `json:",omitempty"`
	IAppAction        string     `json:",omitempty"`
	LX                *lxInput   `json:",omitempty"`
	Placement         map[string]string
	Irreversible      bool
}

func (r *layer) inputs(ctx context.Context, from attributeReader, diags *diag.Diagnostics) (input, bool) {
	var result input
	known := true
	text := func(name string) string {
		var value types.String
		diags.Append(from.GetAttribute(ctx, path.Root(name), &value)...)
		known = known && !value.IsUnknown()
		return value.ValueString()
	}
	result.Name = text("name")
	var irreversible types.Bool
	diags.Append(from.GetAttribute(ctx, path.Root("accept_irreversible"), &irreversible)...)
	known = known && !irreversible.IsUnknown()
	result.Irreversible = irreversible.ValueBool()
	if r.kind == "onboarding" {
		result.Engine, result.Module, result.Level = text("engine"), text("module"), text("level")
		result.Environment, result.Version = text("document_env"), text("document_version")
		result.PackageAction, result.PackageName = text("package_action"), text("package_name")
		result.PackageFrom = text("package_from")
		result.PackageSHA256 = text("package_sha256")
		password := passwordInput{text("bootstrap_env"), text("replacement_env"), text("password_version")}
		if password != (passwordInput{}) {
			result.Password = &password
		}
		software := softwareInput{text("image"), strings.ToLower(text("image_sha256")), text("volume")}
		if software != (softwareInput{}) {
			result.Software = &software
		}
		list := func(name string) *[]string {
			var value types.List
			diags.Append(from.GetAttribute(ctx, path.Root(name), &value)...)
			if value.IsUnknown() {
				known = false
				return nil
			}
			if value.IsNull() {
				return nil
			}
			elements := value.Elements()
			result := make([]string, 0, len(elements))
			for _, element := range elements {
				item := element.(types.String)
				if item.IsUnknown() {
					known = false
					return nil
				}
				if item.IsNull() {
					diags.AddError("Invalid management list", name+" requires a non-null entry at each position.")
					return nil
				}
				result = append(result, item.ValueString())
			}
			return &result
		}
		network := networkInput{list("name_servers"), list("search"), list("servers")}
		if network != (networkInput{}) {
			result.Network = &network
		}

	} else {
		result.Engine, result.Document, result.Owner = text("engine"), text("document"), text("owner")
		result.RetireApplication = text("retire_application")
		if result.Engine == "" || result.Engine == "native" {
			result.Engine = "workload"
		} else if result.Engine != "declared" && result.Engine != "iapp" && result.Engine != "iapps_lx" && known {
			diags.AddError("Unknown BIG-IP workload engine", "The workload engine must be native, declared, iapp or iapps_lx.")
		}
		var app types.Object
		diags.Append(from.GetAttribute(ctx, path.Root("iapp"), &app)...)
		result.IApp, result.IAppAction = classicIAppOf(app, &known, diags)

		var lx types.Object
		diags.Append(from.GetAttribute(ctx, path.Root("iapps_lx"), &lx)...)
		if lx.IsUnknown() {
			known = false
		} else if !lx.IsNull() && !diags.HasError() {
			id, action := lx.Attributes()["block_id"].(types.String), lx.Attributes()["action"].(types.String)
			known = known && !id.IsUnknown() && !action.IsUnknown()
			creation := reviewedTemplateOf(lx.Attributes()["creation"].(types.Object), &known, diags)
			result.LX = &lxInput{BlockID: id.ValueString(), Action: action.ValueString(), Creation: creation}
			update := lx.Attributes()["input_update"].(types.Object)
			if update.IsUnknown() {
				known = false
			} else if !update.IsNull() {
				env := update.Attributes()["parameters_env"].(types.String)
				version := update.Attributes()["parameters_version"].(types.String)
				known = known && !env.IsUnknown() && !version.IsUnknown()
				result.LX.Update = &lxUpdateInput{Environment: env.ValueString(), Version: version.ValueString()}
			}

		}

		var roles types.Map
		diags.Append(from.GetAttribute(ctx, path.Root("placement"), &roles)...)
		if roles.IsUnknown() {
			known = false
		} else if !roles.IsNull() {
			result.Placement = make(map[string]string, len(roles.Elements()))
			for role, value := range roles.Elements() {
				known = known && !value.IsUnknown() && !value.IsNull()
				if text, ok := value.(types.String); ok {
					result.Placement[role] = text.ValueString()
				}
			}
		}
	}
	return result, known && !diags.HasError()
}

func classicIAppOf(app types.Object, known *bool, diags *diag.Diagnostics) (*iappInput, string) {
	spec := reviewedTemplateOf(app, known, diags)
	if spec == nil || !*known || diags.HasError() {
		return spec, ""
	}
	attrs := app.Attributes()
	action := attrs["action"].(types.String).ValueString()
	switch action {
	case "", "create", "reconfigure":
		if attrs["generation"].IsNull() {
			diags.AddError("Missing template generation", "Classic iApp deployment requires a reviewed template generation.")
		}
		// Existing creation requests use the same fingerprint whether create is explicit or omitted.
		if action == "create" {
			action = ""
		}
	case "retire":
		for _, key := range []string{"template", "generation", "parameters_env", "parameters_version"} {
			if !attrs[key].IsNull() {
				diags.AddError("Unexpected template input", "Classic iApp retirement takes a service name and owner. Remove "+key+".")
				break
			}
		}
	}
	return spec, action
}

func reviewedTemplateOf(app types.Object, known *bool, diags *diag.Diagnostics) *iappInput {
	if app.IsUnknown() {
		*known = false
	}
	if app.IsUnknown() || app.IsNull() || diags.HasError() {
		return nil
	}
	attrs := app.Attributes()
	for _, value := range attrs {
		*known = *known && !value.IsUnknown()
	}
	generation := attrs["generation"].(types.Int64).ValueInt64()
	if generation < 0 {
		diags.AddError("Invalid template generation", "The reviewed generation must be nonnegative.")
	}
	return &iappInput{
		Name:        attrs["name"].(types.String).ValueString(),
		Template:    attrs["template"].(types.String).ValueString(),
		Environment: attrs["parameters_env"].(types.String).ValueString(),
		Version:     attrs["parameters_version"].(types.String).ValueString(),
		Generation:  uint64(generation),
	}
}

func (app *iappInput) complete() bool {
	return app != nil && app.Name != "" && app.Template != "" &&
		app.Environment != "" && app.Version != "" && app.Environment != "BIGIP_PASSWORD"
}

func (app *iappInput) token() secret.SecretToken {
	return secret.SecretToken{Secret: app.Environment, Source: "terraform-env", Version: app.Version}
}

func (in input) createsLX() bool {
	return in.Engine == "iapps_lx" && in.LX != nil && in.LX.Action == "create"
}

func (in input) validate() error {
	if in.Name == "" {
		return fmt.Errorf("name must be nonempty")
	}
	if in.RetireApplication != "" && in.Engine != "declared" {
		return fmt.Errorf("retire_application requires the declared workload engine")
	}
	if in.IApp != nil && in.Engine != "iapp" {
		return fmt.Errorf("the iapp settings require the iapp workload engine")
	}
	if in.LX != nil && in.Engine != "iapps_lx" {
		return fmt.Errorf("the iapps_lx settings require the iapps_lx workload engine")
	}

	if in.Engine != "extension" && (in.PackageAction != "" || in.PackageName != "" || in.PackageFrom != "" || in.PackageSHA256 != "") {
		return fmt.Errorf("package settings require the extension onboarding engine")
	}
	if in.Engine != "first_contact" && in.Password != nil {
		return fmt.Errorf("password settings require the first_contact onboarding engine")
	}
	if in.Engine != "software" && in.Software != nil {
		return fmt.Errorf("image settings require the software onboarding engine")
	}
	if in.Engine != "dns" && in.Engine != "ntp" && in.Network != nil {
		return fmt.Errorf("management lists require the dns or ntp onboarding engine")
	}

	switch in.Engine {
	case "dns", "ntp":
		if in.Module != "" || in.Level != "" || in.Environment != "" || in.Version != "" {
			return fmt.Errorf("dns and ntp onboarding apply the selected management lists")
		}
		n := in.Network
		if in.Engine == "dns" && (n == nil || n.Servers != nil || n.NameServers == nil && n.Search == nil) {
			return fmt.Errorf("dns onboarding needs name_servers or search")
		}
		if in.Engine == "ntp" && (n == nil || n.Servers == nil || n.NameServers != nil || n.Search != nil) {
			return fmt.Errorf("ntp onboarding needs servers")
		}
	case "software":
		software := in.Software
		if software == nil || software.Image == "" || software.SHA256 == "" || software.Volume == "" ||
			in.Module != "" || in.Level != "" || in.Environment != "" || in.Version != "" {
			return fmt.Errorf("software onboarding requires image, image_sha256, and volume")
		}
	case "first_contact":
		if in.Module != "" || in.Level != "" || in.Environment != "" || in.Version != "" {
			return fmt.Errorf("first_contact onboarding takes versioned password references")
		}
		password := in.Password
		if password == nil || password.Bootstrap == "" || password.Replacement == "" || password.Version == "" ||
			password.Bootstrap == password.Replacement || password.Bootstrap == "BIGIP_PASSWORD" || password.Replacement == "BIGIP_PASSWORD" {
			return fmt.Errorf("first_contact needs two distinct environment references separate from BIGIP_PASSWORD, and password_version")
		}
	case "native":
		if in.Module == "" || in.Level == "" || in.Environment != "" || in.Version != "" {
			return fmt.Errorf("native onboarding needs module and level")
		}
	case "do":
		if in.Environment == "" || in.Version == "" || in.Module != "" || in.Level != "" {
			return fmt.Errorf("Declarative Onboarding needs document_env and document_version")
		}
	case "extension":
		if in.Module != "" || in.Level != "" || in.Environment != "" || in.Version != "" {
			return fmt.Errorf("extension onboarding takes an exact package identity and action")
		}
		if in.PackageName == "" {
			return fmt.Errorf("extension onboarding needs an exact package_name")
		}
		if in.PackageAction == "uninstall" && in.PackageSHA256 != "" {
			return fmt.Errorf("package_sha256 applies to extension installs and upgrades")
		}
		switch in.PackageAction {
		case "upgrade":
			if in.PackageFrom == "" {
				return fmt.Errorf("extension upgrades require the exact installed identity in package_from")
			}
		case "install", "uninstall":
			if in.PackageFrom != "" {
				return fmt.Errorf("package_from applies to extension upgrades")
			}
		default:
			return fmt.Errorf("package_action must be install, upgrade or uninstall")
		}

	case "object":
		if in.Document == "" {
			return fmt.Errorf("object intent must be nonempty")
		}
	case "workload":
		if in.Document == "" || in.Owner != "" {
			return fmt.Errorf("a native workload needs a document with its own owner")
		}
	case "declared":
		if (in.Document == "") == (in.RetireApplication == "") || in.Owner == "" || len(in.Placement) != 0 {
			return fmt.Errorf("a Declarative API workload needs exactly one of document and retire_application, an owner, and no placement roles")
		}
	case "iapp":
		if in.IApp == nil || in.Owner == "" || in.Document != "" || len(in.Placement) != 0 {
			return fmt.Errorf("a classic iApp needs iapp settings and owner and has no document or placement roles")
		}
		switch in.IAppAction {
		case "retire":
			if in.IApp.Name == "" {
				return fmt.Errorf("classic iApp retirement needs the service name")
			}
		case "", "reconfigure":
			if !in.IApp.complete() {
				return fmt.Errorf("classic iApp deployment needs name, template, and a versioned parameter environment reference")
			}
		default:
			return fmt.Errorf("a classic iApp action must be create, reconfigure or retire")
		}
	case "iapps_lx":
		if in.LX == nil || in.Owner == "" || in.Document != "" || len(in.Placement) != 0 {
			return fmt.Errorf("an iApps LX operation needs iapps_lx settings and owner and has no document or placement roles")
		}
		switch in.LX.Action {
		case "create":
			if in.LX.BlockID != "" || in.LX.Update != nil || !in.LX.Creation.complete() {
				return fmt.Errorf("iApps LX creation needs reviewed template settings and receives its UUID from the device")
			}
		case "update_inputs":
			update := in.LX.Update
			if in.LX.BlockID == "" || in.LX.Creation != nil || update == nil ||
				update.Environment == "" || update.Environment == "BIGIP_PASSWORD" || update.Version == "" {
				return fmt.Errorf("an iApps LX input update needs a block ID and a versioned environment reference")
			}
		case "activate", "deactivate", "delete":
			if in.LX.BlockID == "" || in.LX.Creation != nil || in.LX.Update != nil {
				return fmt.Errorf("an iApps LX operation needs an existing block ID")
			}
		default:
			return fmt.Errorf("the iApps LX action must be create, update_inputs, activate, deactivate or delete")
		}

	default:
		return fmt.Errorf("onboarding engine must be native, do, extension, first_contact, software, dns or ntp")
	}
	return nil
}

func (in input) draft(device *native.Device) (*native.Transaction, error) {
	switch in.Engine {
	case "dns", "ntp":
		document, err := json.Marshal(struct {
			Service string `json:"service"`
			*networkInput
		}{in.Engine, in.Network})
		if err != nil {
			return nil, err
		}
		return device.NetworkBaseline(document, "")
	case "software":
		software := in.Software
		return device.SoftwareInstall(software.Image, software.SHA256, software.Volume, "")
	case "first_contact":
		password := in.Password
		return device.FirstContactPassword(password.token(password.Bootstrap), password.token(password.Replacement), "")
	case "native":
		return device.Provisioning(in.Module, in.Level, "")
	case "do":
		document, err := environmentDocument(in.Environment)
		if err != nil {
			return nil, err
		}
		defer clear(document)
		token := secret.SecretToken{Secret: in.Environment, Source: "terraform-env", Version: in.Version}
		return device.Onboarding(document, token, "")
	case "extension":
		if in.PackageSHA256 != "" {
			return device.ExtensionWithDigest(in.PackageName, in.PackageFrom, in.PackageSHA256, "")
		}
		if in.PackageAction == "upgrade" {
			return device.ExtensionUpgrade(in.PackageFrom, in.PackageName, "")
		}
		return device.ExtensionPackage(in.PackageAction, in.PackageName, "")

	case "declared":
		if in.RetireApplication != "" {
			return device.DeclaredRetirement(in.RetireApplication, in.Owner, "")
		}
		return device.DeclaredWorkload([]byte(in.Document), in.Owner, "")
	case "iapp":
		app := in.IApp
		if in.IAppAction == "retire" {
			return device.IAppRetirement(app.Name, in.Owner, "")
		}
		if in.IAppAction == "reconfigure" {
			return device.IAppReconfiguration(app.Name, app.Template, app.Generation, app.token(), in.Owner, "")
		}
		return device.IAppCreation(app.Name, app.Template, app.Generation, app.token(), in.Owner, "")
	case "iapps_lx":
		if in.createsLX() {
			app := in.LX.Creation
			return device.IAppsLXCreation(app.Name, app.Template, app.Generation, app.token(), in.Owner, "")
		}
		if in.LX.Action == "update_inputs" {
			update := in.LX.Update
			token := secret.SecretToken{Secret: update.Environment, Source: "terraform-env", Version: update.Version}
			return device.IAppsLXInputUpdate(in.LX.BlockID, token, in.Owner, "")
		}
		return device.IAppsLXLifecycle(in.LX.BlockID, in.LX.Action, in.Owner, "")

	default:
		return device.Workload([]byte(in.Document), in.Placement, "")
	}
}

type proposal struct {
	Completed string          `json:"completed,omitempty"`
	Request   string          `json:"request"`
	Input     string          `json:"input"`
	Preview   string          `json:"preview"`
	Stored    json.RawMessage `json:"stored"`
}

func fingerprint(values ...string) string {
	encoded, _ := json.Marshal(values)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func (r *layer) identity(in input) string {
	return fingerprint(r.client.endpoint, r.client.authority, r.kind, in.Name)
}

func (r *layer) inputKey(in input) string {
	encoded, _ := json.Marshal(in)
	if in.Engine == "first_contact" {
		return fingerprint(r.identity(in), r.client.account, string(encoded))
	}
	return fingerprint(r.identity(in), string(encoded))
}

func (r *layer) review(ctx context.Context, in input) (proposal, bool, error) {
	device, err := r.client.adaptor.Device(r.client.authority)
	if err != nil {
		return proposal{}, false, err
	}
	defer device.Close()
	tx, err := in.draft(device)
	if err != nil {
		return proposal{}, false, err
	}
	defer tx.Close()
	if err := tx.Load(ctx); err != nil {
		return proposal{}, false, err
	}
	preview, err := tx.Preview()
	if err != nil {
		return proposal{}, false, err
	}
	if !preview.Ready() {
		if blockers := preview.Blockers(); len(blockers) > 0 {
			return proposal{}, false, blockers[0]
		}
		return proposal{}, false, fmt.Errorf("the preview is missing a required observation")
	}
	return r.proposalOf(ctx, tx, preview, in)
}

func (r *layer) proposalOf(ctx context.Context, tx *native.Transaction, preview *native.Preview, in input) (proposal, bool, error) {
	// Use the executable units, since engine effects can have no field diff.
	var listing struct {
		Units []json.RawMessage `json:"units"`
	}
	if err := json.Unmarshal(preview.JSON(), &listing); err != nil {
		return proposal{}, false, err
	}
	shown, err := hideCommunities(preview.JSON())
	if err != nil {
		return proposal{}, false, err
	}
	result := proposal{Input: r.inputKey(in), Preview: shown}
	if len(listing.Units) == 0 {
		return result, false, nil
	}
	stored, err := tx.Stored()
	if err != nil {
		return proposal{}, false, err
	}
	var packet map[string]json.RawMessage
	if err := json.Unmarshal(stored, &packet); err != nil {
		return proposal{}, false, err
	}
	// A preview has the same digest each time that it makes the same absent
	// object. The last completed run separates the requests, so that a create
	// after a delete does not find the run of the first create.
	last, err := r.locator(in)
	if err != nil {
		return proposal{}, false, err
	}
	parts := []string{r.identity(in), preview.Digest()}
	if last.Completed != "" {
		parts = append(parts, last.Completed)
	}
	if result.Request = r.immutableRequest(in); result.Request == "" {
		if result.Request, err = r.nextRequest(ctx, parts); err != nil {
			return proposal{}, false, err
		}
	}
	packet["request_id"], _ = json.Marshal(result.Request)
	result.Stored, err = json.Marshal(packet)
	return result, true, err
}

// nextRequest is the first request ID of a plan whose run has not ended. A plan
// is right again after a run that changed nothing, and that needs a new run. The
// run of an interrupted apply has not ended, so its request ID stays the same.
func (r *layer) nextRequest(ctx context.Context, parts []string) (string, error) {
	for attempt := 1; ; attempt++ {
		request := "terraform-" + fingerprint(parts...)
		if attempt > 1 {
			request = "terraform-" + fingerprint(append(slices.Clone(parts), fmt.Sprint(attempt))...)
		}
		run, err := r.find(ctx, request)
		if err != nil || run == nil {
			return request, err
		}
		status, err := run.Status(ctx)
		run.Close()
		if err != nil {
			return "", err
		}
		switch status.State {
		case "admitted", "in-doubt", "prepared":
			return request, nil
		}
	}
}

func (r *layer) immutableRequest(in input) string {
	switch in.Engine {
	case "software":
		software := in.Software
		return "terraform-" + fingerprint(r.identity(in), "software", software.Image, software.SHA256, software.Volume)
	case "first_contact":
		password := in.Password
		return "terraform-" + fingerprint(r.identity(in), "first_contact", r.client.account, password.Bootstrap, password.Replacement, password.Version)
	case "do":
		return "terraform-" + fingerprint(r.identity(in), "do", in.Environment, in.Version)
	case "iapp":
		if in.IAppAction == "retire" {
			return ""
		}
		spec, _ := json.Marshal(in.IApp)
		if in.IAppAction == "reconfigure" {
			return "terraform-" + fingerprint(r.identity(in), "iapp-reconfigure", in.Owner, string(spec))
		}
		return "terraform-" + fingerprint(r.identity(in), "iapp", in.Owner, string(spec))
	case "iapps_lx":
		if in.createsLX() {
			spec, _ := json.Marshal(in.LX.Creation)
			return "terraform-" + fingerprint(r.identity(in), "iapps_lx_create", in.Owner, string(spec))
		}
		if in.LX.Action == "update_inputs" {
			update := in.LX.Update
			return "terraform-" + fingerprint(r.identity(in), "iapps_lx_update_inputs", strings.ToLower(in.LX.BlockID), in.Owner, update.Environment, update.Version)
		}
		return ""

	default:
		return ""
	}
}

func (r *layer) find(ctx context.Context, request string) (*native.Run, error) {
	run, err := r.client.adaptor.RunForRequest(ctx, request)
	var problem *bigip.Error
	if errors.As(err, &problem) && problem.Code == "bigip.run.not-found" {
		return nil, nil
	}
	return run, err
}

func (r *layer) plan(ctx context.Context, in input) (proposal, bool, error) {
	last, err := r.locator(in)
	if err != nil {
		return proposal{}, false, err
	}
	if last.Request != "" && last.Completed == "" {
		if last.Input != r.inputKey(in) {
			return proposal{}, false, fmt.Errorf("the previous apply must settle with its original configuration")
		}
		return last, true, nil
	}
	request := r.immutableRequest(in)
	// Older LX creation requests omitted the owner. The completed locator
	// can still reopen that request when it matches the full original input.
	if in.createsLX() && last.Completed != "" && last.Input == r.inputKey(in) {
		request = last.Request
	}
	if request != "" {
		run, err := r.find(ctx, request)
		if err != nil {
			return proposal{}, false, err
		}
		if run != nil {
			defer run.Close()
			status, err := run.Status(ctx)
			if err != nil {
				return proposal{}, false, err
			}
			if status.State != "committed" && status.State != "satisfied" {
				return proposal{}, false, fmt.Errorf("%s revision has run %s in state %s", in.Engine, status.ID, status.State)
			}
			return proposal{Completed: status.ID}, false, nil
		}
	}
	reviewed, changed, err := r.review(ctx, in)
	if err != nil || changed {
		return reviewed, changed, err
	}
	if last.Input == reviewed.Input && last.Completed != "" {
		reviewed.Preview, reviewed.Completed = last.Preview, last.Completed
	}
	return reviewed, false, nil
}

func (r *layer) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	in, known := r.inputs(ctx, req.Config, &resp.Diagnostics)
	if known {
		if err := in.validate(); err != nil {
			resp.Diagnostics.AddError("Invalid BIG-IP resource", err.Error())
		}
	}
}

func (r *layer) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	in, known := r.inputs(ctx, req.Plan, &resp.Diagnostics)
	if !known {
		deferReview(ctx, req.Plan, "accept_irreversible", &resp.Diagnostics)
		return
	}
	if err := in.validate(); err != nil {
		resp.Diagnostics.AddError("Invalid BIG-IP resource", err.Error())
		return
	}
	reviewed, changed, err := r.plan(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Preview BIG-IP resource", err.Error())
		return
	}
	if changed {
		showPreview(reviewed.Preview, r.kind+" "+in.Name, &resp.Diagnostics)
	}
	if r.kind == "workload" {
		block := types.StringNull()
		if in.createsLX() {
			if changed {
				block = types.StringUnknown()
			} else {
				id, err := r.createdBlock(ctx, reviewed.Completed)
				if err != nil {
					resp.Diagnostics.AddError("Read created iApps LX block", err.Error())
					return
				}
				block = types.StringValue(id)
			}
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("created_block_id"), block)...)
	}

	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("in_sync"), types.BoolValue(true))...)
	if changed || req.State.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("preview"), types.StringValue(reviewed.Preview))...)
		id := types.StringValue(reviewed.Completed)
		if changed {
			id = types.StringUnknown()
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("run_id"), id)...)
	} else {
		for _, name := range []string{"preview", "run_id"} {
			var previous types.String
			resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(name), &previous)...)
			if name == "run_id" && reviewed.Completed != "" {
				previous = types.StringValue(reviewed.Completed)
			}
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), previous)...)
		}
	}
	var previous types.String
	if !changed && !req.State.Raw.IsNull() {
		current, currentKnown := r.inputs(ctx, req.State, &resp.Diagnostics)
		if currentKnown && r.inputKey(current) == r.inputKey(in) {
			resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(approvedPlan), &previous)...)
		}
	}
	if !previous.IsNull() && previous.ValueString() != "" {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(approvedPlan), previous)...)
		return
	}
	encoded, err := json.Marshal(reviewed)
	if err != nil {
		resp.Diagnostics.AddError("Store BIG-IP preview", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(approvedPlan), types.StringValue(string(encoded)))...)

}

// deferReview lets apply review inputs that another resource supplies. A person
// must see an effect before accepting it, so its inputs must be known in the plan.
func deferReview(ctx context.Context, plan attributeReader, acceptance string, diags *diag.Diagnostics) {
	var accept types.Bool
	diags.Append(plan.GetAttribute(ctx, path.Root(acceptance), &accept)...)
	if diags.HasError() {
		return
	}
	if accept.IsUnknown() || accept.ValueBool() {
		diags.AddError("Review BIG-IP resource", acceptance+" needs a preview in the plan, and an input of this resource "+
			"is known after apply. Apply the resource that supplies it first, for example with -target, then plan again.")
		return
	}
	diags.AddWarning("Preview deferred to apply", "An input of this resource is known after apply. Apply previews the change then, "+
		"and refuses a step that has no inverse.")
}

func (r *layer) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	in, known := r.inputs(ctx, req.State, &resp.Diagnostics)
	if !known || r.client == nil {
		return
	}
	pending, err := r.pending(in)
	changed := pending.Request != ""
	if err == nil && !changed {
		_, changed, err = r.plan(ctx, in)
	}
	if err != nil {
		resp.Diagnostics.AddError("Read BIG-IP resource", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("in_sync"), types.BoolValue(!changed))...)
}

func (r *layer) apply(ctx context.Context, in input, packet []byte) (string, error) {
	if r.client == nil {
		return "", fmt.Errorf("the BIG-IP provider is not configured")
	}
	if err := in.validate(); err != nil {
		return "", err
	}
	slot, err := r.lock(in)
	if err != nil {
		return "", err
	}
	defer slot.Close()
	pending, err := r.pending(in)
	if err != nil {
		return "", err
	}
	var reviewed proposal
	if len(packet) == 0 {
		return "", fmt.Errorf("the BIG-IP plan has no checked preview; plan again with all inputs known")
	}
	if err := json.Unmarshal(packet, &reviewed); err != nil {
		return "", err
	}
	if pending.Request != "" {
		if pending.Input != r.inputKey(in) {
			return "", fmt.Errorf("the previous apply must settle with its original configuration")
		}
		reviewed = pending
	}
	if reviewed.Input != "" && reviewed.Input != r.inputKey(in) {
		return "", fmt.Errorf("the BIG-IP resource changed after planning")
	}
	if reviewed.Request == "" {
		return reviewed.Completed, nil
	}
	run, err := r.find(ctx, reviewed.Request)
	if err != nil {
		return "", err
	}
	if run == nil {
		device, err := r.client.adaptor.Device(r.client.authority)
		if err != nil {
			return "", err
		}
		defer device.Close()
		tx, err := device.Restore(reviewed.Stored)
		if err != nil {
			return "", err
		}
		defer tx.Close()
		if err := tx.SetAudit(r.client.audit); err != nil {
			return "", err
		}
		if in.Irreversible {
			if err := tx.AcceptIrreversible(); err != nil {
				return "", err
			}
		}
		run, err = tx.Submit(ctx)
		if err != nil {
			return "", err
		}
	}
	defer run.Close()

	// Admission has no effect. Persist the reference before advancing the run.
	if err := r.record(in, reviewed); err != nil {
		return run.ID(), err
	}
	outcome, err := run.Outcome(ctx)
	if err != nil {
		status, statusErr := run.Status(ctx)
		if statusErr == nil {
			switch status.State {
			case "not-committed", "refused", "lost-race", "stopped":
				err = errors.Join(err, r.clear(in))
			}
		}
		return run.ID(), err
	}
	defer outcome.Close()
	reviewed.Completed = run.ID()
	return run.ID(), r.record(in, reviewed)
}

func (r *layer) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	in, known := r.inputs(ctx, req.Plan, &resp.Diagnostics)
	if !known {
		return
	}
	var packet types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(approvedPlan), &packet)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := r.apply(ctx, in, []byte(packet.ValueString()))
	if err != nil {
		resp.Diagnostics.AddError("Apply BIG-IP resource", applyError(id, err))
		return
	}
	resp.State.Raw = req.Plan.Raw
	if in.createsLX() {
		block, err := r.createdBlock(ctx, id)
		if err != nil {
			resp.Diagnostics.AddError("Read created iApps LX block", err.Error())
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("created_block_id"), types.StringValue(block))...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("run_id"), types.StringValue(id))...)
}

func (r *layer) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	in, known := r.inputs(ctx, req.Plan, &resp.Diagnostics)
	if !known {
		return
	}
	var packet types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(approvedPlan), &packet)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := r.apply(ctx, in, []byte(packet.ValueString()))
	if err != nil {
		resp.Diagnostics.AddError("Apply BIG-IP resource", applyError(id, err))
		return
	}
	resp.State.Raw = req.Plan.Raw
	if in.createsLX() {
		block, err := r.createdBlock(ctx, id)
		if err != nil {
			resp.Diagnostics.AddError("Read created iApps LX block", err.Error())
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("created_block_id"), types.StringValue(block))...)
	}
	if id != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("run_id"), types.StringValue(id))...)
	}
}

func (r *layer) createdBlock(ctx context.Context, id string) (string, error) {
	run, err := r.client.adaptor.Run(ctx, id)
	if err != nil {
		return "", err
	}
	defer run.Close()
	result, err := run.Outcome(ctx)
	if err != nil {
		return "", err
	}
	defer result.Close()
	var audit struct{ Key struct{ Kind, Name string } }
	if err := json.Unmarshal(result.Audit(), &audit); err != nil {
		return "", fmt.Errorf("the creation run has no block audit: %w", err)
	}
	block, named := strings.CutPrefix(audit.Key.Name, "/")
	if !result.Committed() || audit.Key.Kind != "sys/iapps-lx-block" || !named || block == "" || strings.Contains(block, "/") {
		return "", fmt.Errorf("the creation run has no acknowledged block UUID")
	}
	return block, nil
}

func applyError(id string, err error) string {
	if id == "" {
		return err.Error()
	}
	return fmt.Sprintf("Durable run %s: %v", id, err)
}

func (r *layer) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	in, known := r.inputs(ctx, req.State, &resp.Diagnostics)
	if !known || r.client == nil {
		return
	}
	lock, err := r.lock(in)
	if err == nil {
		defer lock.Close()
		var pending proposal
		pending, err = r.pending(in)
		if err == nil && pending.Request != "" {
			err = fmt.Errorf("the pending apply must settle before releasing the resource from Terraform")
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Release BIG-IP resource", err.Error())
		return
	}
	resp.State.RemoveResource(ctx)
}
