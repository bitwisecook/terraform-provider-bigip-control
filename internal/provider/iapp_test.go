// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/secret"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformPreviewsClassicIAppLifecycle(t *testing.T) {
	ctx := context.Background()
	var reads, resolves atomic.Int32
	var exists atomic.Bool
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		reads.Add(1)
		switch {
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/application/service/~P~shop.app~shop":
			if exists.Load() {
				return &transport.Response{Status: 200, Body: []byte(`{"fullPath":"/P/shop.app/shop","generation":7,"template":"/P/web","strictUpdates":"enabled","variables":[{"value":"private-iapp-fixture"}]}`)}, nil
			}
			return &transport.Response{Status: 404, Body: []byte(`{"code":404}`)}, nil
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/folder/~P":
			return &transport.Response{Status: 200, Body: []byte(`{"fullPath":"/P"}`)}, nil
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/version":
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"version":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
			}}}}}`)}, nil
		default:
			t.Errorf("unexpected iApp request: %s %s", req.Method, req.Target)
			return nil, fmt.Errorf("unexpected fixture request")
		}
	})
	connection, err := native.Exchange(exchange, true)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	journal := t.TempDir()
	adaptor, err := native.Open(ctx, native.Drivers{"edge": {native.RestDriver{Connection: connection}}}, native.Providers{
		Journal: journal,
		Secrets: secret.SecretResolverFunc(func(context.Context, secret.SecretLookup) ([]byte, error) {
			resolves.Add(1)
			return []byte(`{"variables":[{"name":"secret","value":"private-iapp-fixture"}]}`), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adaptor.Close()
	opened := &client{adaptor: adaptor, authority: "edge", endpoint: "fixture", journal: journal, audit: "always"}
	if syntheticRecords {
		r := &layer{kind: "workload", client: opened}
		in := input{Name: "shop", Engine: "iapp", Owner: "payments", Irreversible: true, IApp: &iappInput{
			Name: "/P/shop", Template: "/P/web", Generation: 5, Environment: "SHOP_CONFIG", Version: "r1",
		}}
		proposal, changed, err := r.plan(ctx, in)
		if err != nil || !changed || !strings.Contains(proposal.Preview, "/P/shop.app") ||
			!strings.Contains(string(proposal.Stored), "SHOP_CONFIG") ||
			strings.Contains(string(proposal.Stored), "private-iapp-fixture") {
			t.Fatalf("classic iApp preview = %+v, changed = %v, error = %v", proposal, changed, err)
		}

		retirement := input{Name: "shop", Engine: "iapp", Owner: "payments", Irreversible: true,
			IAppAction: "retire", IApp: &iappInput{Name: "/P/shop"}}
		if _, changed, err := r.plan(ctx, retirement); err != nil || changed {
			t.Fatalf("already retired: changed %v, error %v", changed, err)
		}
		exists.Store(true)
		update := in
		update.IAppAction = "reconfigure"
		updatePreview, changed, err := r.plan(ctx, update)
		if err != nil || !changed || !strings.Contains(string(updatePreview.Stored), "PATCH") ||
			strings.Contains(string(updatePreview.Stored), "private-iapp-fixture") {
			t.Fatalf("reconfiguration preview = %+v, changed = %v, error = %v", updatePreview, changed, err)
		}
		if updatePreview.Request == proposal.Request {
			t.Fatal("creation and reconfiguration must have distinct requests")
		}
		retirePreview, changed, err := r.plan(ctx, retirement)
		if err != nil || !changed || !strings.Contains(retirePreview.Preview, "/P/shop.app") ||
			!strings.Contains(string(retirePreview.Stored), "DELETE") ||
			strings.Contains(string(retirePreview.Stored), "private-iapp-fixture") {
			t.Fatalf("retirement preview = %+v, changed = %v, error = %v", retirePreview, changed, err)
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
resource "bigipcontrol_workload" "shop" {
  name = "shop"
  engine = "iapp"
  owner = "payments"
  accept_irreversible = true
  iapp = {
    name = "/P/shop"
    template = "/P/web"
    generation = 5
    parameters_env = "SHOP_CONFIG"
    parameters_version = "r1"
  }
}
`, journal)
	retireConfig := strings.Replace(config, `    template = "/P/web"
    generation = 5
    parameters_env = "SHOP_CONFIG"
    parameters_version = "r1"`, `    action = "retire"`, 1)
	updateConfig := strings.Replace(config, `  iapp = {`, "  iapp = {\n    action = \"reconfigure\"", 1)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config, PreConfig: func() { exists.Store(false) }, ExpectError: regexp.MustCompile("no capability record")},
			{Config: updateConfig, PreConfig: func() { exists.Store(true) }, ExpectError: regexp.MustCompile("no capability record")},
			{Config: retireConfig, PreConfig: func() { exists.Store(true) }, ExpectError: regexp.MustCompile("no capability record")},
		},
	})
	if resolves.Load() != 0 || reads.Load() == 0 {
		t.Fatalf("expected device reads without resolving inputs: reads %d, resolves %d", reads.Load(), resolves.Load())
	}
}
