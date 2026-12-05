package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	raff "github.com/rafftechnologies/raff-go"
)

// fakeMaintenanceAPI is a running PostgreSQL database with a weekly window.
// Setting the window answers 400 with refuseMessage when it is set.
type fakeMaintenanceAPI struct {
	mu            sync.Mutex
	day, hour     int
	auto          bool
	refuseMessage string
	calls         []string
}

func (f *fakeMaintenanceAPI) maintenanceBody() string {
	return `{"success":true,"maintenance":{"window_day":` + strconv.Itoa(f.day) + `,"window_hour":` + strconv.Itoa(f.hour) +
		`,"window_auto":` + strconv.FormatBool(f.auto) + `,"window_raff_only":false,"upcoming":null,"history":[],"upgrades":[]}}`
}

func (f *fakeMaintenanceAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := "/api/v1/databases/" + upgradeTestDBID
	db := `{"success":true,"database":{"database_id":"` + upgradeTestDBID + `","name":"orders","engine":"postgres","engine_version":"18","status":"running","plan_id":3,"storage_gb":20}}`
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/databases":
		f.calls = append(f.calls, "create")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(db))
	case r.Method == http.MethodGet && r.URL.Path == base:
		_, _ = w.Write([]byte(db))
	case r.Method == http.MethodGet && r.URL.Path == base+"/maintenance":
		_, _ = w.Write([]byte(f.maintenanceBody()))
	case r.Method == http.MethodPut && r.URL.Path == base+"/maintenance/window":
		b, _ := io.ReadAll(r.Body)
		f.calls = append(f.calls, "window "+string(b))
		if f.refuseMessage != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":false,"error":"` + f.refuseMessage + `"}`))
			return
		}
		var body struct{ Day, Hour int }
		_ = json.Unmarshal(b, &body)
		f.day, f.hour, f.auto = body.Day, body.Hour, false
		_, _ = w.Write([]byte(f.maintenanceBody()))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"success":false,"error":"not found"}`))
	}
}

// windowState is databaseState with a maintenance window.
func windowState(day, hour int, auto bool) *terraform.InstanceState {
	s := databaseState("postgres", "18")
	s.Attributes["maintenance_day"] = strconv.Itoa(day)
	s.Attributes["maintenance_hour"] = strconv.Itoa(hour)
	s.Attributes["maintenance_auto"] = strconv.FormatBool(auto)
	return s
}

func applyWindow(t *testing.T, api *fakeMaintenanceAPI, state *terraform.InstanceState, cfg *terraform.ResourceConfig) (*terraform.InstanceState, diag.Diagnostics) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	client := raff.NewFromToken("test", raff.SetBaseURL(srv.URL), raff.SetProjectID("00000000-0000-0000-0000-000000000001"))
	diff, err := resourceDatabase().SimpleDiff(context.Background(), state, cfg, client)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return resourceDatabase().Apply(context.Background(), state, diff, client)
}

// Without a window in the configuration, a window Raff picked again plans no
// change.
func TestDatabaseUnsetWindowNoDiffWhenRaffRepicks(t *testing.T) {
	diff, err := planDatabase(t, windowState(3, 2, true), databaseConfig("postgres", "", nil))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if diff != nil && !diff.Empty() {
		t.Fatalf("want no change, got %+v", diff.Attributes)
	}
}

// A window removed from the configuration is kept: no change is planned.
func TestDatabaseRemovedWindowNoDiff(t *testing.T) {
	diff, err := planDatabase(t, windowState(2, 2, false), databaseConfig("postgres", "", nil))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if diff != nil && !diff.Empty() {
		t.Fatalf("want no change, got %+v", diff.Attributes)
	}
}

// Day and hour are set together and within range.
func TestDatabaseWindowValidated(t *testing.T) {
	cases := map[string]map[string]any{
		"day without hour":  {"maintenance_day": 2},
		"hour without day":  {"maintenance_hour": 2},
		"day out of range":  {"maintenance_day": 7, "maintenance_hour": 2},
		"hour out of range": {"maintenance_day": 2, "maintenance_hour": 24},
	}
	for name, extra := range cases {
		if diags := resourceDatabase().Validate(databaseConfig("postgres", "", extra)); !diags.HasError() {
			t.Errorf("%s: want an error", name)
		}
	}
	if diags := resourceDatabase().Validate(databaseConfig("postgres", "", map[string]any{"maintenance_day": 0, "maintenance_hour": 0})); diags.HasError() {
		t.Errorf("Sunday 00:00: %v", diags)
	}
}

// Setting the window changes it in place and reads it back.
func TestDatabaseWindowApplySets(t *testing.T) {
	api := &fakeMaintenanceAPI{day: 0, hour: 7, auto: true}
	state, diags := applyWindow(t, api, windowState(0, 7, true), databaseConfig("postgres", "", map[string]any{"maintenance_day": 2, "maintenance_hour": 2}))
	if diags.HasError() {
		t.Fatalf("apply: %v", diags)
	}
	if got := strings.Join(api.calls, ","); got != `window {"day":2,"hour":2}` {
		t.Errorf("calls %s", got)
	}
	if state.Attributes["maintenance_day"] != "2" || state.Attributes["maintenance_hour"] != "2" || state.Attributes["maintenance_auto"] != "false" {
		t.Errorf("state %v", state.Attributes)
	}
}

// Setting the window ends Raff's pick, so the plan does not carry the old
// maintenance_auto into the apply: it is known after it.
func TestDatabaseWindowChangePlansAutoAsUnknown(t *testing.T) {
	diff, err := planDatabase(t, windowState(0, 7, true), databaseConfig("postgres", "", map[string]any{"maintenance_day": 2, "maintenance_hour": 2}))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if a := diff.Attributes["maintenance_auto"]; a == nil || !a.NewComputed {
		t.Errorf("maintenance_auto %+v, want known after apply", a)
	}
}

// The free plan's refusal is the API's sentence, and the state keeps the
// window Raff picked.
func TestDatabaseWindowFreePlanRefused(t *testing.T) {
	const refusal = "The maintenance window of a free database is picked by Raff and cannot be changed."
	api := &fakeMaintenanceAPI{day: 0, hour: 7, auto: true, refuseMessage: refusal}
	state, diags := applyWindow(t, api, windowState(0, 7, true), databaseConfig("postgres", "", map[string]any{"maintenance_day": 2, "maintenance_hour": 2}))
	if !diags.HasError() || diags[0].Summary != "The maintenance window was not set" || diags[0].Detail != refusal {
		t.Fatalf("diagnostics %v, want the API's sentence", diags)
	}
	if state == nil || state.Attributes["maintenance_day"] != "0" || state.Attributes["maintenance_hour"] != "7" {
		t.Fatalf("state %+v, want the old window", state)
	}
}

// A new database without plan_id is free: a window is refused at plan time,
// before the database is created.
func TestDatabaseWindowOnNewFreeDatabaseRefusedAtPlan(t *testing.T) {
	cfg := terraform.NewResourceConfigRaw(map[string]any{"name": "orders", "maintenance_day": 2, "maintenance_hour": 2})
	_, err := resourceDatabase().SimpleDiff(context.Background(), nil, cfg, nil)
	want := "maintenance_day and maintenance_hour need a paid plan_id: Raff picks the maintenance window of a free database"
	if err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
}

// A new database with a window gets it once it is running.
func TestDatabaseWindowSetAtCreate(t *testing.T) {
	api := &fakeMaintenanceAPI{day: 0, hour: 7, auto: true}
	cfg := terraform.NewResourceConfigRaw(map[string]any{"name": "orders", "plan_id": 3, "maintenance_day": 0, "maintenance_hour": 3})
	state, diags := applyWindow(t, api, nil, cfg)
	if diags.HasError() {
		t.Fatalf("apply: %v", diags)
	}
	if got := strings.Join(api.calls, ","); got != `create,window {"day":0,"hour":3}` {
		t.Errorf("calls %s", got)
	}
	if state.Attributes["maintenance_day"] != "0" || state.Attributes["maintenance_hour"] != "3" || state.Attributes["maintenance_auto"] != "false" {
		t.Errorf("state %v", state.Attributes)
	}
}

// Without a window, a new database leaves it to Raff.
func TestDatabaseNoWindowAtCreate(t *testing.T) {
	api := &fakeMaintenanceAPI{day: 0, hour: 7, auto: true}
	state, diags := applyWindow(t, api, nil, terraform.NewResourceConfigRaw(map[string]any{"name": "orders", "plan_id": 3}))
	if diags.HasError() {
		t.Fatalf("apply: %v", diags)
	}
	if got := strings.Join(api.calls, ","); got != "create" {
		t.Errorf("calls %s, want create only", got)
	}
	if state.Attributes["maintenance_auto"] != "true" || state.Attributes["maintenance_hour"] != "7" {
		t.Errorf("state %v", state.Attributes)
	}
}
