# terraform-provider-bigip-control

A Terraform provider for BIG-IP over the Go binding of bigip-control-rs. It is not the provider that F5 publishes.

The object schemas are generated from the catalogue: `bigip-control-generate terraform <this folder>` writes it, and `--check` checks it.

## Generated schema

`internal/schema/zz_*.go` come from the catalogue. Make them again, or check them, from bigip-control-rs:

```bash
# Run this in the SDK checkout. With `--check` it only compares the files.
cargo run -p bigip-control-generator --bin bigip-control-generate -- terraform ../terraform-provider-bigip-control [--check]
```

## Build

The provider links the native library of bigip-control-rs. `sdk.rev` is the
revision that it is built and tested with. The scripts use the checkout next to
this repository, or the one that `BIGIP_CONTROL_SDK` names.

```bash
# Get the SDK revision that `sdk.rev` names.
tools/sdk.sh fetch
# Build the library for a release.
tools/sdk.sh build
# Build the library for the tests. Never put this one in a package.
tools/sdk.sh fixture
# Run the checks and the tests with both libraries. They need no device.
tools/test.sh
# Make the package of this version for this computer.
tools/package.sh 0.1.0
```

`build` makes the release library. `fixture` makes a second library with the
synthetic capabilities of the tests. `package.sh` refuses that library,
because its capabilities permit writes that no device check has qualified. The
package for this platform goes in `dist/`. Nothing is published. The registry
also needs a signature of the checksum file.

A debug library is more than 500 MiB. Use the release library in each package.

## Writes that the library permits

The library sends a write only if a check on a real device qualified it, for the
same version and build. The records of this SDK revision are for BIG-IP 21.1.0.4
build 0.0.3. Without a record the preview has the code `bigip.qualify.capability`,
and nothing is sent. `terraform plan` fails then.

With a record:

- `bigipcontrol_onboarding`: `native` (modules), `dns`, `ntp`, `extension` and `software`
- the push of `bigipcontrol_config_sync` to a device group
- `bigipcontrol_workload`: `native` for the object kinds of the list, `iapp` and `iapps_lx`
- LTM: nodes, pools and members, HTTP and TCP monitors, HTTP and SSL profiles,
  virtual servers and their profiles, iRules, policies, cipher rules and cipher groups
- the certificate entries of a client SSL profile
- `tmsh` scripts, and WAF signatures and signature sets
- in a workload document also: the LTM policies of a virtual server, the rules of an LTM
  policy, and internal data groups with their records
- DNS iRules, the entries of a DNS server, of an A pool and of an A wide IP, tunnels
  and ZoneRunner objects
- a change, but no create, of an access profile, an access policy or its items, and
  of a WAF policy

Without a record, so refused for now:

- `bigipcontrol_onboarding`: `do`
- a passphrase of an SSL profile
- a new firewall policy and external data groups

`catalogue/capabilities.toml` of the SDK has the full list.

## Device onboarding and workloads

The provider runs in the same process as the Go binding and its native library.
Configure a management endpoint, an authority name and a durable journal. Set
`BIGIP_PASSWORD` in the provider's environment. Native provisioning
uses tmsh over that same connection.

HTTPS always verifies the device certificate. By default, it must come from a
public certificate authority. To use your own authority, such as that of your
company, give its PEM file in `ca_file`. Then only the authorities in that file
are trusted. The certificate must have the host of `endpoint` in its subject
alternative name. The certificate that a new BIG-IP makes for itself normally
does not have it, so give the device its own certificate first.

```hcl
# These values tell the provider how to reach one device.
provider "bigipcontrol" {
  # The certificate of the device must have this name.
  endpoint  = "bigip.example.net:443"
  # This is your name for the device. The state and the journal use it.
  authority = "edge"
  username  = "automation"
  # The provider records each change in this folder. Keep it between runs.
  journal   = "/var/lib/bigip-control/journal"
  # Only the authorities in this file are trusted.
  ca_file   = "company-ca.pem"
}
```

The `bigipcontrol_license_status` data source reads the running device's
licensed version, platform, end date and service-check date. Fields the device
does not report are null.

```hcl
# This block only reads the licence status. It changes nothing.
data "bigipcontrol_license_status" "running" {}
```

The `bigipcontrol_config_sync_group` data source reads the configured
members and exact commit revisions from one management endpoint. Use
`jsondecode(data.bigipcontrol_config_sync_group.edge.members_json)` to
access the revisions. Read each peer through its own provider instance
when checking group convergence.

```hcl
# This block only reads the state of one device group.
data "bigipcontrol_config_sync_group" "edge" {
  group = "/Common/edge"
}
```

Use `bigipcontrol_config_sync` to submit a reviewed push from one writer
to the whole group. Configure the additional management endpoints in
the provider's `peers` map. Each entry supplies `endpoint`, `username`
and `password_env`, and can have its own `ca_file` in place of that of the
provider. Use the same authority names and journal for other
resources that manage those peers. The primary endpoint still reads
its password from `BIGIP_PASSWORD`.

```hcl
# This resource pushes the configuration of one device to the others in its group.
resource "bigipcontrol_config_sync" "edge" {
  # The same request ID always means the same push. A new release needs a new ID.
  request_id = "edge-release-17"
  # A device that receives the push can also save it. This line accepts that.
  accept_receiving_save = true
  intent = jsonencode({
    # The configuration of this device goes to the other devices.
    writer   = "edge-a"
    # The push stops if the group does not have this revision.
    previous = var.prior_revision
    target = {
      group    = "/Common/edge"
      # This maps each name in the provider to the device name on the BIG-IP.
      peers    = { edge-a = "/Common/edge-a.example.com", edge-b = "/Common/edge-b.example.com" }
      # The push stops if the writer does not have this revision.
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


The provider is `bitwisecook/bigip-control`, and its resource types start with
`bigipcontrol_`. So use the local name `bigipcontrol`, as here. Without a
`required_providers` block, Terraform looks for another provider.

```hcl
# Terraform finds the provider with this source address.
terraform {
  required_providers {
    bigipcontrol = {
      source = "bitwisecook/bigip-control"
    }
  }
}

# These values tell the provider how to reach the device.
provider "bigipcontrol" {
  endpoint  = "edge.example.net:443"
  authority = "edge"
  username  = "automation"
  # The provider records each change in this folder. Keep it between runs.
  journal   = "/var/lib/bigip-control/edge"
}

# First, the device gets the LTM module.
resource "bigipcontrol_onboarding" "edge" {
  name                = "edge-ltm"
  engine              = "native"
  module              = "ltm"
  # This is the share of memory that BIG-IP gives the module.
  level               = "nominal"
  # Provisioning restarts services, and no step undoes that. This line accepts it.
  accept_irreversible = true
}

# Then the workload makes its objects on the same device.
resource "bigipcontrol_workload" "checkout" {
  name       = "checkout"
  document   = file("checkout.yaml")
  # The document names a role. This line gives the role a device.
  placement  = { edge = "edge" }
  # The objects need the module. Thus the workload waits for it.
  depends_on = [bigipcontrol_onboarding.edge]
}
```

For Declarative Onboarding, use `engine = "do"`, `document_env` naming the
environment variable containing the DO JSON, and `document_version` identifying the
immutable declaration. This keeps the declaration values out of Terraform plans and
state. A DO revision identifies one deployment by this resource. Change the version
when the declaration changes.

The plan warns of each effect that cannot be undone, for this and for each other
resource. Read the warnings before you approve the plan. `terraform apply
-auto-approve` accepts them unread, so do not use it for DO without a reviewed,
saved plan.

**DO can delete objects and turn off modules that the declaration does not name.** If the
declaration names one object of a class, such as one VLAN, DO deletes the others of that
class in Common, also those that it recorded at its first deployment. If it has a
`Provision` class, DO turns off each module that the class leaves out, which restarts
services. For a class that the declaration does not name, DO puts back its record, so it
can delete what another tool added later.

The plan warns of these effects:

- It names each VLAN, self IP, route and tunnel that DO would delete, and
  each module that DO would change.
- It gives only the number of SNMP communities that DO would remove or create, because DO
  uses the community string as the name. The strings are not in the state or the plan file.
  If somebody replaces one community with another between the plan and the apply, their
  number stays the same and the apply does not notice.
- For other classes with named objects, such as trunks, it says that a delete is possible.
  Nobody has tested these classes.
- It says so if DO's record or its inspection of the device cannot be read. Then the list
  is not complete.

A warning does not stop the plan. Name in the declaration each object and module that must
stay, with its present values, also if the plan has no such warning.

A deployment that DO rolls back also interrupts traffic for some seconds, because DO
deletes the VLANs and self IPs before it makes them again.

An expired password for the configured username can be replaced over verified
HTTPS with the onboarding engine `first_contact`. Put the expired password in
the environment variable named by `bootstrap_env`, and the replacement in the
variable named by `replacement_env`. Use two dedicated variables and set
`password_version` to an immutable version of the pair.

```hcl
# Use this resource one time, for a password that the device calls expired.
resource "bigipcontrol_onboarding" "bootstrap" {
  name                = "edge-password"
  # This engine signs in with the old password and sets the new one.
  engine              = "first_contact"
  # These are names of environment variables. The passwords are not in this file.
  bootstrap_env       = "EDGE_BOOTSTRAP_PASSWORD"
  replacement_env     = "EDGE_REPLACEMENT_PASSWORD"
  # Change this name when you change the two passwords.
  password_version    = "initial-v1"
  # The library cannot give the old password back. This line accepts that.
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
# The RPM file must already be in the downloads folder of the device.
resource "bigipcontrol_onboarding" "worker" {
  name                = "edge-worker"
  # This engine installs, upgrades or removes an extension package.
  engine              = "extension"
  package_action      = "install"
  # Give the full name of the package, without `.rpm`.
  package_name        = "example-worker-1.2.0-0001.noarch"
  # The library cannot undo the installation. This line accepts that.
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
# This resource sends one application document to the Declarative API.
resource "bigipcontrol_workload" "shop" {
  name     = "shop"
  engine   = "declared"
  # Only a resource with the same owner can change this application later.
  owner    = "payments"
  # The document gives the partition and the name of the application.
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
# This resource makes one iApp service from a template that is on the device.
resource "bigipcontrol_workload" "shop_service" {
  name                = "shop-service"
  engine              = "iapp"
  # Only a resource with the same owner can change this service later.
  owner               = "payments"
  # The library cannot undo each effect of the template. This line accepts that.
  accept_irreversible = true
  iapp = {
    name               = "/Common/shop"
    template           = "/Common/web"
    # The apply stops if the template is not at the generation that you reviewed.
    generation         = 5
    # This is the name of an environment variable. It has the parameters.
    parameters_env     = "SHOP_IAPP_PARAMETERS"
    # Change this name when you change the parameters.
    parameters_version = "r1"
  }
}
```

The environment variable supplies the protected JSON parameters when a
qualified write is submitted. The keys are `variables`, `tables` and `lists`, as
in iControl REST, and each one is a list of entries with a `name`:
`{"variables":[{"name":"net__port","value":"443"}]}`. BIG-IP accepts a service
only in the partition of its template, or with a template in `/Common`. Use an immutable value for its version.
This path creates a vacant service. Repeating the same request uses its run
history. To rerun the existing service with versioned inputs, set
`iapp.action = "reconfigure"` and review its installed template. For retirement, use `iapp = { action = "retire", name = "/P/shop" }`
with the owner and `accept_irreversible = true`. The preview shows the service
and its folder. Terraform resource removal only releases the entry from state.
Classic iApp writes require live capability records.

An existing iApps LX block uses `engine = "iapps_lx"` and an explicit
lifecycle action.

```hcl
# This resource activates a block that exists and is not active.
resource "bigipcontrol_workload" "shop_block" {
  name                = "shop-block"
  engine              = "iapps_lx"
  owner               = "payments"
  # The library cannot undo the work of the block. This line accepts that.
  accept_irreversible = true
  iapps_lx = {
    # This is the ID of the block on the device.
    block_id = "9ec8ded9-3d05-4822-92df-ae6b104a1854"
    # The other actions are `deactivate` and `delete`.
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
# This resource makes a new block from an iApps LX template.
resource "bigipcontrol_workload" "shop_instance" {
  name                = "shop-instance"
  engine              = "iapps_lx"
  owner               = "payments"
  accept_irreversible = true
  iapps_lx = {
    action = "create"
    creation = {
      name               = "shop"
      # This is the ID of the template on the device.
      template           = "91f50c46-cbc2-45cc-a086-e9ef9383eb3e"
      # The apply stops if the template is not at the generation that you reviewed.
      generation         = 6
      # This is the name of an environment variable. It has the inputs.
      parameters_env     = "SHOP_LX_INPUTS"
      # Change this name when you change the inputs.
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

If the device changes between a saved plan and its apply, the apply sends nothing.
Terraform then reports `Provider produced inconsistent final plan` and calls it a bug
in the provider. It is not: the preview is no longer true. Run `terraform plan` again.

The device still needs a qualified capability for each live write.

## Native workload stages

Set the provider's primary management endpoint and any additional endpoints in
`peers`. Use a `bigipcontrol_workload_stage_preview` data source to review a native
workload across the selected authorities. Pass the resulting `approval` to
`bigipcontrol_workload_stage`. Set the same release, stage, ordered authorities,
document, placement, policy and irreversible acceptance in both blocks.

```hcl
# The preview and the change must have the same inputs. Thus both use these values.
locals {
  release  = "checkout-r42"
  workload = file("checkout.yaml")
}

# The plan shows what the stage will do on the two devices.
data "bigipcontrol_workload_stage_preview" "checkout" {
  release     = local.release
  stage       = "edge"
  # The stage changes the devices in this order.
  authorities = ["east-a", "west-a"]
  # The document names two roles. This line gives each role a device.
  placement   = { primary = "east-a", secondary = "west-a" }
  document    = local.workload
}

# The apply makes the change that the preview showed.
resource "bigipcontrol_workload_stage" "checkout" {
  release     = local.release
  stage       = "edge"
  authorities = ["east-a", "west-a"]
  placement   = { primary = "east-a", secondary = "west-a" }
  document    = local.workload
  # The apply stops if the devices are no longer as in the preview.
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


## WAF policies on a pair

**Known limit:** the library refuses to change a WAF policy that serves traffic if a device
group of the pair has `asm-sync` enabled. `terraform plan` then has the error
`bigip.copy.synchronised`, or `bigip.copy.sync-unread` if the library cannot read the setting.

The library changes such a policy through a copy. With `asm-sync` enabled, BIG-IP later
replaces the copy on the second unit with a new policy, which can block requests that your
policy permits. Keep `asm-sync` disabled for as long as traffic uses a copy.
`asm-sync` is disabled by default. This command shows the value for each device group:

```text
# This command only reads. It shows `asm-sync` for each device group.
tmsh list cm device-group asm-sync
```

With `asm-sync` disabled, the lab changed the policy on both units with one workload
stage, and each unit served the new policy after a failover.

## Copies that take the place of a policy

A change of a WAF policy or an Access policy that serves traffic can go through a copy. The
library copies the policy, changes the copy, and gives it the traffic in one step. The copy has
the name of the original and a suffix, such as `/Common/shop_g0123456789ab`. The original stays
on the device without a change.

With the original name in your files:

- The same configuration again changes nothing, because the library compares it with the copy.
- An LTM policy rule or a virtual server that names the original keeps the copy. The plan warns
  with `bigip.copy.kept` if the library made that choice.
- If you remove the Access profile from the `profiles` of a virtual server, the copy is removed from it.
- The next change of the policy fails with `bigip.copy.superseded`, and the error names the copy. To make
  the change, take the original out of the state with a `removed` block, and import the copy by its name.

A destroy for an original that has a copy fails, and the error names the copy. A delete of
the original would leave the copy in use. First take the copy out of each virtual server and LTM
policy that names it, and delete the copy.

## Catalogue objects

The provider registers the catalogue object types as resources and data sources.
Use the full partition-qualified object name. A data source reads the observed
fields and leaves unavailable fields unset.

```hcl
# This block only reads a node that is on the device.
data "bigipcontrol_ltm_node" "existing" {
  name = "/Common/web1"
}

# This resource makes a pool, and manages it from then on.
resource "bigipcontrol_ltm_pool" "backend" {
  name                = "/Common/backend"
  # Terraform manages only the attributes that you give here.
  load_balancing_mode = "round-robin"
  # Some changes have no way back. This line accepts them. The plan names each one.
  accept_irreversible = true
}
```

Import an existing object before managing it, for example with
`terraform import bigipcontrol_ltm_pool.backend /Common/backend`. Import reads the
object and records an ownership claim in the journal. An object resource manages
explicitly configured scalar fields. Its create, update and destroy use the core
transaction preview and enforce the device's qualified capabilities.

An entry, such as a `members` block of a pool, is managed when the configuration has
it. Terraform ignores each other entry on the device: an import does not put it in the
state, and no plan removes it. In an entry, Terraform changes only the attributes that
the configuration gives.

The import warns about the entries that it leaves out. To delete such an entry, first apply the
configuration with the entry in it, and then remove the entry from the configuration.

The name of an entry in `urls` or `websocket_urls` of a WAF policy starts with the protocol, such as
`http:/index.html` or `wss:/chat`. The plan fails if it does not.

**Older SDK revisions reset settings of pool members.** With an SDK up to `449e3626`,
a change of an existing pool member over REST reset `description`, `priorityGroup`,
`connectionLimit` and the own monitor of every member in the pool, and the apply reported
success. The SDK revision of this repository changes only the member that you name.

If you used an older build, compare the members of each pool that it changed with an
archive from before that change. The journal does not have the lost values. The file
`docs/design/errors.md` of the SDK says how to find such a run.

An entry that is new in the configuration is added to the object. An entry that leaves
the configuration is deleted from the object, also if it existed before Terraform
managed it. The preview names each entry that comes or goes. The library refuses this
for a kind whose entries no device check has qualified.

Give the port of a new pool member as a number. The library refuses a name that BIG-IP
would write in another form, and its message has the name to use. The same holds for the
address of a data group record in a workload document: give its prefix length.

### DNS objects

DNS servers, DNS pools and wide IPs have no resource of their own. Create them,
with their plain fields, in the native `document` of a `bigipcontrol_workload`:

```yaml
# This is the version of the document format.
version: 1
application: checkout-dns
# Only a workload with the same owner can change these objects later.
owner: payments
components:
  # The pool has the addresses for the answers.
  answers:
    kind: gtm/pool/a
    # The `placement` of the resource gives this role a device.
    role: dns
    name: /Common/checkout
    # A client can keep an answer for 30 seconds.
    spec: {ttl: 30}
  # The wide IP is the name that clients ask for.
  site:
    kind: gtm/wideip/a
    role: dns
    name: /Common/www.example.com
    spec: {description: Checkout}
```

Give the role a place on the resource, with the authority of the provider:
`placement = { dns = "edge" }`.

A document does not yet hold the entries of these objects: the virtual servers
of a DNS server, the members of a DNS pool and the pools of a wide IP.

### Attributes that Terraform manages

Terraform manages the attributes in the configuration. An attribute that was
never configured keeps the value of the device. When you remove an attribute
from the configuration, the next apply sets it back to its default.

### State from an earlier build

Builds before the first release had the address `bitwisecook/bigipcontrol`. Change
`source` in the configuration, and then the address in each state, once:

```bash
# Give the resources in the state the new address of the provider.
terraform state replace-provider bitwisecook/bigipcontrol bitwisecook/bigip-control
```

The resource types and the journal do not change. Make a new plan, because Terraform
refuses a plan that it saved before the change.

**Declarative Onboarding.** Two things apply to a build with an SDK before `ef88c8e6`:

- Finish each open DO run before you update, with an apply of the same configuration. The
  library refuses an older draft, and you must plan again.
- The state, the plan files and the journal of such a build can have the SNMP community
  strings of the device in plain text. If you used DO with it, change each community string
  of that device. A new build does not remove the strings from the old files.

### Replacement

A new `name` replaces the object. The plan checks the delete of the earlier
object and the create of the new one. Apply sends each only if its checked
preview still holds. If a reply is lost, apply again with the same journal. The
provider finds the run and sends nothing twice.

**External data groups.** BIG-IP takes the file of an external data group only when it
creates the group. To use another file, give the group a new name too. Terraform refuses
a plan that replaces the group under the same name, because an iRule can still use it.
Create the new group first, and let the iRule take its name from the resource:

```hcl
# A new file needs a new group. Thus the name has a version.
resource "bigipcontrol_ltm_data_group_external" "hosts" {
  name               = "/Common/hosts_v2"
  # This is the file of the new version, which must already be on the device.
  external_file_name = "/Common/hosts_v2"

  # Terraform makes the new group before it deletes the old one.
  lifecycle { create_before_destroy = true }
}
```

In the text of the iRule, write `${bigipcontrol_ltm_data_group_external.hosts.name}`
where it names the group. Terraform then creates the new group, changes the iRule and
deletes the old group, each in its own transaction. The new file must be on the device
before the apply, and the provider does not put it there. The present library has no
capability record for external data groups, so it refuses these writes.

### Inputs from other resources

A value that another resource supplies during apply is not known in the plan.
The plan then shows a warning that the preview is deferred. Terraform plans the
object again during apply, with the known value, and that plan has the full
checks. A resource that accepts an effect (`accept_irreversible = true` on an
onboarding or workload resource, `accept_receiving_save = true` on a ConfigSync)
refuses unknown inputs, because nobody has reviewed what it accepts. Apply the
source of the value first, for example with `-target`.

### Secrets

The generated schemas have no attribute for a secret field. Terraform keeps
each attribute in its state, also a sensitive one. Protected inputs come from
environment variables, and the plan has only the variable name and the version.

**Files of earlier SDK versions:** before SDK v4 the library did not know that some fields are
secrets, such as SNMP communities, bind passwords, and access and API keys. Thus a journal,
a log or a saved plan or state of an earlier version can have their values. Protect or
delete these files. If other people could read them, change the secrets on the device.
