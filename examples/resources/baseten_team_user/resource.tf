resource "baseten_team_user" "alice" {
  team_id    = baseten_team.research.id
  user_email = "alice@example.com"
  team_role  = "TEAM_MEMBER"
}
