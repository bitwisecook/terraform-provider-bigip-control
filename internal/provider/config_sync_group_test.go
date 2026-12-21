// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformReadsConfigSyncGroup(t *testing.T) {
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		if req.Method != "POST" || req.Target != "/mgmt/tm/util/bash" || !strings.Contains(string(req.Body), "run util bash") {
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.Target)
		}
		const output = `{"groups":"cm device-group Common/pair {\n auto-sync disabled\n full-load-on-sync false\n type sync-failover\n devices {\n Common/one { }\n Common/two { }\n }\n}","devices":"cm device Common/one {\n self-device true\n}\n","rows":[
			{"group":"/Common/pair","device":"/Common/one","revision":{"originator":"/Common/one","id":9,"device_data_id":7,"timestamp":7721504115610505324}},
			{"group":"/Common/pair","device":"/Common/two","revision":null}]}`
		body, err := json.Marshal(map[string]string{
			"kind": "tm:util:bash:runstate", "commandResult": output + "\n\n__bigip_shell_status=0\n\n__bigip_shell_status=0\n",
		})
		return &transport.Response{Status: 200, Body: body}, err
	})
	dir := t.TempDir()
	opened := fixtureClient(t, dir, exchange, true)
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
data "bigipcontrol_config_sync_group" "edge" { group = "/Common/pair" }
`, dir)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{{Config: config, Check: tf.ComposeAggregateTestCheckFunc(
			tf.TestCheckResourceAttr("data.bigipcontrol_config_sync_group.edge", "id", "edge:/Common/pair"),
			tf.TestCheckResourceAttr("data.bigipcontrol_config_sync_group.edge", "local_device", "/Common/one"),
			tf.TestCheckResourceAttr("data.bigipcontrol_config_sync_group.edge", "auto_sync", "false"),
			tf.TestCheckResourceAttr("data.bigipcontrol_config_sync_group.edge", "full_load_on_sync", "false"),
			tf.TestCheckResourceAttr("data.bigipcontrol_config_sync_group.edge", "group_type", "sync-failover"),
			tf.TestCheckResourceAttr("data.bigipcontrol_config_sync_group.edge", "members_json",
				`{"/Common/one":{"originator":"/Common/one","id":9,"device_data_id":7,"timestamp":7721504115610505324},"/Common/two":null}`),
		)}},
	})
}
