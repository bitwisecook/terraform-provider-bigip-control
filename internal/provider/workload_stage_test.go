// SPDX-License-Identifier: MIT

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

type beforeStageApply func(context.Context) error

func (fn beforeStageApply) CheckPlan(ctx context.Context, _ plancheck.CheckPlanRequest, result *plancheck.CheckPlanResponse) {
	result.Error = fn(ctx)
}

func TestTerraformWorkloadStageApprovalAndRecovery(t *testing.T) {
	east, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer east.Close()
	west, err := native.NewFixturePool("/P/west-pool", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer west.Close()
	var loseSwitch, sawPool atomic.Bool
	eastExchange := transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		reply, err := east.Send(ctx, request)
		if err != nil {
			return nil, err
		}
		if request.Method == "POST" && request.Target == "/mgmt/tm/ltm/pool" && bytes.Contains(request.Body, []byte("east-pool")) {
			sawPool.Store(true)
		}
		if request.Method == "PATCH" && strings.HasPrefix(request.Target, "/mgmt/tm/transaction/") &&
			sawPool.Load() && loseSwitch.CompareAndSwap(true, false) {
			return nil, fmt.Errorf("fixture lost the switch reply")
		}
		return reply, nil
	})
	journal := t.TempDir()
	open := func(ctx context.Context, _ configuration) (*client, error) {
		eastConnection, err := native.Exchange(eastExchange, true)
		if err != nil {
			return nil, err
		}
		defer eastConnection.Close()
		westConnection, err := native.Fixture(west)
		if err != nil {
			return nil, err
		}
		defer westConnection.Close()
		adaptor, err := native.Open(ctx, native.Drivers{
			"east-a": {native.RestDriver{Connection: eastConnection}},
			"west-a": {native.RestDriver{Connection: westConnection}},
		}, native.Providers{Journal: journal})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = adaptor.Close() })
		return &client{adaptor: adaptor, authority: "east-a", journal: journal}, nil
	}
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint  = "fixture-east"
  authority = "east-a"
  username  = "fixture"
  journal   = %q
  peers = {
    west-a = { endpoint = "fixture-west", username = "fixture", password_env = "FIXTURE_WEST" }
  }
}

locals {
  release  = "checkout-r1"
  document = <<-DOCUMENT
version: 1
application: checkout
owner: payments
components:
  primary: {kind: ltm/pool, role: primary, name: /P/east-pool}
  secondary: {kind: ltm/pool, role: secondary, name: /P/west-pool, spec: {load-balancing-mode: ratio-member}}
DOCUMENT
}

data "bigipcontrol_workload_stage_preview" "checkout" {
  release     = local.release
  stage       = "edge"
  authorities = ["east-a", "west-a"]
  placement   = { primary = "east-a", secondary = "west-a" }
  document    = local.document
}

resource "bigipcontrol_workload_stage" "checkout" {
  release     = local.release
  stage       = "edge"
  authorities = ["east-a", "west-a"]
  placement   = { primary = "east-a", secondary = "west-a" }
  document    = local.document
  approval    = data.bigipcontrol_workload_stage_preview.checkout.approval
}
`, journal)

	var staleWestWrites int
	drift := beforeStageApply(func(ctx context.Context) error {
		provider, err := open(ctx, configuration{})
		if err != nil {
			return err
		}
		device, err := provider.adaptor.Device("west-a")
		if err != nil {
			return err
		}
		defer device.Close()
		key, err := device.Key("ltm/pool", "/P/west-pool")
		if err != nil {
			return err
		}
		tx, err := device.Transaction("fixture-drift-after-plan")
		if err != nil {
			return err
		}
		defer tx.Close()
		if err := tx.Set(key, []string{"load-balancing-mode"}, native.Text("least-connections-member")); err != nil {
			return err
		}
		outcome, err := tx.Commit(ctx)
		if err != nil {
			return err
		}
		defer outcome.Close()
		if !outcome.Committed() {
			return fmt.Errorf("fixture drift did not commit")
		}
		staleWestWrites = west.Writes()
		return nil
	})
	var eastSwitchCommits, westPreparedCommits int
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{open: open}),
		},
		Steps: []tf.TestStep{
			{Config: config, ConfigPlanChecks: tf.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{drift}},
				ExpectError: regexp.MustCompile("bigip.preview.changed")},
			{Config: config, PreConfig: func() {
				if east.Writes() != 0 || west.Writes() != staleWestWrites {
					t.Fatalf("the stale plan staged work: east=%d west=%d", east.Writes(), west.Writes())
				}
				loseSwitch.Store(true)
			}, ExpectError: regexp.MustCompile("Stage estate-")},
			{Config: config, PreConfig: func() {
				if loseSwitch.Load() {
					t.Fatal("the first approved switch was never sent")
				}
				eastSwitchCommits, westPreparedCommits = east.Commits(), west.Commits()
			}, Check: tf.ComposeAggregateTestCheckFunc(
				tf.TestCheckResourceAttr("bigipcontrol_workload_stage.checkout", "in_sync", "true"),
				tf.TestCheckResourceAttrSet("bigipcontrol_workload_stage.checkout", "stage_id"),
				func(*terraform.State) error {
					if east.Commits() != eastSwitchCommits || west.Commits() != westPreparedCommits+1 {
						return fmt.Errorf("the recovery did not settle only the outstanding switch")
					}
					return nil
				},
			)},
			{Config: config, PlanOnly: true},
			{Config: strings.Replace(config, "checkout-r1", "checkout-r2", 1),
				Check: tf.ComposeAggregateTestCheckFunc(
					tf.TestCheckResourceAttr("bigipcontrol_workload_stage.checkout", "in_sync", "true"),
					func(*terraform.State) error {
						if east.Commits() != eastSwitchCommits || west.Commits() != westPreparedCommits+1 {
							return fmt.Errorf("a satisfied stage sent a native change")
						}
						return nil
					},
				),
			},
		},
	})
}

func TestTerraformWorkloadStageReviewsConfigSyncBeforePreparing(t *testing.T) {
	writer, err := native.NewFixturePool("/P/existing", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var drifted atomic.Bool
	const revision = `{"originator":"/Common/one","id":9,"device_data_id":7,"timestamp":7721504115610505324}`
	journal := t.TempDir()
	open := func(ctx context.Context, _ configuration) (*client, error) {
		drivers := make(native.Drivers)
		for authority, member := range map[string]string{"east-a": "one", "west-a": "two"} {
			exchange := transport.ExchangeFunc(func(ctx context.Context, req *transport.Request) (*transport.Response, error) {
				if req.Target != "/mgmt/tm/util/bash" {
					if member != "one" {
						return nil, fmt.Errorf("a workload operation targeted the receiving peer")
					}
					return writer.Send(ctx, req)
				}
				var shell struct{ UtilCmdArgs string }
				if err := json.Unmarshal(req.Body, &shell); err != nil {
					return nil, err
				}
				var output string
				switch {
				case strings.Contains(shell.UtilCmdArgs, "show sys version"):
					output = "Sys::Version\nMain Package\n  Version  21.1.0.4\n  Build    0.0.3\n"
				case strings.Contains(shell.UtilCmdArgs, "run util bash"):
					receiver := revision
					if drifted.Load() {
						receiver = strings.Replace(revision, `"id":9`, `"id":10`, 1)
					}
					output = fmt.Sprintf(`{"groups":"cm device-group Common/pair {\n auto-sync disabled\n full-load-on-sync false\n type sync-only\n devices {\n Common/one { }\n Common/two { }\n }\n}", "devices":"cm device Common/%s {\n self-device true\n}\n", "rows":[{"group":"/Common/pair","device":"/Common/one","revision":%s},{"group":"/Common/pair","device":"/Common/two","revision":%s}]}`, member, revision, receiver)
					output += "\n\n__bigip_shell_status=0\n"
				default:
					return nil, fmt.Errorf("unexpected group fixture command")
				}
				body, err := json.Marshal(map[string]string{
					"kind": "tm:util:bash:runstate", "commandResult": output + "\n__bigip_shell_status=0\n",
				})
				return &transport.Response{Status: 200, Body: body}, err
			})
			rest, err := native.Exchange(exchange, true)
			if err != nil {
				return nil, err
			}
			defer rest.Close()
			shell, err := native.ShellOverREST(rest)
			if err != nil {
				return nil, err
			}
			defer shell.Close()
			drivers[authority] = []native.Driver{native.RestDriver{Connection: rest}, native.TmshDriver{Connection: shell}}
		}
		adaptor, err := native.Open(ctx, drivers, native.Providers{Journal: journal})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = adaptor.Close() })
		return &client{adaptor: adaptor, authority: "east-a", journal: journal}, nil
	}

	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint  = "fixture-east"
  authority = "east-a"
  username  = "fixture"
  journal   = %q
  peers = {
    west-a = { endpoint = "fixture-west", username = "fixture", password_env = "FIXTURE_WEST" }
  }
}

locals {
  document = <<-DOCUMENT
version: 1
application: checkout
owner: payments
components:
  primary: {kind: ltm/pool, role: primary, name: /P/east-pool}
DOCUMENT
  groups = <<-JSON
[{"writer":"east-a","group":"/Common/pair","peers":{"east-a":"/Common/one","west-a":"/Common/two"},
"expected":%s,"accept_receiving_save":true}]
JSON
}

data "bigipcontrol_workload_stage_preview" "checkout" {
  release     = "checkout"
  stage       = "edge"
  authorities = ["east-a"]
  placement   = { primary = "east-a" }
  document    = local.document
  policy      = "hold"
  config_sync = local.groups
}

resource "bigipcontrol_workload_stage" "checkout" {
  release     = "checkout"
  stage       = "edge"
  authorities = ["east-a"]
  placement   = { primary = "east-a" }
  document    = local.document
  policy      = "hold"
  config_sync = local.groups
  approval    = data.bigipcontrol_workload_stage_preview.checkout.approval
}
`, journal, revision)
	drift := beforeStageApply(func(context.Context) error {
		drifted.Store(true)
		return nil
	})
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{open: open}),
		},
		Steps: []tf.TestStep{
			{Config: strings.Replace(config, `"accept_receiving_save":true`, `"accept_receiving_save":false`, 1),
				ExpectError: regexp.MustCompile("receiving ConfigSync peers can save")},
			{Config: config, ConfigPlanChecks: tf.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{drift}},
				ExpectError: regexp.MustCompile("bigip.preview.changed")},
		},
	})
	if writer.Writes() != 0 {
		t.Fatalf("the refused stages staged %d writer operations", writer.Writes())
	}
}

// The second device refuses its change, so the first one gives the new member
// back. A member that the document leaves out stays.
func TestAWorkloadStageRevertsANewMember(t *testing.T) {
	east, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer east.Close()
	west, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer west.Close()
	has := func(device *native.FixtureDevice, pool, member string) bool {
		_, found := device.Ratio("/P/"+pool, "/P/"+member)
		return found
	}
	var refuse, refused atomic.Bool
	westExchange := transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		if refuse.Load() && request.Method == "PATCH" && strings.HasPrefix(request.Target, "/mgmt/tm/transaction/") &&
			has(east, "east-pool", "web2:80") {
			refuse.Store(false)
			refused.Store(true)
			return &transport.Response{Status: 400, Body: []byte(`{"code":400,"message":"01070734:3: Configuration error: refused by the test"}`)}, nil
		}
		return west.Send(ctx, request)
	})
	journal := t.TempDir()
	open := func(ctx context.Context, _ configuration) (*client, error) {
		eastConnection, err := native.Fixture(east)
		if err != nil {
			return nil, err
		}
		defer eastConnection.Close()
		westConnection, err := native.Exchange(westExchange, true)
		if err != nil {
			return nil, err
		}
		defer westConnection.Close()
		adaptor, err := native.Open(ctx, native.Drivers{
			"east-a": {native.RestDriver{Connection: eastConnection}},
			"west-a": {native.RestDriver{Connection: westConnection}},
		}, native.Providers{Journal: journal})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = adaptor.Close() })
		return &client{adaptor: adaptor, authority: "east-a", journal: journal}, nil
	}
	config := func(release string, members ...int) string {
		var entries []string
		for _, number := range members {
			entries = append(entries, fmt.Sprintf("/P/web%d:80: {address: 192.0.2.%d}", number, number))
		}
		spec := "spec: {members: {" + strings.Join(entries, ", ") + "}}"
		return fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint  = "fixture-east"
  authority = "east-a"
  username  = "fixture"
  journal   = %q
  peers     = { west-a = { endpoint = "fixture-west", username = "fixture", password_env = "FIXTURE_WEST" } }
}
locals {
  stage = {
    release     = %q
    stage       = "edge"
    policy      = "revert"
    authorities = ["east-a", "west-a"]
    placement   = { primary = "east-a", secondary = "west-a" }
    document    = <<-DOCUMENT
version: 1
application: checkout
owner: payments
components:
  primary: {kind: ltm/pool, role: primary, name: /P/east-pool, %s}
  secondary: {kind: ltm/pool, role: secondary, name: /P/west-pool, %s}
DOCUMENT
  }
}
data "bigipcontrol_workload_stage_preview" "checkout" {
  release     = local.stage.release
  stage       = local.stage.stage
  policy      = local.stage.policy
  authorities = local.stage.authorities
  placement   = local.stage.placement
  document    = local.stage.document
}
resource "bigipcontrol_workload_stage" "checkout" {
  release     = local.stage.release
  stage       = local.stage.stage
  policy      = local.stage.policy
  authorities = local.stage.authorities
  placement   = local.stage.placement
  document    = local.stage.document
  approval    = data.bigipcontrol_workload_stage_preview.checkout.approval
}
`, journal, release, spec, spec)
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{open: open}),
		},
		Steps: []tf.TestStep{
			{Config: config("checkout-r1", 1)},
			{Config: config("checkout-r2", 1, 2), PreConfig: func() { refuse.Store(true) },
				ExpectError: regexp.MustCompile("bigip.estate.partial")},
			{Config: config("checkout-r3", 1, 2), PreConfig: func() {
				if !refused.Load() || has(east, "east-pool", "web2:80") || has(west, "west-pool", "web2:80") ||
					!has(east, "east-pool", "web1:80") {
					t.Fatal("the stage did not give the new member back")
				}
			}},
			{Config: config("checkout-r4", 1), Check: func(*terraform.State) error {
				if !has(east, "east-pool", "web2:80") {
					return fmt.Errorf("the stage deleted a member that the document only leaves out")
				}
				return nil
			}},
		},
	})
}
