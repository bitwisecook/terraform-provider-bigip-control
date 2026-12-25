// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// wafWithCopy is a device whose LTM policy names the copy of a WAF policy. The
// copy has another description and one more URL than the original.
func wafWithCopy(t *testing.T) transport.Exchange {
	const original, copied = "aaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbb"
	policy := func(id, name, description string) string {
		return fmt.Sprintf(`{"kind":"tm:asm:policies:policystate","selfLink":"https://localhost/mgmt/tm/asm/policies/%s","id":%[1]q,
			"name":%q,"fullPath":%q,"partition":"P","description":%q,"enforcementMode":"blocking","active":true,"isModified":false}`,
			id, name, "/P/"+name, description)
	}
	one := policy(original, "wp", "before")
	two := policy(copied, "wp_g0123456789ab", "after")
	url := func(id, name string) string {
		return fmt.Sprintf(`{"id":%q,"name":%q,"protocol":"https","type":"explicit","method":"*","description":""}`, id, name)
	}
	replies := map[string]string{
		"/mgmt/tm/sys/version": `{"entries":{"local":{"nestedStats":{"entries":{
			"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}}}}}}`,
		"/mgmt/tm/asm/policies":                       `{"items":[` + one + "," + two + `]}`,
		"/mgmt/tm/asm/policies/" + original:           one,
		"/mgmt/tm/asm/policies/" + copied:             two,
		"/mgmt/tm/asm/policies/" + original + "/urls": `{"items":[` + url("u1", "/one") + `]}`,
		"/mgmt/tm/asm/policies/" + copied + "/urls":   `{"items":[` + url("u1", "/one") + "," + url("u2", "/two") + `]}`,
	}
	rule := `{"kind":"tm:ltm:policy:policystate","name":"site","partition":"P","fullPath":"/P/site","generation":4,
		"controls":["asm"],"requires":["http"],"status":"published","strategy":"/Common/first-match",
		"rulesReference":{"isSubcollection":true,"items":[{"name":"all","fullPath":"all","generation":4,"ordinal":0,
		"actionsReference":{"isSubcollection":true,"items":[{"name":"0","fullPath":"0","generation":4,"asm":true,"enable":true,
		"request":true,"policy":"/P/wp_g0123456789ab"}]},"conditionsReference":{"isSubcollection":true}}]}}`
	replies["/mgmt/tm/ltm/policy"] = `{"items":[` + rule + `]}`
	replies["/mgmt/tm/ltm/policy/~P~site"] = rule
	return transport.ExchangeFunc(func(_ context.Context, request *transport.Request) (*transport.Response, error) {
		path, query, _ := strings.Cut(request.Target, "?")
		if request.Method != "GET" {
			return nil, fmt.Errorf("the plan sent %s %s", request.Method, path)
		}
		// The library looks for one policy by its full path.
		for name, reply := range map[string]string{"%2FP%2Fwp%27": one, "%2FP%2Fwp_g0123456789ab%27": two} {
			if path == "/mgmt/tm/asm/policies" && strings.Contains(query, name) {
				return &transport.Response{Status: 200, Body: []byte(`{"items":[` + reply + `]}`)}, nil
			}
		}
		if reply := replies[path]; reply != "" {
			return &transport.Response{Status: 200, Body: []byte(reply)}, nil
		}
		if strings.HasPrefix(path, "/mgmt/tm/asm/") {
			return &transport.Response{Status: 200, Body: []byte(`{"items":[]}`)}, nil
		}
		return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"not found"}`)}, nil
	})
}

func TestAWAFPolicyIsComparedWithItsCopy(t *testing.T) {
	device := wafWithCopy(t)
	// A setting that is not the default of the schema must not change the plan of an entry.
	opened := fixtureClient(t, t.TempDir(), transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		reply, err := device.Send(ctx, request)
		if err == nil {
			reply.Body = []byte(strings.ReplaceAll(string(reply.Body), `"isModified":false`,
				`"caseInsensitive":true,"protocolIndependent":true,"isModified":false`))
		}
		return reply, err
	}), false)
	const address = "bigipcontrol_asm_policy.site"
	provider := `
provider "bigipcontrol" {
  endpoint  = "fixture"
  authority = "edge"
  username  = "test"
  journal   = "unused"
}
`
	config := func(body string) string {
		return provider + "resource \"bigipcontrol_asm_policy\" \"site\" {\n name = \"/P/wp\"\n accept_irreversible = true\n" + body + "\n}\n"
	}
	const url = "urls {\n name = \"https:/two\"\n protocol = \"https\"\n name_value = \"/two\"\n }"
	const both = "description = \"after\"\n " + url
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: config(both), ResourceName: address, ImportState: true, ImportStateId: "/P/wp", ImportStatePersist: true},
			{Config: config(both)},
			{Config: config(both), PlanOnly: true},
			{Config: config("description = \"after\"\n urls {\n name = \"/two\"\n }"), ExpectError: regexp.MustCompile("needs the protocol")},
			{Config: config(`description = "after"`), ExpectError: regexp.MustCompile("wp_g0123456789ab has")},
			{Config: config("description = \"third\"\n " + url), ExpectError: regexp.MustCompile(`bigip\.copy\.superseded`)},
			{Config: config(both), Destroy: true, ExpectError: regexp.MustCompile("a copy of asm/policy")},
			{Config: provider + "removed {\n from = " + address + "\n lifecycle {\n destroy = false\n }\n}\n"},
		},
	})
}

// BIG-IP gives the word disabled in place of a number for these fields of a
// policy from the normal template. The import must not stop there.
func TestAWordInPlaceOfANumberDoesNotStopAnImport(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaaaa"
	device := wafWithCopy(t)
	exchange := transport.ExchangeFunc(func(ctx context.Context, request *transport.Request) (*transport.Response, error) {
		path, _, _ := strings.Cut(request.Target, "?")
		reply := map[string]string{
			"/mgmt/tm/asm/policies/" + id + "/login-enforcement": `{"expirationTimePeriod":"disabled"}`,
			"/mgmt/tm/asm/policies/" + id + "/csrf-protection":   `{"enabled":true,"expirationTimeInSeconds":"disabled","sslOnly":false}`,
			"/mgmt/tm/ltm/policy":                                `{"items":[]}`,
		}[path]
		if reply != "" {
			return &transport.Response{Status: 200, Body: []byte(reply)}, nil
		}
		return device.Send(ctx, request)
	})
	opened := fixtureClient(t, t.TempDir(), exchange, false)
	const address = "bigipcontrol_asm_policy.site"
	config := `
provider "bigipcontrol" {
  endpoint  = "fixture"
  authority = "edge"
  username  = "test"
  journal   = "unused"
}
`
	policy := config + "resource \"bigipcontrol_asm_policy\" \"site\" {\n name = \"/P/wp\"\n description = \"before\"\n accept_irreversible = true\n"
	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{
				open: func(context.Context, configuration) (*client, error) { return opened, nil },
			}),
		},
		Steps: []tf.TestStep{
			{Config: policy + "}\n", ResourceName: address, ImportState: true, ImportStateId: "/P/wp", ImportStatePersist: true},
			{Config: policy + "}\n"},
			{Config: policy + "}\n", PlanOnly: true},
			{Config: policy + "login_enforcement_expiration_time = 600\n}\n", PlanOnly: true, ExpectNonEmptyPlan: true},
			{Config: config + "removed {\n from = " + address + "\n lifecycle {\n destroy = false\n }\n}\n"},
		},
	})
}

func TestATextTypeTakesANumberOrAWord(t *testing.T) {
	for text, want := range map[string]native.Value{"600": native.Integer(600), "disabled": native.Text("disabled")} {
		got, err := toNative(types.StringValue(text), "integer")
		if err != nil || got.Kind() != want.Kind() {
			t.Errorf("%s gives the kind %v, want %v (%v)", text, got.Kind(), want.Kind(), err)
		}
	}
	if got, err := toNative(types.StringValue("600"), "text"); err != nil || got.Kind() != native.TextValue {
		t.Errorf("a text field gives the kind %v (%v)", got.Kind(), err)
	}
}
