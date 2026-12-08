package provider

import (
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	fwschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestTeamUserResourceSchema(t *testing.T) {
	resp := &fwresource.SchemaResponse{}
	newTeamUserResource().Schema(t.Context(), fwresource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestTeamUserResourceValidateConfig(t *testing.T) {
	tests := []struct {
		name      string
		userID    any
		userEmail any
		wantError bool
	}{
		{name: "UserID", userID: "user-1"},
		{name: "UserEmail", userEmail: "alice@example.com"},
		{name: "Both", userID: "user-1", userEmail: "alice@example.com", wantError: true},
		{name: "Neither", wantError: true},
		// Either may still resolve to null, so the check waits for apply.
		{name: "BothUnknown", userID: tftypes.UnknownValue, userEmail: tftypes.UnknownValue},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, teamUserSchema, objectType := teamUserTestResource(t, nil)

			values := teamUserTestValues()
			values["user_id"] = tftypes.NewValue(tftypes.String, test.userID)
			values["user_email"] = tftypes.NewValue(tftypes.String, test.userEmail)

			resp := &fwresource.ValidateConfigResponse{}
			r.ValidateConfig(t.Context(), fwresource.ValidateConfigRequest{
				Config: tfsdk.Config{Schema: teamUserSchema, Raw: tftypes.NewValue(objectType, values)},
			}, resp)

			if resp.Diagnostics.HasError() != test.wantError {
				t.Errorf("got diagnostics %v, want error %v", resp.Diagnostics, test.wantError)
			}
		})
	}
}

func TestTeamUserResourceCreate(t *testing.T) {
	email := "alice@example.com"
	tests := []struct {
		name       string
		userID     any
		userEmail  any
		wantLookup bool
	}{
		{name: "ByEmailResolvesID", userID: tftypes.UnknownValue, userEmail: email, wantLookup: true},
		{name: "ByID", userID: "user-1", userEmail: tftypes.UnknownValue},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, teamUserSchema, objectType := teamUserTestResource(t, map[string]any{
				"GET /v1/users": managementapi.UsersResponse{Items: []managementapi.UserInfo{
					{UserId: "user-1", Email: &email},
				}},
				"POST /v1/teams/team-1/users": teamUserTestTeamUser(managementapi.TeamRole_TEAM_MEMBER),
			})

			values := teamUserTestValues()
			values["user_id"] = tftypes.NewValue(tftypes.String, test.userID)
			values["user_email"] = tftypes.NewValue(tftypes.String, test.userEmail)
			planRaw := tftypes.NewValue(objectType, values)

			resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: teamUserSchema, Raw: planRaw}}
			r.Create(t.Context(), fwresource.CreateRequest{Plan: tfsdk.Plan{Schema: teamUserSchema, Raw: planRaw}}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
			}

			lookups := fake.requestsTo("GET", "/v1/users")
			if (len(lookups) == 1) != test.wantLookup {
				t.Errorf("got %d user lookups, want lookup %v", len(lookups), test.wantLookup)
			}
			if test.wantLookup && lookups[0].Query.Get("email") != email {
				t.Errorf("got lookup by email %q, want %q", lookups[0].Query.Get("email"), email)
			}
			posts := fake.requestsTo("POST", "/v1/teams/team-1/users")
			if len(posts) != 1 {
				t.Fatalf("got %d POSTs, want 1", len(posts))
			}
			for _, want := range []string{`"user_id":"user-1"`, `"team_role":"TEAM_MEMBER"`} {
				if !strings.Contains(posts[0].Body, want) {
					t.Errorf("got POST body %q, want it to carry %s", posts[0].Body, want)
				}
			}

			var got teamUserResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading resulting state: %v", diags)
			}
			if got.UserID.ValueString() != "user-1" || got.UserEmail.ValueString() != email {
				t.Errorf("got user %q <%s>, want user-1 <%s>", got.UserID.ValueString(), got.UserEmail.ValueString(), email)
			}
		})
	}
}

func TestTeamUserResourceRead(t *testing.T) {
	tests := []struct {
		name      string
		responses map[string]any
		wantGone  bool
	}{
		{
			name: "RefreshesRole",
			responses: map[string]any{
				"GET /v1/teams/team-1/users/user-1": teamUserTestTeamUser(managementapi.TeamRole_TEAM_ADMIN),
			},
		},
		{
			// Access only through a directory group leaves nothing to manage.
			name: "NoDirectRoleLeavesState",
			responses: map[string]any{
				"GET /v1/teams/team-1/users/user-1": func() managementapi.TeamUser {
					teamUser := teamUserTestTeamUser(managementapi.TeamRole_TEAM_ADMIN)
					teamUser.DirectTeamRole = nil
					return teamUser
				}(),
			},
			wantGone: true,
		},
		// An unlisted route answers 404, as a user with no access does.
		{name: "NoAccessLeavesState", wantGone: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, teamUserSchema, objectType := teamUserTestResource(t, test.responses)

			// Only the IDs are set, as an import leaves them.
			values := teamUserTestValues()
			values["user_id"] = tftypes.NewValue(tftypes.String, "user-1")
			values["user_email"] = tftypes.NewValue(tftypes.String, nil)
			values["team_role"] = tftypes.NewValue(tftypes.String, nil)
			stateRaw := tftypes.NewValue(objectType, values)

			resp := &fwresource.ReadResponse{State: tfsdk.State{Schema: teamUserSchema, Raw: stateRaw}}
			r.Read(t.Context(), fwresource.ReadRequest{State: tfsdk.State{Schema: teamUserSchema, Raw: stateRaw}}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
			}
			if test.wantGone {
				if !resp.State.Raw.IsNull() {
					t.Error("got a populated state, want it removed")
				}
				return
			}

			var got teamUserResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading resulting state: %v", diags)
			}
			if got.TeamRole.ValueString() != "TEAM_ADMIN" {
				t.Errorf("got team_role %q, want TEAM_ADMIN", got.TeamRole.ValueString())
			}
			if got.UserEmail.ValueString() != "alice@example.com" {
				t.Errorf("got user_email %q, want alice@example.com", got.UserEmail.ValueString())
			}
		})
	}
}

func TestTeamUserResourceUpdateChangesRole(t *testing.T) {
	r, fake, teamUserSchema, objectType := teamUserTestResource(t, map[string]any{
		"PATCH /v1/teams/team-1/users/user-1": teamUserTestTeamUser(managementapi.TeamRole_TEAM_ADMIN),
	})

	stateValues := teamUserTestValues()
	stateValues["user_id"] = tftypes.NewValue(tftypes.String, "user-1")
	stateRaw := tftypes.NewValue(objectType, stateValues)
	planValues := teamUserTestValues()
	planValues["user_id"] = tftypes.NewValue(tftypes.String, "user-1")
	planValues["team_role"] = tftypes.NewValue(tftypes.String, "TEAM_ADMIN")
	planRaw := tftypes.NewValue(objectType, planValues)

	resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: teamUserSchema, Raw: stateRaw}}
	r.Update(t.Context(), fwresource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: teamUserSchema, Raw: planRaw},
		State: tfsdk.State{Schema: teamUserSchema, Raw: stateRaw},
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}

	patches := fake.requestsTo("PATCH", "/v1/teams/team-1/users/user-1")
	if len(patches) != 1 || !strings.Contains(patches[0].Body, `"team_role":"TEAM_ADMIN"`) {
		t.Errorf("got PATCHes %v, want one setting TEAM_ADMIN", patches)
	}
}

func TestTeamUserResourceDeleteToleratesMissing(t *testing.T) {
	// An unlisted route answers 404, as a role already removed does.
	r, fake, teamUserSchema, objectType := teamUserTestResource(t, nil)

	values := teamUserTestValues()
	values["user_id"] = tftypes.NewValue(tftypes.String, "user-1")
	stateRaw := tftypes.NewValue(objectType, values)

	resp := &fwresource.DeleteResponse{State: tfsdk.State{Schema: teamUserSchema, Raw: stateRaw}}
	r.Delete(t.Context(), fwresource.DeleteRequest{State: tfsdk.State{Schema: teamUserSchema, Raw: stateRaw}}, resp)

	if resp.Diagnostics.HasError() {
		t.Errorf("got diagnostics %v, want none", resp.Diagnostics)
	}
	if deletes := fake.requestsTo("DELETE", "/v1/teams/team-1/users/user-1"); len(deletes) != 1 {
		t.Errorf("got %d DELETEs, want 1", len(deletes))
	}
}

func TestTeamUserResourceImportState(t *testing.T) {
	email := "alice@example.com"
	tests := []struct {
		name       string
		id         string
		wantError  bool
		wantLookup bool
	}{
		{name: "UserID", id: "team-1/user-1"},
		{name: "UserEmail", id: "team-1/" + email, wantLookup: true},
		{name: "NoSlash", id: "team-1", wantError: true},
		{name: "EmptyUser", id: "team-1/", wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, teamUserSchema, objectType := teamUserTestResource(t, map[string]any{
				"GET /v1/users": managementapi.UsersResponse{Items: []managementapi.UserInfo{
					{UserId: "user-1", Email: &email},
				}},
			})

			resp := &fwresource.ImportStateResponse{
				State: tfsdk.State{Schema: teamUserSchema, Raw: tftypes.NewValue(objectType, nil)},
			}
			r.ImportState(t.Context(), fwresource.ImportStateRequest{ID: test.id}, resp)

			if resp.Diagnostics.HasError() != test.wantError {
				t.Fatalf("got diagnostics %v, want error %v", resp.Diagnostics, test.wantError)
			}
			if lookups := fake.requestsTo("GET", "/v1/users"); (len(lookups) == 1) != test.wantLookup {
				t.Errorf("got %d user lookups, want lookup %v", len(lookups), test.wantLookup)
			}
			if test.wantError {
				return
			}

			var got teamUserResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading resulting state: %v", diags)
			}
			if got.TeamID.ValueString() != "team-1" || got.UserID.ValueString() != "user-1" {
				t.Errorf("got team_id %q user_id %q, want team-1 and user-1",
					got.TeamID.ValueString(), got.UserID.ValueString())
			}
		})
	}
}

func teamUserTestResource(t *testing.T, responses map[string]any) (*teamUserResource, *fakeAPI, fwschema.Schema, tftypes.Object) {
	t.Helper()

	r := newTeamUserResource().(*teamUserResource)
	fake, managementClient := newFakeAPI(t, responses)
	r.client = managementClient

	resp := &fwresource.SchemaResponse{}
	r.Schema(t.Context(), fwresource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	objectType, ok := resp.Schema.Type().TerraformType(t.Context()).(tftypes.Object)
	if !ok {
		t.Fatalf("got schema type %T, want tftypes.Object", resp.Schema.Type().TerraformType(t.Context()))
	}
	return r, fake, resp.Schema, objectType
}

// teamUserTestValues is a TEAM_MEMBER on team-1, for tests to adjust.
func teamUserTestValues() map[string]tftypes.Value {
	return map[string]tftypes.Value{
		"team_id":    tftypes.NewValue(tftypes.String, "team-1"),
		"user_id":    tftypes.NewValue(tftypes.String, nil),
		"user_email": tftypes.NewValue(tftypes.String, nil),
		"team_role":  tftypes.NewValue(tftypes.String, "TEAM_MEMBER"),
	}
}

// teamUserTestTeamUser is alice on team-1 with a direct team role.
func teamUserTestTeamUser(role managementapi.TeamRole) managementapi.TeamUser {
	email := "alice@example.com"
	return managementapi.TeamUser{
		TeamId:            "team-1",
		TeamName:          "ml",
		UserId:            "user-1",
		UserEmail:         &email,
		DirectTeamRole:    &role,
		EffectiveTeamRole: managementapi.TeamEffectiveRole(role),
	}
}
