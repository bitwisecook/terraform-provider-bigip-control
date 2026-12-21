// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"log"

	"github.com/bitwisecook/terraform-provider-bigipcontrol/internal/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
)

func main() {
	err := providerserver.Serve(context.Background(), provider.New, providerserver.ServeOpts{
		Address: "registry.terraform.io/bitwisecook/bigipcontrol",
	})
	if err != nil {
		log.Fatal(err)
	}
}
