# terraform-provider-bigipcontrol

A Terraform provider for BIG-IP over the Go binding of bigip-control-rs. It is not the provider that F5 publishes.

The schema of each resource is generated from the catalogue: `bigip-control-generate terraform <this folder>` writes it, and `--check` checks it.
