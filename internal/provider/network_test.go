// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformPreviewsManagementListsWithoutSubmittingAnUnqualifiedChange(t *testing.T) {
	const identity = "Sys::Version\nMain Package\n  Version  21.1.0.4\n  Build    0.0.3\n"
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		if req.Method == "GET" && req.Target == "/mgmt/tm/sys/version" {
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"local":{"nestedStats":{"entries":{
			  "Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
			}}}}}`)}, nil
		}
		if req.Method != "POST" || req.Target != "/mgmt/tm/util/bash" {
			return nil, fmt.Errorf("unexpected management fixture request %s %s", req.Method, req.Target)
		}
		var body struct{ UtilCmdArgs string }
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return nil, err
		}
		var output string
		switch {
		case strings.Contains(body.UtilCmdArgs, "list /sys dns all-properties"):
			output = "sys dns {\n name-servers none\n search { old.example }\n}\n"
		case strings.Contains(body.UtilCmdArgs, "list /sys ntp all-properties"):
			output = "sys ntp {\n servers none\n timezone America/Los_Angeles\n}\n"
		case strings.Contains(body.UtilCmdArgs, "show sys version"):
			output = identity
		default:
			t.Error("management fixture received a command other than an inventory read")
			return nil, fmt.Errorf("unexpected management shell command")
		}
		result, err := json.Marshal(map[string]string{
			"kind": "tm:util:bash:runstate", "commandResult": output + "\n__bigip_shell_status=0\n",
		})
		return &transport.Response{Status: 200, Body: result}, err
	})
	journal := t.TempDir()
	opened := fixtureClient(t, journal, exchange, true)
	ctx := context.Background()
	device, err := opened.adaptor.Device(opened.authority)
	if err != nil {
		t.Fatal(err)
	}
	report, err := device.NetworkSettings(ctx, "dns")
	device.Close()
	if err != nil || len(report.Search) != 1 || report.Search[0] != "old.example" ||
		report.NameServers == nil || len(report.NameServers) != 0 {
		t.Fatalf("unexpected management settings %+v, error %v", report, err)
	}
	if syntheticRecords {
		host := &layer{kind: "onboarding", client: opened}
		clear := []string{}
		review, changed, err := host.plan(ctx, input{Name: "edge-dns", Engine: "dns", Network: &networkInput{Search: &clear}})
		if err != nil || !changed || !strings.Contains(review.Preview, "device.management.dns.search") ||
			!strings.Contains(review.Preview, "old.example") {
			t.Fatalf("management preview = %+v, changed = %v, error = %v", review, changed, err)
		}
		return
	}

	provider := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
`, journal)
	dns := provider + `
resource "bigipcontrol_onboarding" "dns" {
  name = "edge-dns"
  engine = "dns"
  search = []
  accept_irreversible = true
}
`
	ntp := provider + `
resource "bigipcontrol_onboarding" "ntp" {
  name = "edge-ntp"
  engine = "ntp"
  servers = ["192.0.2.2", "192.0.2.1"]
  accept_irreversible = true
}
`
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: dns, ExpectError: regexp.MustCompile("no capability record for configure-dns")},
			{Config: ntp, ExpectError: regexp.MustCompile("no capability record for configure-ntp")},
		},
	})
}
