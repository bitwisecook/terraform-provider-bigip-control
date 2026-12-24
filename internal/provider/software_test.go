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

// A record is for one version and build. Another device gets a refusal.
func TestThePlanShowsASoftwareInstallation(t *testing.T) {
	for _, running := range []string{"21.1.0.4", "99.1.0"} {
		t.Run(running, func(t *testing.T) { testSoftwareInstallation(t, running) })
	}
}

func testSoftwareInstallation(t *testing.T, running string) {
	const image = "BIGIP-21.1.0.4.0.0.3.iso"
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const version = "21.1.0.4"
	journal := t.TempDir()
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		if req.Method == "GET" && req.Target == "/mgmt/tm/sys/version" {
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"local":{"nestedStats":{"entries":{
				"Version":{"description":"` + running + `"},"Build":{"description":"0.0.3"}
			}}}}}`)}, nil
		}
		if req.Method != "POST" || req.Target != "/mgmt/tm/util/bash" {
			return nil, fmt.Errorf("unexpected software fixture request %s %s", req.Method, req.Target)
		}
		var body struct{ UtilCmdArgs string }
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return nil, err
		}
		var output string
		switch {
		case strings.Contains(body.UtilCmdArgs, "list /sys software image"):
			output = "sys software image " + image + " {\n build 0.0.3\n product BIG-IP\n verified yes\n version " + version + "\n}\n"
		case strings.Contains(body.UtilCmdArgs, "show /sys software status field-fmt"):
			output = "sys software status HD1.1 {\n active yes\n build 0.0.3\n product BIG-IP\n status complete\n version " + running + "\n volume HD1.1\n}\n" +
				"sys software status HD1.2 {\n active no\n build none\n product none\n status complete\n version none\n volume HD1.2\n}\n"
		case strings.Contains(body.UtilCmdArgs, "show sys version"):
			output = "Sys::Version\nMain Package\n  Version  " + running + "\n  Build    0.0.3\n"
		default:
			t.Errorf("software fixtures allow only inventory and identity reads")
			return nil, fmt.Errorf("unexpected software shell command")
		}
		result, err := json.Marshal(map[string]string{
			"kind": "tm:util:bash:runstate", "commandResult": output + "\n__bigip_shell_status=0\n",
		})
		return &transport.Response{Status: 200, Body: result}, err
	})
	opened := fixtureClient(t, journal, exchange, true)
	device, err := opened.adaptor.Device(opened.authority)
	if err != nil {
		t.Fatal(err)
	}
	report, err := device.SoftwareInventory(context.Background())
	device.Close()
	if err != nil || len(report.Images) != 1 || report.Images[0].Name != image || len(report.Volumes) != 2 {
		t.Fatalf("unexpected software inventory %+v, error %v", report, err)
	}
	if running == version {
		host := &layer{kind: "onboarding", client: opened}
		review, changed, err := host.plan(context.Background(), input{Name: "edge-image", Engine: "software",
			Software: &softwareInput{Image: image, SHA256: digest, Volume: "HD1.2"}})
		if err != nil || !changed || !strings.Contains(review.Preview, "device.software.volume.HD1.2") ||
			!strings.Contains(string(review.Stored), digest) {
			t.Fatalf("software preview = %+v, changed = %v, error = %v", review, changed, err)
		}
	}
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
resource "bigipcontrol_onboarding" "software" {
  name = "edge-image"
  engine = "software"
  image = %q
  image_sha256 = %q
  volume = "HD1.2"
  accept_irreversible = true
}
`, journal, image, digest)
	step := tf.TestStep{Config: config, PlanOnly: true, ExpectNonEmptyPlan: true}
	if running != version {
		step = tf.TestStep{Config: config, ExpectError: regexp.MustCompile("no capability record")}
	}
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{step},
	})
}
