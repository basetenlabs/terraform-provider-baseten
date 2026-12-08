resource "baseten_team" "research" {
  name = "research"
  icon = "🔬"
}

# Anything that takes a team can take this one.
resource "baseten_secret" "hf_access_token" {
  name             = "hf_access_token"
  team_id          = baseten_team.research.id
  value_wo         = var.hf_access_token
  value_wo_version = 1
}
