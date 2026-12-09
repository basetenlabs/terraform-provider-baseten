# Rotation is driven by terraform apply. time_rotating, from the hashicorp/time
# provider, shows a diff once its window has elapsed, which moves expires_at and
# replaces the key. The key expires 10 days after its rotation is due, so there
# is that long to run an apply before it stops working. Do not use timestamp()
# here, which changes on every plan.
resource "time_rotating" "inference" {
  rotation_days = 20
}

resource "baseten_api_key" "inference" {
  name       = "inference"
  type       = "WORKSPACE_INVOKE"
  expires_at = timeadd(time_rotating.inference.rfc3339, "720h") # 30 days
}
