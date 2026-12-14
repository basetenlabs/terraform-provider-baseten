# A volume filled outside Terraform, such as by a sync.
data "baseten_volume" "weights" {
  namespace = "models"
  name      = "llama-weights"
}

# Pinned to the current head: a new head redeploys the model on the next apply.
output "head" {
  value = data.baseten_volume.weights.version_ref
}

# Pinned to whatever the stable tag points at now.
output "stable" {
  value = data.baseten_volume.weights.tags["stable"].version_ref
}
