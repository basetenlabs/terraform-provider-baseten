package provider

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	testVolumePath         = "/v1/volumes/models/weights"
	testVolumePriorDigest  = "b3:1111111111111111111111111111111111111111111111111111111111111111"
	testVolumePushedDigest = "b3:2222222222222222222222222222222222222222222222222222222222222222"
)

func TestVolumeResourceSchema(t *testing.T) {
	resp := &fwresource.SchemaResponse{}
	newVolumeResource().Schema(t.Context(), fwresource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestVolumeResourceValidateConfig(t *testing.T) {
	tests := []struct {
		name    string
		hosting types.String
		tags    []string
		wantErr string
	}{
		{name: "Valid", hosting: types.StringValue("single-tenant"), tags: []string{"latest"}},
		{name: "UnknownHosting", hosting: types.StringValue("on-prem"), wantErr: "Invalid hosting"},
		{name: "HeadTag", hosting: types.StringNull(), tags: []string{"latest", "head"}, wantErr: "Reserved tag"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, volumeSchema, _ := testVolumeResource(t, nil)
			model := testVolumeModel(t, t.TempDir(), test.tags...)
			model.Hosting = test.hosting

			resp := &fwresource.ValidateConfigResponse{}
			r.ValidateConfig(t.Context(), fwresource.ValidateConfigRequest{
				Config: tfsdk.Config{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, model)},
			}, resp)

			got := testDiagnosticsText(resp.Diagnostics)
			if test.wantErr == "" && resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %s, want none", got)
			}
			if test.wantErr != "" && !strings.Contains(got, test.wantErr) {
				t.Fatalf("got diagnostics %q, want one containing %q", got, test.wantErr)
			}
		})
	}
}

func TestVolumeResourceModifyPlanDecidesPush(t *testing.T) {
	dir := testVolumeDir(t, map[string]string{"weights.bin": "v1"})
	hash, err := volumeDirHash(dir)
	if err != nil {
		t.Fatalf("hashing: %v", err)
	}

	tests := []struct {
		name string
		// edit changes the configuration from what produced the prior state.
		edit            func(t *testing.T, config *volumeResourceModel)
		wantPush        bool
		wantHashIs      string
		wantHashUnknown bool
	}{
		{name: "Unchanged", edit: func(*testing.T, *volumeResourceModel) {}, wantHashIs: hash},
		{
			name: "FileChanged",
			edit: func(t *testing.T, _ *volumeResourceModel) {
				if err := os.WriteFile(filepath.Join(dir, "weights.bin"), []byte("v2"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, "weights.bin"), []byte("v1"), 0o600) })
			},
			wantPush: true,
		},
		{
			name: "TriggersChanged",
			edit: func(t *testing.T, config *volumeResourceModel) {
				config.Push = testVolumePush(t, dir, types.StringNull(), map[string]string{"why": "rebuild"})
			},
			wantPush:   true,
			wantHashIs: hash,
		},
		{
			// A configured hash means the directory is never read, so a missing
			// one is not an error.
			name: "ConfiguredSourceHash",
			edit: func(t *testing.T, config *volumeResourceModel) {
				config.Push = testVolumePush(t, filepath.Join(dir, "missing"), types.StringValue("abc"), nil)
			},
			wantPush:   true,
			wantHashIs: "abc",
		},
		{
			// Unknown until apply, so the directory is not read either, and the
			// plan pushes.
			name: "UnknownSourceHash",
			edit: func(t *testing.T, config *volumeResourceModel) {
				config.Push = testVolumePush(t, filepath.Join(dir, "missing"), types.StringUnknown(), nil)
			},
			wantPush:        true,
			wantHashUnknown: true,
		},
		{
			name: "TagAddedOnly",
			edit: func(t *testing.T, config *volumeResourceModel) {
				config.Tags = testVolumeTagSet(t, "latest", "stable")
			},
			wantHashIs: hash,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, volumeSchema, _ := testVolumeResource(t, nil)

			state := testVolumeModel(t, dir, "latest")
			state.Push = testVolumePush(t, dir, types.StringValue(hash), nil)
			state.VersionRef = types.StringValue(volumeVersionRef("models", "weights", testVolumePriorDigest))
			state.Digest = types.StringValue(testVolumePriorDigest)
			state.Ref, state.TagRefs = volumePlannedRefs(state)

			config := testVolumeModel(t, dir, "latest")
			test.edit(t, &config)
			// The plan Terraform proposes keeps prior computed values only when
			// nothing changed, but ModifyPlan has to decide them regardless.
			proposed := config
			proposed.Ref, proposed.VersionRef, proposed.Digest = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()
			proposed.TagRefs = types.MapUnknown(types.StringType)

			planValue := testVolumeValue(t, volumeSchema, proposed)
			resp := &fwresource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: volumeSchema, Raw: planValue}}
			r.ModifyPlan(t.Context(), fwresource.ModifyPlanRequest{
				Config: tfsdk.Config{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, config)},
				Plan:   tfsdk.Plan{Schema: volumeSchema, Raw: planValue},
				State:  tfsdk.State{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, state)},
			}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %s, want none", testDiagnosticsText(resp.Diagnostics))
			}

			var planned volumeResourceModel
			if diags := resp.Plan.Get(t.Context(), &planned); diags.HasError() {
				t.Fatalf("reading plan: %v", diags)
			}
			if got := planned.VersionRef.IsUnknown(); got != test.wantPush {
				t.Errorf("got version_ref unknown %v, want %v (pushes)", got, test.wantPush)
			}
			if !test.wantPush && planned.VersionRef.ValueString() != state.VersionRef.ValueString() {
				t.Errorf("got version_ref %q, want the prior %q", planned.VersionRef.ValueString(), state.VersionRef.ValueString())
			}
			push := testVolumePushOf(t, planned)
			if test.wantHashIs != "" && push.SourceHash.ValueString() != test.wantHashIs {
				t.Errorf("got source_hash %q, want %q", push.SourceHash.ValueString(), test.wantHashIs)
			}
			if test.wantHashUnknown != push.SourceHash.IsUnknown() {
				t.Errorf("got source_hash %s, want unknown %v", push.SourceHash, test.wantHashUnknown)
			}
			if test.wantHashIs == "" && !test.wantHashUnknown && push.SourceHash.ValueString() == hash {
				t.Errorf("got source_hash %s, want a new known hash", push.SourceHash)
			}
			if planned.Ref.ValueString() != "bdn:models/weights" {
				t.Errorf("got ref %q, want bdn:models/weights", planned.Ref.ValueString())
			}
			if got := planned.TagRefs.Elements()["latest"]; got == nil || got.(types.String).ValueString() != "bdn:models/weights:latest" {
				t.Errorf("got tag_refs %v, want latest as bdn:models/weights:latest", planned.TagRefs)
			}
		})
	}
}

func TestVolumeResourceCreatePushesAndSetsExpiry(t *testing.T) {
	r, fake, volumeSchema, pushes := testVolumeResource(t, map[string]any{
		"PATCH " + testVolumePath: managementapi.PatchVolumeResponse{Namespace: "models", Volume: "weights"},
	})
	dir := testVolumeDir(t, map[string]string{"weights.bin": "v1"})

	plan := testVolumeModel(t, dir, "stable", "latest")
	plan.Hosting = types.StringValue("baseten-cloud")
	plan.ExpiresAt = timetypes.NewRFC3339ValueMust("2030-01-02T03:04:05Z")
	plan.Push = testVolumePush(t, dir, types.StringValue("hash-1"), nil)
	plan.Ref, plan.TagRefs = volumePlannedRefs(plan)
	plan.VersionRef, plan.Digest = types.StringUnknown(), types.StringUnknown()

	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: volumeSchema}}
	r.Create(t.Context(), fwresource.CreateRequest{
		Plan: tfsdk.Plan{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, plan)},
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("got diagnostics %s, want none", testDiagnosticsText(resp.Diagnostics))
	}

	if len(*pushes) != 1 {
		t.Fatalf("got %d pushes, want 1", len(*pushes))
	}
	push := (*pushes)[0]
	if push.Ref.String() != "bdn:models/weights" || push.SourceDir != dir || push.Hosting != client.VolumeHostingBasetenCloud {
		t.Errorf("got push of %s from %s in %q, want bdn:models/weights from %s in BASETEN_CLOUD",
			push.Ref, push.SourceDir, push.Hosting, dir)
	}
	if !slices.Equal(push.Tags, []string{"latest", "stable"}) {
		t.Errorf("got push tags %v, want [latest stable]", push.Tags)
	}

	patches := fake.requestsTo("PATCH", testVolumePath)
	if len(patches) != 1 {
		t.Fatalf("got %d PATCHes, want 1", len(patches))
	}
	body := testJSONObject(t, patches[0].Body)
	if body["expires_at"] != "2030-01-02T03:04:05Z" || body["hosting"] != "BASETEN_CLOUD" {
		t.Errorf("got PATCH body %s, want expires_at 2030-01-02T03:04:05Z and hosting BASETEN_CLOUD", patches[0].Body)
	}

	var got volumeResourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading state: %v", diags)
	}
	if got.Digest.ValueString() != testVolumePushedDigest {
		t.Errorf("got digest %q, want %q", got.Digest.ValueString(), testVolumePushedDigest)
	}
	if want := "bdn:models/weights@" + testVolumePushedDigest; got.VersionRef.ValueString() != want {
		t.Errorf("got version_ref %q, want %q", got.VersionRef.ValueString(), want)
	}
}

func TestVolumeResourceUpdate(t *testing.T) {
	tests := []struct {
		name       string
		push       bool
		wantPushed []string
		wantSet    []string
	}{
		// Without a push, added tags are set on the recorded version.
		{name: "TagsOnly", wantSet: []string{"c"}},
		// A push applies every planned tag with the new version, so none is set
		// separately.
		{name: "WithPush", push: true, wantPushed: []string{"b", "c"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, volumeSchema, pushes := testVolumeResource(t, map[string]any{
				"PATCH " + testVolumePath:              managementapi.PatchVolumeResponse{},
				"POST " + testVolumePath + "/tags":     managementapi.SetVolumeTagResponse{},
				"DELETE " + testVolumePath + "/tags/a": managementapi.DeleteVolumeTagResponse{},
			})
			dir := testVolumeDir(t, map[string]string{"weights.bin": "v1"})

			// A removed tag is deleted before any push, so a failed delete is
			// retried rather than forgotten once state records the new version.
			recordPush := r.push
			r.push = func(ctx context.Context, opts client.PushVolumeOptions) (*client.PushVolumeResult, error) {
				if len(fake.requestsTo("DELETE", testVolumePath+"/tags/a")) == 0 {
					t.Error("got push before deleting tag a, want the delete first")
				}
				return recordPush(ctx, opts)
			}

			state := testVolumeModel(t, dir, "a", "b")
			state.Push = testVolumePush(t, dir, types.StringValue("hash-1"), nil)
			state.ExpiresAt = timetypes.NewRFC3339ValueMust("2030-01-02T03:04:05Z")
			state.VersionRef = types.StringValue(volumeVersionRef("models", "weights", testVolumePriorDigest))
			state.Digest = types.StringValue(testVolumePriorDigest)
			state.Ref, state.TagRefs = volumePlannedRefs(state)

			plan := state
			plan.Tags = testVolumeTagSet(t, "b", "c")
			plan.ExpiresAt = timetypes.NewRFC3339Null()
			plan.Ref, plan.TagRefs = volumePlannedRefs(plan)
			if test.push {
				plan.Push = testVolumePush(t, dir, types.StringValue("hash-2"), nil)
				plan.VersionRef, plan.Digest = types.StringUnknown(), types.StringUnknown()
			}

			resp := &fwresource.UpdateResponse{State: tfsdk.State{Schema: volumeSchema}}
			r.Update(t.Context(), fwresource.UpdateRequest{
				Plan:  tfsdk.Plan{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, plan)},
				State: tfsdk.State{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, state)},
			}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %s, want none", testDiagnosticsText(resp.Diagnostics))
			}

			if !test.push && len(*pushes) != 0 {
				t.Errorf("got %d pushes, want none", len(*pushes))
			}
			if test.push && (len(*pushes) != 1 || !slices.Equal((*pushes)[0].Tags, test.wantPushed)) {
				t.Errorf("got pushes %+v, want one with tags %v", *pushes, test.wantPushed)
			}

			var set []string
			for _, request := range fake.requestsTo("POST", testVolumePath+"/tags") {
				body := testJSONObject(t, request.Body)
				if body["version"] != "@"+testVolumePriorDigest {
					t.Errorf("got tag set on %v, want @%s", body["version"], testVolumePriorDigest)
				}
				set = append(set, body["tag"].(string))
			}
			if !slices.Equal(set, test.wantSet) {
				t.Errorf("got tags set %v, want %v", set, test.wantSet)
			}
			if deletes := fake.requestsTo("DELETE", testVolumePath+"/tags/a"); len(deletes) != 1 {
				t.Errorf("got %d deletes of tag a, want 1", len(deletes))
			}

			patches := fake.requestsTo("PATCH", testVolumePath)
			if len(patches) != 1 || !strings.Contains(patches[0].Body, `"expires_at":null`) {
				t.Errorf("got PATCHes %+v, want one clearing expires_at", patches)
			}

			var got volumeResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading state: %v", diags)
			}
			wantDigest := testVolumePriorDigest
			if test.push {
				wantDigest = testVolumePushedDigest
			}
			if got.Digest.ValueString() != wantDigest {
				t.Errorf("got digest %q, want %q", got.Digest.ValueString(), wantDigest)
			}
			if tags, _ := volumeTags(t.Context(), got.Tags); !slices.Equal(tags, []string{"b", "c"}) {
				t.Errorf("got tags %v, want [b c]", tags)
			}
		})
	}
}

func TestVolumeResourceRead(t *testing.T) {
	expiresAt := time.Date(2031, 5, 6, 7, 8, 9, 0, time.UTC)
	versionPath := testVolumePath + "/versions/@" + testVolumePriorDigest

	tests := []struct {
		name            string
		responses       map[string]any
		wantRemoved     bool
		wantTags        []string
		wantHashCleared bool
	}{
		{name: "VolumeGone", responses: map[string]any{}, wantRemoved: true},
		{
			name:        "VersionGone",
			responses:   map[string]any{"GET " + testVolumePath: managementapi.Volume{}},
			wantRemoved: true,
		},
		{
			// Still restorable, so it stays, with the hash cleared so the plan
			// pushes and the digest kept for that push to restore.
			name: "VersionTombstoned",
			responses: map[string]any{
				"GET " + testVolumePath: managementapi.Volume{ExpiresAt: &expiresAt},
				"GET " + versionPath:    managementapi.VolumeVersionDetail{Lifecycle: "TOMBSTONED", Tags: []string{"a"}},
			},
			wantTags:        []string{},
			wantHashCleared: true,
		},
		{
			// Tag a moved elsewhere, so it is dropped for the plan to set again.
			// Tag z is on the version but not configured, so it is not reported.
			name: "TagMoved",
			responses: map[string]any{
				"GET " + testVolumePath: managementapi.Volume{ExpiresAt: &expiresAt},
				"GET " + versionPath:    managementapi.VolumeVersionDetail{Lifecycle: "ALIVE", Tags: []string{"b", "z"}},
			},
			wantTags: []string{"b"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, volumeSchema, _ := testVolumeResource(t, test.responses)

			state := testVolumeModel(t, t.TempDir(), "a", "b")
			state.Push = testVolumePush(t, t.TempDir(), types.StringValue("hash-1"), nil)
			state.VersionRef = types.StringValue(volumeVersionRef("models", "weights", testVolumePriorDigest))
			state.Digest = types.StringValue(testVolumePriorDigest)
			state.Ref, state.TagRefs = volumePlannedRefs(state)

			stateValue := testVolumeValue(t, volumeSchema, state)
			resp := &fwresource.ReadResponse{State: tfsdk.State{Schema: volumeSchema, Raw: stateValue}}
			r.Read(t.Context(), fwresource.ReadRequest{State: tfsdk.State{Schema: volumeSchema, Raw: stateValue}}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %s, want none", testDiagnosticsText(resp.Diagnostics))
			}

			if test.wantRemoved {
				if !resp.State.Raw.IsNull() {
					t.Fatal("got resource kept in state, want it removed")
				}
				return
			}
			var got volumeResourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading state: %v", diags)
			}
			if tags, _ := volumeTags(t.Context(), got.Tags); !slices.Equal(tags, test.wantTags) {
				t.Errorf("got tags %v, want %v", tags, test.wantTags)
			}
			if len(got.TagRefs.Elements()) != len(test.wantTags) {
				t.Errorf("got tag_refs %v, want only %v", got.TagRefs, test.wantTags)
			}
			if gotExpiry, _ := got.ExpiresAt.ValueRFC3339Time(); !gotExpiry.Equal(expiresAt) {
				t.Errorf("got expires_at %s, want %s", got.ExpiresAt, expiresAt)
			}
			if got := testVolumePushOf(t, got).SourceHash.IsNull(); got != test.wantHashCleared {
				t.Errorf("got source_hash cleared %v, want %v", got, test.wantHashCleared)
			}
			if got.Digest.ValueString() != testVolumePriorDigest {
				t.Errorf("got digest %q, want the prior %q kept", got.Digest.ValueString(), testVolumePriorDigest)
			}
		})
	}
}

func TestVolumeResourcePushRestoresDeletedVersion(t *testing.T) {
	restorePath := testVolumePath + "/versions/@" + testVolumePriorDigest + "/restore"
	tests := []struct {
		name string
		// restoreDigest is the digest state recorded, empty on a create.
		restoreDigest string
		wantRestores  int
		wantPushes    int
		wantErr       string
	}{
		{name: "RestoresAndRetries", restoreDigest: testVolumePriorDigest, wantRestores: 1, wantPushes: 2},
		{name: "NothingToRestore", wantPushes: 1, wantErr: "baseten volume restore"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, _, pushes := testVolumeResource(t, map[string]any{
				"POST " + restorePath: managementapi.RestoreVolumeVersionResponse{},
			})
			recordPush := r.push
			r.push = func(ctx context.Context, opts client.PushVolumeOptions) (*client.PushVolumeResult, error) {
				result, _ := recordPush(ctx, opts)
				if len(fake.requestsTo("POST", restorePath)) == 0 {
					return nil, &client.VolumeError{Reason: volumeReasonInvalidLifecycle, Message: "version is deleted"}
				}
				return result, nil
			}

			model := testVolumeModel(t, t.TempDir())
			model.Push = testVolumePush(t, t.TempDir(), types.StringValue("hash-1"), nil)
			diags := r.pushVolume(t.Context(), &model, test.restoreDigest)

			got := testDiagnosticsText(diags)
			if test.wantErr == "" && diags.HasError() {
				t.Fatalf("got diagnostics %s, want none", got)
			}
			if test.wantErr != "" && !strings.Contains(got, test.wantErr) {
				t.Fatalf("got diagnostics %q, want one containing %q", got, test.wantErr)
			}
			if restores := fake.requestsTo("POST", restorePath); len(restores) != test.wantRestores {
				t.Errorf("got %d restores, want %d", len(restores), test.wantRestores)
			}
			if len(*pushes) != test.wantPushes {
				t.Errorf("got %d pushes, want %d", len(*pushes), test.wantPushes)
			}
			if test.wantErr == "" && model.Digest.ValueString() != testVolumePushedDigest {
				t.Errorf("got digest %q, want %q", model.Digest.ValueString(), testVolumePushedDigest)
			}
		})
	}
}

func TestVolumeResourceDelete(t *testing.T) {
	tests := []struct {
		name        string
		protection  bool
		wantDeletes int
	}{
		{name: "Protected", protection: true},
		{name: "Unprotected", wantDeletes: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, fake, volumeSchema, _ := testVolumeResource(t, map[string]any{
				"DELETE " + testVolumePath: managementapi.DeleteVolumeResponse{},
			})
			state := testVolumeModel(t, t.TempDir())
			state.DeletionProtection = types.BoolValue(test.protection)
			state.Hosting = types.StringValue("self-hosted")

			resp := &fwresource.DeleteResponse{}
			r.Delete(t.Context(), fwresource.DeleteRequest{
				State: tfsdk.State{Schema: volumeSchema, Raw: testVolumeValue(t, volumeSchema, state)},
			}, resp)

			if got := resp.Diagnostics.HasError(); got != test.protection {
				t.Errorf("got error %v, want %v: %s", got, test.protection, testDiagnosticsText(resp.Diagnostics))
			}
			deletes := fake.requestsTo("DELETE", testVolumePath)
			if len(deletes) != test.wantDeletes {
				t.Fatalf("got %d deletes, want %d", len(deletes), test.wantDeletes)
			}
			if test.wantDeletes > 0 && testJSONObject(t, deletes[0].Body)["hosting"] != "SELF_HOSTED" {
				t.Errorf("got delete body %s, want hosting SELF_HOSTED", deletes[0].Body)
			}
		})
	}
}

func TestVolumeDirHash(t *testing.T) {
	base := map[string]string{"a.txt": "a", "sub/b.txt": "b"}
	hashOf := func(t *testing.T, dir string) string {
		t.Helper()
		hash, err := volumeDirHash(dir)
		if err != nil {
			t.Fatalf("hashing: %v", err)
		}
		return hash
	}
	want := hashOf(t, testVolumeDir(t, base))

	// The same contents at another path hash the same.
	if got := hashOf(t, testVolumeDir(t, base)); got != want {
		t.Errorf("got %s for identical contents elsewhere, want %s", got, want)
	}

	// A symlinked root hashes what it points at.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(testVolumeDir(t, base), link); err != nil {
		t.Fatal(err)
	}
	if got := hashOf(t, link); got != want {
		t.Errorf("got %s through a symlinked root, want %s", got, want)
	}

	edits := map[string]func(t *testing.T, dir string){
		"Content": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"Mode": func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "a.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"FileSetuid": func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "a.txt"), 0o644|fs.ModeSetuid); err != nil {
				t.Fatal(err)
			}
		},
		"DirSticky": func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "sub"), 0o755|fs.ModeSticky); err != nil {
				t.Fatal(err)
			}
		},
		"Rename": func(t *testing.T, dir string) {
			if err := os.Rename(filepath.Join(dir, "a.txt"), filepath.Join(dir, "c.txt")); err != nil {
				t.Fatal(err)
			}
		},
		"EmptyDir": func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"Symlink": func(t *testing.T, dir string) {
			if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			dir := testVolumeDir(t, base)
			edit(t, dir)
			if got := hashOf(t, dir); got == want {
				t.Errorf("got an unchanged hash after the edit, want a different one")
			}
		})
	}
}

// testVolumeResource builds a resource against a fake API, with pushes recorded
// rather than sent. Every push publishes testVolumePushedDigest, so it is
// distinguishable from the testVolumePriorDigest a test's state starts from.
func testVolumeResource(
	t *testing.T,
	responses map[string]any,
) (*volumeResource, *fakeAPI, schema.Schema, *[]client.PushVolumeOptions) {
	t.Helper()

	r := newVolumeResource().(*volumeResource)
	schemaResp := &fwresource.SchemaResponse{}
	r.Schema(t.Context(), fwresource.SchemaRequest{}, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", schemaResp.Diagnostics)
	}

	fake, managementClient := newFakeAPI(t, responses)
	r.client = managementClient
	pushes := &[]client.PushVolumeOptions{}
	r.push = func(ctx context.Context, opts client.PushVolumeOptions) (*client.PushVolumeResult, error) {
		*pushes = append(*pushes, opts)
		return &client.PushVolumeResult{
			VersionRef: client.VolumeRef{
				Namespace: opts.Ref.Namespace, Volume: opts.Ref.Volume, Digest: testVolumePushedDigest,
			},
			HeadUpdated: true,
			TagsApplied: opts.Tags,
		}, nil
	}
	return r, fake, schemaResp.Schema, pushes
}

// testVolumeModel is a volume bdn:models/weights pushed from dir with the given
// tags, everything else left out of the configuration.
func testVolumeModel(t *testing.T, dir string, tags ...string) volumeResourceModel {
	t.Helper()

	model := volumeResourceModel{
		Namespace:          types.StringValue("models"),
		Name:               types.StringValue("weights"),
		Hosting:            types.StringNull(),
		Push:               testVolumePush(t, dir, types.StringNull(), nil),
		Tags:               types.SetNull(types.StringType),
		ExpiresAt:          timetypes.NewRFC3339Null(),
		DeletionProtection: types.BoolValue(true),
		Ref:                types.StringNull(),
		VersionRef:         types.StringNull(),
		Digest:             types.StringNull(),
		TagRefs:            types.MapNull(types.StringType),
	}
	if len(tags) > 0 {
		model.Tags = testVolumeTagSet(t, tags...)
	}
	return model
}

func testVolumePush(t *testing.T, dir string, sourceHash types.String, triggers map[string]string) types.Object {
	t.Helper()

	push := volumePushModel{
		Dir:        types.StringValue(dir),
		SourceHash: sourceHash,
		Triggers:   types.MapNull(types.StringType),
	}
	if triggers != nil {
		var diags diag.Diagnostics
		push.Triggers, diags = types.MapValueFrom(t.Context(), types.StringType, triggers)
		if diags.HasError() {
			t.Fatalf("building triggers: %v", diags)
		}
	}
	object, diags := types.ObjectValueFrom(t.Context(), attrTypesOf(volumePushSchemaAttributes()), push)
	if diags.HasError() {
		t.Fatalf("building push: %v", diags)
	}
	return object
}

func testVolumePushOf(t *testing.T, model volumeResourceModel) volumePushModel {
	t.Helper()

	var push volumePushModel
	if diags := model.Push.As(t.Context(), &push, basetypes.ObjectAsOptions{}); diags.HasError() {
		t.Fatalf("reading push: %v", diags)
	}
	return push
}

func testVolumeTagSet(t *testing.T, tags ...string) types.Set {
	t.Helper()

	values := make([]attr.Value, len(tags))
	for index, tag := range tags {
		values[index] = types.StringValue(tag)
	}
	set, diags := types.SetValue(types.StringType, values)
	if diags.HasError() {
		t.Fatalf("building tags: %v", diags)
	}
	return set
}

// testVolumeValue renders a resource model as the raw value a config, plan, or
// state carries.
func testVolumeValue(t *testing.T, volumeSchema schema.Schema, model volumeResourceModel) tftypes.Value {
	t.Helper()

	state := tfsdk.State{Schema: volumeSchema}
	if diags := state.Set(t.Context(), &model); diags.HasError() {
		t.Fatalf("building resource value: %v", diags)
	}
	return state.Raw
}

// testVolumeDir writes files, keyed by slash-separated relative path, into a new
// directory.
func testVolumeDir(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
