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

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/secret"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformIAppsLXLifecyclePreviewsAndRefusesUnqualifiedWrites(t *testing.T) {
	const id = "9ec8ded9-3d05-4822-92df-ae6b104a1854"
	const block = "/mgmt/shared/iapp/blocks/" + id
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		switch {
		case req.Method == "GET" && req.Target == block:
			return &transport.Response{Status: 200, Body: []byte(`{"id":"` + id + `","name":"shop","state":"UNBOUND","generation":9,
				"inputProperties":[{"id":"password","value":"fixture-protected-input"}]}`)}, nil
		case req.Method == "GET" && req.Target == "/mgmt/shared/iapp/blocks":
			return &transport.Response{Status: 200, Body: []byte(`{"totalItems":0,"items":[]}`)}, nil

		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/version":
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"version":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
			}}}}}`)}, nil
		default:
			t.Errorf("unexpected LX request %s %s", req.Method, req.Target)
			return nil, fmt.Errorf("unexpected LX fixture request")
		}
	})
	journal := t.TempDir()
	connection, err := native.Exchange(exchange, true)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	adaptor, err := native.Open(context.Background(), native.Drivers{"edge": {native.RestDriver{Connection: connection}}}, native.Providers{
		Journal: journal,
		Secrets: secret.SecretResolverFunc(func(context.Context, secret.SecretLookup) ([]byte, error) {
			t.Error("unqualified creation resolved inputs")
			return nil, fmt.Errorf("unexpected input resolution")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adaptor.Close()
	opened := &client{adaptor: adaptor, authority: "edge", endpoint: "fixture", journal: journal, audit: "always"}
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
resource "bigipcontrol_workload" "shop" {
  name = "shop-lx"
  engine = "iapps_lx"
  owner = "payments"
  accept_irreversible = true
  iapps_lx = {
    block_id = %q
    action = "activate"
  }
}
`, journal, id)
	creation := strings.Replace(config, fmt.Sprintf(`block_id = %q
    action = "activate"`, id), `action = "create"
    creation = {
      name = "new-workload"
      template = "91f50c46-cbc2-45cc-a086-e9ef9383eb3e"
      generation = 9
      parameters_env = "SHOP_INPUTS"
      parameters_version = "v1"
    }`, 1)

	update := strings.Replace(config, `action = "activate"`, `action = "update_inputs"
    input_update = {
      parameters_env = "SHOP_INPUTS"
      parameters_version = "v2"
    }`, 1)
	if syntheticRecords {
		host := &layer{kind: "workload", client: opened}
		for _, action := range []string{"activate", "delete", "deactivate"} {
			in := input{Name: "shop-lx", Engine: "iapps_lx", Owner: "payments", LX: &lxInput{BlockID: id, Action: action}}
			review, changed, err := host.plan(context.Background(), in)
			if err != nil || changed != (action != "deactivate") {
				t.Fatalf("action %s: changed %v, error %v", action, changed, err)
			}
			if changed && (!strings.Contains(review.Preview, block) ||
				strings.Contains(review.Preview+string(review.Stored), "fixture-protected-input")) {
				t.Fatalf("action %s: unexpected preview %s", action, review.Preview)
			}
		}

		fresh := input{Name: "shop-lx", Engine: "iapps_lx", Owner: "payments", LX: &lxInput{Action: "create", Creation: &iappInput{
			Name: "new-workload", Template: "91f50c46-cbc2-45cc-a086-e9ef9383eb3e", Generation: 9,
			Environment: "SHOP_INPUTS", Version: "v1",
		}}}
		review, changed, err := host.plan(context.Background(), fresh)
		if err != nil || !changed || !strings.Contains(string(review.Stored), "SHOP_INPUTS") ||
			!strings.Contains(review.Preview, "new-workload") {
			t.Fatalf("unexpected LX creation preview %+v, change %v, error %v", review, changed, err)
		}
		otherOwner := fresh
		otherOwner.Owner = "inventory"
		if review.Request == host.immutableRequest(otherOwner) {
			t.Fatal("LX creation requests for different owners must be distinct")
		}

		inputUpdate := input{Name: "shop-lx", Engine: "iapps_lx", Owner: "payments", LX: &lxInput{
			BlockID: id, Action: "update_inputs", Update: &lxUpdateInput{Environment: "SHOP_INPUTS", Version: "v2"},
		}}
		review, changed, err = host.plan(context.Background(), inputUpdate)
		if err != nil || !changed || !strings.Contains(string(review.Stored), "SHOP_INPUTS") ||
			!strings.Contains(review.Preview, block) || strings.Contains(review.Preview, "fixture-protected-input") {
			t.Fatalf("unexpected LX input update preview %+v, change %v, error %v", review, changed, err)
		}
		original := review.Request
		inputUpdate.LX.BlockID = strings.ToUpper(id)
		if original != host.immutableRequest(inputUpdate) {
			t.Fatal("equivalent UUID spellings must use the same update request")
		}
		inputUpdate.LX.Update.Version = "v3"
		if original == host.immutableRequest(inputUpdate) {
			t.Fatal("new inputs version must have a distinct update request")
		}
		return
	}

	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config, ExpectError: regexp.MustCompile("no capability record")},
			{Config: creation, ExpectError: regexp.MustCompile("no capability record")},
			{Config: update, ExpectError: regexp.MustCompile("no capability record")},
		},
	})
}

// Build the native library with BIGIP_PRIVATE_CATALOGUE set to the absolute
// path of testdata/private-capability, then run with
// BIGIP_FIXTURE_CAPABILITY=1. The pack uses a synthetic device version.
func TestIAppsLXActivationAppliesAndReopensWithoutReplay(t *testing.T) {
	if !syntheticRecords {
		t.Skip("requires a native library built with the synthetic activation capability")
	}
	const id = "9ec8ded9-3d05-4822-92df-ae6b104a1854"
	const block = "/mgmt/shared/iapp/blocks/" + id
	ctx := context.Background()
	for _, lost := range []bool{false, true} {
		name := "acknowledged"
		if lost {
			name = "lost_reply"
		}
		t.Run(name, func(t *testing.T) {
			var writes atomic.Int32
			exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
				switch {
				case req.Method == "GET" && req.Target == "/mgmt/tm/sys/version":
					return &transport.Response{Status: 200, Body: []byte(`{"entries":{"version":{"nestedStats":{"entries":{
						"Version":{"description":"99.99.99"},"Build":{"description":"999.0.0"}
					}}}}}`)}, nil
				case req.Method == "GET" && req.Target == block:
					body := `{"id":"` + id + `","name":"shop","state":"UNBOUND","generation":9}`
					if writes.Load() != 0 {
						body = `{"id":"` + id + `","name":"shop","state":"BOUND","generation":10}`
					}
					return &transport.Response{Status: 200, Body: []byte(body)}, nil
				case req.Method == "PATCH" && req.Target == block:
					var requested struct{ State string }
					if err := json.Unmarshal(req.Body, &requested); err != nil || requested.State != "BINDING" {
						t.Errorf("fixture activation PATCH %q: %v", req.Body, err)
					}
					writes.Add(1)
					if lost {
						return nil, fmt.Errorf("fixture disconnected after activation")
					}
					return &transport.Response{Status: 200, Body: []byte(`{"id":"` + id + `","name":"shop","state":"BINDING","generation":10}`)}, nil
				default:
					t.Errorf("unexpected LX request %s %s", req.Method, req.Target)
					return nil, fmt.Errorf("unexpected LX fixture request")
				}
			})
			journal := t.TempDir()
			in := input{Name: "shop-lx", Engine: "iapps_lx", Owner: "payments", Irreversible: true, LX: &lxInput{BlockID: id, Action: "activate"}}
			before := &layer{kind: "workload", client: fixtureClient(t, journal, exchange, false)}
			reviewed, changed, err := before.plan(ctx, in)
			if err != nil || !changed || writes.Load() != 0 {
				t.Fatalf("plan: changed %v, error %v, writes %d", changed, err, writes.Load())
			}
			packet, err := json.Marshal(reviewed)
			if err != nil {
				t.Fatal(err)
			}
			runID, err := before.apply(ctx, in, packet)
			if (err != nil) != lost || runID == "" || writes.Load() != 1 {
				t.Fatalf("apply: run %q, error %v, writes %d", runID, err, writes.Load())
			}
			before.client.adaptor.Close()
			after := &layer{kind: "workload", client: fixtureClient(t, journal, exchange, false)}
			reopenedID, err := after.apply(ctx, in, packet)
			if (err != nil) != lost || reopenedID != runID || writes.Load() != 1 {
				t.Fatalf("reopened apply: run %q, error %v, writes %d", reopenedID, err, writes.Load())
			}
			run, err := after.client.adaptor.Run(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			defer run.Close()
			status, err := run.Status(ctx)
			expected := "committed"
			if lost {
				expected = "in-doubt"
			}
			if err != nil || status.State != expected {
				t.Fatalf("reopened run state: %q, error %v", status.State, err)
			}
		})
	}
}
