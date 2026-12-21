// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformConfigSyncRecordsAnAlreadyConvergedRequest(t *testing.T) {
	status := tf.ComposeAggregateTestCheckFunc(
		tf.TestCheckResourceAttrSet("bigipcontrol_config_sync.edge", "run_id"),
		tf.TestCheckResourceAttr("bigipcontrol_config_sync.edge", "acknowledged", "false"),
	)
	testConfigSyncResource(t, "99.1.0", true, 0,
		tf.TestStep{Check: status}, tf.TestStep{PlanOnly: true})
}

func TestTerraformConfigSyncRequiresAQualifiedWriterBeforePush(t *testing.T) {
	testConfigSyncResource(t, "99.1.0", false, 0,
		tf.TestStep{ExpectError: regexp.MustCompile("no exact-build capability record")})
}

func TestTerraformConfigSyncRecoversALostReplyWithoutResending(t *testing.T) {
	if os.Getenv("BIGIP_CONFIG_SYNC_FIXTURE_CAPABILITY") == "" {
		t.Skip("requires private ConfigSync fixture capability")
	}
	testConfigSyncResource(t, "21.1.0.4", false, 1,
		tf.TestStep{ExpectError: regexp.MustCompile("in doubt: run sync-")},
		tf.TestStep{Check: tf.ComposeAggregateTestCheckFunc(
			tf.TestCheckResourceAttrSet("bigipcontrol_config_sync.edge", "run_id"),
			tf.TestCheckResourceAttr("bigipcontrol_config_sync.edge", "acknowledged", "false"),
		)},
		tf.TestStep{PlanOnly: true})
}

func testConfigSyncResource(t *testing.T, version string, converged bool, wantedPushes int32, steps ...tf.TestStep) {
	t.Helper()
	var pushes atomic.Int32
	var peerUpdated, readsBlocked atomic.Bool
	peerUpdated.Store(converged)
	const previous = `{"originator":"/Common/one","id":8,"device_data_id":7,"timestamp":7721504115610505323}`
	const expected = `{"originator":"/Common/one","id":9,"device_data_id":7,"timestamp":7721504115610505324}`
	peerExchange := func(local string) transport.Exchange {
		return transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
			if req.Method != "POST" || req.Target != "/mgmt/tm/util/bash" {
				return nil, fmt.Errorf("unexpected ConfigSync fixture exchange")
			}
			var shell struct{ UtilCmdArgs string }
			if err := json.Unmarshal(req.Body, &shell); err != nil {
				return nil, err
			}
			if strings.Contains(shell.UtilCmdArgs, "run /cm config-sync to-group ") {
				if local != "one" {
					t.Error("push went through the wrong endpoint")
				}
				pushes.Add(1)
				peerUpdated.Store(true)
				readsBlocked.Store(true)
				return nil, fmt.Errorf("fixture lost the acknowledged ConfigSync response")
			}
			if local == "one" && readsBlocked.Load() {
				return nil, fmt.Errorf("fixture writer is temporarily unreachable")
			}
			var output string
			switch {
			case strings.Contains(shell.UtilCmdArgs, "show sys version"):
				output = fmt.Sprintf("Sys::Version\nMain Package\n  Version  %s\n  Build    0.0.3\n", version)
			case strings.Contains(shell.UtilCmdArgs, "run util bash"):
				peer := previous
				if peerUpdated.Load() {
					peer = expected
				}
				output = fmt.Sprintf(`{"groups":"cm device-group Common/pair {\n auto-sync disabled\n full-load-on-sync false\n type sync-failover\n devices {\n Common/one { }\n Common/two { }\n }\n}",
"devices":"cm device Common/%s {\n self-device true\n}\n","rows":[
{"group":"/Common/pair","device":"/Common/one","revision":%s},
{"group":"/Common/pair","device":"/Common/two","revision":%s}]}`, local, expected, peer)
				output += "\n\n__bigip_shell_status=0\n"
			default:
				return nil, fmt.Errorf("unexpected ConfigSync fixture command")
			}
			body, err := json.Marshal(map[string]string{
				"kind": "tm:util:bash:runstate", "commandResult": output + "\n__bigip_shell_status=0\n",
			})
			return &transport.Response{Status: 200, Body: body}, err
		})
	}
	journal := t.TempDir()
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint  = "fixture-a"
  authority = "a"
  username  = "tester"
  journal   = %q
  peers = {
    b = {
      endpoint     = "fixture-b"
      username     = "tester"
      password_env = "FIXTURE_PEER_PASSWORD"
    }
  }
}
resource "bigipcontrol_config_sync" "edge" {
  request_id = "reviewed-edge-push"
  accept_receiving_save = true
  intent = <<-JSON
    {"writer":"a","previous":%s,"target":{
      "group":"/Common/pair","peers":{"a":"/Common/one","b":"/Common/two"},"expected":%s}}
  JSON
}
`, journal, previous, expected)
	open := func(ctx context.Context, settings configuration) (*client, error) {
		resolved, err := managementConnections(ctx, settings)
		if err != nil {
			return nil, err
		}
		if len(resolved) != 2 || resolved["b"].endpoint != "fixture-b" || resolved["b"].passwordEnv != "FIXTURE_PEER_PASSWORD" {
			return nil, fmt.Errorf("configured peer endpoint or credential reference was lost")
		}
		readsBlocked.Store(false)
		drivers := make(native.Drivers)
		for authority, local := range map[string]string{"a": "one", "b": "two"} {
			rest, err := native.Exchange(peerExchange(local), true)
			if err != nil {
				return nil, err
			}
			defer rest.Close()
			shell, err := native.ShellOverREST(rest)
			if err != nil {
				return nil, err
			}
			defer shell.Close()
			drivers[authority] = []native.Driver{native.TmshDriver{Connection: shell}}
		}
		adaptor, err := native.Open(ctx, drivers, native.Providers{Journal: journal})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = adaptor.Close() })
		return &client{adaptor: adaptor, authority: "a", endpoint: "fixture-a", journal: journal}, nil
	}
	for i := range steps {
		steps[i].Config = config
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{open: open}),
		},
		Steps: steps,
	})
	if pushes.Load() != wantedPushes {
		t.Fatalf("sent %d pushes, want %d", pushes.Load(), wantedPushes)
	}
}
