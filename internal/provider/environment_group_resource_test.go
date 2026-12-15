package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestEnvironmentGroupResourceSchema(t *testing.T) {
	resp := &fwresource.SchemaResponse{}
	newEnvironmentGroupResource().Schema(t.Context(), fwresource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestEnvironmentGroupResourceCreatePatchesConfiguredValues(t *testing.T) {
	ctx := t.Context()
	r := newEnvironmentGroupResource()
	groupSchema, objectType := environmentGroupTestSchema(t, r)

	// The response lists admins beside the configured user, which must not reach state.
	fake, managementClient := newFakeAPI(t, map[string]any{
		"PATCH /v1/teams/team-ml/environment_groups/staging": managementapi.EnvironmentGroup{
			Name:     "staging",
			TeamId:   "team-ml",
			TeamName: "ml",
			ManageAccess: managementapi.EnvironmentGroupManageAccess{
				IsRestricted: true,
				Users: &[]managementapi.EnvironmentGroupUser{
					{UserId: "user-admin"},
					{UserId: "user-alice"},
				},
			},
		},
	})
	r.(*environmentGroupResource).client = managementClient

	plan := environmentGroupTestValue(objectType, "team-ml", nil, true, []string{"user-alice"})
	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: groupSchema, Raw: plan}}
	r.Create(ctx, fwresource.CreateRequest{Plan: tfsdk.Plan{Schema: groupSchema, Raw: plan}}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}
	patches := fake.requestsTo("PATCH", "/v1/teams/team-ml/environment_groups/staging")
	if len(patches) != 1 {
		t.Fatalf("got %d PATCHes, want 1", len(patches))
	}
	var body managementapi.UpdateEnvironmentGroupRequest
	if err := json.Unmarshal([]byte(patches[0].Body), &body); err != nil {
		t.Fatalf("decoding PATCH body: %v", err)
	}
	if body.ManageAccess == nil || !body.ManageAccess.IsRestricted ||
		body.ManageAccess.UserIds == nil || len(*body.ManageAccess.UserIds) != 1 ||
		(*body.ManageAccess.UserIds)[0] != "user-alice" {
		t.Errorf("got PATCH body %s, want restricted to user-alice", patches[0].Body)
	}

	var got environmentGroupResourceModel
	if diags := resp.State.Get(ctx, &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.TeamName.ValueString() != "ml" {
		t.Errorf("got team_name %q, want %q", got.TeamName.ValueString(), "ml")
	}
	if len(got.ManageAccess.UserIDs) != 1 || got.ManageAccess.UserIDs[0] != "user-alice" {
		t.Errorf("got user_ids %v, want [user-alice]", got.ManageAccess.UserIDs)
	}
}

func TestEnvironmentGroupResourceCreateMissingGroup(t *testing.T) {
	ctx := t.Context()
	r := newEnvironmentGroupResource()
	groupSchema, objectType := environmentGroupTestSchema(t, r)

	// No route is listed, so the PATCH answers 404 like a group that does not exist.
	_, managementClient := newFakeAPI(t, map[string]any{})
	r.(*environmentGroupResource).client = managementClient

	plan := environmentGroupTestValue(objectType, nil, nil, false, []string{})
	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: groupSchema, Raw: plan}}
	r.Create(ctx, fwresource.CreateRequest{Plan: tfsdk.Plan{Schema: groupSchema, Raw: plan}}, resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("got no error for a missing environment group, want one")
	}
	if summary := resp.Diagnostics.Errors()[0].Summary(); summary != "Environment group not found" {
		t.Errorf("got error summary %q, want %q", summary, "Environment group not found")
	}
}

func TestEnvironmentGroupResourceUpdatePatchesConfiguredValues(t *testing.T) {
	ctx := t.Context()
	r := newEnvironmentGroupResource()
	groupSchema, objectType := environmentGroupTestSchema(t, r)

	fake, managementClient := newFakeAPI(t, map[string]any{
		"PATCH /v1/environment_groups/staging": managementapi.EnvironmentGroup{
			Name:     "staging",
			TeamId:   "team-default",
			TeamName: "Default Team",
		},
	})
	r.(*environmentGroupResource).client = managementClient

	state := environmentGroupTestValue(objectType, nil, "Default Team", true, []string{"user-alice"})
	plan := environmentGroupTestValue(objectType, nil, "Default Team", false, []string{})
	resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: groupSchema, Raw: state}}
	r.Update(ctx, fwresource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: groupSchema, Raw: plan},
		State: tfsdk.State{Schema: groupSchema, Raw: state},
	}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}
	patches := fake.requestsTo("PATCH", "/v1/environment_groups/staging")
	if len(patches) != 1 {
		t.Fatalf("got %d PATCHes, want 1", len(patches))
	}
	// An empty user list is sent explicitly rather than omitted.
	if !strings.Contains(patches[0].Body, `"user_ids":[]`) || !strings.Contains(patches[0].Body, `"is_restricted":false`) {
		t.Errorf("got PATCH body %s, want unrestricted with empty user_ids", patches[0].Body)
	}

	var got environmentGroupResourceModel
	if diags := resp.State.Get(ctx, &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.ManageAccess.IsRestricted.ValueBool() {
		t.Error("got is_restricted true in state, want false")
	}
}

func TestEnvironmentGroupResourceUpdateKeepsPlannedTeamName(t *testing.T) {
	ctx := t.Context()
	r := newEnvironmentGroupResource()
	groupSchema, objectType := environmentGroupTestSchema(t, r)

	// The team was renamed earlier in the same apply, after the plan was made.
	_, managementClient := newFakeAPI(t, map[string]any{
		"PATCH /v1/teams/team-ml/environment_groups/staging": managementapi.EnvironmentGroup{
			Name:     "staging",
			TeamId:   "team-ml",
			TeamName: "renamed-ml",
		},
	})
	r.(*environmentGroupResource).client = managementClient

	state := environmentGroupTestValue(objectType, "team-ml", "ml", true, []string{"user-alice"})
	plan := environmentGroupTestValue(objectType, "team-ml", "ml", false, []string{})
	resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: groupSchema, Raw: state}}
	r.Update(ctx, fwresource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: groupSchema, Raw: plan},
		State: tfsdk.State{Schema: groupSchema, Raw: state},
	}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}
	var got environmentGroupResourceModel
	if diags := resp.State.Get(ctx, &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.TeamName.ValueString() != "ml" {
		t.Errorf("got team_name %q, want planned %q", got.TeamName.ValueString(), "ml")
	}
}

func TestEnvironmentGroupResourceReadRefreshesTeamOnly(t *testing.T) {
	ctx := t.Context()
	r := newEnvironmentGroupResource()
	groupSchema, objectType := environmentGroupTestSchema(t, r)

	// The team was renamed, and the response lists an admin who is not configured.
	_, managementClient := newFakeAPI(t, map[string]any{
		"GET /v1/teams/team-ml/environment_groups/staging": managementapi.EnvironmentGroup{
			Name:     "staging",
			TeamId:   "team-ml",
			TeamName: "renamed-ml",
			ManageAccess: managementapi.EnvironmentGroupManageAccess{
				IsRestricted: true,
				Users: &[]managementapi.EnvironmentGroupUser{
					{UserId: "user-admin"},
					{UserId: "user-alice"},
				},
			},
		},
	})
	r.(*environmentGroupResource).client = managementClient

	state := tfsdk.State{
		Schema: groupSchema,
		Raw:    environmentGroupTestValue(objectType, "team-ml", "ml", true, []string{"user-alice"}),
	}
	resp := &fwresource.ReadResponse{State: state}
	r.Read(ctx, fwresource.ReadRequest{State: state}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}
	var got environmentGroupResourceModel
	if diags := resp.State.Get(ctx, &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.TeamName.ValueString() != "renamed-ml" {
		t.Errorf("got team_name %q, want %q", got.TeamName.ValueString(), "renamed-ml")
	}
	if len(got.ManageAccess.UserIDs) != 1 || got.ManageAccess.UserIDs[0] != "user-alice" {
		t.Errorf("got user_ids %v, want [user-alice]", got.ManageAccess.UserIDs)
	}
}

func TestEnvironmentGroupResourceDeleteMakesNoCalls(t *testing.T) {
	ctx := t.Context()
	r := newEnvironmentGroupResource()
	groupSchema, objectType := environmentGroupTestSchema(t, r)

	fake, managementClient := newFakeAPI(t, map[string]any{})
	r.(*environmentGroupResource).client = managementClient

	state := tfsdk.State{
		Schema: groupSchema,
		Raw:    environmentGroupTestValue(objectType, "team-ml", "ml", true, []string{"user-alice"}),
	}
	resp := &fwresource.DeleteResponse{State: state}
	r.Delete(ctx, fwresource.DeleteRequest{State: state}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}
	if len(fake.requests) != 0 {
		t.Errorf("got %d API requests, want none", len(fake.requests))
	}
}

func environmentGroupTestSchema(t *testing.T, r fwresource.Resource) (schema.Schema, tftypes.Object) {
	t.Helper()

	resp := &fwresource.SchemaResponse{}
	r.Schema(t.Context(), fwresource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	objectType, ok := resp.Schema.Type().TerraformType(t.Context()).(tftypes.Object)
	if !ok {
		t.Fatalf("got schema type %T, want tftypes.Object", resp.Schema.Type().TerraformType(t.Context()))
	}
	return resp.Schema, objectType
}

// environmentGroupTestValue builds a resource value for the "staging" group. A nil
// team ID or name is null.
func environmentGroupTestValue(objectType tftypes.Object, teamID, teamName any, isRestricted bool, userIDs []string) tftypes.Value {
	manageAccessType := objectType.AttributeTypes["manage_access"].(tftypes.Object)
	userIDValues := make([]tftypes.Value, len(userIDs))
	for i, userID := range userIDs {
		userIDValues[i] = tftypes.NewValue(tftypes.String, userID)
	}
	return tftypes.NewValue(objectType, map[string]tftypes.Value{
		"name":      tftypes.NewValue(tftypes.String, "staging"),
		"team_id":   tftypes.NewValue(tftypes.String, teamID),
		"team_name": tftypes.NewValue(tftypes.String, teamName),
		"manage_access": tftypes.NewValue(manageAccessType, map[string]tftypes.Value{
			"is_restricted": tftypes.NewValue(tftypes.Bool, isRestricted),
			"user_ids":      tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, userIDValues),
		}),
	})
}
