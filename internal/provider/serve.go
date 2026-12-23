// SPDX-License-Identifier: MIT

package provider

import (
	"context"

	"github.com/bitwisecook/bigip-control-rs/bindings/go/adaptor/native"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
)

// Serve runs the provider until Terraform stops it. Then it gives back the
// token of each login that is left. Without that, each command of Terraform
// would leave tokens on the device until they expire.
func Serve(ctx context.Context) error {
	defer native.LogOut()
	return providerserver.Serve(ctx, New, providerserver.ServeOpts{
		Address: "registry.terraform.io/bitwisecook/bigip-control",
	})
}
