# Read-only. This team is not managed here, so Terraform resolves its name to an
# ID and never creates, changes, or destroys it.
data "baseten_team" "research" {
  name = "research"
}

resource "baseten_api_key" "research_inference" {
  name    = "inference"
  type    = "WORKSPACE_INVOKE"
  team_id = data.baseten_team.research.id
}
