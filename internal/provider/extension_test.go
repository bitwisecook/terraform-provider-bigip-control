// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformExtensionOnboardingUsesInventoryAndCapabilityGate(t *testing.T) {
	const tasks = "/mgmt/shared/iapp/package-management-tasks"
	const query = "96167cfe-de71-4ef8-93e5-5171510a4d31"
	const packageName = "example-worker-1.2.0-0001.noarch"
	const predecessor = "example-worker-1.1.0-0001.noarch"
	var oldInstalled atomic.Bool
	var installed atomic.Bool
	var hasWorkload atomic.Bool
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		switch {
		case req.Method == "POST" && req.Target == tasks:
			var body struct{ Operation string }
			if err := json.Unmarshal(req.Body, &body); err != nil || body.Operation != "QUERY" {
				t.Errorf("unexpected package operation %q: %v", body.Operation, err)
				return nil, fmt.Errorf("unexpected package mutation")
			}
			return &transport.Response{Status: 200, Body: []byte(`{"operation":"QUERY","status":"CREATED","id":"` + query + `"}`)}, nil
		case req.Method == "GET" && req.Target == tasks+"/"+query:

			var entries []string
			if installed.Load() {
				entries = append(entries, `{"name":"example-worker","version":"1.2.0","release":"0001","arch":"noarch","packageName":"`+packageName+`"}`)
			}
			if oldInstalled.Load() {
				entries = append(entries, `{"name":"example-worker","version":"1.1.0","release":"0001","arch":"noarch","packageName":"`+predecessor+`"}`)
			}
			return &transport.Response{Status: 200, Body: []byte(`{"operation":"QUERY","status":"FINISHED","id":"` + query + `","queryResponse":[` + strings.Join(entries, ",") + `]}`)}, nil

		case req.Method == "GET" && req.Target == "/mgmt/shared/iapp/blocks":
			if hasWorkload.Load() {
				return &transport.Response{Status: 200, Body: []byte(`{"items":[{"id":"` + query + `","name":"fixture-workload","state":"BOUND"}]}`)}, nil
			}
			return &transport.Response{Status: 200, Body: []byte(`{"items":[]}`)}, nil
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/version":
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"version":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
			}}}}}`)}, nil
		default:
			t.Errorf("unexpected package request %s %s", req.Method, req.Target)
			return nil, fmt.Errorf("unexpected package fixture request")
		}
	})
	journal := t.TempDir()
	opened := fixtureClient(t, journal, exchange, false)
	host := &layer{kind: "onboarding", client: opened}
	const digest = "061705c234ff82546df9ccc5752ce15067a8167ed781d7fb60f5cae4f9f04234"
	if syntheticRecords {
		for _, inventory := range []bool{false, true} {
			installed.Store(inventory)
			for _, action := range []string{"install", "uninstall"} {
				in := input{Name: "edge-packages", Engine: "extension", PackageAction: action, PackageName: packageName}
				review, changed, err := host.plan(context.Background(), in)
				if err != nil || changed != ((action == "install") != inventory) {
					t.Fatalf("action %s, inventory %v: changed %v, error %v", action, inventory, changed, err)
				}
				if changed && (!strings.Contains(review.Preview, "device.extension-packages") ||
					!strings.Contains(string(review.Stored), packageName)) {
					t.Fatalf("action %s has unexpected preview %s", action, review.Preview)
				}
			}
		}

		installed.Store(false)
		oldInstalled.Store(true)
		intent := input{Name: "edge-packages", Engine: "extension", PackageAction: "upgrade",
			PackageFrom: predecessor, PackageName: packageName, PackageSHA256: digest}
		preview, changed, err := host.plan(context.Background(), intent)
		if err != nil || !changed || !strings.Contains(preview.Preview, predecessor) ||
			!strings.Contains(preview.Preview, packageName) || !strings.Contains(preview.Preview, digest) {
			t.Fatalf("upgrade: changed %v, error %v, preview %s", changed, err, preview.Preview)
		}
		hasWorkload.Store(true)
		if _, _, err := host.plan(context.Background(), intent); err == nil || !strings.Contains(err.Error(), "bigip.ownership.other") {
			t.Fatalf("upgrade with an existing workload: %v", err)
		}
		hasWorkload.Store(false)
		oldInstalled.Store(false)
		installed.Store(true)
		if _, changed, err := host.plan(context.Background(), intent); err != nil || changed {
			t.Fatalf("completed upgrade: changed %v, error %v", changed, err)
		}
		return
	}

	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
resource "bigipcontrol_onboarding" "extensions" {
  name = "edge-packages"
  engine = "extension"
  package_action = "install"
  package_name = %q
  package_sha256 = %q
  accept_irreversible = true
}
`, journal, packageName, digest)
	uninstall := strings.Replace(config, `package_action = "install"`, `package_action = "uninstall"`, 1)
	uninstall = strings.Replace(uninstall, fmt.Sprintf("  package_sha256 = %q\n", digest), "", 1)
	upgrade := strings.Replace(config, `package_action = "install"`,
		fmt.Sprintf(`package_action = %q
  package_from = %q`, "upgrade", predecessor), 1)
	unqualified := regexp.MustCompile("no capability record")
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config, PreConfig: func() { installed.Store(false) }, ExpectError: unqualified},
			{Config: uninstall, PreConfig: func() { installed.Store(true) }, ExpectError: unqualified},
			{Config: upgrade, PreConfig: func() {
				installed.Store(false)
				oldInstalled.Store(true)
			}, ExpectError: unqualified},
		},
	})
}
