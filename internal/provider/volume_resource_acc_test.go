package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// accVolumeNamespace holds every volume this suite pushes. Namespaces cannot be
// deleted, so one fixed namespace is reused and each run gets its own volume.
const accVolumeNamespace = "tf-acc"

// TestAccVolume pushes a tiny tree, edits it so a second push moves the tag,
// and checks the data source resolves the same refs the resource reports.
func TestAccVolume(t *testing.T) {
	testAccPreCheck(t)

	volumeName := "vol-" + accRandomSuffix(t)
	t.Cleanup(func() { accDeleteVolume(t, volumeName) })

	dir := t.TempDir()
	writeFile := func(content string) {
		if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte(content), 0o644); err != nil {
			t.Fatalf("writing volume source: %v", err)
		}
	}
	writeFile("first")

	resourceConfig := fmt.Sprintf(`
resource "baseten_volume" "test" {
  namespace           = %q
  name                = %q
  push                = { dir = %q }
  tags                = ["latest"]
  deletion_protection = false
}
`, accVolumeNamespace, volumeName, dir)
	// depends_on defers the read to the apply, after the push it should see.
	dataSourceConfig := resourceConfig + fmt.Sprintf(`
data "baseten_volume" "test" {
  namespace  = %q
  name       = %q
  depends_on = [baseten_volume.test]
}
`, accVolumeNamespace, volumeName)

	ref := fmt.Sprintf("bdn:%s/%s", accVolumeNamespace, volumeName)
	versionChanged := statecheck.CompareValue(compare.ValuesDiffer())

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			ctx, cancel := context.WithTimeout(context.Background(), accCleanupTimeout)
			defer cancel()
			if alive := accVolumeAliveVersions(ctx, t, volumeName); alive > 0 {
				return fmt.Errorf("volume %q has %d live versions after destroy, want none", volumeName, alive)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: resourceConfig,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("baseten_volume.test",
						tfjsonpath.New("ref"), knownvalue.StringExact(ref)),
					statecheck.ExpectKnownValue("baseten_volume.test",
						tfjsonpath.New("tag_refs").AtMapKey("latest"), knownvalue.StringExact(ref+":latest")),
					statecheck.ExpectKnownValue("baseten_volume.test",
						tfjsonpath.New("digest"), knownvalue.NotNull()),
					versionChanged.AddStateValue("baseten_volume.test", tfjsonpath.New("version_ref")),
				},
			},

			// Editing the tree pushes a new version, and the tag moves with it.
			{
				PreConfig: func() { writeFile("second") },
				Config:    dataSourceConfig,
				ConfigStateChecks: []statecheck.StateCheck{
					versionChanged.AddStateValue("baseten_volume.test", tfjsonpath.New("version_ref")),
					statecheck.ExpectKnownValue("data.baseten_volume.test",
						tfjsonpath.New("ref"), knownvalue.StringExact(ref)),
					statecheck.CompareValuePairs(
						"baseten_volume.test", tfjsonpath.New("version_ref"),
						"data.baseten_volume.test", tfjsonpath.New("version_ref"),
						compare.ValuesSame()),
					statecheck.CompareValuePairs(
						"baseten_volume.test", tfjsonpath.New("version_ref"),
						"data.baseten_volume.test", tfjsonpath.New("tags").AtMapKey("latest").AtMapKey("version_ref"),
						compare.ValuesSame()),
					statecheck.CompareValuePairs(
						"baseten_volume.test", tfjsonpath.New("tag_refs").AtMapKey("latest"),
						"data.baseten_volume.test", tfjsonpath.New("tags").AtMapKey("latest").AtMapKey("ref"),
						compare.ValuesSame()),
				},
			},
		},
	})
}

// accVolumeAliveVersions counts the volume's live versions, zero when it is gone.
func accVolumeAliveVersions(ctx context.Context, t *testing.T, name string) int {
	t.Helper()

	versions, err := accClient(t).API().GetVolumesVersions(ctx, accVolumeNamespace, name,
		managementapi.GetV1VolumesVolumeNamespaceVolumeNameVersionsParams{})
	if modelIsNotFound(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("listing volume versions: %v", err)
	}
	alive := 0
	for _, version := range versions.Versions {
		if version.Lifecycle == "ALIVE" {
			alive++
		}
	}
	return alive
}

// accDeleteVolume is the net for a run that failed before its own destroy.
func accDeleteVolume(t *testing.T, name string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), accCleanupTimeout)
	defer cancel()

	if accVolumeAliveVersions(ctx, t, name) == 0 {
		return
	}
	t.Logf("deleting volume %s/%s", accVolumeNamespace, name)
	_, err := accClient(t).API().DeleteVolumes(ctx, accVolumeNamespace, name, managementapi.DeleteVolumeRequest{})
	if err != nil && !modelIsNotFound(err) {
		t.Errorf("deleting volume %s: %v", name, err)
	}
}
