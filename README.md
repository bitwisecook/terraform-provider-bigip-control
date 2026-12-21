# terraform-provider-bigipcontrol

A Terraform provider for BIG-IP over the Go binding of bigip-control-rs. It is not the provider that F5 publishes.

The object schemas are generated from the catalogue: `bigip-control-generate terraform <this folder>` writes it, and `--check` checks it.

## Generated schema

`internal/schema/zz_*.go` come from the catalogue. Make them again, or check them, from bigip-control-rs:

```bash
cargo run -p bigip-control-generator --bin bigip-control-generate -- terraform ../terraform-provider-bigipcontrol [--check]
```

## Build

Build the C static library from the matching bigip-control-rs checkout and
link the provider against it. The Go binding expects the library to be named
`libbigip-control.a`.

```bash
cargo build --locked --manifest-path ../bigip-control-rs/Cargo.toml -p bigip-control-c
native=$(mktemp -d)
ln -s "$PWD/../bigip-control-rs/target/debug/libbigip_control_c.a" "$native/libbigip-control.a"
CGO_LDFLAGS="-L$native" go build .
CGO_LDFLAGS="-L$native" TF_ACC_TERRAFORM_PATH="$(command -v terraform)" go test ./...
```

## Device onboarding and workloads

The provider runs in the same process as the Go binding and its native library.
Configure a management endpoint, an authority name and a durable journal. Set
`BIGIP_PASSWORD` in the provider's environment. HTTPS verifies the device
certificate. Native provisioning uses tmsh over that same connection.

The `bigipcontrol_license_status` data source reads the running device's
licensed version, platform, end date and service-check date. Fields the device
does not report are null.

```hcl
data "bigipcontrol_license_status" "running" {}
```

The `bigipcontrol_config_sync_group` data source reads the configured
members and exact commit revisions from one management endpoint. Use
`jsondecode(data.bigipcontrol_config_sync_group.edge.members_json)` to
access the revisions. Read each peer through its own provider instance
when checking group convergence.

```hcl
data "bigipcontrol_config_sync_group" "edge" {
  group = "/Common/edge"
}
```

Use `bigipcontrol_config_sync` to submit a reviewed push from one writer
to the whole group. Configure the additional management endpoints in
the provider's `peers` map. Each entry supplies `endpoint`, `username`
and `password_env`. Use the same authority names and journal for other
resources that manage those peers. The primary endpoint still reads
its password from `BIGIP_PASSWORD`.

```hcl
resource "bigipcontrol_config_sync" "edge" {
  request_id = "edge-release-17"
  accept_receiving_save = true
  intent = jsonencode({
    writer   = "edge-a"
    previous = var.prior_revision
    target = {
      group    = "/Common/edge"
      peers    = { edge-a = "/Common/edge-a.example.com", edge-b = "/Common/edge-b.example.com" }
      expected = var.writer_revision
    }
  })
}
```

The plan contains the reviewed preconditions and receiving save effect.
Apply requires a qualified shared software build. If the result is
uncertain, reapply the same request with the same journal so the provider
can recover by readback. The resource records that request's outcome.
Use a new request ID for a later reviewed revision. Removing the
resource releases Terraform state.


```hcl
terraform {
  required_providers {
    bigipcontrol = {
      source = "bitwisecook/bigipcontrol"
    }
  }
}

provider "bigipcontrol" {
  endpoint  = "edge.example.net:443"
  authority = "edge"
  username  = "automation"
  journal   = "/var/lib/bigip-control/edge"
}

resource "bigipcontrol_onboarding" "edge" {
  name                = "edge-ltm"
  engine              = "native"
  module              = "ltm"
  level               = "nominal"
  accept_irreversible = true
}

resource "bigipcontrol_workload" "checkout" {
  name       = "checkout"
  document   = file("checkout.yaml")
  placement  = { edge = "edge" }
  depends_on = [bigipcontrol_onboarding.edge]
}
```

For Declarative Onboarding, use `engine = "do"`, `document_env` naming the
environment variable containing the DO JSON, and `document_version` identifying the
immutable declaration. This keeps the declaration values out of Terraform plans and
state. A DO revision identifies one deployment by this resource. Change the version
when the declaration changes.

An expired password for the configured username can be replaced over verified
HTTPS with the onboarding engine `first_contact`. Put the expired password in
the environment variable named by `bootstrap_env`, and the replacement in the
variable named by `replacement_env`. Use two dedicated variables and set
`password_version` to an immutable version of the pair.

```hcl
resource "bigipcontrol_onboarding" "bootstrap" {
  name                = "edge-password"
  engine              = "first_contact"
  bootstrap_env       = "EDGE_BOOTSTRAP_PASSWORD"
  replacement_env     = "EDGE_REPLACEMENT_PASSWORD"
  password_version    = "initial-v1"
  accept_irreversible = true
}
```

Keep the same inputs and durable journal when recovering an apply. Recovery
checks the replacement credential and never resends the change. Update
`BIGIP_PASSWORD` for subsequent management operations.

Use the onboarding engine `dns` with `name_servers` or `search` for management
DNS, and `ntp` with `servers` for time sources. Lists are ordered. Empty lists
clear the corresponding setting. To approve the change's effects, set
`accept_irreversible = true`.

The onboarding engine `software` previews installation of a staged ISO on an
inactive boot volume. Set `image`, `image_sha256` and `volume`. An installation
does not switch the boot volume. Live submission requires a capability record for
the device build, and the same inputs and journal identify the run on recovery.

Extension package changes use the onboarding resource with
`engine = "extension"`. Give the exact installed RPM identity without the
`.rpm` suffix.

```hcl
resource "bigipcontrol_onboarding" "worker" {
  name                = "edge-worker"
  engine              = "extension"
  package_action      = "install"
  package_name        = "example-worker-1.2.0-0001.noarch"
  accept_irreversible = true
}
```

Install uses the named RPM staged in the device's REST downloads directory.
Set `package_sha256` to the expected SHA-256 of the staged RPM for install or
upgrade. The device reads the digest again before the package task is sent.
Upgrade and uninstall require a complete iApps LX catalogue with no workload
instances while package ownership of blocks is unresolved.
Use `package_action = "uninstall"` to remove that exact installed identity.
For an upgrade, use `package_action = "upgrade"` with the reviewed installed
identity in `package_from` and the staged replacement in `package_name`. The
replacement must share the RPM name and architecture. The preview shows both
identities. Recovery checks that the replacement is present and the previous
identity has left the installed inventory.

For a Declarative API application, use the workload resource with
`engine = "declared"`, an explicit `owner`, and a JSON `document`.

```hcl
resource "bigipcontrol_workload" "shop" {
  name     = "shop"
  engine   = "declared"
  owner    = "payments"
  document = file("shop.json")
}
```

The declaration supplies the device application path through its `partition`
and `name`. The checked baseline determines whether to create or replace it.
Supply documents without protected inputs. To retire an application, keep its
existing owner and replace `document` with `retire_application = "/P/shop"`.
Set `accept_irreversible = true` to approve the retirement shown in the plan.

Classic iApps use `engine = "iapp"`. Supply an owner and the
`iapp` settings instead of a workload document or placement.

```hcl
resource "bigipcontrol_workload" "shop_service" {
  name                = "shop-service"
  engine              = "iapp"
  owner               = "payments"
  accept_irreversible = true
  iapp = {
    name               = "/Common/shop"
    template           = "/Common/web"
    generation         = 5
    parameters_env     = "SHOP_IAPP_PARAMETERS"
    parameters_version = "r1"
  }
}
```

The environment variable supplies the protected JSON parameters when a
qualified write is submitted. Use an immutable value for its version.
This path creates a vacant service. Repeating the same request uses its run
history. To rerun the existing service with versioned inputs, set
`iapp.action = "reconfigure"` and review its installed template. For retirement, use `iapp = { action = "retire", name = "/P/shop" }`
with the owner and `accept_irreversible = true`. The preview shows the service
and its folder. Terraform resource removal only releases the entry from state.
Classic iApp writes require live capability records.

An existing iApps LX block uses `engine = "iapps_lx"` and an explicit
lifecycle action.

```hcl
resource "bigipcontrol_workload" "shop_block" {
  name                = "shop-block"
  engine              = "iapps_lx"
  owner               = "payments"
  accept_irreversible = true
  iapps_lx = {
    block_id = "9ec8ded9-3d05-4822-92df-ae6b104a1854"
    action   = "activate"
  }
}
```

Activation requires an unbound instance. Deactivate a bound instance and
verify it becomes unbound before planning deletion. The preview covers the
block endpoint and reports incomplete processor effects. A write requires
a qualified capability for its lifecycle action.

To create an unbound iApps LX instance, use `iapps_lx.action = "create"`
with the reviewed creation settings.

```hcl
resource "bigipcontrol_workload" "shop_instance" {
  name                = "shop-instance"
  engine              = "iapps_lx"
  owner               = "payments"
  accept_irreversible = true
  iapps_lx = {
    action = "create"
    creation = {
      name               = "shop"
      template           = "91f50c46-cbc2-45cc-a086-e9ef9383eb3e"
      generation         = 6
      parameters_env     = "SHOP_LX_INPUTS"
      parameters_version = "r1"
    }
  }
}
```

The environment variable supplies a JSON mapping from template input IDs
to values. A confirmed creation exposes the device UUID in
`created_block_id`. Use that UUID as `block_id` in a subsequent activation
plan. The creation preview omits input values.

To replace an existing block's inputs, set `iapps_lx.action = "update_inputs"`,
supply its `block_id`, and set `iapps_lx.input_update` with
`parameters_env` and `parameters_version`. The environment variable holds
the complete mapping of input IDs to values. Supply a new immutable version
for changed inputs. A bound workload can restart, so the preview requires
acceptance of the irreversible effect.

Use a distinct `name` for each resource of a given type and authority using the same
journal. Plan reads through the adaptor and carries the checked preview into apply.
Apply qualifies it again. A run with a lost reply is found by its durable request ID.
Keep the journal when rebuilding the provider process. Removing one of these resources
from Terraform releases Terraform tracking and keeps the device configuration.

The device still needs a qualified capability for each live write.

## Native workload stages

Set the provider's primary management endpoint and any additional endpoints in
`peers`. Use a `bigipcontrol_workload_stage_preview` data source to review a native
workload across the selected authorities. Pass the resulting `approval` to
`bigipcontrol_workload_stage`. Set the same release, stage, ordered authorities,
document, placement, policy and irreversible acceptance in both blocks.

```hcl
locals {
  release  = "checkout-r42"
  workload = file("checkout.yaml")
}

data "bigipcontrol_workload_stage_preview" "checkout" {
  release     = local.release
  stage       = "edge"
  authorities = ["east-a", "west-a"]
  placement   = { primary = "east-a", secondary = "west-a" }
  document    = local.workload
}

resource "bigipcontrol_workload_stage" "checkout" {
  release     = local.release
  stage       = "edge"
  authorities = ["east-a", "west-a"]
  placement   = { primary = "east-a", secondary = "west-a" }
  document    = local.workload
  approval    = data.bigipcontrol_workload_stage_preview.checkout.approval
}
```

All inputs to the preview must be available during plan. Apply checks the
reviewed preview before preparation. If the baseline changes, run Terraform
plan again. After an interrupted apply, the preview data source reads the
approval and status from the same journalled stage. Apply recovers that stage.
Retain the shared journal across Terraform runs. Use a new release or stage
name for different desired inputs. Removing the resource releases its Terraform
state entry.

To apply a workload through a manual ConfigSync group, set `policy = "hold"`
and the same `config_sync` JSON array on the preview and resource. Each entry
includes `writer`, `group`, `peers`, `expected`, and `accept_receiving_save`.
`peers` maps all management authorities in the group to their full CM device
names. `expected` is the exact prior commit returned by `bigipcontrol_config_sync_group`.
Set `traffic_group` for a sync-failover group. Configure the receiving endpoints
in the provider and list only the group writer in the stage's `authorities`.
The preview includes the peer evidence and the approval includes the group
intent and management scope. After apply or recovery, the preview data source
reports the captured revision, peer readback and serving member from the journal.


## Catalogue objects

The provider registers the catalogue object types as resources and data sources.
Use the full partition-qualified object name. A data source reads the observed
fields and leaves unavailable fields unset.

```hcl
data "bigipcontrol_ltm_node" "existing" {
  name = "/Common/web1"
}

resource "bigipcontrol_ltm_pool" "backend" {
  name                = "/Common/backend"
  load_balancing_mode = "round-robin"
  accept_irreversible = true
}
```

Import an existing object before managing it, for example with
`terraform import bigipcontrol_ltm_pool.backend /Common/backend`. Import reads the
object and records an ownership claim in the journal. An object resource manages
explicitly configured scalar fields. Its create, update and destroy use the core
transaction preview and enforce the device's qualified capabilities. Nested
entry creation and removal require additional codec support.
