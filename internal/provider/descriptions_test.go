// SPDX-License-Identifier: MIT

package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

// `terraform providers schema` and editors show these texts.
func TestEverySchemaHasATextForEachAttribute(t *testing.T) {
	server, err := providerserver.NewProtocol6WithError(New())()
	if err != nil {
		t.Fatal(err)
	}
	reply, err := server.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var attributes func(string, []*tfprotov6.SchemaAttribute)
	attributes = func(name string, all []*tfprotov6.SchemaAttribute) {
		for _, attribute := range all {
			if attribute.Description == "" {
				t.Errorf("%s.%s has no description", name, attribute.Name)
			}
			if attribute.NestedType != nil {
				attributes(name+"."+attribute.Name, attribute.NestedType.Attributes)
			}
		}
	}
	var block func(string, *tfprotov6.SchemaBlock)
	block = func(name string, shape *tfprotov6.SchemaBlock) {
		attributes(name, shape.Attributes)
		for _, nested := range shape.BlockTypes {
			block(name+"."+nested.TypeName, nested.Block)
		}
	}
	check := func(name string, shape *tfprotov6.Schema) {
		if shape.Block.Description == "" {
			t.Errorf("%s has no description", name)
		}
		block(name, shape.Block)
	}
	check("provider", reply.Provider)
	for name, shape := range reply.ResourceSchemas {
		check(name, shape)
	}
	for name, shape := range reply.DataSourceSchemas {
		check("data."+name, shape)
	}
}
