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
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const application = `
version: 1
application: checkout
owner: payments
components:
  backend:
    kind: ltm/pool
    role: edge
    name: /P/backend
    spec:
      load-balancing-mode: ratio-member
  shared:
    kind: ltm/pool
    name: /P/shared
    management: borrowed
`

func openFixtureClient(ctx context.Context, journal string, exchange transport.Exchange, shell bool) (*client, error) {
	rest, err := native.Exchange(exchange, true)
	if err != nil {
		return nil, err
	}
	defer rest.Close()
	drivers := []native.Driver{native.RestDriver{Connection: rest}}
	if shell {
		tmsh, err := native.ShellOverREST(rest)
		if err != nil {
			return nil, err
		}
		defer tmsh.Close()
		drivers = append(drivers, native.TmshDriver{Connection: tmsh})
	}
	adaptor, err := native.Open(ctx, native.Drivers{"edge": drivers}, native.Providers{Journal: journal})
	if err != nil {
		return nil, err
	}
	return &client{adaptor: adaptor, authority: "edge", endpoint: "fixture", journal: journal, audit: "always"}, nil
}

// syntheticRecords says that the tests use the library of "tools/sdk.sh fixture".
// The library of a release refuses a write without a capability record at the
// plan, so only the fixture library shows the preview of such a write.
var syntheticRecords = os.Getenv("BIGIP_FIXTURE_CAPABILITY") != ""

func fixtureClient(t *testing.T, journal string, exchange transport.Exchange, shell bool) *client {
	t.Helper()
	opened, err := openFixtureClient(context.Background(), journal, exchange, shell)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.adaptor.Close() })
	return opened
}

func TestWorkloadRecoversALostReplyAcrossProviderInstances(t *testing.T) {
	ctx := context.Background()
	lab, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	var dropped atomic.Bool
	exchange := transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		reply, err := lab.Send(ctx, request)
		if err == nil && request.Method == "PATCH" && strings.HasPrefix(request.Target, "/mgmt/tm/transaction/") &&
			dropped.CompareAndSwap(false, true) {
			return nil, fmt.Errorf("fixture disconnected after applying the commit")
		}
		return reply, err
	})
	journal := t.TempDir()
	before := &layer{kind: "workload", client: fixtureClient(t, journal, exchange, false)}
	in := input{Name: "checkout", Engine: "workload", Document: application, Placement: map[string]string{"edge": "edge"}}
	planned, changed, err := before.plan(ctx, in)
	if err != nil || !changed || !strings.Contains(planned.Preview, "/P/backend") {
		t.Fatalf("workload plan: changed = %v, %v, %s", changed, err, planned.Preview)
	}
	if lab.Writes() != 0 {
		t.Fatal("workload plan wrote to the appliance")
	}
	packet, err := json.Marshal(planned)
	if err != nil {
		t.Fatal(err)
	}
	id, err := before.apply(ctx, in, packet)
	if err == nil || id == "" || !dropped.Load() || lab.Commits() != 1 {
		t.Fatalf("expected uncertainty after one commit: id %q, error %v, commits %d", id, err, lab.Commits())
	}
	before.client.adaptor.Close()
	after := &layer{kind: "workload", client: fixtureClient(t, journal, lab, false)}
	recovered, err := after.apply(ctx, in, packet)
	if err != nil || recovered != id || lab.Commits() != 1 {
		t.Fatalf("recovery: id %q, error %v, commits %d", recovered, err, lab.Commits())
	}
	satisfied, changed, err := after.plan(ctx, in)
	if err != nil || changed || satisfied.Completed != id {
		t.Fatalf("read after recovery = %+v, changed = %v, error = %v", satisfied, changed, err)
	}
}

func TestOnboardingPreviewsNativeProvisioningAndDOWithoutEffects(t *testing.T) {
	ctx := context.Background()
	t.Setenv("FIXTURE_DO_MODULES", `{"class":"Device","schemaVersion":"1.9.0","async":true,
		"Common":{"class":"Tenant","modules":{"class":"Provision","ltm":"minimum"}}}`)
	t.Setenv("FIXTURE_DO", `{"class":"Device","schemaVersion":"1.9.0","async":true,
		"Common":{"class":"Tenant","license":{"class":"License","regKey":"fixture-private-license"}}}`)
	t.Setenv("FIXTURE_DO_COMMUNITY", `{"class":"Device","schemaVersion":"1.9.0","async":true,
		"Common":{"class":"Tenant","fixture-new":{"class":"SnmpCommunity"}}}`)
	exchange := transport.ExchangeFunc(func(_ context.Context, request *transport.Request) (*transport.Response, error) {
		const do = "/mgmt/shared/declarative-onboarding"
		var body string
		if request.Method == "POST" && request.Target == "/mgmt/tm/util/bash" {
			var output string
			switch cmd := string(request.Body); {
			case strings.Contains(cmd, "list sys provision ltm all-properties"):
				output = "sys provision ltm {\n level minimum\n}\n"
			case strings.Contains(cmd, "show /sys mcp-state"):
				output = "Sys::mcpd State:\nRunning Phase    running\n"
			case strings.Contains(cmd, "show /sys ready field-fmt"):
				output = "sys bigip-ready {\n provision-ready yes\n}\n"
			case strings.Contains(cmd, "show sys version"):
				output = "Sys::Version\nMain Package\n  Version     21.1.0.4\n  Build       0.0.3\n"
			default:
				t.Errorf("unexpected native command")
				return nil, fmt.Errorf("unexpected native command")
			}
			payload, err := json.Marshal(map[string]string{
				"kind":          "tm:util:bash:runstate",
				"commandResult": output + "\n__bigip_shell_status=0\n",
			})
			return &transport.Response{Status: 200, Body: payload}, err
		}
		switch {
		case request.Method == "GET" && request.Target == "/mgmt/tm/cm/device":
			body = `{"items":[{"selfDevice":true,"machineId":"fixture"}]}`
		case request.Method == "GET" && request.Target == "/mgmt/tm/sys/version":
			body = `{"entries":{"version":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
			}}}}}`
		case request.Method == "GET" && request.Target == do+"/info":
			body = `[{"version":"1.49.0","schemaMinimum":"1.0.0","schemaCurrent":"1.49.0"}]`
		case request.Method == "GET" && (request.Target == do+"?statusCodes=experimental" || request.Target == do+"/task"):
			body = `[]`
		case request.Method == "GET" && request.Target == do+"/inspect":
			body = `[{"result":{"status":"OK","code":200},"declaration":{"class":"DO",
				"declaration":{"class":"Device","schemaVersion":"1.9.0","Common":{"class":"Tenant",
				"fixture, \"old\"":{"class":"SnmpCommunity","name":"fixture, \"old\""}}}}}]`
		// Another tool made the VLAN "later" after DO recorded the device.
		case request.Method == "GET" && request.Target == do+"/config":
			body = `[{"Common":{"VLAN":{"first":{"name":"first"}},"Provision":{"ltm":"minimum","gtm":"nominal"}}}]`
		case request.Method == "GET" && request.Target == "/mgmt/tm/net/vlan":
			body = `{"items":[{"name":"first","partition":"Common"},{"name":"later","partition":"Common"}]}`
		case request.Method == "GET" && (request.Target == "/mgmt/tm/net/self" || request.Target == "/mgmt/tm/net/route" ||
			request.Target == "/mgmt/tm/net/tunnels/tunnel"):
			body = `{"items":[]}`
		case request.Method == "GET" && request.Target == "/mgmt/tm/sys/provision":
			body = `{"items":[{"name":"ltm","level":"minimum"},{"name":"gtm","level":"nominal"}]}`
		default:
			t.Errorf("unexpected baseline request %s %s", request.Method, request.Target)
			return nil, fmt.Errorf("unexpected fixture request")
		}
		return &transport.Response{Status: 200, Body: []byte(body)}, nil
	})
	r := layer{kind: "onboarding", client: fixtureClient(t, t.TempDir(), exchange, true)}
	for _, example := range []struct {
		input
		footprint string
	}{
		{input{Name: "module", Engine: "native", Module: "ltm", Level: "nominal"}, "sys/provision"},
		{input{Name: "declaration", Engine: "do", Environment: "FIXTURE_DO", Version: "v1"}, "device.DO.License"},
		{input{Name: "modules", Engine: "do", Environment: "FIXTURE_DO_MODULES", Version: "v1"}, "device.DO.Provision"},
		{input{Name: "community", Engine: "do", Environment: "FIXTURE_DO_COMMUNITY", Version: "v1"}, "device.DO.SnmpCommunity"},
	} {
		planned, changed, err := r.plan(ctx, example.input)
		if example.Engine == "do" && !syntheticRecords {
			if err == nil || !strings.Contains(err.Error(), "bigip.qualify.capability") {
				t.Fatalf("%s has no record, so the plan must refuse it: %v", example.Name, err)
			}
			continue
		}
		if err != nil || !changed || !strings.Contains(planned.Preview, example.footprint) {
			t.Fatalf("baseline preview for %s: changed = %v, error = %v, %s", example.Engine, changed, err, planned.Preview)
		}
		if strings.Contains(string(planned.Stored), "fixture-private-license") || strings.Contains(planned.Preview, "fixture-private-license") {
			t.Fatal("the DO license escaped the protected document")
		}
		// DO uses the community string as the name of the object.
		kept := planned.Preview + string(planned.Stored)
		if strings.Contains(kept, "fixture-new") || strings.Contains(kept, "fixture, ") {
			t.Fatalf("the preview or the stored draft names an SNMP community: %s", kept)
		}
		effect := map[string]string{"community": "remove each SnmpCommunity that the document does not name"}[example.Name]
		if example.Engine == "do" && effect == "" {
			effect = "remove 1 SnmpCommunity with a hidden name"
		}
		if !strings.Contains(planned.Preview, effect) {
			t.Fatalf("the preview must say that DO removes a community: %s", planned.Preview)
		}
		var shown diag.Diagnostics
		showPreview(planned.Preview, "onboarding "+example.Name, &shown)
		if shown.WarningsCount() != 1 || !strings.Contains(shown[0].Detail(), "restart services") {
			t.Fatalf("the plan does not warn of the irreversible effects: %v", shown)
		}
		if named := strings.Contains(shown[0].Detail(), "remove VLAN /Common/later"); named != (example.Engine == "do") {
			t.Fatalf("the plan must name the VLAN that DO deletes: %v", shown)
		}
		if named := strings.Contains(shown[0].Detail(), "change module gtm from nominal to none"); named != (example.Name == "modules") {
			t.Fatalf("the plan must name the module that DO turns off: %v", shown)
		}
	}
}

func TestTerraformAppliesAWorkloadAndRefreshesTheSameState(t *testing.T) {
	lab, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	directory := t.TempDir()
	var dropNext atomic.Bool
	exchange := transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		reply, err := lab.Send(ctx, request)
		if err == nil && request.Method == "PATCH" && strings.HasPrefix(request.Target, "/mgmt/tm/transaction/") &&
			dropNext.CompareAndSwap(true, false) {
			return nil, fmt.Errorf("fixture disconnected after applying the commit")
		}
		return reply, err
	})
	dimensioned := strings.Replace(application, "components:", "dimensions:\n  cohort: {values: [blue, green]}\ncomponents:", 1)
	dimensioned = strings.Replace(dimensioned, "name: /P/backend", "for_each: [cohort]\n    name: /P/backend-{cohort}", 1)
	tfConfig := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
resource "bigipcontrol_workload" "checkout" {
  name = "checkout"
  placement = { edge = "edge" }
  document = <<-DOCUMENT
%s
DOCUMENT
}
`, directory, dimensioned)
	update := strings.Replace(tfConfig, "  shared:", `  secondary:
    kind: ltm/pool
    role: edge
    name: /P/backend-v2
    spec:
      load-balancing-mode: ratio-member
  shared:`, 1)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(ctx context.Context, _ configuration) (*client, error) {
					opened, err := openFixtureClient(ctx, directory, exchange, false)
					if err == nil {
						t.Cleanup(func() { opened.adaptor.Close() })
					}
					return opened, err
				},
			}),
		},
		Steps: []tf.TestStep{
			{Config: tfConfig, Check: tf.ComposeAggregateTestCheckFunc(
				tf.TestCheckResourceAttr("bigipcontrol_workload.checkout", "in_sync", "true"),
				tf.TestCheckResourceAttrSet("bigipcontrol_workload.checkout", "run_id"),
			)},
			{Config: tfConfig, PlanOnly: true},
			{Config: update, PreConfig: func() { dropNext.Store(true) }, ExpectError: regexp.MustCompile("Durable run run-")},
			{Config: update, Check: tf.TestCheckResourceAttr("bigipcontrol_workload.checkout", "in_sync", "true")},
			{Config: update, PlanOnly: true},
		},
	})
	device, err := fixtureClient(t, directory, exchange, false).adaptor.Device("edge")
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	for _, name := range []string{"backend-blue", "backend-green", "backend-v2"} {
		key, err := device.Key("ltm/pool", "/P/"+name)
		if err != nil {
			t.Fatal(err)
		}
		view, err := device.Load(context.Background(), native.LoadOptions{Keys: []native.Key{key}})
		if err != nil {
			t.Fatal(err)
		}
		defer view.Close()
		pool, ok := view.Get(key)
		if !ok || pool.Presence() != native.Present {
			t.Fatalf("pool %s is missing", name)
		}
	}
	if lab.Commits() != 2 {
		t.Fatalf("Terraform committed %d times", lab.Commits())
	}
}

func TestThePlanGivesTheWarningsOfThePreview(t *testing.T) {
	var shown diag.Diagnostics
	showPreview(`{"irreversible": [], "warnings": [{"code": "c", "target": "/P/shop", "reason": "read the inputs"}]}`, "workload shop", &shown)
	if shown.HasError() || shown.WarningsCount() != 1 || shown[0].Detail() != "- /P/shop: read the inputs" {
		t.Fatalf("the warning of the library is missing: %v", shown)
	}
}
