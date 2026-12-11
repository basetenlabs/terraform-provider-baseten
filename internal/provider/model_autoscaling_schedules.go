package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const modelOneTimeScheduleCadence = "ONE_TIME"

// modelAutoscalingSchedulesModel mirrors the API's schedule collection: one
// timezone shared by every schedule, and the schedules keyed by name, which is
// unique per environment and the only identity a configuration can carry. The
// server's schedule IDs never reach the configuration; they are looked up by
// name from a read whenever a write needs them.
type modelAutoscalingSchedulesModel struct {
	Timezone  types.String `tfsdk:"timezone"`
	Schedules types.Map    `tfsdk:"schedules"`
}

// modelAutoscalingScheduleModel is one schedule. Cadence decides which fields
// apply, as it does in the API: recurring schedules use the weekdays and the
// hour and minute window, one-time schedules use start_at and end_at.
type modelAutoscalingScheduleModel struct {
	Cadence     types.String      `tfsdk:"cadence"`
	Enabled     types.Bool        `tfsdk:"enabled"`
	Weekdays    types.Set         `tfsdk:"weekdays"`
	StartHour   types.Int64       `tfsdk:"start_hour"`
	StartMinute types.Int64       `tfsdk:"start_minute"`
	EndHour     types.Int64       `tfsdk:"end_hour"`
	EndMinute   types.Int64       `tfsdk:"end_minute"`
	StartAt     timetypes.RFC3339 `tfsdk:"start_at"`
	EndAt       timetypes.RFC3339 `tfsdk:"end_at"`
	Autoscaling types.Object      `tfsdk:"autoscaling"`
}

func modelAutoscalingSchedulesSchemaAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"timezone": schema.StringAttribute{
			MarkdownDescription: "IANA timezone shared by every schedule on the environment, for example " +
				"`America/New_York`. Required for the first schedule. Left out, the current timezone is kept.",
			Optional: true,
			Computed: true,
		},
		"schedules": schema.MapNestedAttribute{
			MarkdownDescription: "Schedules keyed by name, which is unique among the environment's schedules. " +
				"This is the complete set: schedules at Baseten that are not listed are deleted.",
			Optional:     true,
			NestedObject: schema.NestedAttributeObject{Attributes: modelAutoscalingScheduleSchemaAttributes()},
		},
	}
}

func modelAutoscalingScheduleSchemaAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"cadence": schema.StringAttribute{
			MarkdownDescription: "Shape of the schedule. One of `DAILY` or `HOURLY`, which are recurring and use " +
				"`weekdays` and the hour and minute window, or `ONE_TIME`, which uses `start_at` and `end_at`.",
			Required: true,
		},
		"enabled": schema.BoolAttribute{
			MarkdownDescription: "Whether the schedule is enabled. Defaults to true.",
			Optional:            true,
			Computed:            true,
			Default:             booldefault.StaticBool(true),
		},
		"weekdays": schema.SetAttribute{
			MarkdownDescription: "Weekdays on which the schedule runs, for example `MONDAY`. Recurring schedules only.",
			Optional:            true,
			ElementType:         types.StringType,
		},
		"start_hour": schema.Int64Attribute{
			MarkdownDescription: "Start hour in the environment schedule timezone. Omit for unrestricted " +
				"`HOURLY` schedules. Recurring schedules only.",
			Optional: true,
		},
		"start_minute": schema.Int64Attribute{
			MarkdownDescription: "Start minute of the schedule window. Required for recurring schedules.",
			Optional:            true,
		},
		"end_hour": schema.Int64Attribute{
			MarkdownDescription: "End hour in the environment schedule timezone. Omit for unrestricted " +
				"`HOURLY` schedules. Recurring schedules only.",
			Optional: true,
		},
		"end_minute": schema.Int64Attribute{
			MarkdownDescription: "End minute of the schedule window. Required for recurring schedules.",
			Optional:            true,
		},
		"start_at": schema.StringAttribute{
			MarkdownDescription: "Inclusive start of the schedule window in RFC 3339 format. New schedules must " +
				"start in the future. Required for one-time schedules.",
			Optional:   true,
			CustomType: timetypes.RFC3339Type{},
		},
		"end_at": schema.StringAttribute{
			MarkdownDescription: "Exclusive end of the schedule window in RFC 3339 format. Required for " +
				"one-time schedules.",
			Optional:   true,
			CustomType: timetypes.RFC3339Type{},
		},
		"autoscaling": schema.SingleNestedAttribute{
			MarkdownDescription: "Autoscaling settings while the schedule is active. Attributes left out " +
				"follow the environment's own `autoscaling`.",
			Required:   true,
			Attributes: modelScheduleAutoscalingSchemaAttributes(),
		},
	}
}

// modelScheduleAutoscalingSchemaAttributes matches the environment's autoscaling
// attributes, so it shares modelAutoscalingModel, but null here is a value: it
// stores no override, and the environment's own value applies.
func modelScheduleAutoscalingSchemaAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"min_replica": schema.Int64Attribute{
			MarkdownDescription: "Minimum number of replicas.",
			Required:            true,
		},
		"max_replica": schema.Int64Attribute{
			MarkdownDescription: "Maximum number of replicas.",
			Required:            true,
		},
		"concurrency_target": schema.Int64Attribute{
			MarkdownDescription: "Number of requests per replica before scaling up.",
			Optional:            true,
		},
		"autoscaling_window": schema.Int64Attribute{
			MarkdownDescription: "Timeframe of traffic considered for autoscaling decisions, in seconds.",
			Optional:            true,
		},
		"scale_down_delay": schema.Int64Attribute{
			MarkdownDescription: "Waiting period before scaling down any active replica, in seconds.",
			Optional:            true,
		},
		"target_utilization_percentage": schema.Int64Attribute{
			MarkdownDescription: "Target utilization percentage for scaling up and down.",
			Optional:            true,
		},
		"max_scale_down_rate": schema.Int64Attribute{
			MarkdownDescription: "Maximum percentage of replicas that can be removed per autoscaling window.",
			Optional:            true,
		},
		"target_in_flight_tokens": schema.Int64Attribute{
			MarkdownDescription: "Target number of in-flight tokens for autoscaling decisions. Early access only.",
			Optional:            true,
		},
	}
}

func modelAutoscalingScheduleObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: attrTypesOf(modelAutoscalingScheduleSchemaAttributes())}
}

// modelAutoscalingSchedulesFromAPI builds the collection as Baseten reports it.
// With no schedules there is no timezone either, since Baseten stores it on each
// schedule, and the map is null rather than empty.
func modelAutoscalingSchedulesFromAPI(
	ctx context.Context,
	collection *managementapi.EnvironmentAutoscalingSchedules,
) (types.Object, diag.Diagnostics) {
	var diags diag.Diagnostics
	settings := modelAutoscalingSchedulesModel{
		Timezone:  types.StringNull(),
		Schedules: types.MapNull(modelAutoscalingScheduleObjectType()),
	}
	if collection != nil && len(collection.Schedules) > 0 {
		if collection.Timezone != nil {
			settings.Timezone = types.StringValue(*collection.Timezone)
		}
		schedules := make(map[string]modelAutoscalingScheduleModel, len(collection.Schedules))
		for _, item := range collection.Schedules {
			name, _, schedule, scheduleDiags := modelAutoscalingScheduleFromAPI(ctx, item)
			diags.Append(scheduleDiags...)
			schedules[name] = schedule
		}
		if diags.HasError() {
			return types.ObjectNull(attrTypesOf(modelAutoscalingSchedulesSchemaAttributes())), diags
		}
		schedulesMap, mapDiags := types.MapValueFrom(ctx, modelAutoscalingScheduleObjectType(), schedules)
		diags.Append(mapDiags...)
		settings.Schedules = schedulesMap
	}
	object, objectDiags := types.ObjectValueFrom(ctx, attrTypesOf(modelAutoscalingSchedulesSchemaAttributes()), &settings)
	diags.Append(objectDiags...)
	return object, diags
}

// modelAutoscalingScheduleFromAPI converts one schedule from a read, returning
// its name and server ID alongside it.
func modelAutoscalingScheduleFromAPI(
	ctx context.Context,
	item managementapi.EnvironmentAutoscalingSchedules_Schedules_Item,
) (string, string, modelAutoscalingScheduleModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	schedule := modelAutoscalingScheduleModel{
		Weekdays:    types.SetNull(types.StringType),
		StartHour:   types.Int64Null(),
		StartMinute: types.Int64Null(),
		EndHour:     types.Int64Null(),
		EndMinute:   types.Int64Null(),
		StartAt:     timetypes.NewRFC3339Null(),
		EndAt:       timetypes.NewRFC3339Null(),
	}

	cadence, err := item.Discriminator()
	if err != nil {
		diags.AddError("Unable to read Baseten autoscaling schedule", err.Error())
		return "", "", schedule, diags
	}
	var name, id string
	var settings managementapi.AutoscalingScheduleSettings
	if cadence == modelOneTimeScheduleCadence {
		oneTime, err := item.AsOneTimeAutoscalingSchedule()
		if err != nil {
			diags.AddError("Unable to read Baseten autoscaling schedule", err.Error())
			return "", "", schedule, diags
		}
		name, id, settings = oneTime.Name, oneTime.Id, oneTime.AutoscalingSettings
		schedule.Enabled = types.BoolValue(oneTime.Enabled)
		// NewRFC3339TimeValue drops fractional seconds, which Baseten keeps.
		schedule.StartAt = timetypes.NewRFC3339ValueMust(oneTime.StartAt.Format(time.RFC3339Nano))
		schedule.EndAt = timetypes.NewRFC3339ValueMust(oneTime.EndAt.Format(time.RFC3339Nano))
	} else {
		recurring, err := item.AsAutoscalingSchedule()
		if err != nil {
			diags.AddError("Unable to read Baseten autoscaling schedule", err.Error())
			return "", "", schedule, diags
		}
		name, id, settings = recurring.Name, recurring.Id, recurring.AutoscalingSettings
		schedule.Enabled = types.BoolValue(recurring.Enabled)
		weekdays := make([]string, 0, len(recurring.Weekdays))
		for _, weekday := range recurring.Weekdays {
			weekdays = append(weekdays, string(weekday))
		}
		weekdaysSet, setDiags := types.SetValueFrom(ctx, types.StringType, weekdays)
		diags.Append(setDiags...)
		schedule.Weekdays = weekdaysSet
		schedule.StartHour = modelInt64PointerValue(recurring.StartHour)
		schedule.StartMinute = types.Int64Value(int64(recurring.StartMinute))
		schedule.EndHour = modelInt64PointerValue(recurring.EndHour)
		schedule.EndMinute = types.Int64Value(int64(recurring.EndMinute))
	}
	schedule.Cadence = types.StringValue(cadence)

	autoscaling, autoscalingDiags := types.ObjectValueFrom(ctx, attrTypesOf(modelScheduleAutoscalingSchemaAttributes()), &modelAutoscalingModel{
		MinReplica:                  types.Int64Value(int64(settings.MinReplica)),
		MaxReplica:                  types.Int64Value(int64(settings.MaxReplica)),
		ConcurrencyTarget:           modelInt64PointerValue(settings.ConcurrencyTarget),
		AutoscalingWindow:           modelInt64PointerValue(settings.AutoscalingWindow),
		ScaleDownDelay:              modelInt64PointerValue(settings.ScaleDownDelay),
		TargetUtilizationPercentage: modelInt64PointerValue(settings.TargetUtilizationPercentage),
		MaxScaleDownRate:            modelInt64PointerValue(settings.MaxScaleDownRate),
		TargetInFlightTokens:        modelInt64PointerValue(settings.TargetInFlightTokens),
	})
	diags.Append(autoscalingDiags...)
	schedule.Autoscaling = autoscaling
	return name, id, schedule, diags
}

// modelAutoscalingScheduleUpsert builds the upsert for one schedule. id is nil to
// create it. Times are sent in UTC, so the same instant always encodes the same
// way, which is what lets modelAutoscalingSchedulesUpdate compare an upsert built
// from the plan with one built from a read.
func modelAutoscalingScheduleUpsert(
	ctx context.Context,
	name string,
	id *string,
	schedule modelAutoscalingScheduleModel,
) (managementapi.UpdateAutoscalingScheduleSettings_Schedules_Item, diag.Diagnostics) {
	var item managementapi.UpdateAutoscalingScheduleSettings_Schedules_Item
	var autoscaling modelAutoscalingModel
	diags := schedule.Autoscaling.As(ctx, &autoscaling, modelObjectAsOptions)
	if diags.HasError() {
		return item, diags
	}
	settings := managementapi.AutoscalingScheduleSettingsRequest{
		MinReplica:                  int(autoscaling.MinReplica.ValueInt64()),
		MaxReplica:                  int(autoscaling.MaxReplica.ValueInt64()),
		ConcurrencyTarget:           modelIntPointer(autoscaling.ConcurrencyTarget),
		AutoscalingWindow:           modelIntPointer(autoscaling.AutoscalingWindow),
		ScaleDownDelay:              modelIntPointer(autoscaling.ScaleDownDelay),
		TargetUtilizationPercentage: modelIntPointer(autoscaling.TargetUtilizationPercentage),
		MaxScaleDownRate:            modelIntPointer(autoscaling.MaxScaleDownRate),
		TargetInFlightTokens:        modelIntPointer(autoscaling.TargetInFlightTokens),
	}
	// Defaulted to true in the schema, so only a value from a stale or hand-built
	// object would be unset.
	enabled := schedule.Enabled.IsNull() || schedule.Enabled.IsUnknown() || schedule.Enabled.ValueBool()

	var err error
	if schedule.Cadence.ValueString() == modelOneTimeScheduleCadence {
		startAt, startDiags := schedule.StartAt.ValueRFC3339Time()
		diags.Append(startDiags...)
		endAt, endDiags := schedule.EndAt.ValueRFC3339Time()
		diags.Append(endDiags...)
		if diags.HasError() {
			return item, diags
		}
		err = item.FromOneTimeAutoscalingScheduleUpsert(managementapi.OneTimeAutoscalingScheduleUpsert{
			AutoscalingSettings: settings,
			Cadence:             modelOneTimeScheduleCadence,
			Enabled:             enabled,
			EndAt:               endAt.UTC(),
			Id:                  id,
			Name:                name,
			StartAt:             startAt.UTC(),
		})
	} else {
		var weekdays []string
		diags.Append(schedule.Weekdays.ElementsAs(ctx, &weekdays, false)...)
		if diags.HasError() {
			return item, diags
		}
		// Sets have no order, so sort to make the same set always encode the same way.
		sort.Strings(weekdays)
		upsertWeekdays := make([]managementapi.AutoscalingScheduleWeekday, 0, len(weekdays))
		for _, weekday := range weekdays {
			upsertWeekdays = append(upsertWeekdays, managementapi.AutoscalingScheduleWeekday(weekday))
		}
		err = item.FromAutoscalingScheduleUpsert(managementapi.AutoscalingScheduleUpsert{
			AutoscalingSettings: settings,
			Cadence:             managementapi.AutoscalingScheduleUpsertCadence(schedule.Cadence.ValueString()),
			Enabled:             enabled,
			EndHour:             modelIntPointer(schedule.EndHour),
			EndMinute:           int(schedule.EndMinute.ValueInt64()),
			Id:                  id,
			Name:                name,
			StartHour:           modelIntPointer(schedule.StartHour),
			StartMinute:         int(schedule.StartMinute.ValueInt64()),
			Weekdays:            upsertWeekdays,
		})
	}
	if err != nil {
		diags.AddError(fmt.Sprintf("Unable to build autoscaling schedule %q", name), err.Error())
	}
	return item, diags
}

// modelAutoscalingSchedulesUpdate builds the schedule payload for a configured
// collection, which is authoritative: a schedule missing from it is deleted. Only
// what differs from current is sent: schedules whose upsert would change, and
// the timezone when it moves. It returns nil when the configuration left the
// collection out, or nothing differs.
func modelAutoscalingSchedulesUpdate(
	ctx context.Context,
	planned types.Object,
	current *managementapi.EnvironmentAutoscalingSchedules,
) (*managementapi.UpdateAutoscalingScheduleSettings, diag.Diagnostics) {
	var diags diag.Diagnostics
	if !modelIsSet(planned) {
		return nil, diags
	}
	var settings modelAutoscalingSchedulesModel
	diags.Append(planned.As(ctx, &settings, modelObjectAsOptions)...)
	plannedSchedules := map[string]modelAutoscalingScheduleModel{}
	if modelIsSet(settings.Schedules) {
		diags.Append(settings.Schedules.ElementsAs(ctx, &plannedSchedules, false)...)
	}
	if diags.HasError() {
		return nil, diags
	}

	type currentSchedule struct {
		id     string
		upsert managementapi.UpdateAutoscalingScheduleSettings_Schedules_Item
	}
	currentByName := map[string]currentSchedule{}
	var currentTimezone *string
	if current != nil {
		currentTimezone = current.Timezone
		for _, item := range current.Schedules {
			name, id, schedule, scheduleDiags := modelAutoscalingScheduleFromAPI(ctx, item)
			diags.Append(scheduleDiags...)
			upsert, upsertDiags := modelAutoscalingScheduleUpsert(ctx, name, &id, schedule)
			diags.Append(upsertDiags...)
			currentByName[name] = currentSchedule{id: id, upsert: upsert}
		}
	}
	if diags.HasError() {
		return nil, diags
	}

	update := managementapi.UpdateAutoscalingScheduleSettings{}
	var upserts []managementapi.UpdateAutoscalingScheduleSettings_Schedules_Item
	for _, name := range modelSortedScheduleNames(plannedSchedules) {
		var id *string
		existing, found := currentByName[name]
		if found {
			id = &existing.id
		}
		upsert, upsertDiags := modelAutoscalingScheduleUpsert(ctx, name, id, plannedSchedules[name])
		diags.Append(upsertDiags...)
		if diags.HasError() {
			return nil, diags
		}
		if found {
			same, err := modelSameJSON(upsert, existing.upsert)
			if err != nil {
				diags.AddError(fmt.Sprintf("Unable to compare autoscaling schedule %q", name), err.Error())
				return nil, diags
			}
			if same {
				continue
			}
		}
		upserts = append(upserts, upsert)
	}
	if len(upserts) > 0 {
		update.Schedules = &upserts
	}

	// Only a configured map is the complete set. One that is not set leaves the
	// schedules at Baseten alone.
	var deletes []string
	if modelIsSet(settings.Schedules) {
		for name, existing := range currentByName {
			if _, kept := plannedSchedules[name]; !kept {
				deletes = append(deletes, existing.id)
			}
		}
	}
	if len(deletes) > 0 {
		sort.Strings(deletes)
		update.DeleteSchedules = &deletes
	}

	// Baseten accepts a timezone with no schedules but stores nothing, which would
	// diff forever.
	if modelIsSet(settings.Timezone) && !modelIsSet(settings.Schedules) && len(currentByName) == 0 {
		diags.AddError("Timezone without schedules",
			"Baseten stores the timezone on each schedule, so it cannot be set on an environment with no "+
				"schedules. Add a schedule or remove the timezone.")
		return nil, diags
	}
	if modelIsSet(settings.Timezone) && (currentTimezone == nil || *currentTimezone != settings.Timezone.ValueString()) {
		timezone := settings.Timezone.ValueString()
		update.Timezone = managementapi.NewOptional(&timezone)
	}

	if update.Schedules == nil && update.DeleteSchedules == nil && !update.Timezone.IsSet() {
		return nil, diags
	}
	return &update, diags
}

// modelValidateAutoscalingSchedules checks what Baseten cannot see once the
// request is built: a recurring schedule's minutes are plain integers on the
// wire, so a missing one would be sent as 0 and read back as a perpetual diff,
// and fields from the other cadence would be dropped silently. A timezone with an
// empty schedules map is rejected too, since Baseten stores it on each schedule
// and would lose it.
func modelValidateAutoscalingSchedules(
	ctx context.Context,
	environmentName string,
	object types.Object,
	diags *diag.Diagnostics,
) {
	if !modelIsSet(object) {
		return
	}
	var settings modelAutoscalingSchedulesModel
	if diags.Append(object.As(ctx, &settings, modelObjectAsOptions)...); diags.HasError() {
		return
	}
	at := path.Root("environments").AtMapKey(environmentName).AtName("autoscaling_schedules")

	// Omitted schedules keep the ones at Baseten, so that case is checked on apply.
	if modelIsSet(settings.Timezone) && modelIsSet(settings.Schedules) && len(settings.Schedules.Elements()) == 0 {
		diags.AddAttributeError(at.AtName("timezone"), "Timezone without schedules",
			"Baseten stores the timezone on each schedule, so it cannot be set on an environment with no "+
				"schedules. Add a schedule or remove the timezone.")
	}
	if !modelIsSet(settings.Schedules) {
		return
	}
	// A schedule taken from another resource can be unknown while planning, and
	// cannot be decoded until it resolves, so it is validated then.
	schedules := map[string]modelAutoscalingScheduleModel{}
	for name, element := range settings.Schedules.Elements() {
		object, ok := element.(types.Object)
		if !ok || !modelIsSet(object) {
			continue
		}
		var schedule modelAutoscalingScheduleModel
		if diags.Append(object.As(ctx, &schedule, modelObjectAsOptions)...); diags.HasError() {
			return
		}
		schedules[name] = schedule
	}
	for _, name := range modelSortedScheduleNames(schedules) {
		schedule := schedules[name]
		if schedule.Cadence.IsUnknown() {
			continue
		}
		scheduleAt := at.AtName("schedules").AtMapKey(name)
		oneTime := schedule.Cadence.ValueString() == modelOneTimeScheduleCadence
		fields := []struct {
			name      string
			value     interface{ IsNull() bool }
			recurring bool
		}{
			{"weekdays", schedule.Weekdays, true},
			{"start_hour", schedule.StartHour, true},
			{"start_minute", schedule.StartMinute, true},
			{"end_hour", schedule.EndHour, true},
			{"end_minute", schedule.EndMinute, true},
			{"start_at", schedule.StartAt, false},
			{"end_at", schedule.EndAt, false},
		}
		for _, field := range fields {
			if field.recurring == oneTime && !field.value.IsNull() {
				diags.AddAttributeError(scheduleAt.AtName(field.name), "Field does not apply to this cadence",
					fmt.Sprintf("%s is not used by %s schedules.", field.name, schedule.Cadence.ValueString()))
			}
		}
		var required []string
		if oneTime {
			required = []string{"start_at", "end_at"}
		} else {
			required = []string{"weekdays", "start_minute", "end_minute"}
		}
		for _, field := range fields {
			for _, requiredName := range required {
				if field.name == requiredName && field.value.IsNull() {
					diags.AddAttributeError(scheduleAt.AtName(field.name), "Missing schedule field",
						fmt.Sprintf("%s is required for %s schedules.", field.name, schedule.Cadence.ValueString()))
				}
			}
		}
	}
}

func modelSortedScheduleNames(schedules map[string]modelAutoscalingScheduleModel) []string {
	names := make([]string, 0, len(schedules))
	for name := range schedules {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// modelSameJSON reports whether two payloads encode the same JSON, comparing
// decoded values so key order does not matter.
func modelSameJSON(a, b any) (bool, error) {
	var decoded [2]any
	for i, value := range []any{a, b} {
		encoded, err := json.Marshal(value)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(encoded, &decoded[i]); err != nil {
			return false, err
		}
	}
	return reflect.DeepEqual(decoded[0], decoded[1]), nil
}
