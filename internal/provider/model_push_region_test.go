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

// TestModelResourceModifyPlanRegionChangePushes covers changing only the region
// of an unchanged source: the plan says it pushes and why, and the dry run asks
// Baseten about the new region, so a slug it does not offer fails the plan.
func TestModelResourceModifyPlanRegionChangePushes(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})

	r, fake, modelSchema := testModelResource(t, map[string]any{
		"POST /v1/prepare_model_upload": managementapi.PrepareModelUploadResponse{},
	})

	pushed := modelPushModel{ConfigDir: types.StringValue(dir), Region: types.StringValue("us")}
	source, diags := modelPushResolveSource(t.Context(), pushed, "")
	if diags.HasError() {
		t.Fatalf("resolving source: %v", diags)
	}
	hashes, err := source.Hashes(t.Context())
	source.Close()
	if err != nil {
		t.Fatalf("hashing source: %v", err)
	}
	pushed.SourceHash = types.StringValue(hashes.OverallHash())

	state := tfsdk.State{Schema: modelSchema, Raw: testModelValue(t, modelSchema, modelResourceModel{
		ID:                            types.StringValue("model-1"),
		Name:                          types.StringValue("whisper"),
		CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		DeploymentID:                  types.StringValue("deployment-1"),
		DeploymentRegion:              types.StringValue("us"),
		Push:                          testModelPushObject(t, pushed),
	})}

	configuredValue := testModelValue(t, modelSchema, modelResourceModel{
		Name:                          types.StringValue("whisper"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		Push: testModelPushObject(t, modelPushModel{
			ConfigDir: types.StringValue(dir),
			Region:    types.StringValue("eu"),
		}),
	})
	// Terraform carries computed values from state into the plan before the
	// provider sees it.
	plannedValue := testModelValue(t, modelSchema, modelResourceModel{
		ID:                            types.StringValue("model-1"),
		Name:                          types.StringValue("whisper"),
		CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		DeploymentID:                  types.StringValue("deployment-1"),
		DeploymentRegion:              types.StringValue("us"),
		Push: testModelPushObject(t, modelPushModel{
			ConfigDir:  types.StringValue(dir),
			SourceHash: pushed.SourceHash,
			Region:     types.StringValue("eu"),
		}),
	})

	resp := &fwresource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: modelSchema, Raw: plannedValue}}
	r.ModifyPlan(t.Context(), fwresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: modelSchema, Raw: configuredValue},
		Plan:   tfsdk.Plan{Schema: modelSchema, Raw: plannedValue},
		State:  state,
	}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want warnings only", resp.Diagnostics)
	}
	warnings := testDiagnosticsText(resp.Diagnostics.Warnings())
	if !strings.Contains(warnings, `region changes from "us" to "eu"`) {
		t.Errorf("got warnings %q, want one saying the region change pushes", warnings)
	}

	var planned modelResourceModel
	if diags := resp.Plan.Get(t.Context(), &planned); diags.HasError() {
		t.Fatalf("reading resulting plan: %v", diags)
	}
	if !planned.DeploymentID.IsUnknown() || !planned.DeploymentRegion.IsUnknown() {
		t.Errorf("got deployment_id %v and deployment_region %v, want both unknown until the push",
			planned.DeploymentID, planned.DeploymentRegion)
	}

	dryRuns := fake.requestsTo("POST", "/v1/prepare_model_upload")
	if len(dryRuns) != 1 || !strings.Contains(dryRuns[0].Body, `"dry_run":true`) {
		t.Fatalf("got requests %v, want one dry run", dryRuns)
	}
	if want := `"region":"eu"`; !strings.Contains(dryRuns[0].Body, want) {
		t.Errorf("got dry-run body %q, want it to carry %s", dryRuns[0].Body, want)
	}
}

// TestModelResourceUpdateRegionChangePushes covers the apply side: the push
// carries the new region and state records where Baseten placed the deployment.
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
		Region:    &managementapi.Region{Slug: "eu", DisplayName: "Europe"},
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
		DeploymentRegion:              types.StringValue("us"),
		Push: testModelPushObject(t, modelPushModel{
			ConfigDir:  types.StringValue(dir),
			SourceHash: types.StringValue("hash-pushed"),
			Region:     types.StringValue("us"),
		}),
	}
	planned := prior
	planned.DeploymentID = types.StringUnknown()
	planned.DeploymentRegion = types.StringUnknown()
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
	if got.DeploymentRegion.ValueString() != "eu" {
		t.Errorf("got deployment_region %q, want %q", got.DeploymentRegion.ValueString(), "eu")
	}
}

// TestModelResourceCreateRecordsServerChosenRegion covers a push without a
// region: nothing is sent, and state shows where Baseten put the deployment.
func TestModelResourceCreateRecordsServerChosenRegion(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})

	r, fake, modelSchema := testModelResource(t, map[string]any{
		"GET /v1/models":                managementapi.Models{},
		"POST /v1/prepare_model_upload": managementapi.PrepareModelUploadResponse{},
		"POST /v1/models": managementapi.CreatedModelDeployment{
			Model: managementapi.Model{
				Id: "model-1", Name: "whisper", TeamName: "Default Team", CreatedAt: testTimestamp(t),
			},
			Deployment: managementapi.Deployment{
				Id: "deployment-1", ModelId: "model-1", CreatedAt: testTimestamp(t),
				Status: managementapi.DeploymentStatus_BUILDING,
				Region: &managementapi.Region{Slug: "us", DisplayName: "United States"},
			},
		},
		"GET /v1/models/model-1/environments": managementapi.Environments{},
	})

	plan := tfsdk.Plan{Schema: modelSchema, Raw: testModelPlanValue(t, modelSchema, modelResourceModel{
		Name:                          types.StringValue("whisper"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		Push: testModelPushObject(t, modelPushModel{
			ConfigDir:  types.StringValue(dir),
			SourceHash: types.StringValue("hash-local"),
		}),
	})}

	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: modelSchema}}
	r.Create(t.Context(), fwresource.CreateRequest{Plan: plan}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}

	creates := fake.requestsTo("POST", "/v1/models")
	if len(creates) != 1 {
		t.Fatalf("got %d model creates, want 1", len(creates))
	}
	if strings.Contains(creates[0].Body, `"region"`) {
		t.Errorf("got create body %q, want no region so Baseten chooses", creates[0].Body)
	}

	var got modelResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.DeploymentRegion.ValueString() != "us" {
		t.Errorf("got deployment_region %q, want the chosen %q", got.DeploymentRegion.ValueString(), "us")
	}
}
