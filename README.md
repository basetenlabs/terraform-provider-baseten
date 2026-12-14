# Terraform Provider for Baseten

[![CI](https://github.com/basetenlabs/terraform-provider-baseten/actions/workflows/ci.yml/badge.svg)](https://github.com/basetenlabs/terraform-provider-baseten/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/basetenlabs/terraform-provider-baseten)](LICENSE)

Terraform and OpenTofu provider for [Baseten](https://baseten.co). See the
[provider documentation](https://registry.terraform.io/providers/basetenlabs/baseten/latest/docs) for its resources,
data sources, and guides.

⚠️ Resources and attributes may change between releases until this provider reaches 1.0.

## Installation

Terraform resolves a bare `baseten` to `hashicorp/baseten`, so spell the source address out:

```hcl
terraform {
  required_providers {
    baseten = {
      source  = "basetenlabs/baseten"
      version = "~> 0.1"
    }
  }
}
```

Then `terraform init`. OpenTofu uses the same address, from
[its own registry](https://search.opentofu.org/provider/basetenlabs/baseten).

## Usage

Authenticate with `BASETEN_API_KEY` in the environment, or set `api_key` on the provider. The
[provider documentation](https://registry.terraform.io/providers/basetenlabs/baseten/latest/docs) covers every
resource and data source, with a getting started guide.

## Building

    go build ./

See [CONTRIBUTING.md](CONTRIBUTING.md) for contribution guidelines.
