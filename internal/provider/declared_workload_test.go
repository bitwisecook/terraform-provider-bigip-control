// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformDeploysAndRetiresDeclarativeAPIWorkload(t *testing.T) {
	const collection = "/mgmt/shared/declarative/app-service"
	const item = collection + "/~P~shop"
	var mu sync.Mutex
	var current map[string]any
	var methods []string
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == "GET" && req.Target == "/mgmt/tm/cm/device":
			return &transport.Response{Status: 200, Body: []byte(`{"items":[{"selfDevice":true,"machineId":"fixture"}]}`)}, nil
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/folder/~P":
			return &transport.Response{Status: 200, Body: []byte(`{"fullPath":"/P"}`)}, nil
		case req.Method == "GET" && req.Target == collection:
			body := []byte(`[]`)
			if current != nil {
				body = []byte(`[{"name":"shop","partition":"P"}]`)
			}
			return &transport.Response{Status: 200, Body: body}, nil
		case req.Method == "DELETE" && req.Target == item:
			current = nil
			methods = append(methods, req.Method)
			return &transport.Response{Status: 204}, nil
		case req.Method == "GET" && req.Target == item:
			if current == nil {
				return &transport.Response{Status: 404, Body: []byte(`{"code":404}`)}, nil
			}
			body, err := json.Marshal(current)
			return &transport.Response{Status: 200, Body: body}, err
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/version":
			return &transport.Response{Status: 200, Body: []byte(`{"entries":{"version":{"nestedStats":{"entries":{
				"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
			}}}}}`)}, nil
		case req.Method == "POST" && req.Target == collection, req.Method == "PUT" && req.Target == item:
			if err := json.Unmarshal(req.Body, &current); err != nil {
				return nil, err
			}
			current["name"] = "/P/shop"
			resource := current["resources"].([]any)[0].(map[string]any)
			resource["properties"].(map[string]any)["fullPath"] = "/P/shop/web"
			methods = append(methods, req.Method)
			return &transport.Response{Status: 200, Body: []byte(`{}`)}, nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.Target)
		}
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
resource "bigipcontrol_workload" "shop" {
  name = "shop"
  engine = "declared"
  owner = "payments"
  document = jsonencode({
    name = "shop", partition = "P",
    resources = [{kind = "tm:ltm:pool", properties = {name = "web", description = "initial"}}]
  })
}
`, directory)
	update := strings.Replace(config, "initial", "updated", 1)
	retire := strings.SplitN(config, "  document = jsonencode", 2)[0] + "  retire_application = \"/P/shop\"\n  accept_irreversible = true\n}\n"
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config, Check: tf.TestCheckResourceAttr("bigipcontrol_workload.shop", "in_sync", "true")},
			{Config: update, Check: tf.TestCheckResourceAttr("bigipcontrol_workload.shop", "in_sync", "true")},
			{Config: update, PlanOnly: true},
			{Config: retire, Check: tf.TestCheckResourceAttr("bigipcontrol_workload.shop", "in_sync", "true")},
			{Config: retire, PlanOnly: true},
		},
	})
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(methods, ",") != "POST,PUT,DELETE" {
		t.Fatalf("writes = %v", methods)
	}
}
