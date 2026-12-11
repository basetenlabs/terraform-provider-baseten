package provider

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Each changed setting reaches an environment one way only. An apply that pushes
// into an environment sends its autoscaling, backpressure and schedules with the
// push, and writes its promotion settings before the push when it exists, or
// sends them as the push's override and writes them after when the push creates
// it. Every other environment, and every apply that does not push into one, has
// its settings written directly.
func TestModelResourceUpdatePushSettings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pushes        bool
		pushEnv       string
		stagingExists bool
		override      bool

		// wantStagingWrites lists, in order, the settings each POST or PATCH to
		// staging carries.
		wantStagingWrites [][]string
		// wantPushSettings lists the settings the push carries.
		wantPushSettings []string
		// wantOverride is the promotion override the push carries, if any.
		wantOverride map[string]any
		// wantStagingAfterPush is whether staging is written after the push
		// rather than before it.
		wantStagingAfterPush bool
		wantStagingWarning   bool
	}{
		{
			name:               "no push",
			pushEnv:            "staging",
			stagingExists:      true,
			wantStagingWrites:  [][]string{testPushAllEnvironmentSettings},
			wantStagingWarning: true,
		},
		{
			name:    "no push creates environment",
			pushEnv: "staging",
			// The create takes everything but the schedules.
			wantStagingWrites: [][]string{
				{"autoscaling_settings", "promotion_settings", "request_backpressure_settings"},
				{"autoscaling_schedule_settings"},
			},
		},
		{
			name:               "push without environment",
			pushes:             true,
			stagingExists:      true,
			wantStagingWrites:  [][]string{testPushAllEnvironmentSettings},
			wantStagingWarning: true,
		},
		{
			name:              "push into existing environment",
			pushes:            true,
			pushEnv:           "staging",
			stagingExists:     true,
			wantStagingWrites: [][]string{{"promotion_settings"}},
			wantPushSettings:  testPushCarriedSettings,
		},
		{
			name:              "push into existing environment with override",
			pushes:            true,
			pushEnv:           "staging",
			stagingExists:     true,
			override:          true,
			wantStagingWrites: [][]string{{"promotion_settings"}},
			wantPushSettings:  append([]string{"promotion_settings_override"}, testPushCarriedSettings...),
			wantOverride:      map[string]any{"ramp_up_duration_seconds": float64(60)},
		},
		{
			name:                 "push creates environment",
			pushes:               true,
			pushEnv:              "staging",
			wantStagingWrites:    [][]string{{"promotion_settings"}},
			wantPushSettings:     append([]string{"promotion_settings_override"}, testPushCarriedSettings...),
			wantOverride:         map[string]any{"redeploy_on_promotion": true},
			wantStagingAfterPush: true,
		},
		{
			name:                 "push creates environment with override",
			pushes:               true,
			pushEnv:              "staging",
			override:             true,
			wantStagingWrites:    [][]string{{"promotion_settings"}},
			wantPushSettings:     append([]string{"promotion_settings_override"}, testPushCarriedSettings...),
			wantOverride:         map[string]any{"ramp_up_duration_seconds": float64(60)},
			wantStagingAfterPush: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
			model := managementapi.Model{
				Id: "model-1", Name: "whisper", TeamName: "Default Team", CreatedAt: testTimestamp(t),
			}
			deployment := managementapi.Deployment{
				Id: "deployment-2", ModelId: "model-1", CreatedAt: testTimestamp(t),
				Status: managementapi.DeploymentStatus_BUILDING,
			}
			// Both have a promotion running, so changing their promotion settings
			// warns unless a push is about to start a promotion that uses them.
			production := testAPIEnvironment(t, "production", 1)
			production.InProgressPromotion = &managementapi.InProgressPromotion{Status: "RELEASING"}
			staging := testAPIEnvironment(t, "staging", 0)
			staging.InProgressPromotion = &managementapi.InProgressPromotion{Status: "RELEASING"}

			var fake *fakeAPI
			pushRoute := "/v1/models/model-1/deployments"
			r, apiFake, modelSchema := testModelResource(t, map[string]any{
				// staging appears once it exists, which is either from the start or
				// once the push or the create made it.
				"GET /v1/models/model-1/environments": func() any {
					environments := []managementapi.Environment{production}
					if tc.stagingExists || len(fake.requestsTo("POST", pushRoute)) > 0 ||
						len(fake.requestsTo("POST", "/v1/models/model-1/environments")) > 0 {
						environments = append(environments, staging)
					}
					return managementapi.Environments{Environments: environments}
				},
				"POST /v1/models/model-1/environments": staging,
				"PATCH /v1/models/model-1/environments/production": managementapi.UpdateAutoscalingSettingsResponse{
					Status: managementapi.UpdateAutoscalingSettingsStatus_ACCEPTED,
				},
				"PATCH /v1/models/model-1/environments/staging": managementapi.UpdateAutoscalingSettingsResponse{
					Status: managementapi.UpdateAutoscalingSettingsStatus_ACCEPTED,
				},
				"POST /v1/prepare_model_upload": managementapi.PrepareModelUploadResponse{},
				"POST " + pushRoute: managementapi.CreatedModelDeployment{
					Model: model, Deployment: deployment,
				},
			})
			fake = apiFake

			push := modelPushModel{
				ConfigDir:  types.StringValue(dir),
				SourceHash: types.StringValue("hash-pushed"),
			}
			if tc.pushEnv != "" {
				push.Environment = types.StringValue(tc.pushEnv)
			}
			prior := modelResourceModel{
				ID:                            types.StringValue("model-1"),
				Name:                          types.StringValue("whisper"),
				CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
				DeletionProtection:            types.BoolValue(true),
				EnvironmentDeletionProtection: types.BoolValue(true),
				DeploymentID:                  types.StringValue("deployment-1"),
				Push:                          testModelPushObject(t, push),
				Environments: testModelEnvironments(t, map[string]modelEnvironmentModel{
					"production": {},
				}),
			}

			planned := prior
			if tc.pushes {
				push.SourceHash = types.StringValue("hash-edited")
				planned.DeploymentID = types.StringUnknown()
			}
			if tc.override {
				push.PromotionOverride = testModelObject(t, modelPromotionSchemaAttributes(false), &modelPromotionModel{
					RampUpDurationSeconds: types.Int64Value(60),
					RollingDeploy:         types.ObjectNull(attrTypesOf(modelRollingDeploySchemaAttributes(false))),
				})
			}
			planned.Push = testModelPushObject(t, push)
			planned.Environments = testModelEnvironments(t, map[string]modelEnvironmentModel{
				"production": testPushSettingsEnvironment(t, 3),
				"staging":    testPushSettingsEnvironment(t, 2),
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

			// Production is never pushed into here, so it is always written
			// directly, with everything that changed.
			productionWrites := testPushEnvironmentWrites(t, fake, "production")
			if !reflect.DeepEqual(productionWrites, [][]string{testPushAllEnvironmentSettings}) {
				t.Errorf("got production writes %v, want one with every setting", productionWrites)
			}

			stagingWrites := testPushEnvironmentWrites(t, fake, "staging")
			if !reflect.DeepEqual(stagingWrites, tc.wantStagingWrites) {
				t.Errorf("got staging writes %v, want %v", stagingWrites, tc.wantStagingWrites)
			}

			pushes := fake.requestsTo("POST", pushRoute)
			if !tc.pushes {
				if len(pushes) != 0 {
					t.Fatalf("got %d pushes, want none", len(pushes))
				}
			} else {
				if len(pushes) != 1 {
					t.Fatalf("got %d pushes, want 1", len(pushes))
				}
				body := testPushPayload(t, pushes[0].Body)
				if got := testPushSettingKeys(body); !reflect.DeepEqual(got, testSorted(tc.wantPushSettings)) {
					t.Errorf("got push settings %v, want %v", got, testSorted(tc.wantPushSettings))
				}
				if tc.wantOverride != nil && !reflect.DeepEqual(body["promotion_settings_override"], tc.wantOverride) {
					t.Errorf("got promotion override %v, want %v", body["promotion_settings_override"], tc.wantOverride)
				}

				pushIndex := testRequestIndex(fake, "POST", pushRoute)
				stagingIndex := testRequestIndex(fake, "PATCH", "/v1/models/model-1/environments/staging")
				if tc.pushEnv != "" && (stagingIndex > pushIndex) != tc.wantStagingAfterPush {
					t.Errorf("got staging written at request %d and the push at %d, want staging after the push: %v",
						stagingIndex, pushIndex, tc.wantStagingAfterPush)
				}
			}

			var warnings []string
			for _, warning := range resp.Diagnostics.Warnings() {
				warnings = append(warnings, warning.Summary())
			}
			wantWarnings := []string{`Promotion in progress on environment "production"`}
			if tc.wantStagingWarning {
				wantWarnings = append(wantWarnings, `Promotion in progress on environment "staging"`)
			}
			if !reflect.DeepEqual(warnings, wantWarnings) {
				t.Errorf("got warnings %v, want %v", warnings, wantWarnings)
			}

			var got modelResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading resulting state: %v", diags)
			}
			entries, diags := modelEnvironmentEntries(t.Context(), got.Environments)
			if diags.HasError() {
				t.Fatalf("reading environments from state: %v", diags)
			}
			// State holds what was asked for, even where it only lands when the
			// promotion completes.
			if got := testModelAutoscalingOf(t, entries["staging"]).MinReplica.ValueInt64(); got != 2 {
				t.Errorf("got staging min_replica %d in state, want the planned 2", got)
			}
			if tc.pushes && got.DeploymentID.ValueString() != "deployment-2" {
				t.Errorf("got deployment_id %q, want the pushed deployment-2", got.DeploymentID.ValueString())
			}
		})
	}
}

// A push that creates its environment and then fails its wait still created a
// deployment, so state has to record it, or the next apply pushes the same source
// again. The environment it created still gets its promotion settings.
func TestModelResourceUpdatePushCreatesEnvironmentFailedWait(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
	model := managementapi.Model{
		Id: "model-1", Name: "whisper", TeamName: "Default Team", CreatedAt: testTimestamp(t),
	}
	failed := managementapi.Deployment{
		Id: "deployment-2", ModelId: "model-1", CreatedAt: testTimestamp(t),
		Status: managementapi.DeploymentStatus_BUILD_FAILED,
	}
	production := testAPIEnvironment(t, "production", 1)
	staging := testAPIEnvironment(t, "staging", 0)

	var fake *fakeAPI
	pushRoute := "/v1/models/model-1/deployments"
	r, apiFake, modelSchema := testModelResource(t, map[string]any{
		"GET /v1/models/model-1/environments": func() any {
			environments := []managementapi.Environment{production}
			if len(fake.requestsTo("POST", pushRoute)) > 0 {
				environments = append(environments, staging)
			}
			return managementapi.Environments{Environments: environments}
		},
		"PATCH /v1/models/model-1/environments/staging": managementapi.UpdateAutoscalingSettingsResponse{
			Status: managementapi.UpdateAutoscalingSettingsStatus_ACCEPTED,
		},
		"POST /v1/prepare_model_upload":                   managementapi.PrepareModelUploadResponse{},
		"POST " + pushRoute:                               managementapi.CreatedModelDeployment{Model: model, Deployment: failed},
		"GET /v1/models/model-1/deployments/deployment-2": failed,
	})
	fake = apiFake

	push := modelPushModel{
		ConfigDir:   types.StringValue(dir),
		SourceHash:  types.StringValue("hash-pushed"),
		Environment: types.StringValue("staging"),
		Wait:        types.BoolValue(true),
	}
	prior := modelResourceModel{
		ID:                            types.StringValue("model-1"),
		Name:                          types.StringValue("whisper"),
		CreatedAt:                     types.StringValue("2026-08-19T12:00:00Z"),
		DeletionProtection:            types.BoolValue(true),
		EnvironmentDeletionProtection: types.BoolValue(true),
		DeploymentID:                  types.StringValue("deployment-1"),
		Push:                          testModelPushObject(t, push),
		Environments:                  testModelEnvironments(t, map[string]modelEnvironmentModel{}),
	}
	planned := prior
	push.SourceHash = types.StringValue("hash-edited")
	planned.Push = testModelPushObject(t, push)
	planned.DeploymentID = types.StringUnknown()
	planned.Environments = testModelEnvironments(t, map[string]modelEnvironmentModel{
		"staging": testPushSettingsEnvironment(t, 2),
	})

	priorValue := testModelValue(t, modelSchema, prior)
	resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: modelSchema, Raw: priorValue}}
	r.Update(t.Context(), fwresource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: modelSchema, Raw: testModelValue(t, modelSchema, planned)},
		State: tfsdk.State{Schema: modelSchema, Raw: priorValue},
	}, resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("got no error for a deployment that failed to build, want one")
	}

	var got modelResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.DeploymentID.ValueString() != "deployment-2" {
		t.Errorf("got deployment_id %q, want the pushed deployment-2", got.DeploymentID.ValueString())
	}
	gotPush, _, diags := modelPushEntry(t.Context(), got.Push)
	if diags.HasError() {
		t.Fatalf("reading push from state: %v", diags)
	}
	if gotPush.SourceHash.ValueString() != "hash-edited" {
		t.Errorf("got source_hash %q, want the pushed hash-edited, or the next apply pushes it again",
			gotPush.SourceHash.ValueString())
	}
	if writes := testPushEnvironmentWrites(t, fake, "staging"); !reflect.DeepEqual(writes, [][]string{{"promotion_settings"}}) {
		t.Errorf("got staging writes %v, want its promotion settings written after the push", writes)
	}
	entries, diags := modelEnvironmentEntries(t.Context(), got.Environments)
	if diags.HasError() {
		t.Fatalf("reading environments from state: %v", diags)
	}
	if _, ok := entries["staging"]; !ok {
		t.Error("got no staging in state, want the environment the push created")
	}
}

// The push that creates a model creates the environment it lands in too, so that
// environment's settings all go with it, its promotion settings as the override.
// Those are written to the environment after, so later promotions use them.
func TestModelResourceCreatePushSettings(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		pushEnv              string
		override             bool
		wantProductionWrites [][]string
		wantPushSettings     []string
		wantOverride         map[string]any
		wantWarning          bool
	}{
		{
			name:                 "push into configured environment",
			pushEnv:              "production",
			wantProductionWrites: [][]string{{"promotion_settings"}},
			wantPushSettings:     append([]string{"promotion_settings_override"}, testPushCarriedSettings...),
			wantOverride:         map[string]any{"redeploy_on_promotion": true},
		},
		{
			name:                 "push into configured environment with override",
			pushEnv:              "production",
			override:             true,
			wantProductionWrites: [][]string{{"promotion_settings"}},
			wantPushSettings:     append([]string{"promotion_settings_override"}, testPushCarriedSettings...),
			wantOverride:         map[string]any{"ramp_up_duration_seconds": float64(60)},
		},
		{
			name:                 "push into unconfigured environment",
			pushEnv:              "staging",
			wantProductionWrites: [][]string{testPushAllEnvironmentSettings},
			wantWarning:          true,
		},
		{
			name:                 "push without environment",
			wantProductionWrites: [][]string{testPushAllEnvironmentSettings},
			wantWarning:          true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})
			production := testAPIEnvironment(t, "production", 1)
			production.InProgressPromotion = &managementapi.InProgressPromotion{Status: "RELEASING"}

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
					},
				},
				"GET /v1/models/model-1/environments": managementapi.Environments{
					Environments: []managementapi.Environment{production},
				},
				"PATCH /v1/models/model-1/environments/production": managementapi.UpdateAutoscalingSettingsResponse{
					Status: managementapi.UpdateAutoscalingSettingsStatus_ACCEPTED,
				},
				"GET /v1/models/model-1/environments/production": production,
			})

			push := modelPushModel{
				ConfigDir:  types.StringValue(dir),
				SourceHash: types.StringValue("hash-local"),
			}
			if tc.pushEnv != "" {
				push.Environment = types.StringValue(tc.pushEnv)
			}
			if tc.override {
				push.PromotionOverride = testModelObject(t, modelPromotionSchemaAttributes(false), &modelPromotionModel{
					RampUpDurationSeconds: types.Int64Value(60),
					RollingDeploy:         types.ObjectNull(attrTypesOf(modelRollingDeploySchemaAttributes(false))),
				})
			}
			plan := tfsdk.Plan{Schema: modelSchema, Raw: testModelPlanValue(t, modelSchema, modelResourceModel{
				Name:                          types.StringValue("whisper"),
				DeletionProtection:            types.BoolValue(true),
				EnvironmentDeletionProtection: types.BoolValue(true),
				Push:                          testModelPushObject(t, push),
				Environments: testModelEnvironments(t, map[string]modelEnvironmentModel{
					"production": testPushSettingsEnvironment(t, 3),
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
			body := testPushPayload(t, creates[0].Body)
			if got := testPushSettingKeys(body); !reflect.DeepEqual(got, testSorted(tc.wantPushSettings)) {
				t.Errorf("got push settings %v, want %v", got, testSorted(tc.wantPushSettings))
			}
			if tc.wantOverride != nil && !reflect.DeepEqual(body["promotion_settings_override"], tc.wantOverride) {
				t.Errorf("got promotion override %v, want %v", body["promotion_settings_override"], tc.wantOverride)
			}

			productionWrites := testPushEnvironmentWrites(t, fake, "production")
			if !reflect.DeepEqual(productionWrites, tc.wantProductionWrites) {
				t.Errorf("got production writes %v, want %v", productionWrites, tc.wantProductionWrites)
			}

			gotWarning := len(resp.Diagnostics.Warnings()) > 0
			if gotWarning != tc.wantWarning {
				t.Errorf("got warnings %v, want a promotion-in-progress warning: %v",
					resp.Diagnostics.Warnings(), tc.wantWarning)
			}
		})
	}
}

// testPushAllEnvironmentSettings is every setting an environment write can carry.
var testPushAllEnvironmentSettings = []string{
	"autoscaling_schedule_settings", "autoscaling_settings", "promotion_settings", "request_backpressure_settings",
}

// testPushCarriedSettings is what a push carries for the environment it lands in.
var testPushCarriedSettings = []string{
	"autoscaling_schedule_settings", "autoscaling_settings", "request_backpressure_settings",
}

// testPushSettingsEnvironment changes every setting from what testAPIEnvironment
// reports: min_replica, a backpressure policy, a schedule, and
// redeploy_on_promotion.
func testPushSettingsEnvironment(t *testing.T, minReplica int64) modelEnvironmentModel {
	t.Helper()

	return modelEnvironmentModel{
		Autoscaling: testModelObject(t, modelAutoscalingSchemaAttributes(), &modelAutoscalingModel{
			MinReplica: types.Int64Value(minReplica),
		}),
		Promotion: testModelObject(t, modelPromotionSchemaAttributes(true), &modelPromotionModel{
			RedeployOnPromotion: types.BoolValue(true),
			RollingDeploy:       types.ObjectNull(attrTypesOf(modelRollingDeploySchemaAttributes(true))),
		}),
		RequestBackpressure: testModelObject(t, modelRequestBackpressureSchemaAttributes(),
			&modelRequestBackpressureModel{Policy: types.StringValue("REJECT_ON_FULL")}),
		AutoscalingSchedules: testScheduleCollection(t, types.StringValue("UTC"),
			map[string]modelAutoscalingScheduleModel{"nightly": testDailySchedule(t, 2)}),
	}
}

// testPushEnvironmentWrites lists, in order, the settings each create or update
// of one environment carried.
func testPushEnvironmentWrites(t *testing.T, fake *fakeAPI, name string) [][]string {
	t.Helper()

	var writes [][]string
	for _, request := range fake.requests {
		isCreate := request.Method == "POST" && request.Path == "/v1/models/model-1/environments"
		isUpdate := request.Method == "PATCH" && request.Path == "/v1/models/model-1/environments/"+name
		if !isCreate && !isUpdate {
			continue
		}
		body := testJSONObject(t, request.Body)
		if isCreate && body["name"] != name {
			continue
		}
		var keys []string
		for key := range body {
			if key != "name" {
				keys = append(keys, key)
			}
		}
		writes = append(writes, testSorted(keys))
	}
	return writes
}

// testPushSettingKeys lists the environment settings a push request carries.
func testPushSettingKeys(body map[string]any) []string {
	keys := []string{}
	for _, key := range []string{
		"autoscaling_schedule_settings", "autoscaling_settings", "promotion_settings_override",
		"request_backpressure_settings",
	} {
		if _, ok := body[key]; ok {
			keys = append(keys, key)
		}
	}
	return keys
}

// testPushPayload extracts the deployment payload a push request nests under its
// source.
func testPushPayload(t *testing.T, body string) map[string]any {
	t.Helper()

	source, _ := testJSONObject(t, body)["source"].(map[string]any)
	payload, ok := source["deployment"].(map[string]any)
	if !ok {
		t.Fatalf("got push body %q, want a source.deployment payload", body)
	}
	return payload
}

func testRequestIndex(fake *fakeAPI, method, path string) int {
	for i, request := range fake.requests {
		if request.Method == method && request.Path == path {
			return i
		}
	}
	return -1
}

func testJSONObject(t *testing.T, body string) map[string]any {
	t.Helper()

	var object map[string]any
	if err := json.Unmarshal([]byte(body), &object); err != nil {
		t.Fatalf("decoding request body %q: %v", body, err)
	}
	return object
}

func testSorted(values []string) []string {
	sorted := append([]string{}, values...)
	sort.Strings(sorted)
	if sorted == nil {
		return []string{}
	}
	return sorted
}
