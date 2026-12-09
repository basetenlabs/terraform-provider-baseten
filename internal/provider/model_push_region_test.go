package provider

import (
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// TestModelPushRegionDeploys covers every way the region can move, each of which
// needs a new deployment, since a deployment's region is fixed when it is created.
func TestModelPushRegionDeploys(t *testing.T) {
	tests := []struct {
		name        string
		prior       types.String
		planned     types.String
		deploys     bool
		wantSummary string
	}{
		{name: "UnsetStaysUnset", prior: types.StringNull(), planned: types.StringNull()},
		{name: "Unchanged", prior: types.StringValue("eu"), planned: types.StringValue("eu")},
		{
			name: "Set", prior: types.StringNull(), planned: types.StringValue("eu"), deploys: true,
			wantSummary: `region changes from a region Baseten chooses to "eu"`,
		},
		{
			name: "Changed", prior: types.StringValue("us"), planned: types.StringValue("eu"), deploys: true,
			wantSummary: `region changes from "us" to "eu"`,
		},
		{
			// Like running baseten model push without --region: Baseten picks again.
			name: "Removed", prior: types.StringValue("eu"), planned: types.StringNull(), deploys: true,
			wantSummary: `region changes from "eu" to a region Baseten chooses`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			prior := modelPushModel{
				SourceHash: types.StringValue("hash-1"),
				Triggers:   types.MapNull(types.StringType),
				Labels:     types.MapNull(types.StringType),
				Region:     test.prior,
			}
			planned := prior
			planned.Region = test.planned

			if got := modelPushDeploys(planned, prior); got != test.deploys {
				t.Errorf("got deploys %v, want %v", got, test.deploys)
			}
			if got := modelPushRegionChange(planned, prior); got != test.wantSummary {
				t.Errorf("got summary %q, want %q", got, test.wantSummary)
			}
			if deferred := modelPushDeferredChanges(planned, prior); len(deferred) != 0 {
				t.Errorf("got deferred %v, want none: a region change pushes rather than waiting", deferred)
			}
		})
	}
}

// TestModelResourceUpdateRegionChangePushes covers the apply side: the push
// carries the new region.
func TestModelResourceUpdateRegionChangePushes(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
	model := managementapi.Model{
		Id: "model-1", Name: "whisper", TeamName: "Default Team", CreatedAt: testTimestamp(t),
	}
	created := managementapi.Deployment{
		Id:        "deployment-2",
		ModelId:   "model-1",
		Status:    managementapi.DeploymentStatus_BUILDING,
		CreatedAt: testTimestamp(t),
	}

	r, fake, modelSchema := testModelResource(t, map[string]any{
		"GET /v1/models/model-1/environments": managementapi.Environments{},
		"POST /v1/prepare_model_upload":       managementapi.PrepareModelUploadResponse{},
		"POST /v1/models/model-1/deployments": managementapi.CreatedModelDeployment{
			Model: model, Deployment: created,
		},
	})

	prior := modelResourceModel{
		ID:                            types.StringValue("model-1"),
		Name:                          types.StringValue("whisper"),
		CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		DeploymentID:                  types.StringValue("deployment-1"),
		Push: testModelPushObject(t, modelPushModel{
			ConfigDir:  types.StringValue(dir),
			SourceHash: types.StringValue("hash-pushed"),
			Region:     types.StringValue("us"),
		}),
	}
	planned := prior
	planned.DeploymentID = types.StringUnknown()
	planned.Push = testModelPushObject(t, modelPushModel{
		ConfigDir:  types.StringValue(dir),
		SourceHash: types.StringValue("hash-pushed"),
		Region:     types.StringValue("eu"),
	})

	priorValue := testModelValue(t, modelSchema, prior)
	resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: modelSchema, Raw: priorValue}}
	r.Update(t.Context(), fwresource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: modelSchema, Raw: testModelValue(t, modelSchema, planned)},
		State: tfsdk.State{Schema: modelSchema, Raw: priorValue},
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}

	pushes := fake.requestsTo("POST", "/v1/models/model-1/deployments")
	if len(pushes) != 1 {
		t.Fatalf("got %d pushes, want 1", len(pushes))
	}
	if want := `"region":"eu"`; !strings.Contains(pushes[0].Body, want) {
		t.Errorf("got push body %q, want it to carry %s", pushes[0].Body, want)
	}

	var got modelResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.DeploymentID.ValueString() != "deployment-2" {
		t.Errorf("got deployment_id %q, want the created %q", got.DeploymentID.ValueString(), "deployment-2")
	}
}
