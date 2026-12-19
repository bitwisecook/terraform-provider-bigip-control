# terraform-provider-bigipcontrol

A Terraform provider for BIG-IP over the Go binding of bigip-control-rs. It is not the provider that F5 publishes.

The schema of each resource is generated from the catalogue: `bigip-control-generate terraform <this folder>` writes it, and `--check` checks it.

## Generated schema

`internal/schema/zz_*.go` come from the catalogue. Make them again, or check them, from bigip-control-rs:

```bash
cargo run -p bigip-control-generator --bin bigip-control-generate -- terraform ../terraform-provider-bigipcontrol [--check]
```
