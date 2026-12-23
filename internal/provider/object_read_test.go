// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestGeneratedDataSourceSchemas(t *testing.T) {
	ctx := context.Background()
	for _, spec := range catalogue.Resources {
		t.Run(spec.Kind, func(t *testing.T) {
			var response datasource.SchemaResponse
			reader := objectReader{spec: spec}
			reader.Schema(ctx, datasource.SchemaRequest{}, &response)
			response.Diagnostics.Append(response.Schema.ValidateImplementation(ctx)...)
			if response.Diagnostics.HasError() {
				t.Fatal(response.Diagnostics)
			}
			if len(response.Schema.Attributes) != len(spec.Fields)+2 {
				t.Fatal("a generated field did not reach the data source")
			}
			for _, name := range []string{"passphrase", "proxy_ca_passphrase"} {
				if _, present := response.Schema.Attributes[name]; present {
					t.Fatalf("secret attribute %q reached the data source", name)
				}
			}
		})
	}
}

func TestTerraformReadsDataSourcesWithoutWrites(t *testing.T) {
	replies := map[string]string{
		"/mgmt/tm/ltm/node/~P~web1": `{"address":"10.0.0.1%2","fullPath":"/P/web1","generation":3,"name":"web1","ratio":1}`,
		"/mgmt/tm/ltm/pool/~P~web": `{"fullPath":"/P/web","generation":8,"loadBalancingMode":"least-connections-member",
			"membersReference":{"isSubcollection":true,"items":[{"address":"10.0.0.1","fullPath":"/P/web1:443","generation":9,
			"kind":"tm:ltm:pool:members:membersstate","name":"web1:443","partition":"P","ratio":3,"session":"monitor-enabled"}]}}`,
		"/mgmt/tm/ltm/rule/~P~r": `{"apiAnonymous":"when HTTP_REQUEST { pool /P/web }","fullPath":"/P/r","generation":2,"name":"r"}`,
		"/mgmt/tm/ltm/virtual/~P~vs": `{"description":"checkout listener","destination":"/P/10.0.0.10:443","disabled":true,
			"fullPath":"/P/vs","generation":10,"ipProtocol":"tcp","name":"vs","pool":"/P/web","rules":["/P/r"]}`,
		"/mgmt/tm/ltm/profile/client-ssl/~P~front": `{"description":"checkout TLS","fullPath":"/P/front","generation":2,"name":"front",
			"passphrase":"private-fixture-value"}`,
		"/mgmt/tm/sys/license": `{"entries":{"https://localhost/mgmt/tm/sys/license/0":{"nestedStats":{"entries":{
			"licensedVersion":{"description":"21.1.0"},"licenseEndDate":{"description":"2027/01/06"},
			"registrationKey":{"description":"fixture-registration"}
		}}}}}`,
	}
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		path, _, _ := strings.Cut(req.Target, "?")
		if req.Method != "GET" {
			t.Errorf("read-only data sources sent %s %s", req.Method, path)
			return nil, fmt.Errorf("unexpected write")
		}
		if body, ok := replies[path]; ok {
			return &transport.Response{Status: 200, Body: []byte(body)}, nil
		}
		return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"absent"}`)}, nil
	})
	directory := t.TempDir()
	opened := fixtureClient(t, directory, exchange, false)
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "test"
  journal = %q
}
data "bigipcontrol_ltm_node" "web" { name = "/P/web1" }
data "bigipcontrol_ltm_pool" "web" { name = "/P/web" }
data "bigipcontrol_ltm_rule" "checkout" { name = "/P/r" }
data "bigipcontrol_ltm_virtual" "checkout" { name = "/P/vs" }
data "bigipcontrol_ltm_profile_client_ssl" "checkout" { name = "/P/front" }
data "bigipcontrol_license_status" "running" {}
`, directory)
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{{Config: config, Check: tf.ComposeAggregateTestCheckFunc(
			tf.TestCheckResourceAttr("data.bigipcontrol_ltm_node.web", "address", "10.0.0.1%2"),
			tf.TestCheckResourceAttr("data.bigipcontrol_ltm_pool.web", "members.#", "1"),
			tf.TestCheckResourceAttr("data.bigipcontrol_ltm_pool.web", "load_balancing_mode", "least-connections-member"),
			tf.TestCheckResourceAttr("data.bigipcontrol_ltm_rule.checkout", "id", "edge:/P/r"),
			tf.TestCheckResourceAttr("data.bigipcontrol_ltm_virtual.checkout", "default_pool", "/P/web"),
			tf.TestCheckResourceAttr("data.bigipcontrol_ltm_profile_client_ssl.checkout", "id", "edge:/P/front"),
			tf.TestCheckNoResourceAttr("data.bigipcontrol_ltm_profile_client_ssl.checkout", "passphrase"),
			tf.TestCheckResourceAttr("data.bigipcontrol_license_status.running", "licensed_version", "21.1.0"),
			tf.TestCheckResourceAttr("data.bigipcontrol_license_status.running", "license_end_date", "2027/01/06"),
			tf.TestCheckNoResourceAttr("data.bigipcontrol_license_status.running", "service_check_date"),
			tf.TestCheckNoResourceAttr("data.bigipcontrol_license_status.running", "registration_key"),
		)}},
	})
}
