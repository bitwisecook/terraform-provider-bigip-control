// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"log"

	"github.com/bitwisecook/terraform-provider-bigip-control/internal/provider"
)

func main() {
	if err := provider.Serve(context.Background()); err != nil {
		log.Fatal(err)
	}
}
