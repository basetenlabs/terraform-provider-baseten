package provider

import (
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A push added to a model that already exists deploys unless something is
// already deployed where it points: the environment's current deployment, or one
// being promoted into it, or for a push without an environment, the model.
func TestModelResourceModifyPlanFirstPushRule(t *testing.T) {
	staging := testAPIEnvironment(t, "staging", 0)
	stagingServing := staging
	stagingServing.CurrentDeployment = &managementapi.Deployment{Id: "deployment-1"}
	stagingPromoting := staging
	stagingPromoting.CandidateDeployment = &managementapi.Deployment{Id: "deployment-1"}

	for _, tc := range []struct {
		name        string
		environment string
		responses   map[string]any
		wantPush    bool
	}{
		{
			name:        "EnvironmentServing",
			environment: "staging",
			responses:   map[string]any{"GET /v1/models/model-1/environments/staging": stagingServing},
		},
		{
			name:        "EnvironmentPromoting",
			environment: "staging",
			responses:   map[string]any{"GET /v1/models/model-1/environments/staging": stagingPromoting},
		},
		{
			name:        "EnvironmentEmpty",
			environment: "staging",
			responses:   map[string]any{"GET /v1/models/model-1/environments/staging": staging},
			wantPush:    true,
		},
		// The route is absent, so the environment reads as missing.
		{
			name:        "EnvironmentMissing",
			environment: "staging",
			responses:   map[string]any{},
			wantPush:    true,
		},
		// Without an environment the push points at the model, which exists.
		{
			name:      "NoEnvironment",
			responses: map[string]any{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
			tc.responses["POST /v1/prepare_model_upload"] = managementapi.PrepareModelUploadResponse{}
			r, fake, modelSchema := testModelResource(t, tc.responses)

			push := modelPushModel{ConfigDir: types.StringValue(dir)}
			if tc.environment != "" {
				push.Environment = types.StringValue(tc.environment)
			}
			configuredValue := testModelValue(t, modelSchema, modelResourceModel{
				Name:                          types.StringValue("whisper"),
				DeletionProtection:            types.BoolValue(true),
				EnvironmentDeletionProtection: types.BoolValue(true),
				Pushes:                        testModelPushes(t, push),
			})
			// The model is adopted, so the push is new.
			state := tfsdk.State{Schema: modelSchema, Raw: testModelValue(t, modelSchema, modelResourceModel{
				ID:                            types.StringValue("model-1"),
				Name:                          types.StringValue("whisper"),
				CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
				DeletionProtection:            types.BoolValue(true),
				EnvironmentDeletionProtection: types.BoolValue(true),
			})}

			resp := &fwresource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: modelSchema, Raw: configuredValue}}
			r.ModifyPlan(t.Context(), fwresource.ModifyPlanRequest{
				Config: tfsdk.Config{Schema: modelSchema, Raw: configuredValue},
				Plan:   tfsdk.Plan{Schema: modelSchema, Raw: configuredValue},
				State:  state,
			}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got errors %v, want none", resp.Diagnostics)
			}

			var planned modelResourceModel
			if diags := resp.Plan.Get(t.Context(), &planned); diags.HasError() {
				t.Fatalf("reading resulting plan: %v", diags)
			}
			plannedPush := testModelPushEntries(t, planned)[0]
			warnings := testDiagnosticsText(resp.Diagnostics.Warnings())
			dryRuns := fake.requestsTo("POST", "/v1/prepare_model_upload")
			if tc.wantPush {
				if !plannedPush.DeploymentID.IsUnknown() {
					t.Errorf("got planned deployment_id %v, want unknown for a push", plannedPush.DeploymentID)
				}
				if !strings.Contains(warnings, "will be pushed") {
					t.Errorf("got warnings %q, want one announcing the push", warnings)
				}
				if len(dryRuns) != 1 {
					t.Errorf("got %d dry runs, want 1 for a plan that pushes", len(dryRuns))
				}
				return
			}
			if !plannedPush.DeploymentID.IsNull() {
				t.Errorf("got planned deployment_id %v, want null for a takeover", plannedPush.DeploymentID)
			}
			if !strings.Contains(warnings, "Taking over") {
				t.Errorf("got warnings %q, want one announcing the takeover", warnings)
			}
			if len(dryRuns) != 0 {
				t.Errorf("got %d dry runs, want none for a plan that does not push", len(dryRuns))
			}
		})
	}
}

// Entries are matched to state by environment, so reordering them changes
// nothing: no push, and each keeps its own deployment_id.
func TestModelResourceModifyPlanReorderedPushes(t *testing.T) {
	r, fake, modelSchema := testModelResource(t, nil)

	production := modelPushModel{
		ConfigDir:   types.StringValue("./production"),
		SourceHash:  types.StringValue("hash-production"),
		Environment: types.StringValue("production"),
	}
	staging := modelPushModel{
		ConfigDir:   types.StringValue("./staging"),
		SourceHash:  types.StringValue("hash-staging"),
		Environment: types.StringValue("staging"),
	}
	configuredValue := testModelValue(t, modelSchema, modelResourceModel{
		Name:                          types.StringValue("whisper"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		Pushes:                        testModelPushes(t, staging, production),
	})

	production.DeploymentID = types.StringValue("deployment-production")
	staging.DeploymentID = types.StringValue("deployment-staging")
	state := tfsdk.State{Schema: modelSchema, Raw: testModelValue(t, modelSchema, modelResourceModel{
		ID:                            types.StringValue("model-1"),
		Name:                          types.StringValue("whisper"),
		CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		Pushes:                        testModelPushes(t, production, staging),
	})}

	resp := &fwresource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: modelSchema, Raw: configuredValue}}
	r.ModifyPlan(t.Context(), fwresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: modelSchema, Raw: configuredValue},
		Plan:   tfsdk.Plan{Schema: modelSchema, Raw: configuredValue},
		State:  state,
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got errors %v, want none", resp.Diagnostics)
	}
	if warnings := resp.Diagnostics.Warnings(); len(warnings) != 0 {
		t.Errorf("got warnings %q, want none for a reorder", testDiagnosticsText(warnings))
	}
	if len(fake.requests) != 0 {
		t.Errorf("got requests %v, want none for a reorder", fake.requests)
	}

	var planned modelResourceModel
	if diags := resp.Plan.Get(t.Context(), &planned); diags.HasError() {
		t.Fatalf("reading resulting plan: %v", diags)
	}
	plannedPushes := testModelPushEntries(t, planned)
	for index, want := range []string{"deployment-staging", "deployment-production"} {
		if got := plannedPushes[index].DeploymentID.ValueString(); got != want {
			t.Errorf("got pushes[%d].deployment_id %q, want %q", index, got, want)
		}
	}
}

// Pushes run one at a time in the order written, and a failure stops the rest.
// An entry that pushed records its deployment, and one that never reached
// Baseten keeps its prior state, or is left out when it is new, so the next
// plan retries it.
func TestModelResourceUpdateSequentialPushes(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
	// No config.yaml, so this entry fails before reaching Baseten.
	brokenDir := t.TempDir()
	model := managementapi.Model{
		Id: "model-1", Name: "whisper", TeamName: "Default Team", CreatedAt: testTimestamp(t),
	}

	var fake *fakeAPI
	pushRoute := "/v1/models/model-1/deployments"
	r, apiFake, modelSchema := testModelResource(t, map[string]any{
		"POST /v1/prepare_model_upload": managementapi.PrepareModelUploadResponse{},
		"POST " + pushRoute: func() any {
			return managementapi.CreatedModelDeployment{Model: model, Deployment: managementapi.Deployment{
				Id:        []string{"deployment-a", "deployment-b"}[len(fake.requestsTo("POST", pushRoute))-1],
				ModelId:   "model-1",
				CreatedAt: testTimestamp(t),
				Status:    managementapi.DeploymentStatus_BUILDING,
			}}
		},
	})
	fake = apiFake

	entry := func(environment, configDir, hash string, deploymentID types.String) modelPushModel {
		return modelPushModel{
			ConfigDir:    types.StringValue(configDir),
			SourceHash:   types.StringValue(hash),
			Environment:  types.StringValue(environment),
			DeploymentID: deploymentID,
		}
	}
	prior := modelResourceModel{
		ID:                            types.StringValue("model-1"),
		Name:                          types.StringValue("whisper"),
		CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		Pushes: testModelPushes(t,
			entry("production", dir, "hash-production", types.StringValue("deployment-production")),
			entry("staging", dir, "hash-staging", types.StringValue("deployment-staging")),
			entry("canary", brokenDir, "hash-canary", types.StringValue("deployment-canary")),
		),
	}
	// Every entry pushes, including a new one at the end, and the third fails.
	planned := prior
	planned.Pushes = testModelPushes(t,
		entry("staging", dir, "hash-staging-2", types.StringUnknown()),
		entry("production", dir, "hash-production-2", types.StringUnknown()),
		entry("canary", brokenDir, "hash-canary-2", types.StringUnknown()),
		entry("preview", dir, "hash-preview", types.StringUnknown()),
	)

	priorValue := testModelValue(t, modelSchema, prior)
	resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: modelSchema, Raw: priorValue}}
	r.Update(t.Context(), fwresource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: modelSchema, Raw: testModelValue(t, modelSchema, planned)},
		State: tfsdk.State{Schema: modelSchema, Raw: priorValue},
	}, resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("got no error for a push that failed, want one")
	}

	pushes := fake.requestsTo("POST", pushRoute)
	if len(pushes) != 2 {
		t.Fatalf("got %d pushes, want 2: the failure stops the rest", len(pushes))
	}
	for index, environment := range []string{"staging", "production"} {
		if want := `"environment_name":"` + environment + `"`; !strings.Contains(pushes[index].Body, want) {
			t.Errorf("got push %d body %q, want it to carry %s", index, pushes[index].Body, want)
		}
	}

	var got modelResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	gotPushes := testModelPushEntries(t, got)
	want := []struct{ environment, hash, deploymentID string }{
		{"staging", "hash-staging-2", "deployment-a"},
		{"production", "hash-production-2", "deployment-b"},
		{"canary", "hash-canary", "deployment-canary"},
	}
	if len(gotPushes) != len(want) {
		t.Fatalf("got %d pushes in state, want %d: the new preview never pushed", len(gotPushes), len(want))
	}
	for index, w := range want {
		gotPush := gotPushes[index]
		if gotPush.Environment.ValueString() != w.environment || gotPush.SourceHash.ValueString() != w.hash ||
			gotPush.DeploymentID.ValueString() != w.deploymentID {
			t.Errorf("got pushes[%d] (%s, %s, %s), want (%s, %s, %s)", index,
				gotPush.Environment.ValueString(), gotPush.SourceHash.ValueString(),
				gotPush.DeploymentID.ValueString(), w.environment, w.hash, w.deploymentID)
		}
	}
}

// Creating a model takes the first push, and every other push follows into the
// model it created, since nothing is deployed anywhere in a new model.
func TestModelResourceCreateNewModelWithSeveralPushes(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
	model := managementapi.Model{
		Id: "model-1", Name: "whisper", TeamName: "Default Team", CreatedAt: testTimestamp(t),
	}

	r, fake, modelSchema := testModelResource(t, map[string]any{
		"GET /v1/models":                managementapi.Models{},
		"POST /v1/prepare_model_upload": managementapi.PrepareModelUploadResponse{},
		"POST /v1/models": managementapi.CreatedModelDeployment{Model: model, Deployment: managementapi.Deployment{
			Id: "deployment-production", ModelId: "model-1", CreatedAt: testTimestamp(t),
			Status: managementapi.DeploymentStatus_BUILDING,
		}},
		"POST /v1/models/model-1/deployments": managementapi.CreatedModelDeployment{
			Model: model, Deployment: managementapi.Deployment{
				Id: "deployment-staging", ModelId: "model-1", CreatedAt: testTimestamp(t),
				Status: managementapi.DeploymentStatus_BUILDING,
			},
		},
	})

	plan := tfsdk.Plan{Schema: modelSchema, Raw: testModelPlanValue(t, modelSchema, modelResourceModel{
		Name:                          types.StringValue("whisper"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		Pushes: testModelPushes(t,
			modelPushModel{
				ConfigDir:   types.StringValue(dir),
				SourceHash:  types.StringValue("hash-local"),
				Environment: types.StringValue("production"),
			},
			modelPushModel{
				ConfigDir:   types.StringValue(dir),
				SourceHash:  types.StringValue("hash-local"),
				Environment: types.StringValue("staging"),
			},
		),
	})}

	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: modelSchema}}
	r.Create(t.Context(), fwresource.CreateRequest{Plan: plan}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}

	if creates := fake.requestsTo("POST", "/v1/models"); len(creates) != 1 ||
		!strings.Contains(creates[0].Body, `"environment_name":"production"`) {
		t.Errorf("got model creates %v, want one pushing into production", creates)
	}
	if pushes := fake.requestsTo("POST", "/v1/models/model-1/deployments"); len(pushes) != 1 ||
		!strings.Contains(pushes[0].Body, `"environment_name":"staging"`) {
		t.Errorf("got pushes %v, want one into staging after the model was created", pushes)
	}

	var got modelResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	gotPushes := testModelPushEntries(t, got)
	for index, want := range []string{"deployment-production", "deployment-staging"} {
		if got := gotPushes[index].DeploymentID.ValueString(); got != want {
			t.Errorf("got pushes[%d].deployment_id %q, want %q", index, got, want)
		}
	}
}
