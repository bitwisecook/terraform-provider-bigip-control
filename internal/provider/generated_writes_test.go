// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/transport"
	catalogue "github.com/bitwisecook/terraform-provider-bigip-control/internal/schema"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// refusedCreates are the generated kinds that the SDK does not create through
// iControl REST alone, with the reason that it gives. Each other kind must
// draft a create. A new entry here is a lost write.
var refusedCreates = map[string]string{
	"apm/policy/access-policy": "bigip.cycle.owner", // Needs its access profile in the same view.
	"apm/policy/policy-item":   "bigip.cycle.owner",
	"asm/policy":               "bigip.waf.create",  // Comes from a template or a document.
	"pem/sfc/metadata-format":  "did not establish", // Only the GUI driver reads it.
	"sys/app-service":          "bigip.rest.reply",  // Belongs to bigipcontrol_workload.
	"zonerunner/options":       "the source did not establish whether",
	"zonerunner/record":        "the source did not establish whether",
	"zonerunner/view":          "the source did not establish whether",
	"zonerunner/zone":          "the source did not establish whether",
}

func TestEachGeneratedKindDraftsACreate(t *testing.T) {
	ctx := context.Background()
	absent := transport.ExchangeFunc(func(_ context.Context, request *transport.Request) (*transport.Response, error) {
		if request.Method != "GET" {
			return nil, fmt.Errorf("a preview sent %s %s", request.Method, request.Target)
		}
		if path, _, _ := strings.Cut(request.Target, "?"); !strings.Contains(path, "~") {
			words := strings.Split(strings.TrimPrefix(path, "/mgmt/"), "/")
			kind := strings.Join(words, ":") + ":" + words[len(words)-1] + "collectionstate"
			return &transport.Response{Status: 200, Body: fmt.Appendf(nil, `{"kind":%q,"items":[]}`, kind)}, nil
		}
		return &transport.Response{Status: 404, Body: []byte(`{"code":404,"message":"01020036:3: The requested object was not found."}`)}, nil
	})
	opened := fixtureClient(t, t.TempDir(), absent, false)
	for _, spec := range catalogue.Resources {
		configured := map[string]attr.Value{}
		for name, attribute := range spec.Schema().Attributes {
			if _, ok := spec.Fields[name]; !ok || !attribute.IsRequired() {
				continue
			}
			switch attribute.(type) {
			case schema.StringAttribute:
				configured[name] = types.StringValue("x")
			case schema.Int64Attribute:
				configured[name] = types.Int64Value(1)
			case schema.BoolAttribute:
				configured[name] = types.BoolValue(true)
			}
		}
		t.Run(spec.Kind, func(t *testing.T) {
			r := &objectResource{spec: spec, client: opened}
			edits, err := objectEdits(spec, configured, configured, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			in := input{Name: "/Common/new", Engine: "object", Document: "x"}
			drafted, changed, err := r.draft(ctx, in, false, true, edits)
			if reason, refused := refusedCreates[spec.Kind]; refused {
				if err == nil || !strings.Contains(err.Error(), reason) {
					t.Fatalf("want a refusal with %s, got changed = %v, error = %v", reason, changed, err)
				}
				return
			}
			if err != nil && !syntheticRecords && strings.Contains(err.Error(), "bigip.qualify.capability") {
				return // The fixture library checks the preview of this kind.
			}
			if err != nil || !changed || !strings.Contains(drafted.Preview, spec.Kind) {
				t.Fatalf("changed = %v, error = %v, preview = %s", changed, err, drafted.Preview)
			}
		})
	}
}
