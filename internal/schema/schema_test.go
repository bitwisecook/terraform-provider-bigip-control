// SPDX-License-Identifier: MIT

package schema

import (
	"context"
	"testing"
)

// Each generated schema is valid for the plugin framework, and each
// attribute has the field of the catalogue that it maps to.
func TestEachSchemaIsValid(t *testing.T) {
	if len(Resources) == 0 {
		t.Fatal("no resources")
	}
	names := map[string]bool{}
	for _, resource := range Resources {
		if names[resource.Name] {
			t.Errorf("%s: the name is not unique", resource.Name)
		}
		names[resource.Name] = true
		got := resource.Schema()
		if diags := got.ValidateImplementation(context.Background()); diags.HasError() {
			t.Errorf("%s: %v", resource.Kind, diags)
		}
		for name := range got.Attributes {
			if name == "id" || name == "name" {
				continue
			}
			if _, ok := resource.Fields[name]; !ok {
				t.Errorf("%s: attribute %s has no field", resource.Kind, name)
			}
		}
		for name := range got.Blocks {
			if field, ok := resource.Fields[name]; !ok || field.Kind == "" {
				t.Errorf("%s: block %s has no part kind", resource.Kind, name)
			}
		}
	}
}
