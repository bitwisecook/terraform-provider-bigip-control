// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A device whose certificate comes from a private authority gets a request only
// when ca_file names that authority.
func TestOnlyTheConfiguredAuthorityIsTrusted(t *testing.T) {
	var requests atomic.Int32
	device := func(out http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		out.WriteHeader(404)
		fmt.Fprint(out, `{"code":404,"message":"01020036:3: The requested object was not found."}`)
	}
	line := newCommandLine(t, device, map[string]string{"BIGIP_PASSWORD": "canary-management-4Wp"}, `
data "bigipcontrol_ltm_pool" "web" {
  name = "/Common/web"
}`)
	line.run(false, "plan")
	if requests.Load() == 0 {
		t.Fatal("the device whose authority is in ca_file got no request")
	}

	requests.Store(0)
	other, _ := privateAuthority(t)
	line.write("ca.pem", other)
	if output := line.run(false, "plan"); !strings.Contains(output, "bigip.transport.certificate") {
		t.Fatalf("want a certificate failure, got\n%s", withoutTrace([]byte(output)))
	}
	line.write("ca.pem", "no certificate")
	if output := line.run(false, "plan"); !strings.Contains(output, "bigip.connection.ca") {
		t.Fatalf("want a refusal of the file, got\n%s", withoutTrace([]byte(output)))
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("a device without trust got %d requests", got)
	}
}

func TestAPeerCanHaveItsOwnAuthority(t *testing.T) {
	peer := map[string]attr.Type{"endpoint": types.StringType, "username": types.StringType,
		"password_env": types.StringType, "ca_file": types.StringType}
	settings := func(own types.String) configuration {
		return configuration{
			Endpoint: types.StringValue("a:443"), Authority: types.StringValue("a"), Username: types.StringValue("u"),
			CAFile: types.StringValue(filepath.Join("trust", "lab.pem")),
			Peers: types.MapValueMust(types.ObjectType{AttrTypes: peer}, map[string]attr.Value{
				"b": types.ObjectValueMust(peer, map[string]attr.Value{"endpoint": types.StringValue("b:443"),
					"username": types.StringValue("u"), "password_env": types.StringValue("B"), "ca_file": own}),
			}),
		}
	}
	for want, own := range map[string]types.String{
		filepath.Join("trust", "lab.pem"): types.StringNull(), "other.pem": types.StringValue("other.pem"), "": types.StringValue(""),
	} {
		connections, err := managementConnections(context.Background(), settings(own))
		if err != nil || connections["b"].caFile != want {
			t.Errorf("ca_file %s: %q, %v", own, connections["b"].caFile, err)
		}
	}
	if _, err := managementConnections(context.Background(), settings(types.StringUnknown())); err == nil {
		t.Error("an unknown ca_file of a peer was accepted")
	}
}
