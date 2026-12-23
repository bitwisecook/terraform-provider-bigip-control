// SPDX-License-Identifier: MIT

package provider

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Each command of Terraform starts the provider, and each start logs in.
func TestNoLoginTokenStaysOnTheDevice(t *testing.T) {
	var lock sync.Mutex
	logins, open := 0, map[string]bool{}
	device := func(out http.ResponseWriter, request *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		const tokens = "/mgmt/shared/authz/tokens/"
		switch path := request.URL.Path; {
		case path == "/mgmt/shared/authn/login":
			logins++
			token := fmt.Sprintf("FIXTURETOKEN%d", logins)
			open[token] = true
			fmt.Fprintf(out, `{"token":{"token":%q,"name":%q,"timeout":1200,"kind":"shared:authz:tokens:authtokenitemstate"}}`, token, token)
		case request.Method == http.MethodDelete && strings.HasPrefix(path, tokens):
			delete(open, strings.TrimPrefix(path, tokens))
			fmt.Fprint(out, `{}`)
		case strings.HasPrefix(path, "/mgmt/tm/ltm/node/"):
			fmt.Fprint(out, `{"kind":"tm:ltm:node:nodestate","name":"web1","fullPath":"/P/web1","address":"192.0.2.10"}`)
		default:
			out.WriteHeader(http.StatusNotFound)
			fmt.Fprint(out, `{"code":404,"message":"not found"}`)
		}
	}
	line := newCommandLine(t, device, map[string]string{"BIGIP_PASSWORD": "canary-login-password"}, `
data "bigipcontrol_ltm_node" "web" { name = "/P/web1" }
output "address" { value = data.bigipcontrol_ltm_node.web.address }
`)
	line.run(true, "apply", "-auto-approve", "-no-color")
	line.run(true, "plan", "-no-color")
	lock.Lock()
	defer lock.Unlock()
	if logins == 0 {
		t.Fatal("the provider did not log in, so this test shows nothing")
	}
	if len(open) != 0 {
		t.Errorf("%d of %d tokens stay on the device", len(open), logins)
	}
}
