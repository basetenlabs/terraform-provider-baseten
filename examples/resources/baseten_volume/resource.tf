# Pushes ./weights as a new version whenever anything in it changes.
resource "baseten_volume" "weights" {
  namespace = "models"
  name      = "llama-weights"

  push = {
    dir = "${path.module}/weights"
  }

  # Moved to each new version along with the push.
  tags = ["latest"]
}
