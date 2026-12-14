resource "baseten_environment_group" "production" {
  name = "production"

  manage_access = {
    is_restricted = true
    user_ids      = ["user-id-1", "user-id-2"]
  }

  # The group exists once an environment of the same name does.
  depends_on = [baseten_model.example]
}
