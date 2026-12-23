// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func poolResource(opened *client) *objectResource {
	for _, spec := range catalogue.Resources {
		if spec.Kind == "ltm/pool" {
			return &objectResource{spec: spec, client: opened}
		}
	}
	panic("generated pool schema is missing")
}

func TestImportAdoptsTheObservedObjectWithoutChangingIt(t *testing.T) {
	ctx := context.Background()
	lab, err := native.NewFixturePool("/P/shared", []native.FixtureMember{{Name: "/P/web1:80", Ratio: 2}})
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	opened := fixtureClient(t, t.TempDir(), lab, false)
	r := poolResource(opened)
	response := resource.ImportStateResponse{State: tfsdk.State{Schema: r.schema()}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "/P/shared"}, &response)
	if response.Diagnostics.HasError() {
		t.Fatal(response.Diagnostics)
	}
	for name, expect := range map[string]string{"name": "/P/shared", "id": "edge:/P/shared", "load_balancing_mode": "round-robin"} {
		var actual string
		if ds := response.State.GetAttribute(ctx, path.Root(name), &actual); ds.HasError() || actual != expect {
			t.Fatalf("%s: %q, diagnostics %v", name, actual, ds)
		}
	}
	device, err := opened.adaptor.Device("edge")
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	claims, err := device.Claims([]native.Key{{Kind: "ltm/pool", Name: "/P/shared"}})
	if err != nil || len(claims) != 1 || claims[0] == nil || claims[0].Owner != r.owner("/P/shared") || lab.Writes() != 0 {
		t.Fatalf("claim = %+v, writes = %d, error = %v", claims, lab.Writes(), err)
	}
}

func TestTerraformAppliesGeneratedPoolResource(t *testing.T) {
	lab, err := native.NewFixturePool("/P/shared", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	directory := t.TempDir()
	opened := fixtureClient(t, directory, lab, false)
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
resource "bigipcontrol_ltm_pool" "web" {
  name = "/P/backend"
  accept_irreversible = true
  load_balancing_mode = "ratio-member"
}
`, directory)
	update := strings.Replace(config, "ratio-member", "least-connections-member", 1)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config, Check: tf.TestCheckResourceAttr("bigipcontrol_ltm_pool.web", "id", "edge:/P/backend")},
			{Config: update, Check: tf.TestCheckResourceAttr("bigipcontrol_ltm_pool.web", "load_balancing_mode", "least-connections-member")},
			{Config: update, PlanOnly: true},
		},
	})
	device, err := opened.adaptor.Device("edge")
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	claims, err := device.Claims([]native.Key{{Kind: "ltm/pool", Name: "/P/backend"}})
	if err != nil || len(claims) != 1 || claims[0] != nil || lab.Commits() != 3 {
		t.Fatalf("destroy must delete the pool and release its claim: commits %d, claims %+v, error %v",
			lab.Commits(), claims, err)
	}
}

func TestAnExternalDataGroupIsNotReplacedUnderItsName(t *testing.T) {
	if err := refuseReplacement("ltm/data-group/external", "/P/hosts", "/P/hosts"); err == nil || !strings.Contains(err.Error(), "another name") {
		t.Fatalf("an iRule can still use the group: %v", err)
	}
	for _, allowed := range [][3]string{{"ltm/data-group/external", "/P/hosts", "/P/hosts_v2"}, {"ltm/pool", "/P/web", "/P/web"}} {
		if err := refuseReplacement(allowed[0], allowed[1], allowed[2]); err != nil {
			t.Fatal(err)
		}
	}
}

// The catalogue calls the field `default-pool`; `pool` is its name on the device.
func TestTheDefaultPoolChangesWithAndWithoutAnEarlierOne(t *testing.T) {
	for _, earlier := range []string{`,"pool":"/P/web"`, ""} {
		exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
			if path, _, _ := strings.Cut(req.Target, "?"); req.Method == "GET" && path == "/mgmt/tm/ltm/virtual/~P~vs" {
				return &transport.Response{Status: 200, Body: []byte(`{"destination":"/P/10.0.0.10:443","fullPath":"/P/vs","generation":10,"ipProtocol":"tcp","name":"vs"` + earlier + `}`)}, nil
			}
			return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"absent"}`)}, nil
		})
		r := &objectResource{client: fixtureClient(t, t.TempDir(), exchange, false)}
		for _, spec := range catalogue.Resources {
			if spec.Kind == "ltm/virtual" {
				r.spec = spec
			}
		}
		imported := resource.ImportStateResponse{State: tfsdk.State{Schema: r.schema()}}
		r.ImportState(context.Background(), resource.ImportStateRequest{ID: "/P/vs"}, &imported)
		if imported.Diagnostics.HasError() {
			t.Fatal(imported.Diagnostics)
		}
		edits := objectConfig{fields: map[string]native.Value{r.spec.Fields["default_pool"].ID: native.Text("/P/other")}, managed: []string{"default-pool"}}
		proposed, changed, err := r.draft(context.Background(), input{Name: "/P/vs", Engine: "object"}, false, false, edits)
		if err != nil || !changed || !strings.Contains(proposed.Preview, "/P/other") {
			t.Fatalf("earlier pool %q: changed = %v, error = %v", earlier, changed, err)
		}
	}
}

// The device gives a destination in /Common or in the folder of the object
// without its folder. Each plan then showed a change.
func TestARefreshKeepsTheSpellingOfAnEqualValue(t *testing.T) {
	ctx := context.Background()
	for device, want := range map[string]string{
		"/P/10.0.0.10:443": "/P/10.0.0.10:443",
		"10.0.0.10:443":    "/P/10.0.0.10:443",
		"/P/10.0.0.10:80":  "10.0.0.10:80",
	} {
		exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
			if path, _, _ := strings.Cut(req.Target, "?"); req.Method == "GET" && path == "/mgmt/tm/ltm/virtual/~P~vs" {
				return &transport.Response{Status: 200, Body: []byte(`{"destination":"` + device + `","description":"theirs","fullPath":"/P/vs","generation":10,"ipProtocol":"tcp","name":"vs","partition":"P"}`)}, nil
			}
			return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"absent"}`)}, nil
		})
		r := &objectResource{client: fixtureClient(t, t.TempDir(), exchange, false)}
		for _, spec := range catalogue.Resources {
			if spec.Kind == "ltm/virtual" {
				r.spec = spec
			}
		}
		imported := resource.ImportStateResponse{State: tfsdk.State{Schema: r.schema()}}
		r.ImportState(ctx, resource.ImportStateRequest{ID: "/P/vs"}, &imported)
		state := imported.State
		for name, value := range map[string]string{"destination": "/P/10.0.0.10:443", "description": "ours"} {
			imported.Diagnostics.Append(state.SetAttribute(ctx, path.Root(name), types.StringValue(value))...)
		}
		read := resource.ReadResponse{State: state}
		r.Read(ctx, resource.ReadRequest{State: state}, &read)
		imported.Diagnostics.Append(read.Diagnostics...)
		var destination, description types.String
		imported.Diagnostics.Append(read.State.GetAttribute(ctx, path.Root("destination"), &destination)...)
		imported.Diagnostics.Append(read.State.GetAttribute(ctx, path.Root("description"), &description)...)
		if imported.Diagnostics.HasError() {
			t.Fatal(imported.Diagnostics)
		}
		if got := destination.ValueString(); got != want {
			t.Errorf("device %s: the state has %s, want %s", device, got, want)
		}
		if got := description.ValueString(); got != "theirs" {
			t.Errorf("the state hides a change of the description: %s", got)
		}
	}
}
