// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/secret"
	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestTerraformFirstContactRecoversALostReply(t *testing.T) {
	const bootstrap = "fixture-expired"
	const replacement = "fixture-replacement"
	var patches atomic.Int32
	exchange := transport.ExchangeFunc(func(_ context.Context, req *transport.Request) (*transport.Response, error) {
		password := bootstrap
		if patches.Load() != 0 {
			password = replacement
		}
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+password))
		if req.Header.Get("Authorization") != want {
			return nil, fmt.Errorf("unexpected first-contact credential")
		}
		switch {
		case req.Method == "GET" && req.Target == "/mgmt/tm/sys/version":
			if password == replacement {
				return &transport.Response{Status: 200, Body: []byte(`{"entries":{"local":{"nestedStats":{"entries":{
					"Version":{"description":"21.1.0.4"},"Build":{"description":"0.0.3"}
				}}}}}`)}, nil
			}
			return &transport.Response{Status: 401, Body: []byte(`{"code":401,"message":"Authentication failed: Password expired. Update password via /mgmt/shared/authz/users."}`)}, nil
		case req.Method == "PATCH" && req.Target == "/mgmt/shared/authz/users/admin":
			patches.Add(1)
			return nil, fmt.Errorf("fixture lost the acknowledged password change")
		default:
			return nil, fmt.Errorf("unexpected first-contact request %s %s", req.Method, req.Target)
		}
	})
	t.Setenv("FIRST_CONTACT_OLD", bootstrap)
	t.Setenv("FIRST_CONTACT_NEW", replacement)
	journal := t.TempDir()
	config := fmt.Sprintf(`
provider "bigipcontrol" {
  endpoint = "fixture"
  authority = "edge"
  username = "admin"
  journal = %q
}
resource "bigipcontrol_onboarding" "bootstrap" {
  name = "initial-password"
  engine = "first_contact"
  bootstrap_env = "FIRST_CONTACT_OLD"
  replacement_env = "FIRST_CONTACT_NEW"
  password_version = "v1"
  accept_irreversible = true
}
`, journal)

	open := func(ctx context.Context, settings configuration) (*client, error) {
		connection, err := native.Exchange(exchange, true)
		if err != nil {
			return nil, err
		}
		defer connection.Close()
		account, err := connection.WithAccount(settings.Username.ValueString())
		if err != nil {
			return nil, err
		}
		defer account.Close()
		adaptor, err := native.Open(ctx, native.Drivers{"edge": {native.RestDriver{Connection: account}}}, native.Providers{
			Journal: journal,
			Secrets: secret.SecretResolverFunc(func(_ context.Context, lookup secret.SecretLookup) ([]byte, error) {
				if lookup.Source != "terraform-env" || lookup.Version != "v1" {
					return nil, fmt.Errorf("unexpected first-contact reference")
				}
				return environmentDocument(lookup.Location)
			}),
		})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = adaptor.Close() })
		return &client{adaptor: adaptor, authority: "edge", endpoint: "fixture",
			account: settings.Username.ValueString(), journal: journal, audit: "always"}, nil
	}

	tf.UnitTest(t, tf.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"bigipcontrol": providerserver.NewProtocol6WithError(&controller{open: open}),
		},
		Steps: []tf.TestStep{
			{Config: config, ExpectError: regexp.MustCompile("Durable run run-")},
			{Config: config, Check: tf.TestCheckResourceAttrSet("bigipcontrol_onboarding.bootstrap", "run_id")},
			{Config: config, PlanOnly: true},
		},
	})
	if got := patches.Load(); got != 1 {
		t.Fatalf("password PATCH count = %d, want 1", got)
	}
}
