---
page_title: "Teams"
subcategory: "Guides"
description: |-
  Create teams, give users team roles, and scope models, secrets, and API keys
  to a team.
---

# Teams

⚠️ The Baseten team management API is not GA yet, so `baseten_team` and
`baseten_team_user` may change between releases. Team roles are temporary and may
be removed once fine-grained access control is available.

Managing teams requires an organization admin, and an organization with team
management. Without it, every team management call gets not found.

## Set up a team

`baseten_team` creates the team. `baseten_team_user` gives one user a team role on
it, which is what adds them. Use `for_each` so removing one user leaves the others
alone.

```terraform
resource "baseten_team" "research" {
  name = "research"
  icon = "🔬"
}

resource "baseten_team_user" "research" {
  for_each = {
    "alice@example.com" = "TEAM_ADMIN"
    "bob@example.com"   = "TEAM_MEMBER"
  }

  team_id    = baseten_team.research.id
  user_email = each.key
  team_role  = each.value
}
```

Each `baseten_team_user` manages one user's team role. Users added outside
Terraform, and users with access through a directory group or from being an
organization admin, are left alone. Organization admins have access to every
team and can't be given a team role.

## Scope resources to the team

Models, secrets, and API keys take a `team_id`:

```terraform
resource "baseten_secret" "hf_access_token" {
  name             = "hf_access_token"
  team_id          = baseten_team.research.id
  value_wo         = var.hf_access_token
  value_wo_version = 1
}

resource "baseten_api_key" "research_inference" {
  name    = "inference"
  type    = "WORKSPACE_INVOKE"
  team_id = baseten_team.research.id
}
```

Renaming a team keeps its ID, so a rename doesn't replace anything scoped to it.

## Bring existing teams under management

A team is imported by ID, which the `baseten_team` data source looks up by name.
A team role is imported by the team's ID and the user's ID or email:

```terraform
data "baseten_team" "research" {
  name = "research"
}

import {
  to = baseten_team.research
  id = data.baseten_team.research.id
}

import {
  to = baseten_team_user.research["alice@example.com"]
  id = "${data.baseten_team.research.id}/alice@example.com"
}
```

Creating a team or giving a role that already exists fails rather than taking it
over, so import instead. Importing the default team manages its name and icon,
but it can't be deleted.

To refer to a team without managing it, use the data source alone.

## Removing users and teams

Removing a user's team role removes them from the team and reassigns their
models, chains, and training projects in the team to an organization admin.
Giving the role back doesn't return them.

Deleting a team deletes its inactive models, chains, and training projects, its
secrets and service accounts, and revokes its team API keys. None of it can be
undone, so `deletion_protection` defaults to true. Deactivate the team's
deployments and stop its training jobs, then set it to false and apply before
destroying:

```terraform
resource "baseten_team" "research" {
  name                = "research"
  deletion_protection = false
}
```
