package provider

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Only schedules whose upsert would change are sent, matched to their ID by name.
// A new name is created without an ID and a schedule left out is deleted. The
// same instant spelled with an offset is not a change, since Baseten reports UTC.
func TestModelAutoscalingSchedulesUpdate(t *testing.T) {
	timezone := "America/New_York"
	current := &managementapi.EnvironmentAutoscalingSchedules{
		Timezone: &timezone,
		Schedules: []managementapi.EnvironmentAutoscalingSchedules_Schedules_Item{
			testAPIOneTimeSchedule(t, "schedule-launch", "launch", time.Date(2027, 1, 2, 8, 4, 5, 0, time.UTC)),
			testAPIDailySchedule(t, "schedule-nightly", "nightly", 2),
			testAPIDailySchedule(t, "schedule-dropped", "dropped", 1),
		},
	}
	planned := testScheduleCollection(t, types.StringValue(timezone), map[string]modelAutoscalingScheduleModel{
		"launch":  testOneTimeSchedule(t, "2027-01-02T03:04:05-05:00", "2027-01-02T05:04:05-05:00"),
		"nightly": testDailySchedule(t, 5),
		"added":   testDailySchedule(t, 1),
	})

	update, diags := modelAutoscalingSchedulesUpdate(t.Context(), planned, current)
	if diags.HasError() {
		t.Fatalf("got diagnostics %v, want none", diags)
	}
	if update == nil {
		t.Fatal("got no update, want one")
	}

	sent := testScheduleUpserts(t, update)
	if len(sent) != 2 {
		t.Fatalf("got upserts %v, want only added and nightly", sent)
	}
	if id, ok := sent["nightly"]; !ok || id != "schedule-nightly" {
		t.Errorf("got nightly upsert ID %q (sent %t), want schedule-nightly", id, ok)
	}
	if id, ok := sent["added"]; !ok || id != "" {
		t.Errorf("got added upsert ID %q (sent %t), want it created without one", id, ok)
	}
	if update.DeleteSchedules == nil || len(*update.DeleteSchedules) != 1 || (*update.DeleteSchedules)[0] != "schedule-dropped" {
		t.Errorf("got deletes %v, want only schedule-dropped", update.DeleteSchedules)
	}
	if update.Timezone.IsSet() {
		t.Error("got timezone sent, want it left out since it did not change")
	}
}

func TestModelAutoscalingSchedulesUpdateTimezone(t *testing.T) {
	timezone := "America/New_York"
	current := &managementapi.EnvironmentAutoscalingSchedules{
		Timezone: &timezone,
		Schedules: []managementapi.EnvironmentAutoscalingSchedules_Schedules_Item{
			testAPIDailySchedule(t, "schedule-nightly", "nightly", 2),
		},
	}
	schedules := map[string]modelAutoscalingScheduleModel{"nightly": testDailySchedule(t, 2)}

	update, diags := modelAutoscalingSchedulesUpdate(t.Context(),
		testScheduleCollection(t, types.StringValue(timezone), schedules), current)
	if diags.HasError() {
		t.Fatalf("got diagnostics %v, want none", diags)
	}
	if update != nil {
		t.Errorf("got update %+v, want none when nothing differs", update)
	}

	update, diags = modelAutoscalingSchedulesUpdate(t.Context(),
		testScheduleCollection(t, types.StringValue("Europe/Berlin"), schedules), current)
	if diags.HasError() {
		t.Fatalf("got diagnostics %v, want none", diags)
	}
	if update == nil || !update.Timezone.IsSet() {
		t.Fatalf("got update %+v, want the timezone sent", update)
	}
	if update.Schedules != nil || update.DeleteSchedules != nil {
		t.Errorf("got schedules %v and deletes %v, want only the timezone", update.Schedules, update.DeleteSchedules)
	}
}

// A block that leaves schedules out plans them unknown, which keeps the schedules
// at Baseten rather than deleting every one of them.
func TestModelAutoscalingSchedulesUpdateKeepsUnconfiguredSchedules(t *testing.T) {
	timezone := "America/New_York"
	current := &managementapi.EnvironmentAutoscalingSchedules{
		Timezone: &timezone,
		Schedules: []managementapi.EnvironmentAutoscalingSchedules_Schedules_Item{
			testAPIDailySchedule(t, "schedule-nightly", "nightly", 2),
		},
	}
	planned := testModelObject(t, modelAutoscalingSchedulesSchemaAttributes(), &modelAutoscalingSchedulesModel{
		Timezone:  types.StringValue("Europe/Berlin"),
		Schedules: types.MapUnknown(modelAutoscalingScheduleObjectType()),
	})

	update, diags := modelAutoscalingSchedulesUpdate(t.Context(), planned, current)
	if diags.HasError() {
		t.Fatalf("got diagnostics %v, want none", diags)
	}
	if update == nil || !update.Timezone.IsSet() {
		t.Fatalf("got update %+v, want the timezone sent", update)
	}
	if update.Schedules != nil || update.DeleteSchedules != nil {
		t.Errorf("got schedules %v and deletes %v, want the schedules left alone",
			update.Schedules, update.DeleteSchedules)
	}
}

// Baseten accepts a timezone on an environment with no schedules but stores
// nothing, so it is rejected rather than diffing forever.
func TestModelAutoscalingSchedulesUpdateTimezoneWithoutSchedules(t *testing.T) {
	planned := testModelObject(t, modelAutoscalingSchedulesSchemaAttributes(), &modelAutoscalingSchedulesModel{
		Timezone:  types.StringValue("Europe/Berlin"),
		Schedules: types.MapUnknown(modelAutoscalingScheduleObjectType()),
	})

	_, diags := modelAutoscalingSchedulesUpdate(t.Context(), planned, &managementapi.EnvironmentAutoscalingSchedules{})
	if len(diags.Errors()) != 1 || diags.Errors()[0].Summary() != "Timezone without schedules" {
		t.Errorf("got diagnostics %v, want one %q error", diags, "Timezone without schedules")
	}
}

func TestModelValidateAutoscalingSchedules(t *testing.T) {
	missingMinute := testDailySchedule(t, 2)
	missingMinute.StartMinute = types.Int64Null()
	oneTimeWithWeekdays := testOneTimeSchedule(t, "2027-01-02T03:04:05Z", "2027-01-02T05:04:05Z")
	oneTimeWithWeekdays.Weekdays = types.SetValueMust(types.StringType, []attr.Value{types.StringValue("MONDAY")})
	oneTimeMissingEnd := testOneTimeSchedule(t, "2027-01-02T03:04:05Z", "2027-01-02T05:04:05Z")
	oneTimeMissingEnd.EndAt = timetypes.NewRFC3339Null()

	for _, tc := range []struct {
		name      string
		timezone  types.String
		schedules map[string]modelAutoscalingScheduleModel
		wantError string
	}{
		{
			name:      "valid",
			timezone:  types.StringValue("UTC"),
			schedules: map[string]modelAutoscalingScheduleModel{"nightly": testDailySchedule(t, 2)},
		},
		{
			name:      "timezone without schedules",
			timezone:  types.StringValue("UTC"),
			schedules: map[string]modelAutoscalingScheduleModel{},
			wantError: "Timezone without schedules",
		},
		{
			name:      "recurring missing minute",
			timezone:  types.StringNull(),
			schedules: map[string]modelAutoscalingScheduleModel{"nightly": missingMinute},
			wantError: "Missing schedule field",
		},
		{
			name:      "one-time missing end",
			timezone:  types.StringNull(),
			schedules: map[string]modelAutoscalingScheduleModel{"launch": oneTimeMissingEnd},
			wantError: "Missing schedule field",
		},
		{
			name:      "one-time with recurring field",
			timezone:  types.StringNull(),
			schedules: map[string]modelAutoscalingScheduleModel{"launch": oneTimeWithWeekdays},
			wantError: "Field does not apply to this cadence",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			modelValidateAutoscalingSchedules(t.Context(), "production",
				testScheduleCollection(t, tc.timezone, tc.schedules), &diags)
			if tc.wantError == "" {
				if diags.HasError() {
					t.Errorf("got diagnostics %v, want none", diags)
				}
				return
			}
			if len(diags.Errors()) != 1 || diags.Errors()[0].Summary() != tc.wantError {
				t.Errorf("got diagnostics %v, want one %q error", diags, tc.wantError)
			}
		})
	}
}

// Omitted schedules keep the ones at Baseten, so a timezone alone is valid until
// apply shows whether any exist.
func TestModelValidateAutoscalingSchedulesTimezoneOnly(t *testing.T) {
	object := testModelObject(t, modelAutoscalingSchedulesSchemaAttributes(), &modelAutoscalingSchedulesModel{
		Timezone:  types.StringValue("Europe/Berlin"),
		Schedules: types.MapNull(modelAutoscalingScheduleObjectType()),
	})

	var diags diag.Diagnostics
	modelValidateAutoscalingSchedules(t.Context(), "production", object, &diags)
	if diags.HasError() {
		t.Errorf("got diagnostics %v, want none", diags)
	}
}

// A schedule taken from another resource is unknown while planning, which has to
// plan rather than fail to decode.
func TestModelValidateAutoscalingSchedulesUnknownSchedule(t *testing.T) {
	schedules := types.MapValueMust(modelAutoscalingScheduleObjectType(), map[string]attr.Value{
		"computed": types.ObjectUnknown(modelAutoscalingScheduleObjectType().AttrTypes),
	})
	object := testModelObject(t, modelAutoscalingSchedulesSchemaAttributes(),
		&modelAutoscalingSchedulesModel{Timezone: types.StringValue("UTC"), Schedules: schedules})

	var diags diag.Diagnostics
	modelValidateAutoscalingSchedules(t.Context(), "production", object, &diags)
	if diags.HasError() {
		t.Errorf("got diagnostics %v, want none", diags)
	}
}

func testScheduleCollection(
	t *testing.T,
	timezone types.String,
	schedules map[string]modelAutoscalingScheduleModel,
) types.Object {
	t.Helper()

	schedulesMap, diags := types.MapValueFrom(t.Context(), modelAutoscalingScheduleObjectType(), schedules)
	if diags.HasError() {
		t.Fatalf("building schedules: %v", diags)
	}
	return testModelObject(t, modelAutoscalingSchedulesSchemaAttributes(),
		&modelAutoscalingSchedulesModel{Timezone: timezone, Schedules: schedulesMap})
}

// testDailySchedule runs Mondays from startHour for one hour with 1 to 2 replicas,
// matching testAPIDailySchedule.
func testDailySchedule(t *testing.T, startHour int64) modelAutoscalingScheduleModel {
	t.Helper()

	return modelAutoscalingScheduleModel{
		Cadence:     types.StringValue("DAILY"),
		Enabled:     types.BoolValue(true),
		Weekdays:    types.SetValueMust(types.StringType, []attr.Value{types.StringValue("MONDAY")}),
		StartHour:   types.Int64Value(startHour),
		StartMinute: types.Int64Value(0),
		EndHour:     types.Int64Value(startHour + 1),
		EndMinute:   types.Int64Value(0),
		StartAt:     timetypes.NewRFC3339Null(),
		EndAt:       timetypes.NewRFC3339Null(),
		Autoscaling: testScheduleAutoscaling(t),
	}
}

func testOneTimeSchedule(t *testing.T, startAt, endAt string) modelAutoscalingScheduleModel {
	t.Helper()

	return modelAutoscalingScheduleModel{
		Cadence:     types.StringValue(modelOneTimeScheduleCadence),
		Enabled:     types.BoolValue(true),
		Weekdays:    types.SetNull(types.StringType),
		StartHour:   types.Int64Null(),
		StartMinute: types.Int64Null(),
		EndHour:     types.Int64Null(),
		EndMinute:   types.Int64Null(),
		StartAt:     timetypes.NewRFC3339ValueMust(startAt),
		EndAt:       timetypes.NewRFC3339ValueMust(endAt),
		Autoscaling: testScheduleAutoscaling(t),
	}
}

func testScheduleAutoscaling(t *testing.T) types.Object {
	t.Helper()

	return testModelObject(t, modelScheduleAutoscalingSchemaAttributes(), &modelAutoscalingModel{
		MinReplica: types.Int64Value(1),
		MaxReplica: types.Int64Value(2),
	})
}

func testAPIDailySchedule(t *testing.T, id, name string, startHour int) managementapi.EnvironmentAutoscalingSchedules_Schedules_Item {
	t.Helper()

	endHour := startHour + 1
	var item managementapi.EnvironmentAutoscalingSchedules_Schedules_Item
	if err := item.FromAutoscalingSchedule(managementapi.AutoscalingSchedule{
		AutoscalingSettings: managementapi.AutoscalingScheduleSettings{MinReplica: 1, MaxReplica: 2},
		Cadence:             managementapi.AutoscalingScheduleCadence_DAILY,
		Enabled:             true,
		Id:                  id,
		Name:                name,
		StartHour:           &startHour,
		EndHour:             &endHour,
		Weekdays:            []managementapi.AutoscalingScheduleWeekday{managementapi.AutoscalingScheduleWeekday_MONDAY},
	}); err != nil {
		t.Fatalf("building schedule: %v", err)
	}
	return item
}

// testAPIOneTimeSchedule runs for two hours from startAt.
func testAPIOneTimeSchedule(t *testing.T, id, name string, startAt time.Time) managementapi.EnvironmentAutoscalingSchedules_Schedules_Item {
	t.Helper()

	var item managementapi.EnvironmentAutoscalingSchedules_Schedules_Item
	if err := item.FromOneTimeAutoscalingSchedule(managementapi.OneTimeAutoscalingSchedule{
		AutoscalingSettings: managementapi.AutoscalingScheduleSettings{MinReplica: 1, MaxReplica: 2},
		Cadence:             modelOneTimeScheduleCadence,
		Enabled:             true,
		Id:                  id,
		Name:                name,
		StartAt:             startAt,
		EndAt:               startAt.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("building schedule: %v", err)
	}
	return item
}

// testScheduleUpserts returns the ID each sent upsert carries, keyed by name, with
// an empty ID for a create.
func testScheduleUpserts(t *testing.T, update *managementapi.UpdateAutoscalingScheduleSettings) map[string]string {
	t.Helper()

	sent := map[string]string{}
	if update.Schedules == nil {
		return sent
	}
	for _, item := range *update.Schedules {
		encoded, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("encoding upsert: %v", err)
		}
		var upsert struct {
			Name string  `json:"name"`
			ID   *string `json:"id"`
		}
		if err := json.Unmarshal(encoded, &upsert); err != nil {
			t.Fatalf("decoding upsert: %v", err)
		}
		id := ""
		if upsert.ID != nil {
			id = *upsert.ID
		}
		sent[upsert.Name] = id
	}
	return sent
}
