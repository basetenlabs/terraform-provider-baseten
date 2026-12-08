# Every region the organization can deploy models in, like `baseten org regions`.
data "baseten_regions" "all" {}

# Only the regions one team can deploy in. Set team_id instead to skip the name
# lookup.
data "baseten_regions" "research" {
  team_name = "research"
}

output "region_slugs" {
  value = data.baseten_regions.all.regions[*].slug
}

# A slug is what push.region takes, the same value as
# `baseten model push --region`. Checking it against this list fails the plan
# early with a readable message, without hardcoding which regions exist.
variable "region" {
  type = string
}

resource "baseten_model" "whisper" {
  name      = "whisper"
  team_name = "research"

  push = {
    config_dir = "${path.module}/whisper"
    region     = var.region
  }

  lifecycle {
    precondition {
      condition     = contains(data.baseten_regions.research.regions[*].slug, var.region)
      error_message = "Region ${var.region} is not available to the research team."
    }
  }
}
