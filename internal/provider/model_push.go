package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"gopkg.in/yaml.v3"
)

const (
	modelPushConfigFileName = "config.yaml"

	// modelPushDefaultBundledPkgDir is where external package dirs are inlined
	// when the config does not say otherwise, matching Baseten's default.
	modelPushDefaultBundledPkgDir = "packages"

	// modelPushWarmupTimeout is how long a just-created deployment is allowed to
	// read as missing before that is treated as a real error.
	modelPushWarmupTimeout = 30 * time.Second

	// modelPushQuotaMarker is how Baseten tags the deployment log line saying
	// the account has no GPU quota left for it.
	modelPushQuotaMarker = "[QUOTA]"

	// modelPushQuotaLogSkew widens the log query back from when the push
	// started, so a local clock running ahead of Baseten's cannot hide a line.
	// The deployment is new, so an earlier start only covers time it has no
	// logs for.
	modelPushQuotaLogSkew = 5 * time.Minute
)

// modelPushPollInterval paces the wait for a deployment to settle. The
// resource-level timeouts block bounds the whole wait. A variable so tests can
// poll without sleeping.
var modelPushPollInterval = 5 * time.Second

// modelPushModel describes one entry of pushes and its arguments rather than
// desired state, which is what lets the rule for when it runs fit in a sentence:
// an entry pushes when it is first added and nothing is deployed where it points
// yet, when the model source changes, or when Triggers changes. Every other
// attribute is an argument the next push will use, the same way the Baseten CLI's
// flags apply to the push being run rather than to the deployment already
// serving.
//
// Environment is the entry's identity rather than an argument: entries are
// matched to prior state by it, so reordering pushes changes nothing, and
// changing it removes one entry and adds another.
type modelPushModel struct {
	ConfigDir               types.String `tfsdk:"config_dir"`
	Config                  types.String `tfsdk:"config"`
	SourceHash              types.String `tfsdk:"source_hash"`
	Triggers                types.Map    `tfsdk:"triggers"`
	Environment             types.String `tfsdk:"environment"`
	Region                  types.String `tfsdk:"region"`
	DeploymentName          types.String `tfsdk:"deployment_name"`
	Labels                  types.Map    `tfsdk:"labels"`
	Wait                    types.Bool   `tfsdk:"wait"`
	FailOnQuota             types.Bool   `tfsdk:"fail_on_quota"`
	DeployTimeoutMinutes    types.Int64  `tfsdk:"deploy_timeout_minutes"`
	PreserveEnvInstanceType types.Bool   `tfsdk:"preserve_env_instance_type"`
	PromotionOverride       types.Object `tfsdk:"promotion_settings_override"`
	DeploymentID            types.String `tfsdk:"deployment_id"`
}

func modelPushSchemaAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"config_dir": schema.StringAttribute{
			MarkdownDescription: "Path to the model directory to push, containing at least a `config.yaml`. " +
				"Set this or `config`. **Editing any file it uploads pushes a new deployment**, unless " +
				"`source_hash` is set. A `.truss_ignore` file in the directory decides what is uploaded.",
			Optional: true,
		},
		// A string rather than a dynamic object because the framework does not
		// allow a dynamic attribute anywhere inside a list such as pushes.
		"config": schema.StringAttribute{
			MarkdownDescription: "Model configuration written inline as YAML, accepting any field `config.yaml` " +
				"accepts. Write it with `yamlencode`: `config = yamlencode({ ... })`. JSON works too, since it " +
				"is valid YAML. Set this or `config_dir`. **Editing what it says pushes a new deployment**, " +
				"unless `source_hash` is set. Reformatting the same configuration does not. Shorthand for a " +
				"directory holding only this configuration, so it suits models built from configuration alone " +
				"and cannot carry model code. `model_name` is filled in from the resource. See the " +
				"[configuration reference](https://docs.baseten.co/reference/truss-configuration).",
			Optional: true,
		},
		"source_hash": schema.StringAttribute{
			MarkdownDescription: "How the provider recognizes that the source changed. Left unset it is " +
				"computed: from the files `config_dir` uploads, or from the canonical form of an inline `config`. " +
				"Hashing a directory reads all of it on every plan, so set this to skip that on a large one, " +
				"supplying any value that changes when the source does, such as a commit SHA.\n\n" +
				"~> This overrides *how the source is identified*; it is not a way to force a push. Taking it " +
				"over means the source is no longer read, and removing it later resumes hashing, which pushes " +
				"once. Use `triggers` to force a push.",
			Optional: true,
			Computed: true,
		},
		"triggers": schema.MapAttribute{
			MarkdownDescription: "Arbitrary values that push a new deployment when any of them changes, even " +
				"though the source did not. Use it to redeploy identical code, for instance because a base image " +
				"moved or a secret rotated. Keys are yours to choose and record why: " +
				"`triggers = { base_image = \"v2\" }`.\n\n" +
				"Unlike taking over `source_hash`, this composes with automatic hashing, so bumping a trigger " +
				"forces one push and leaves the source still tracked.",
			Optional:    true,
			ElementType: types.StringType,
		},
		"environment": schema.StringAttribute{
			MarkdownDescription: "Environment this push deploys into, the same way `--environment` applies to " +
				"`baseten model push`. Leave unset to push a deployment outside any environment. Required on " +
				"every entry when `pushes` has more than one, and no two entries may share an environment.\n\n" +
				"A push to `production`, which every model has, or with this unset, always has somewhere to " +
				"land. So does a push to an environment configured in `environments`: the push creates it when " +
				"the model does not have it yet, which is what lets one apply create a model and push straight " +
				"into a new environment. Any other environment must already exist on the model, or the push " +
				"fails.\n\n" +
				"When the environment is configured in `environments`, its settings go with the push and land " +
				"when the promotion completes. Each setting there says how.\n\n" +
				"This identifies the entry: entries are matched to what Terraform recorded by environment, so " +
				"reordering `pushes` changes nothing. Changing it is the same as removing this entry and adding " +
				"a new one. The deployment already running in the old environment is left alone, and the new " +
				"entry pushes if nothing is deployed in its environment yet.",
			Optional: true,
		},
		"region": schema.StringAttribute{
			MarkdownDescription: "Slug of the region the next push deploys into, as `baseten model push " +
				"--region` takes. Leave unset to let Baseten choose.\n\n" +
				"Changing this does not push, and does not move the deployment already running. It applies to " +
				"the next push.",
			Optional: true,
		},
		"wait": schema.BoolAttribute{
			MarkdownDescription: "Whether to wait for a pushed deployment to finish deploying, failing the " +
				"apply if it does not become active. Defaults to false, which returns as soon as the deployment " +
				"is created, so a later build failure surfaces as drift rather than an apply error. Pushes run " +
				"one at a time in the order written, so a push that waits holds up the ones after it. The " +
				"resource-level `timeouts` block bounds the whole apply, every push and wait included.\n\n" +
				"Changing this does not push. It applies to the next push.",
			Optional: true,
		},
		"fail_on_quota": schema.BoolAttribute{
			MarkdownDescription: "Whether `wait` fails as soon as Baseten reports that the account has no GPU " +
				"quota left for the deployment, rather than waiting for it to become active. Defaults to false. " +
				"Only takes effect with `wait = true`. While waiting, the provider reads the deployment's logs " +
				"for a line tagged `[QUOTA]` and fails the apply quoting it. The deployment is not cancelled and " +
				"still exists at Baseten; only the wait stops, so the apply ends without running out the " +
				"resource-level `timeouts`.\n\n" +
				"Changing this does not push. It applies to the next push.",
			Optional: true,
		},
		"deployment_name": schema.StringAttribute{
			MarkdownDescription: "Name for the deployment a push creates. Names are unique per model and a " +
				"push never removes the deployment it replaces, so a literal name can be pushed only once. " +
				"Leave unset to let Baseten assign `deployment-N`.\n\n" +
				"Changing this does not push, and does not rename the deployment already running. It applies to " +
				"the next push.",
			Optional: true,
		},
		"labels": schema.MapAttribute{
			MarkdownDescription: "Labels for the deployment a push creates.\n\n" +
				"Changing this does not push, and does not relabel the deployment already running. It applies " +
				"to the next push.",
			Optional:    true,
			ElementType: types.StringType,
		},
		"deploy_timeout_minutes": schema.Int64Attribute{
			MarkdownDescription: "How long Baseten allows the deployment a push creates to take, from 10 to " +
				"1440 minutes. Leave unset to use Baseten's own default. This bounds the deploy itself, not how " +
				"long Terraform waits, which is the resource-level `timeouts` block.\n\n" +
				"Changing this does not push. It applies to the next push.",
			Optional: true,
		},
		"preserve_env_instance_type": schema.BoolAttribute{
			MarkdownDescription: "Whether a push into `environment` keeps that environment's current instance " +
				"type instead of the one in the configuration. Defaults to false.\n\n" +
				"Changing this does not push. It applies to the next push.",
			Optional: true,
		},
		"promotion_settings_override": schema.SingleNestedAttribute{
			MarkdownDescription: "Promotion settings for the promotion a push into `environment` starts, " +
				"instead of the environment's own. Only that one promotion uses them: the environment keeps its " +
				"`promotion` settings. Requires `environment`.\n\n" +
				"Changing this does not push. It applies to the next push.",
			Optional:   true,
			Attributes: modelPromotionSchemaAttributes(false),
		},
		// No UseStateForUnknown: plan modifiers on a list element see the prior
		// state at the same index, which after a reorder is a different entry.
		// ModifyPlan sets this from the entry matched by environment instead.
		"deployment_id": schema.StringAttribute{
			MarkdownDescription: "Unique identifier of the deployment this push last created. Null until " +
				"Terraform pushes, including after taking over a model or environment that was already " +
				"deployed, and never reflects a deployment created outside Terraform.",
			Computed: true,
		},
	}
}

func modelPushObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: attrTypesOf(modelPushSchemaAttributes())}
}

// modelPushesPath is the path of one entry of pushes.
func modelPushesPath(index int) path.Path {
	return path.Root("pushes").AtListIndex(index)
}

// modelPushKey is what identifies a push among pushes: its environment, or empty
// for a push into no environment. The environment has to be known.
func modelPushKey(push modelPushModel) string {
	return push.Environment.ValueString()
}

// modelPushDescription names a push in messages, which is the only way to tell
// entries apart once there is more than one.
func modelPushDescription(push modelPushModel) string {
	if push.Environment.IsUnknown() {
		return "The push"
	}
	if modelPushKey(push) == "" {
		return "The push without an environment"
	}
	return fmt.Sprintf("The push into environment %q", modelPushKey(push))
}

// modelPushDeploys reports whether the difference between two pushes deploys
// anything. Only the source's identity and the explicit triggers do.
//
// planned.SourceHash has to be settled first: an unknown hash compares unequal to
// everything, which pushes, and that is the safe answer but not a decision this
// should make by accident.
func modelPushDeploys(planned, prior modelPushModel) bool {
	return !planned.SourceHash.Equal(prior.SourceHash) || !planned.Triggers.Equal(prior.Triggers)
}

// modelPushDeferredChanges names the arguments that changed without a push to
// carry them, so a plan never silently drops an edit. Environment is not one of
// them: it is what matched the two pushes, so it cannot differ.
func modelPushDeferredChanges(planned, prior modelPushModel) []string {
	changed := map[string]bool{
		"deploy_timeout_minutes":      !planned.DeployTimeoutMinutes.Equal(prior.DeployTimeoutMinutes),
		"deployment_name":             !planned.DeploymentName.Equal(prior.DeploymentName),
		"labels":                      !planned.Labels.Equal(prior.Labels),
		"preserve_env_instance_type":  !planned.PreserveEnvInstanceType.Equal(prior.PreserveEnvInstanceType),
		"promotion_settings_override": !planned.PromotionOverride.Equal(prior.PromotionOverride),
		"region":                      !planned.Region.Equal(prior.Region),
	}
	deferred := make([]string, 0, len(changed))
	for name, differs := range changed {
		if differs {
			deferred = append(deferred, name)
		}
	}
	sort.Strings(deferred)
	return deferred
}

// modelPushSource is a resolved, pushable model source: the options baseten-go
// needs, plus what this provider must remember to hash it and to clean up after
// an inline configuration.
type modelPushSource struct {
	options client.PushModelOptions

	// inlineHashes is set for an inline configuration, which has no directory to
	// walk. It is taken before model_name is filled in, so the hash describes
	// what the user wrote and does not depend on resolving the model.
	inlineHashes *modelPushHashes

	// removeSynthesizedDir deletes the directory written for an inline
	// configuration.
	removeSynthesizedDir func()
}

// modelPushCreatesEnvironment reports whether a push may create its target environment.
func modelPushCreatesEnvironment(push modelPushModel, environments types.Map) bool {
	// Configuring an environment already asks for it to exist, so a push into one
	// may create it. That matters on create, where the push has to come first
	// because it is what creates the model, and for the plan-time dry run, which
	// runs before Update reconciles environments.
	_, configured := environments.Elements()[push.Environment.ValueString()]
	return configured
}

// modelPushTargetName names the configured environment a push lands in, whose
// settings go with the push, or is empty when the push lands in none of them.
func modelPushTargetName(push modelPushModel, environments types.Map) string {
	if !modelIsSet(push.Environment) || !modelPushCreatesEnvironment(push, environments) {
		return ""
	}
	return push.Environment.ValueString()
}

// modelPushPromotionOverride converts promotion settings built for an environment
// into the push's override, which the API types separately.
func modelPushPromotionOverride(settings *managementapi.UpdateModelPromotionSettings) *managementapi.UpdatePromotionSettings {
	if settings == nil {
		return nil
	}
	return &managementapi.UpdatePromotionSettings{
		PromotionCleanupStrategy: settings.PromotionCleanupStrategy,
		RampUpDurationSeconds:    settings.RampUpDurationSeconds,
		RampUpWhilePromoting:     settings.RampUpWhilePromoting,
		RedeployOnPromotion:      settings.RedeployOnPromotion,
		RollingDeploy:            settings.RollingDeploy,
		RollingDeployConfig:      settings.RollingDeployConfig,
	}
}

// modelPushResolveSource reads the configuration and prepares everything needed
// to hash or push it. modelName fills in the configuration's model_name, and may
// be empty when only the hash is wanted, since the hash never depends on it. at
// is the entry's path, which errors are attached to.
func modelPushResolveSource(
	ctx context.Context,
	push modelPushModel,
	modelName string,
	at path.Path,
) (*modelPushSource, diag.Diagnostics) {
	var diags diag.Diagnostics
	source := &modelPushSource{}

	switch {
	case modelIsSet(push.ConfigDir):
		if err := modelPushReadConfigDir(push.ConfigDir.ValueString(), &source.options); err != nil {
			diags.AddAttributeError(at.AtName("config_dir"), "Unable to read the model configuration", err.Error())
			return nil, diags
		}
	case modelIsSet(push.Config):
		var config map[string]any
		if err := yaml.Unmarshal([]byte(push.Config.ValueString()), &config); err != nil {
			diags.AddAttributeError(
				at.AtName("config"),
				"Unable to read the model configuration",
				fmt.Sprintf("config has to be a YAML mapping of configuration fields: %v", err),
			)
			return nil, diags
		}
		if config == nil {
			config = map[string]any{}
		}
		source.options.Config = config
		// Kept verbatim for display and download, as for a config.yaml, so
		// comments in a heredoc survive. The hash uses the parsed configuration.
		source.options.RawConfig = push.Config.ValueString()

		hashes, err := modelPushInlineHashes(config)
		if err != nil {
			diags.AddAttributeError(at.AtName("config"), "Unable to hash the model configuration", err.Error())
			return nil, diags
		}
		source.inlineHashes = &hashes
	default:
		diags.AddAttributeError(
			at,
			"Missing model configuration",
			"Set config_dir or config so the provider knows what to deploy.",
		)
		return nil, diags
	}

	// The resource owns the model's identity, so a configuration disagreeing
	// with it is an error rather than a silent rename, which Baseten cannot do.
	if existing, ok := source.options.Config["model_name"].(string); ok && existing != "" && existing != modelName {
		if modelName != "" {
			diags.AddError(
				"Model name disagrees with the configuration",
				fmt.Sprintf("The resource manages the model %q but the configuration names %q. Baseten cannot "+
					"rename a model, so remove model_name from the configuration or point the resource at %q.",
					modelName, existing, existing),
			)
			return nil, diags
		}
	} else if modelName != "" {
		source.options.Config["model_name"] = modelName
	}

	// An inline configuration has no directory, and baseten-go requires one even
	// for formats built from the configuration alone, so write it out and archive
	// that. The path is an implementation detail that can appear in archive
	// errors.
	if source.inlineHashes != nil {
		dir, err := os.MkdirTemp("", "baseten-model-config-*")
		if err != nil {
			diags.AddAttributeError(at.AtName("config"), "Unable to prepare the inline configuration", err.Error())
			return nil, diags
		}
		source.removeSynthesizedDir = func() { _ = os.RemoveAll(dir) }

		encoded, err := yaml.Marshal(source.options.Config)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, modelPushConfigFileName), encoded, 0o600)
		}
		if err != nil {
			source.Close()
			diags.AddAttributeError(at.AtName("config"), "Unable to prepare the inline configuration", err.Error())
			return nil, diags
		}
		source.options.Archive.Dir = dir
	}

	source.options.DeploymentName = push.DeploymentName.ValueString()
	source.options.EnvironmentName = push.Environment.ValueString()
	source.options.Region = push.Region.ValueString()
	source.options.PreserveEnvInstanceType = push.PreserveEnvInstanceType.ValueBool()
	if modelIsSet(push.PromotionOverride) {
		override, overrideDiags := modelPromotionUpdate(ctx, push.PromotionOverride)
		diags.Append(overrideDiags...)
		if diags.HasError() {
			source.Close()
			return nil, diags
		}
		source.options.BasePayload.PromotionSettingsOverride = modelPushPromotionOverride(override)
	}
	if modelIsSet(push.DeployTimeoutMinutes) {
		source.options.DeployTimeoutMinutes = int(push.DeployTimeoutMinutes.ValueInt64())
	}
	if modelIsSet(push.Labels) {
		labels := map[string]string{}
		diags.Append(push.Labels.ElementsAs(ctx, &labels, false)...)
		if diags.HasError() {
			source.Close()
			return nil, diags
		}
		// Baseten types label values as arbitrary JSON; the schema restricts them
		// to strings, which is what a label is.
		source.options.Labels = make(map[string]any, len(labels))
		for key, value := range labels {
			source.options.Labels[key] = value
		}
	}

	return source, diags
}

func (s *modelPushSource) Close() {
	if s.removeSynthesizedDir != nil {
		s.removeSynthesizedDir()
	}
}

// Hashes describes the source as the provider recognizes it, walking the model
// directory or reusing the inline configuration's hash.
func (s *modelPushSource) Hashes(ctx context.Context) (modelPushHashes, error) {
	if s.inlineHashes != nil {
		return *s.inlineHashes, nil
	}
	return modelPushWalkHashes(ctx, s.options.Archive)
}

// Push deploys the source, creating the model when modelID is empty, and waits
// for the deployment to settle when asked. failOnQuota ends that wait early
// when Baseten logs that the account is out of GPU quota.
func (s *modelPushSource) Push(
	ctx context.Context,
	managementClient *client.ManagementClient,
	modelID, teamID string,
	wait, failOnQuota bool,
) (*client.PushModelResult, diag.Diagnostics) {
	var diags diag.Diagnostics

	options := s.options
	options.ModelID = modelID
	if modelID == "" {
		options.TeamID = teamID
	}
	options.ModelUploader = modelPushUpload

	pushedAt := time.Now()
	result, err := managementClient.PushModel(ctx, options)
	if err != nil {
		diags.AddError("Unable to push the Baseten model", err.Error())
		return nil, diags
	}
	if !wait {
		return result, diags
	}

	deployment, waitDiags := modelPushWaitForDeployment(
		ctx, managementClient, result.Model.Id, result.Deployment.Id, failOnQuota, pushedAt)
	diags.Append(waitDiags...)
	if deployment != nil {
		result.Deployment = deployment
	}
	return result, diags
}

// Validate asks Baseten to check the configuration without creating anything, so
// a bad configuration fails the plan rather than the apply. It also builds and
// discards the archive, which is the only way to catch the ignore rules and
// external package dirs the server cannot see.
func (s *modelPushSource) Validate(
	ctx context.Context,
	managementClient *client.ManagementClient,
	modelID, teamID string,
	at path.Path,
) diag.Diagnostics {
	var diags diag.Diagnostics

	options := s.options
	options.ModelID = modelID
	if modelID == "" {
		options.TeamID = teamID
	}
	options.DryRun = true

	if _, err := managementClient.PushModel(ctx, options); err != nil {
		diags.AddAttributeError(at, "Baseten rejected the model configuration", err.Error())
	}
	return diags
}

// modelPushDeploying reports whether a deployment is still on its way to a
// terminal status. Every other status is settled, matching the Baseten CLI's
// --wait so both tools agree on when a push has finished.
func modelPushDeploying(status managementapi.DeploymentStatus) bool {
	switch status {
	case managementapi.DeploymentStatus_BUILDING,
		managementapi.DeploymentStatus_DEPLOYING,
		managementapi.DeploymentStatus_LOADING_MODEL,
		managementapi.DeploymentStatus_UPDATING:
		return true
	default:
		return false
	}
}

// modelPushWaitForDeployment polls until the deployment settles, failing on
// anything but ACTIVE. The caller's context carries the resource timeout, whose
// expiry ends the wait without cancelling the deployment. With failOnQuota, it
// also fails while the deployment is still deploying once its logs since
// pushedAt carry a quota line.
func modelPushWaitForDeployment(
	ctx context.Context,
	managementClient *client.ManagementClient,
	modelID, deploymentID string,
	failOnQuota bool,
	pushedAt time.Time,
) (*managementapi.Deployment, diag.Diagnostics) {
	var diags diag.Diagnostics

	ticker := time.NewTicker(modelPushPollInterval)
	defer ticker.Stop()

	warmupDeadline := time.Now().Add(modelPushWarmupTimeout)
	warmedUp := false
	var lastSeen *managementapi.Deployment

	for {
		deployment, err := managementClient.API().GetModelsDeploymentsDeploymentId(ctx, modelID, deploymentID)
		switch {
		case err == nil:
			warmedUp = true
			lastSeen = deployment
			if !modelPushDeploying(deployment.Status) {
				if deployment.Status != managementapi.DeploymentStatus_ACTIVE {
					diags.AddError(
						"The pushed deployment did not become active",
						fmt.Sprintf("Deployment %s settled in status %s. It still exists, so nothing is rolled "+
							"back and the next plan reads the model as it now stands.",
							deployment.Id, deployment.Status),
					)
				}
				return deployment, diags
			}
			if failOnQuota {
				line, err := modelPushQuotaLine(ctx, managementClient, modelID, deploymentID, pushedAt)
				if err != nil {
					diags.AddError(
						"Unable to read the pushed deployment's logs",
						fmt.Sprintf("fail_on_quota reads deployment %s's logs to tell whether it is blocked on "+
							"GPU quota: %v", deploymentID, err),
					)
					return deployment, diags
				}
				if line != "" {
					diags.AddError(
						"The pushed deployment is out of GPU quota",
						fmt.Sprintf("Baseten reported that the account has no GPU quota left for deployment %s:\n\n"+
							"  %s\n\n"+
							"The deployment is not cancelled and still exists at Baseten; only the wait stopped, "+
							"because fail_on_quota is set. Free up or raise the quota, or deactivate the "+
							"deployment. The next plan reads the model as it now stands.", deploymentID, line),
					)
					return deployment, diags
				}
			}
		// A deployment Baseten has only just created can read as missing for a
		// few seconds. Retry that one case, and only until the first successful
		// read, so a genuine 404 later still fails.
		case !warmedUp && modelIsNotFound(err) && time.Now().Before(warmupDeadline):
		default:
			diags.AddError("Unable to read the pushed Baseten deployment", err.Error())
			return lastSeen, diags
		}

		select {
		case <-ctx.Done():
			diags.AddError(
				"Timed out waiting for the pushed deployment",
				fmt.Sprintf("Deployment %s is still deploying at Baseten and keeps going; only the wait "+
					"stopped. Read it on the next plan, raise the create or update timeout, which covers every "+
					"push in the apply, or set wait = false on the push.", deploymentID),
			)
			return lastSeen, diags
		case <-ticker.C:
		}
	}
}

// modelPushQuotaLine returns the first log line since pushedAt in which Baseten
// reports the deployment out of GPU quota, or empty when there is none.
func modelPushQuotaLine(
	ctx context.Context,
	managementClient *client.ManagementClient,
	modelID, deploymentID string,
	pushedAt time.Time,
) (string, error) {
	// Filtering for the marker server-side means a poll returns at most one
	// line however much the deployment logs, so rereading the whole window each
	// time costs little and cannot miss a line that was ingested late.
	direction := managementapi.SortOrder_asc
	limit := 1
	includes := []string{modelPushQuotaMarker}
	params := managementapi.GetV1ModelsModelIdDeploymentsDeploymentIdLogsParams{
		Direction: &direction,
		Limit:     &limit,
		Includes:  &includes,
	}
	// The API types the start as int, which cannot hold epoch milliseconds on a
	// 32-bit build. Leaving it out falls back to the API's default window of
	// the last 30 minutes, which still covers a wait that is polling.
	if millis := pushedAt.Add(-modelPushQuotaLogSkew).UnixMilli(); int64(int(millis)) == millis {
		start := int(millis)
		params.StartEpochMillis = &start
	}

	logs, err := managementClient.API().GetModelsDeploymentsLogs(ctx, modelID, deploymentID, params)
	if err != nil {
		return "", err
	}
	for _, entry := range logs.Logs {
		if strings.Contains(entry.Message, modelPushQuotaMarker) {
			return entry.Message, nil
		}
	}
	return "", nil
}

// modelPushUpload streams the archive to the location Baseten issued credentials
// for. baseten-go leaves this to the caller so it takes no AWS dependency.
func modelPushUpload(ctx context.Context, upload client.ModelUpload) error {
	awsConfig := aws.Config{
		Region: upload.Region,
		Credentials: awscreds.NewStaticCredentialsProvider(
			upload.AccessKeyID, upload.SecretAccessKey, upload.SessionToken),
	}
	uploader := transfermanager.New(s3.NewFromConfig(awsConfig))
	_, err := uploader.UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket: &upload.Bucket,
		Key:    &upload.Key,
		Body:   upload.Body,
	})
	return err
}

// modelPushReadConfigDir loads config.yaml from dir into options: the parsed
// configuration, the verbatim text, and the archive's package-dir options.
func modelPushReadConfigDir(dir string, options *client.PushModelOptions) error {
	configPath := filepath.Join(dir, modelPushConfigFileName)
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}

	if err := yaml.Unmarshal(raw, &options.Config); err != nil {
		return fmt.Errorf("parse %s: %w", configPath, err)
	}
	if options.Config == nil {
		options.Config = map[string]any{}
	}
	// Kept verbatim for display and download. Baseten never builds from it, so
	// it keeps comments and formatting the parsed configuration has lost.
	options.RawConfig = string(raw)
	options.Archive.Dir = dir

	if externalDirs, ok := options.Config["external_package_dirs"].([]any); ok {
		for _, entry := range externalDirs {
			if asString, ok := entry.(string); ok {
				options.Archive.ExternalPackageDirs = append(options.Archive.ExternalPackageDirs, asString)
			}
		}
		// The external contents are inlined under the bundled packages dir, so
		// the configuration the build reads must not still name them. Baseten
		// rejects relative paths the extracted archive lacks.
		delete(options.Config, "external_package_dirs")
		cleared, err := yaml.Marshal(options.Config)
		if err != nil {
			return fmt.Errorf("re-serialize %s without external_package_dirs: %w", configPath, err)
		}
		options.Archive.ConfigYAMLOverride = cleared
	}
	if bundled, ok := options.Config["bundled_packages_dir"].(string); ok && bundled != "" {
		options.Archive.BundledPackagesDir = bundled
	} else {
		options.Archive.BundledPackagesDir = modelPushDefaultBundledPkgDir
	}
	return nil
}
