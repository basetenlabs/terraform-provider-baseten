package provider

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestModelPushValidateConfig(t *testing.T) {
	configDir := func(environment string) modelPushModel {
		push := modelPushModel{ConfigDir: types.StringValue("./whisper")}
		if environment != "" {
			push.Environment = types.StringValue(environment)
		}
		return push
	}

	tests := []struct {
		name      string
		pushes    []modelPushModel
		wantError string
	}{
		{
			name:   "ConfigDirOnly",
			pushes: []modelPushModel{configDir("")},
		},
		{
			name:   "InlineConfigOnly",
			pushes: []modelPushModel{{Config: testModelConfig(t, "whisper")}},
		},
		{
			name: "BothConflict",
			pushes: []modelPushModel{{
				ConfigDir: types.StringValue("./whisper"),
				Config:    testModelConfig(t, "whisper"),
			}},
			wantError: "not both",
		},
		{
			name:      "NeitherIsMissingConfiguration",
			pushes:    []modelPushModel{{}},
			wantError: "Missing model configuration",
		},
		// An empty list would be a second way of saying adopted.
		{
			name:      "EmptyRejected",
			pushes:    []modelPushModel{},
			wantError: "at least one entry",
		},
		{
			name:   "SeveralWithDistinctEnvironments",
			pushes: []modelPushModel{configDir("production"), configDir("staging")},
		},
		{
			name:      "SeveralNeedEnvironments",
			pushes:    []modelPushModel{configDir("production"), configDir("")},
			wantError: "Missing push environment",
		},
		// Empty would be a second way of saying no environment.
		{
			name: "EmptyEnvironmentRejected",
			pushes: []modelPushModel{{
				ConfigDir:   types.StringValue("./whisper"),
				Environment: types.StringValue(""),
			}},
			wantError: "Empty push environment",
		},
		{
			name:      "SeveralWithSameEnvironment",
			pushes:    []modelPushModel{configDir("production"), configDir("production")},
			wantError: "Duplicate push environment",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r, _, modelSchema := testModelResource(t, nil)
			config := tfsdk.Config{Schema: modelSchema, Raw: testModelValue(t, modelSchema, modelResourceModel{
				Name:   types.StringValue("whisper"),
				Pushes: testModelPushes(t, test.pushes...),
			})}

			resp := &fwresource.ValidateConfigResponse{}
			r.ValidateConfig(t.Context(), fwresource.ValidateConfigRequest{Config: config}, resp)

			if test.wantError == "" {
				if resp.Diagnostics.HasError() {
					t.Fatalf("got diagnostics %v, want none", resp.Diagnostics)
				}
				return
			}
			if !strings.Contains(testDiagnosticsText(resp.Diagnostics.Errors()), test.wantError) {
				t.Fatalf("got errors %v, want one containing %q", resp.Diagnostics.Errors(), test.wantError)
			}
		})
	}
}

// TestModelPushDeletionProtectionWithoutPushWarns covers the flag being
// meaningless in adopted mode, where destroy deletes no model.
func TestModelPushDeletionProtectionWithoutPushWarns(t *testing.T) {
	r, _, modelSchema := testModelResource(t, nil)
	config := tfsdk.Config{Schema: modelSchema, Raw: testModelValue(t, modelSchema, modelResourceModel{
		Name:               types.StringValue("whisper"),
		DeletionProtection: types.BoolValue(false),
	})}

	resp := &fwresource.ValidateConfigResponse{}
	r.ValidateConfig(t.Context(), fwresource.ValidateConfigRequest{Config: config}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got errors %v, want warnings only", resp.Diagnostics)
	}
	if got := testDiagnosticsText(resp.Diagnostics.Warnings()); !strings.Contains(got, "does nothing without push") {
		t.Errorf("got warnings %q, want one saying the flag does nothing", got)
	}
}

func TestModelPushFailOnQuotaWithoutWaitWarns(t *testing.T) {
	r, _, modelSchema := testModelResource(t, nil)
	config := tfsdk.Config{Schema: modelSchema, Raw: testModelValue(t, modelSchema, modelResourceModel{
		Name: types.StringValue("whisper"),
		Pushes: testModelPushes(t, modelPushModel{
			ConfigDir:   types.StringValue("./whisper"),
			FailOnQuota: types.BoolValue(true),
		}),
	})}

	resp := &fwresource.ValidateConfigResponse{}
	r.ValidateConfig(t.Context(), fwresource.ValidateConfigRequest{Config: config}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("got errors %v, want warnings only", resp.Diagnostics)
	}
	if got := testDiagnosticsText(resp.Diagnostics.Warnings()); !strings.Contains(got, "does nothing without wait") {
		t.Errorf("got warnings %q, want one saying fail_on_quota does nothing", got)
	}
}

func TestModelPushSourceHashesDirectory(t *testing.T) {
	dir := testModelDir(t, map[string]string{
		"config.yaml":    "model_name: whisper\n",
		"model/model.py": "print('hi')\n",
	})

	source, diags := modelPushResolveSource(t.Context(), modelPushModel{
		ConfigDir: types.StringValue(dir),
	}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving source: %v", diags)
	}
	defer source.Close()

	hashes, err := source.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing source: %v", err)
	}
	if _, ok := hashes.Files["config.yaml"]; !ok {
		t.Errorf("got files %v, want config.yaml among them", hashes.Files)
	}
	if _, ok := hashes.Files["model/model.py"]; !ok {
		t.Errorf("got files %v, want model/model.py among them", hashes.Files)
	}

	// Hashing again over the same bytes has to agree, or every plan would push.
	repeat, err := source.Hashes(t.Context())
	if err != nil {
		t.Fatalf("re-hashing source: %v", err)
	}
	if repeat.OverallHash() != hashes.OverallHash() {
		t.Errorf("got hash %q on the second walk, want the first %q", repeat.OverallHash(), hashes.OverallHash())
	}

	// Editing a file has to change the hash, or a push would never happen.
	if err := os.WriteFile(filepath.Join(dir, "model", "model.py"), []byte("print('bye')\n"), 0o600); err != nil {
		t.Fatalf("editing the model source: %v", err)
	}
	edited, err := source.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing edited source: %v", err)
	}
	if edited.OverallHash() == hashes.OverallHash() {
		t.Error("got the same hash after editing model/model.py, want a different one")
	}
	if summary := edited.ChangeSummary(hashes); !strings.Contains(summary, "model/model.py") {
		t.Errorf("got change summary %q, want it to name model/model.py", summary)
	}
}

// TestModelPushSourceHashesInlineConfig covers the inline path, which has no
// directory to walk: equal configurations must hash equal so a plan does not
// push, and the synthesized directory has to hold what the push builds from.
func TestModelPushSourceHashesInlineConfig(t *testing.T) {
	first, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: testModelConfig(t, "whisper")}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving first source: %v", diags)
	}
	defer first.Close()

	second, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: testModelConfig(t, "whisper")}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving second source: %v", diags)
	}
	defer second.Close()

	firstHashes, err := first.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing first source: %v", err)
	}
	secondHashes, err := second.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing second source: %v", err)
	}
	if firstHashes.OverallHash() != secondHashes.OverallHash() {
		t.Errorf("got hashes %q and %q for the same configuration, want them equal",
			firstHashes.OverallHash(), secondHashes.OverallHash())
	}

	// The same configuration written differently, with a comment, is not a
	// change, but the text is kept as written for Baseten to show.
	reformattedText := "# tuned for throughput\n{\"model_name\": \"whisper\"}\n"
	reformatted, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: types.StringValue(reformattedText)}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving reformatted source: %v", diags)
	}
	defer reformatted.Close()
	reformattedHashes, err := reformatted.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing reformatted source: %v", err)
	}
	if reformattedHashes.OverallHash() != firstHashes.OverallHash() {
		t.Errorf("got hashes %q and %q for a reformatted configuration, want them equal",
			reformattedHashes.OverallHash(), firstHashes.OverallHash())
	}
	if reformatted.options.RawConfig != reformattedText {
		t.Errorf("got raw config %q, want the text as written %q", reformatted.options.RawConfig, reformattedText)
	}

	changed, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: testModelConfig(t, "whisper-v2")}, "whisper-v2", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving changed source: %v", diags)
	}
	defer changed.Close()
	changedHashes, err := changed.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing changed source: %v", err)
	}
	if changedHashes.OverallHash() == firstHashes.OverallHash() {
		t.Error("got the same hash for a different configuration, want a different one")
	}

	written, err := os.ReadFile(filepath.Join(first.options.Archive.Dir, modelPushConfigFileName))
	if err != nil {
		t.Fatalf("reading the synthesized config: %v", err)
	}
	if !strings.Contains(string(written), "model_name: whisper") {
		t.Errorf("got synthesized config %q, want it to carry model_name", written)
	}
}

// TestModelPushInlineAndDirectorySourcesDiffer settles what moving between the
// two ways of writing the same model does. It pushes, and it has to: the same
// configuration written in HCL and written as YAML are equal only in intent, and
// nothing here can prove the resulting model is the same one. What the plan must
// not do is call it an edit to config.yaml, since no file changed, so the
// inventory names an inline config as itself and the swap reads as a swap.
func TestModelPushInlineAndDirectorySourcesDiffer(t *testing.T) {
	dir := testModelDir(t, map[string]string{"config.yaml": "model_name: whisper\n"})

	directorySource, diags := modelPushResolveSource(t.Context(),
		modelPushModel{ConfigDir: types.StringValue(dir)}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving directory source: %v", diags)
	}
	defer directorySource.Close()

	inlineSource, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: testModelConfig(t, "whisper")}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving inline source: %v", diags)
	}
	defer inlineSource.Close()

	directoryHashes, err := directorySource.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing directory source: %v", err)
	}
	inlineHashes, err := inlineSource.Hashes(t.Context())
	if err != nil {
		t.Fatalf("hashing inline source: %v", err)
	}

	if inlineHashes.OverallHash() == directoryHashes.OverallHash() {
		t.Error("got the same hash for an inline config and a directory, want different: " +
			"the provider cannot claim the two produce the same model")
	}
	if _, named := inlineHashes.Files[modelPushConfigFileName]; named {
		t.Errorf("got inventory %v, want it not to name config.yaml: no file changed",
			inlineHashes.Files)
	}
	summary := inlineHashes.ChangeSummary(directoryHashes)
	if !strings.Contains(summary, "added "+modelPushInlineConfigLabel) ||
		!strings.Contains(summary, "removed "+modelPushConfigFileName) {
		t.Errorf("got summary %q, want it to read as one source swapped for another", summary)
	}
}

// TestModelPushInlineSourceCleansUp covers the synthesized directory not being
// left behind, since one is written on every plan that hashes an inline config.
func TestModelPushInlineSourceCleansUp(t *testing.T) {
	source, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: testModelConfig(t, "whisper")}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving source: %v", diags)
	}
	dir := source.options.Archive.Dir
	source.Close()

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("got the synthesized directory %s still present, want it removed", dir)
	}
}

// TestModelPushInlineConfigTakesModelName covers model_name being filled in from
// the resource, so an inline configuration never has to repeat it.
func TestModelPushInlineConfigTakesModelName(t *testing.T) {
	config := types.StringValue("python_version: py311\n")

	source, diags := modelPushResolveSource(t.Context(), modelPushModel{Config: config}, "whisper", modelPushesPath(0))
	if diags.HasError() {
		t.Fatalf("resolving source: %v", diags)
	}
	defer source.Close()

	if got := source.options.Config["model_name"]; got != "whisper" {
		t.Errorf("got model_name %v, want %q", got, "whisper")
	}
}

// TestModelPushRejectsDisagreeingModelName covers the resource owning identity:
// a configuration naming a different model is an error, not a silent rename.
func TestModelPushRejectsDisagreeingModelName(t *testing.T) {
	_, diags := modelPushResolveSource(t.Context(),
		modelPushModel{Config: testModelConfig(t, "something-else")}, "whisper", modelPushesPath(0))

	if !diags.HasError() {
		t.Fatal("got no error for a disagreeing model_name, want one")
	}
	if got := testDiagnosticsText(diags.Errors()); !strings.Contains(got, "disagrees") {
		t.Errorf("got errors %q, want one about the name disagreeing", got)
	}
}

// TestModelPushReadConfigDirExternalPackageDirs covers the coupling between the
// configuration and the archive: external dirs are inlined, so the configuration
// the build reads must no longer name them.
func TestModelPushReadConfigDirExternalPackageDirs(t *testing.T) {
	dir := testModelDir(t, map[string]string{
		"config.yaml": "model_name: whisper\nexternal_package_dirs:\n  - ../shared\n",
	})

	var options = testModelPushOptions(t, dir)

	if got := options.Archive.ExternalPackageDirs; len(got) != 1 || got[0] != "../shared" {
		t.Errorf("got external package dirs %v, want [../shared]", got)
	}
	if _, still := options.Config["external_package_dirs"]; still {
		t.Error("got external_package_dirs still in the parsed config, want it cleared")
	}
	if options.Archive.ConfigYAMLOverride == nil {
		t.Error("got no archived config override, want the cleared config")
	} else if strings.Contains(string(options.Archive.ConfigYAMLOverride), "external_package_dirs") {
		t.Errorf("got archived config %q, want it without external_package_dirs",
			options.Archive.ConfigYAMLOverride)
	}
	if options.Archive.BundledPackagesDir != modelPushDefaultBundledPkgDir {
		t.Errorf("got bundled packages dir %q, want the default %q",
			options.Archive.BundledPackagesDir, modelPushDefaultBundledPkgDir)
	}
	// RawConfig is stored verbatim, so it keeps what the parsed config dropped.
	if !strings.Contains(options.RawConfig, "external_package_dirs") {
		t.Errorf("got raw config %q, want it to keep external_package_dirs verbatim", options.RawConfig)
	}
}

func TestModelPushReadConfigDirBundledPackagesDir(t *testing.T) {
	dir := testModelDir(t, map[string]string{
		"config.yaml": "model_name: whisper\nbundled_packages_dir: vendor\n",
	})

	if got := testModelPushOptions(t, dir).Archive.BundledPackagesDir; got != "vendor" {
		t.Errorf("got bundled packages dir %q, want %q", got, "vendor")
	}
}

func TestModelPushDeploys(t *testing.T) {
	base := modelPushModel{
		SourceHash:  types.StringValue("hash-1"),
		Triggers:    types.MapNull(types.StringType),
		Environment: types.StringValue("production"),
	}

	tests := []struct {
		name    string
		mutate  func(*modelPushModel)
		deploys bool
	}{
		{name: "Unchanged", mutate: func(*modelPushModel) {}},
		{
			name:    "SourceHashChanged",
			mutate:  func(p *modelPushModel) { p.SourceHash = types.StringValue("hash-2") },
			deploys: true,
		},
		{
			name: "TriggersChanged",
			mutate: func(p *modelPushModel) {
				p.Triggers = types.MapValueMust(types.StringType, map[string]attr.Value{
					"base_image": types.StringValue("v2"),
				})
			},
			deploys: true,
		},
		// Everything below is an argument for the next push, so none of it deploys.
		{name: "EnvironmentChanged", mutate: func(p *modelPushModel) { p.Environment = types.StringValue("staging") }},
		{name: "RegionChanged", mutate: func(p *modelPushModel) { p.Region = types.StringValue("eu") }},
		{name: "LabelsChanged", mutate: func(p *modelPushModel) {
			p.Labels = types.MapValueMust(types.StringType, map[string]attr.Value{
				"team": types.StringValue("ml"),
			})
		}},
		{name: "DeploymentNameChanged", mutate: func(p *modelPushModel) {
			p.DeploymentName = types.StringValue("v2")
		}},
		{name: "DeployTimeoutChanged", mutate: func(p *modelPushModel) {
			p.DeployTimeoutMinutes = types.Int64Value(30)
		}},
		{name: "PreserveInstanceTypeChanged", mutate: func(p *modelPushModel) {
			p.PreserveEnvInstanceType = types.BoolValue(false)
		}},
		{name: "WaitChanged", mutate: func(p *modelPushModel) { p.Wait = types.BoolValue(true) }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			planned := base
			test.mutate(&planned)

			if got := modelPushDeploys(planned, base); got != test.deploys {
				t.Errorf("got deploys %v, want %v", got, test.deploys)
			}
		})
	}
}

func TestModelPushDeferredChanges(t *testing.T) {
	// Typed nulls, as the framework always produces: a zero-value map has no
	// element type and never compares equal, even to another zero value.
	prior := modelPushModel{
		Environment: types.StringValue("production"),
		Labels:      types.MapNull(types.StringType),
	}
	planned := modelPushModel{
		Environment:    types.StringValue("production"),
		DeploymentName: types.StringValue("v2"),
		Labels:         types.MapNull(types.StringType),
		Region:         types.StringValue("eu"),
	}

	got := modelPushDeferredChanges(planned, prior)
	want := []string{"deployment_name", "region"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got deferred %v, want %v", got, want)
	}
}

func TestModelPushDeploying(t *testing.T) {
	deploying := []managementapi.DeploymentStatus{
		managementapi.DeploymentStatus_BUILDING,
		managementapi.DeploymentStatus_DEPLOYING,
		managementapi.DeploymentStatus_LOADING_MODEL,
		managementapi.DeploymentStatus_UPDATING,
	}
	for _, status := range deploying {
		if !modelPushDeploying(status) {
			t.Errorf("got settled for %s, want still deploying", status)
		}
	}

	// Everything else settles, matching the CLI's --wait, so a scaled-to-zero or
	// unhealthy deployment ends the wait instead of polling forever.
	settled := []managementapi.DeploymentStatus{
		managementapi.DeploymentStatus_ACTIVE,
		managementapi.DeploymentStatus_BUILD_FAILED,
		managementapi.DeploymentStatus_SCALED_TO_ZERO,
		managementapi.DeploymentStatus_UNHEALTHY,
		managementapi.DeploymentStatus_INACTIVE,
	}
	for _, status := range settled {
		if modelPushDeploying(status) {
			t.Errorf("got still deploying for %s, want settled", status)
		}
	}
}

const (
	testWaitDeploymentPath = "/v1/models/model-1/deployments/deployment-1"
	testWaitLogsPath       = testWaitDeploymentPath + "/logs"
	testQuotaLine          = "[QUOTA] Not enough GPU quota to schedule a replica: H100 limit reached"
)

// testModelPushWait sets up a deployment that reads as deploying for the first
// deployingReads reads and active after, and logs that answer each read with
// the next of logPolls, repeating the last. It returns the fake API and a
// client, with polling shortened so the wait does not sleep.
func testModelPushWait(
	t *testing.T,
	deployingReads int,
	logPolls ...[]managementapi.Log,
) (*fakeAPI, *client.ManagementClient) {
	t.Helper()

	previous := modelPushPollInterval
	modelPushPollInterval = time.Millisecond
	t.Cleanup(func() { modelPushPollInterval = previous })

	reads, logReads := 0, 0
	return newFakeAPI(t, map[string]any{
		"GET " + testWaitDeploymentPath: func() any {
			reads++
			status := managementapi.DeploymentStatus_ACTIVE
			if reads <= deployingReads {
				status = managementapi.DeploymentStatus_DEPLOYING
			}
			return managementapi.Deployment{
				Id: "deployment-1", ModelId: "model-1", Status: status, CreatedAt: testTimestamp(t),
			}
		},
		"GET " + testWaitLogsPath: func() any {
			logs := logPolls[min(logReads, len(logPolls)-1)]
			logReads++
			return managementapi.GetLogsResponse{Logs: logs}
		},
	})
}

func testLog(message string) managementapi.Log {
	return managementapi.Log{Message: message, Timestamp: "1766300000000000000"}
}

func TestModelPushWaitFailOnQuotaFailsFast(t *testing.T) {
	// Deploying for longer than the test runs, as a deployment waiting on GPUs
	// does, so only the quota line can end the wait.
	fake, managementClient := testModelPushWait(t, 1_000_000,
		nil,
		[]managementapi.Log{testLog(testQuotaLine)},
	)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	deployment, diags := modelPushWaitForDeployment(ctx, managementClient, "model-1", "deployment-1", true, time.Now())

	if !diags.HasError() {
		t.Fatal("got no error for a deployment out of GPU quota, want one")
	}
	got := testDiagnosticsText(diags.Errors())
	for _, want := range []string{"out of GPU quota", testQuotaLine, "deployment-1", "still exists at Baseten"} {
		if !strings.Contains(got, want) {
			t.Errorf("got errors %q, want them to contain %q", got, want)
		}
	}
	if deployment == nil || deployment.Id != "deployment-1" {
		t.Errorf("got deployment %v, want the one still deploying, so its id is recorded", deployment)
	}
	if reads := len(fake.requestsTo("GET", testWaitDeploymentPath)); reads != 2 {
		t.Errorf("got %d deployment reads, want 2: the wait has to stop on the poll that sees the line", reads)
	}
}

func TestModelPushWaitFailOnQuotaWaitsWithoutQuotaLine(t *testing.T) {
	// A line without the marker stands in for a server that ignored the filter,
	// which must not be read as a quota failure.
	fake, managementClient := testModelPushWait(t, 3, []managementapi.Log{testLog("Acquiring resources")})
	pushedAt := time.Now()

	deployment, diags := modelPushWaitForDeployment(
		t.Context(), managementClient, "model-1", "deployment-1", true, pushedAt)

	if diags.HasError() {
		t.Fatalf("got errors %v, want none", diags)
	}
	if deployment == nil || deployment.Status != managementapi.DeploymentStatus_ACTIVE {
		t.Fatalf("got deployment %v, want it active", deployment)
	}

	logReads := fake.requestsTo("GET", testWaitLogsPath)
	if len(logReads) != 3 {
		t.Fatalf("got %d log reads, want one per poll that found the deployment still deploying", len(logReads))
	}
	query := logReads[0].Query
	if got := query["includes"]; len(got) != 1 || got[0] != modelPushQuotaMarker {
		t.Errorf("got includes %v, want only %q so a poll returns at most the quota line", got, modelPushQuotaMarker)
	}
	if got := query.Get("limit"); got != "1" {
		t.Errorf("got limit %q, want 1", got)
	}
	want := pushedAt.Add(-modelPushQuotaLogSkew).UnixMilli()
	if int64(int(want)) != want {
		if got := query.Get("start_epoch_millis"); got != "" {
			t.Errorf("got start_epoch_millis %q, want it omitted when it cannot fit in int", got)
		}
	} else {
		start, err := strconv.ParseInt(query.Get("start_epoch_millis"), 10, 64)
		if err != nil {
			t.Fatalf("parsing start_epoch_millis %q: %v", query.Get("start_epoch_millis"), err)
		}
		if start != want {
			t.Errorf("got start_epoch_millis %d, want %d, from just before the push", start, want)
		}
	}
}

func TestModelPushWaitWithoutFailOnQuotaSkipsLogs(t *testing.T) {
	fake, managementClient := testModelPushWait(t, 2, []managementapi.Log{testLog(testQuotaLine)})

	deployment, diags := modelPushWaitForDeployment(
		t.Context(), managementClient, "model-1", "deployment-1", false, time.Now())

	if diags.HasError() {
		t.Fatalf("got errors %v, want none", diags)
	}
	if deployment == nil || deployment.Status != managementapi.DeploymentStatus_ACTIVE {
		t.Fatalf("got deployment %v, want it active", deployment)
	}
	if logReads := len(fake.requestsTo("GET", testWaitLogsPath)); logReads != 0 {
		t.Errorf("got %d log reads, want none with fail_on_quota off", logReads)
	}
}

func TestModelPushHashesOverallHashOrderIndependent(t *testing.T) {
	first := modelPushHashes{Files: map[string]string{"a": "1", "b": "2"}}
	second := modelPushHashes{Files: map[string]string{"b": "2", "a": "1"}}
	if first.OverallHash() != second.OverallHash() {
		t.Errorf("got %q and %q for the same files, want them equal", first.OverallHash(), second.OverallHash())
	}

	// Paths are length-delimited, so no rearrangement collides.
	shifted := modelPushHashes{Files: map[string]string{"ab": "1", "": "2"}}
	if shifted.OverallHash() == first.OverallHash() {
		t.Error("got the same hash for differently split paths, want them different")
	}
}

func TestModelPushHashesChangeSummary(t *testing.T) {
	prior := modelPushHashes{Files: map[string]string{"kept": "1", "edited": "1", "gone": "1"}}
	next := modelPushHashes{Files: map[string]string{"kept": "1", "edited": "2", "new": "1"}}

	got := next.ChangeSummary(prior)
	for _, want := range []string{"added new", "changed edited", "removed gone"} {
		if !strings.Contains(got, want) {
			t.Errorf("got summary %q, want it to contain %q", got, want)
		}
	}
	if next.ChangeSummary(next) != "" {
		t.Errorf("got summary %q for an unchanged inventory, want empty", next.ChangeSummary(next))
	}
}

// TestModelPushHashesChangeSummaryBounded covers a churning build directory not
// producing an unreadable wall of paths.
func TestModelPushHashesChangeSummaryBounded(t *testing.T) {
	next := modelPushHashes{Files: map[string]string{}}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		next.Files[name] = "1"
	}

	got := next.ChangeSummary(modelPushHashes{Files: map[string]string{}})
	if !strings.Contains(got, "and 2 more") {
		t.Errorf("got summary %q, want it to summarize the tail as \"and 2 more\"", got)
	}
}

// testModelDir writes a model directory, keyed by slash-separated path.
func testModelDir(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	for name, contents := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("creating %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(contents), 0o600); err != nil {
			t.Fatalf("writing %s: %v", full, err)
		}
	}
	return dir
}

// testModelConfig is a minimal inline configuration naming a model.
func testModelConfig(t *testing.T, modelName string) types.String {
	t.Helper()

	return types.StringValue("model_name: " + modelName + "\n")
}

// testModelPushes renders push models as the list the schema carries,
// defaulting unset collections to typed nulls so they can convert.
func testModelPushes(t *testing.T, pushes ...modelPushModel) types.List {
	t.Helper()

	for index := range pushes {
		push := &pushes[index]
		if push.Triggers.ElementType(t.Context()) == nil {
			push.Triggers = types.MapNull(types.StringType)
		}
		if push.Labels.ElementType(t.Context()) == nil {
			push.Labels = types.MapNull(types.StringType)
		}
		if len(push.PromotionOverride.AttributeTypes(t.Context())) == 0 {
			push.PromotionOverride = types.ObjectNull(attrTypesOf(modelPromotionSchemaAttributes(false)))
		}
	}
	list, diags := types.ListValueFrom(t.Context(), modelPushObjectType(), pushes)
	if diags.HasError() {
		t.Fatalf("building pushes: %v", diags)
	}
	return list
}

// testModelPushEntries reads pushes back out of a model, failing the test on
// a conversion error.
func testModelPushEntries(t *testing.T, model modelResourceModel) []modelPushModel {
	t.Helper()

	entries, diags := modelPushEntries(t.Context(), model.Pushes)
	if diags.HasError() {
		t.Fatalf("reading pushes: %v", diags)
	}
	return entries
}

// testModelPushOptions reads a model directory the way a push would.
func testModelPushOptions(t *testing.T, dir string) client.PushModelOptions {
	t.Helper()

	var options client.PushModelOptions
	if err := modelPushReadConfigDir(dir, &options); err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	return options
}

// testDiagnosticsText flattens diagnostics so a test can assert on the wording a
// user would read.
func testDiagnosticsText(diagnostics []diag.Diagnostic) string {
	rendered := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		rendered = append(rendered, diagnostic.Summary()+": "+diagnostic.Detail())
	}
	return strings.Join(rendered, "\n")
}
