package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	fwschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestTeamResourceSchema(t *testing.T) {
	resp := &fwresource.SchemaResponse{}
	newTeamResource().Schema(t.Context(), fwresource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestTeamResourceCreate(t *testing.T) {
	icon := "🧪"
	r, fake, teamSchema, objectType := teamTestResource(t, map[string]any{
		"POST /v1/teams": managementapi.Team{
			Id: "team-1", Name: "ml", Icon: &icon, CreatedAt: teamTestCreatedAt,
		},
	})

	values := teamTestValues()
	values["icon"] = tftypes.NewValue(tftypes.String, icon)
	planRaw := tftypes.NewValue(objectType, values)

	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: teamSchema, Raw: planRaw}}
	r.Create(t.Context(), fwresource.CreateRequest{Plan: tfsdk.Plan{Schema: teamSchema, Raw: planRaw}}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
	}

	posts := fake.requestsTo("POST", "/v1/teams")
	if len(posts) != 1 {
		t.Fatalf("got %d POSTs to /v1/teams, want 1", len(posts))
	}
	for _, want := range []string{`"name":"ml"`, `"icon":"🧪"`} {
		if !strings.Contains(posts[0].Body, want) {
			t.Errorf("got create body %q, want it to carry %s", posts[0].Body, want)
		}
	}

	var got teamResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	if got.ID.ValueString() != "team-1" {
		t.Errorf("got id %q, want %q", got.ID.ValueString(), "team-1")
	}
	if got.Default.ValueBool() {
		t.Error("got default true, want false")
	}
	if got.CreatedAt.ValueString() != "2026-08-19T12:00:00Z" {
		t.Errorf("got created_at %q, want %q", got.CreatedAt.ValueString(), "2026-08-19T12:00:00Z")
	}
}

func TestTeamResourceRead(t *testing.T) {
	icon := "🧪"
	tests := []struct {
		name      string
		responses map[string]any
		wantGone  bool
	}{
		{
			name: "RefreshesFromTeam",
			responses: map[string]any{
				"GET /v1/teams/team-1": managementapi.Team{
					Id: "team-1", Name: "renamed", Icon: &icon, Default: true, CreatedAt: teamTestCreatedAt,
				},
			},
		},
		{
			// An unlisted route answers 404, as a deleted team does.
			name:     "DeletedTeamLeavesState",
			wantGone: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, teamSchema, objectType := teamTestResource(t, test.responses)

			// Only id is set, as an import leaves it.
			values := teamTestValues()
			values["name"] = tftypes.NewValue(tftypes.String, nil)
			values["deletion_protection"] = tftypes.NewValue(tftypes.Bool, nil)
			values["id"] = tftypes.NewValue(tftypes.String, "team-1")
			stateRaw := tftypes.NewValue(objectType, values)

			resp := &fwresource.ReadResponse{State: tfsdk.State{Schema: teamSchema, Raw: stateRaw}}
			r.Read(t.Context(), fwresource.ReadRequest{State: tfsdk.State{Schema: teamSchema, Raw: stateRaw}}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
			}
			if test.wantGone {
				if !resp.State.Raw.IsNull() {
					t.Error("got a populated state for a deleted team, want it removed")
				}
				return
			}

			var got teamResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading resulting state: %v", diags)
			}
			if got.Name.ValueString() != "renamed" {
				t.Errorf("got name %q, want %q", got.Name.ValueString(), "renamed")
			}
			if got.Icon.ValueString() != icon {
				t.Errorf("got icon %q, want %q", got.Icon.ValueString(), icon)
			}
			if !got.Default.ValueBool() {
				t.Error("got default false, want true")
			}
			if !got.DeletionProtection.ValueBool() {
				t.Error("got deletion_protection false after import, want the default true")
			}
		})
	}
}

func TestTeamResourceUpdate(t *testing.T) {
	icon := "🧪"
	tests := []struct {
		name        string
		plan        func(map[string]tftypes.Value)
		wantPatch   bool
		wantBody    string
		wantMissing string
	}{
		{
			name:        "RenameSendsOnlyName",
			plan:        func(values map[string]tftypes.Value) { values["name"] = tftypes.NewValue(tftypes.String, "renamed") },
			wantPatch:   true,
			wantBody:    `"name":"renamed"`,
			wantMissing: `"icon"`,
		},
		{
			name:        "RemovingIconClearsIt",
			plan:        func(values map[string]tftypes.Value) { values["icon"] = tftypes.NewValue(tftypes.String, nil) },
			wantPatch:   true,
			wantBody:    `"icon":null`,
			wantMissing: `"name"`,
		},
		{
			name: "DeletionProtectionAloneCallsNothing",
			plan: func(values map[string]tftypes.Value) {
				values["deletion_protection"] = tftypes.NewValue(tftypes.Bool, false)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, teamSchema, objectType := teamTestResource(t, map[string]any{
				"PATCH /v1/teams/team-1": managementapi.Team{Id: "team-1", Name: "renamed", CreatedAt: teamTestCreatedAt},
			})

			stateValues := teamTestValues()
			stateValues["icon"] = tftypes.NewValue(tftypes.String, icon)
			stateValues["id"] = tftypes.NewValue(tftypes.String, "team-1")
			stateValues["default"] = tftypes.NewValue(tftypes.Bool, false)
			stateValues["created_at"] = tftypes.NewValue(tftypes.String, "2026-08-19T12:00:00Z")
			stateRaw := tftypes.NewValue(objectType, stateValues)

			planValues := teamTestValues()
			for name, value := range stateValues {
				planValues[name] = value
			}
			test.plan(planValues)
			planRaw := tftypes.NewValue(objectType, planValues)

			resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: teamSchema, Raw: stateRaw}}
			r.Update(t.Context(), fwresource.UpdateRequest{
				Plan:  tfsdk.Plan{Schema: teamSchema, Raw: planRaw},
				State: tfsdk.State{Schema: teamSchema, Raw: stateRaw},
			}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
			}

			patches := fake.requestsTo("PATCH", "/v1/teams/team-1")
			if !test.wantPatch {
				if len(patches) != 0 {
					t.Errorf("got %d PATCHes, want none", len(patches))
				}
				return
			}
			if len(patches) != 1 {
				t.Fatalf("got %d PATCHes, want 1", len(patches))
			}
			if !strings.Contains(patches[0].Body, test.wantBody) {
				t.Errorf("got PATCH body %q, want it to carry %s", patches[0].Body, test.wantBody)
			}
			if strings.Contains(patches[0].Body, test.wantMissing) {
				t.Errorf("got PATCH body %q, want it to leave out the unchanged %s", patches[0].Body, test.wantMissing)
			}
		})
	}
}

func TestTeamResourceDelete(t *testing.T) {
	tests := []struct {
		name       string
		protected  bool
		responses  map[string]any
		wantError  bool
		wantDelete bool
	}{
		{name: "ProtectedRefuses", protected: true, wantError: true},
		{
			name:       "UnprotectedDeletes",
			responses:  map[string]any{"DELETE /v1/teams/team-1": managementapi.TeamTombstone{Id: "team-1", Name: "ml"}},
			wantDelete: true,
		},
		// An unlisted route answers 404, as a team already deleted does.
		{name: "AlreadyDeletedSucceeds", wantDelete: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, teamSchema, objectType := teamTestResource(t, test.responses)

			values := teamTestValues()
			values["deletion_protection"] = tftypes.NewValue(tftypes.Bool, test.protected)
			values["id"] = tftypes.NewValue(tftypes.String, "team-1")
			stateRaw := tftypes.NewValue(objectType, values)

			resp := &fwresource.DeleteResponse{State: tfsdk.State{Schema: teamSchema, Raw: stateRaw}}
			r.Delete(t.Context(), fwresource.DeleteRequest{State: tfsdk.State{Schema: teamSchema, Raw: stateRaw}}, resp)

			if resp.Diagnostics.HasError() != test.wantError {
				t.Errorf("got diagnostics %v, want error %v", resp.Diagnostics, test.wantError)
			}
			if deletes := fake.requestsTo("DELETE", "/v1/teams/team-1"); (len(deletes) == 1) != test.wantDelete {
				t.Errorf("got %d DELETEs, want delete %v", len(deletes), test.wantDelete)
			}
		})
	}
}

var teamTestCreatedAt = time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)

func teamTestResource(t *testing.T, responses map[string]any) (*teamResource, *fakeAPI, fwschema.Schema, tftypes.Object) {
	t.Helper()

	r := newTeamResource().(*teamResource)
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

// teamTestValues is a new team named ml, for tests to adjust.
func teamTestValues() map[string]tftypes.Value {
	return map[string]tftypes.Value{
		"name":                tftypes.NewValue(tftypes.String, "ml"),
		"icon":                tftypes.NewValue(tftypes.String, nil),
		"deletion_protection": tftypes.NewValue(tftypes.Bool, true),
		"id":                  tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
		"default":             tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue),
		"created_at":          tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
	}
}
