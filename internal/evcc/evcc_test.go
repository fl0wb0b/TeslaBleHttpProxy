package evcc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// house simulates evcc and the cars plugged into its loadpoints.
type house struct {
	t       *testing.T
	lps     []*loadpoint
	plugged map[int]string // loadpoint index -> VIN really plugged in
	phases  map[int]float64
	writes  []string
	reads   int
	fail    string // reject writes whose path contains this
	down    bool   // evcc has just started and knows no loadpoints yet
	onRead  func()
}

func (h *house) amps(i int) float64 {
	return min(h.lps[i].OfferedCurrent, h.lps[i].MaxCurrent)
}

func (h *house) read(_ context.Context, vin string) (Car, error) {
	h.reads++
	if h.onRead != nil {
		h.onRead()
	}
	for i, v := range h.plugged {
		if v == vin && h.lps[i].Charging {
			amps := h.amps(i)
			return Car{Charging: true, PowerKW: float64(int(amps * 230 * h.phases[i] / 1000 * 0.955)), Amps: amps}, nil
		}
	}
	return Car{}, errors.New("vehicle is sleeping")
}

func (h *house) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/state" {
		for i, lp := range h.lps {
			if h.phases[i] > 0 && lp.Charging {
				lp.ChargePower = h.amps(i) * 230 * h.phases[i]
			}
		}
		lps := h.lps
		if h.down {
			lps = nil
		}
		json.NewEncoder(w).Encode(map[string]any{"loadpoints": lps})
		return
	}
	if h.fail != "" && strings.Contains(r.URL.Path, h.fail) {
		http.Error(w, "no", http.StatusInternalServerError)
		return
	}
	h.writes = append(h.writes, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api/loadpoints/"))
	p := strings.Split(r.URL.Path, "/") // "", api, loadpoints, n, what, value
	n, _ := strconv.Atoi(p[3])
	lp := h.lps[n-1]
	switch {
	case r.Method == "DELETE" && p[4] == "vehicle":
		lp.VehicleName = ""
		if lp.AlwaysCharge == "once" {
			lp.AlwaysCharge = "off"
		}
	case p[4] == "vehicle":
		for _, other := range h.lps {
			if other.VehicleName == p[5] {
				other.VehicleName = ""
			}
		}
		lp.VehicleName, lp.Mode, lp.AlwaysCharge = p[5], "smart", "off" // evcc applies the vehicle's defaults
		lp.Detecting = false
	case p[4] == "maxcurrent":
		lp.MaxCurrent, _ = strconv.ParseFloat(p[5], 64)
	case p[4] == "mode":
		lp.Mode = p[5]
	case p[4] == "alwayscharge":
		lp.AlwaysCharge = p[5]
	default:
		h.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
}

func lp(charging bool, offered, minA, maxA float64, vehicle string) *loadpoint {
	return &loadpoint{Charging: charging, Connected: true, OfferedCurrent: offered, MinCurrent: minA, MaxCurrent: maxA, VehicleName: vehicle, Mode: "smart", AlwaysCharge: "off"}
}

func setup(t *testing.T, lps []*loadpoint, phases map[int]float64, plugged map[int]string) (*house, *Detector) {
	h := &house{t: t, lps: lps, phases: phases, plugged: plugged}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	d := New(srv.URL+"/", map[string]string{"VINA": "db:1", "VINB": "db:2"}, nil)
	d.read = h.read
	d.settle, d.confirm = 0, 0
	d.restoreFile = filepath.Join(t.TempDir(), "restore.json")
	return h, d
}

func ticks(t *testing.T, d *Detector, n int) {
	t.Helper()
	for range n {
		if err := d.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func wantVehicles(t *testing.T, h *house, want ...string) {
	t.Helper()
	for i, w := range want {
		if h.lps[i].VehicleName != w {
			t.Errorf("loadpoint %d shows %q, want %q", i+1, h.lps[i].VehicleName, w)
		}
	}
}

// Wallbox with 11 kW, socket with 2.3 kW, evcc has the cars swapped.
func TestAssignsByPower(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "db:2"), lp(true, 10, 10, 10, "db:1")},
		map[int]float64{0: 3, 1: 1}, map[int]string{0: "VINA", 1: "VINB"})
	h.lps[0].Mode, h.lps[0].AlwaysCharge = "now", "on"

	ticks(t, d, 1)
	if len(h.writes) != 0 {
		t.Fatalf("one round must not change anything, got %v", h.writes)
	}
	ticks(t, d, 1)
	wantVehicles(t, h, "db:1", "db:2")
	if h.writes[0] != "DELETE 2/vehicle" {
		t.Errorf("evcc loses the car unless it is freed first, got %v", h.writes)
	}
	if h.lps[0].Mode != "now" || h.lps[0].AlwaysCharge != "on" {
		t.Errorf("mode %q, always charge %q were not put back", h.lps[0].Mode, h.lps[0].AlwaysCharge)
	}

	// Identified: no more requests to the cars, and a later manual choice stays.
	reads := h.reads
	h.lps[0].VehicleName = "db:9"
	ticks(t, d, 3)
	if h.reads != reads {
		t.Errorf("cars were read again after they were identified")
	}
	wantVehicles(t, h, "db:9", "db:2")
}

func TestCorrectAssignmentIsNotTouched(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "db:1")}, map[int]float64{0: 3}, map[int]string{0: "VINA"})
	ticks(t, d, 3)
	if len(h.writes) != 0 {
		t.Errorf("unexpected writes %v", h.writes)
	}
}

func TestNothingChargingReadsNoCar(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(false, 0, 6, 16, "")}, map[int]float64{0: 3}, map[int]string{0: "VINA"})
	ticks(t, d, 2)
	if h.reads != 0 {
		t.Errorf("read a car although nothing charges")
	}
}

func TestHeatersAreIgnored(t *testing.T) {
	heater := lp(true, 0, 2, 2, "")
	heater.Heating, heater.ChargePower = true, 2000
	h, d := setup(t, []*loadpoint{heater, lp(true, 10, 10, 10, "")}, map[int]float64{1: 1}, map[int]string{1: "VINB"})
	ticks(t, d, 2)
	wantVehicles(t, h, "", "db:2")
}

// At midnight the wallbox can still show a value from ramping up that fits the other car.
func TestRampUpValueIsNotTrusted(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(false, 10, 10, 10, "")},
		map[int]float64{1: 1}, map[int]string{0: "VINA", 1: "VINB"})
	h.lps[0].ChargePower = 2300
	h.lps[1].Charging = true
	d.read = func(ctx context.Context, vin string) (Car, error) {
		if vin == "VINB" {
			return Car{Charging: true, PowerKW: 2, Amps: 10}, nil
		}
		return Car{Charging: true, PowerKW: 11, Amps: 16}, nil
	}
	h.lps[1].Charging = false // evcc has not noticed the socket yet
	ticks(t, d, 1)
	h.phases[0], h.lps[1].Charging = 3, true
	ticks(t, d, 2)
	wantVehicles(t, h, "db:1", "db:2")
	for _, w := range h.writes {
		if w == "POST 1/vehicle/db:2" {
			t.Errorf("trusted the value from ramping up: %v", h.writes)
		}
	}
}

func TestUnstablePowerIsDiscarded(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "")}, map[int]float64{0: 3}, map[int]string{0: "VINA"})
	h.onRead = func() { h.lps[0].OfferedCurrent = 30 - h.lps[0].OfferedCurrent } // 16 <-> 14 A, two cars read
	d.names = map[string]string{"VINA": "db:1"}
	ticks(t, d, 4)
	if len(h.writes) != 0 {
		t.Errorf("assigned on changing power: %v", h.writes)
	}
	h.onRead = nil
	ticks(t, d, 1)
	if len(h.writes) != 0 {
		t.Errorf("a round with changing power was counted: %v", h.writes)
	}
	ticks(t, d, 1)
	wantVehicles(t, h, "db:1")
}

// One own car and a guest at the same power: the own car fits both loadpoints.
func TestGuestAtSamePower(t *testing.T) {
	for own, guest := range []int{1, 0} {
		h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(true, 16, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, map[int]string{own: "VINA", guest: "GUEST"})
		ticks(t, d, 4)
		if len(h.writes) != 0 {
			t.Fatalf("assigned although unclear: %v", h.writes)
		}
		ticks(t, d, 8)
		want := []string{"", ""}
		want[own] = "db:1"
		wantVehicles(t, h, want...)
	}
}

// Two equal wallboxes: only the current test can tell the cars apart.
func TestCurrentTest(t *testing.T) {
	for _, plugged := range []map[int]string{{0: "VINA", 1: "VINB"}, {0: "VINB", 1: "VINA"}} {
		h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "db:1"), lp(true, 16, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, plugged)
		ticks(t, d, 4)
		if len(h.writes) != 0 {
			t.Fatalf("the test must be the last resort, got %v", h.writes)
		}
		ticks(t, d, 1)
		wantVehicles(t, h, d.names[plugged[0]], d.names[plugged[1]])
		if h.writes[0] != "POST 1/maxcurrent/10" || h.writes[1] != "POST 1/maxcurrent/16" {
			t.Errorf("writes %v", h.writes)
		}
		n := len(h.writes)
		ticks(t, d, 5)
		if _, err := os.Stat(d.restoreFile); !os.IsNotExist(err) {
			t.Errorf("restore file left behind: %v", err)
		}
		if len(h.writes) != n {
			t.Errorf("more writes after the cars were identified: %v", h.writes[n:])
		}
	}
}

func TestCurrentTestNeedsRoom(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 8, 6, 16, ""), lp(true, 8, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, map[int]string{0: "VINA", 1: "VINB"})
	ticks(t, d, 12)
	if len(h.writes) != 0 {
		t.Errorf("unexpected writes %v", h.writes)
	}
}

// Clouds stop and start charging; the test must not run again while the car stays plugged in.
func TestCurrentTestOncePerPlugIn(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(true, 16, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, nil)
	d.read = func(context.Context, string) (Car, error) { return Car{Charging: true, PowerKW: 11, Amps: 16}, nil } // never reacts
	for range 3 {
		ticks(t, d, 12)
		h.lps[0].Charging, h.lps[1].Charging = false, false
		ticks(t, d, 1)
		h.lps[0].Charging, h.lps[1].Charging = true, true
	}
	tests := 0
	for _, w := range h.writes {
		if strings.HasSuffix(w, "maxcurrent/10") {
			tests++
		}
	}
	if tests != 2 {
		t.Errorf("%d tests, want one per loadpoint: %v", tests, h.writes)
	}
	wantVehicles(t, h, "", "")
}

func TestCurrentIsRestoredAfterFailure(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(true, 16, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, map[int]string{0: "VINA", 1: "VINB"})
	ticks(t, d, 4)
	h.onRead = func() {
		if h.lps[0].MaxCurrent == 10 {
			h.fail = "maxcurrent" // evcc stops answering in the middle of the test
		}
	}
	if err := d.tick(context.Background()); err == nil {
		t.Fatal("expected the failed restore to be reported")
	}
	if h.lps[0].MaxCurrent != 10 {
		t.Fatalf("test setup: max current is %v", h.lps[0].MaxCurrent)
	}
	h.fail, h.onRead = "", nil

	// A restarted proxy only has the file.
	restarted := New(d.url, d.names, nil)
	restarted.read, restarted.settle, restarted.confirm, restarted.restoreFile = h.read, 0, 0, d.restoreFile
	ticks(t, restarted, 1)
	if h.lps[0].MaxCurrent != 16 {
		t.Errorf("max current is %v after the restart, want 16", h.lps[0].MaxCurrent)
	}
}

func TestRestoreKeepsUserChange(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(true, 16, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, map[int]string{0: "VINA", 1: "VINB"})
	ticks(t, d, 4)
	h.onRead = func() {
		if h.lps[0].MaxCurrent == 10 {
			h.lps[0].MaxCurrent = 8
		}
	}
	ticks(t, d, 1)
	if h.lps[0].MaxCurrent != 8 {
		t.Errorf("max current is %v, the user's 8 A were overwritten", h.lps[0].MaxCurrent)
	}
}

// A guest charges: the own cars must not be asked all night, that keeps them awake.
func TestGivesUpOnGuest(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "")}, map[int]float64{0: 3}, map[int]string{0: "GUEST"})
	ticks(t, d, 30)
	if h.reads != 2*maxRounds {
		t.Errorf("%d reads, want %d", h.reads, 2*maxRounds)
	}
}

// The second car arrives while the first one is already identified at the same power.
func TestSecondCarByElimination(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(false, 16, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, map[int]string{0: "VINA", 1: "VINB"})
	ticks(t, d, 2)
	h.lps[1].Charging = true
	ticks(t, d, 2)
	wantVehicles(t, h, "db:1", "db:2")
	for _, w := range h.writes {
		if strings.Contains(w, "maxcurrent") {
			t.Errorf("current test was not needed: %v", h.writes)
		}
	}
}

func TestEvccUnreachable(t *testing.T) {
	d := New("http://127.0.0.1:1", map[string]string{"VINA": "db:1"}, nil)
	if err := d.tick(context.Background()); err == nil {
		t.Error("expected an error")
	}
}

// startTest runs until the current test is about to happen in the next round.
func startTest(t *testing.T, offered float64) (*house, *Detector) {
	h, d := setup(t, []*loadpoint{lp(true, offered, 6, 16, ""), lp(true, offered, 6, 16, "")}, map[int]float64{0: 3, 1: 3}, map[int]string{0: "VINA", 1: "VINB"})
	ticks(t, d, 4)
	return h, d
}

func (h *house) wantMax(want float64) {
	h.t.Helper()
	if h.lps[0].MaxCurrent != want {
		h.t.Errorf("max current is %v, want %v", h.lps[0].MaxCurrent, want)
	}
}

// evcc rounds what it reports, so a computed current must survive that.
func TestFractionalCurrentIsRestored(t *testing.T) {
	h, d := startTest(t, 13.7)
	h.onRead = func() { h.lps[0].MaxCurrent = float64(int(h.lps[0].MaxCurrent*1000+0.5)) / 1000 }
	ticks(t, d, 1)
	if h.writes[0] != "POST 1/maxcurrent/8" {
		t.Errorf("writes %v", h.writes)
	}
	ticks(t, d, 1)
	h.wantMax(16)
}

func TestTestNeverRaisesCurrent(t *testing.T) {
	h, d := startTest(t, 16)
	h.lps[0].MaxCurrent, h.lps[1].MaxCurrent = 8, 8
	ticks(t, d, 8)
	if len(h.writes) != 0 {
		t.Errorf("unexpected writes %v", h.writes)
	}
}

// evcc restarts during the test and answers before it knows its loadpoints.
func TestCurrentIsRestoredAfterEvccRestart(t *testing.T) {
	h, d := startTest(t, 16)
	h.onRead = func() { h.down = h.down || h.lps[0].MaxCurrent == 10 }
	d.tick(context.Background())
	d.tick(context.Background())
	h.down, h.onRead = false, nil
	h.wantMax(10)
	ticks(t, d, 1)
	h.wantMax(16)
}

// A request that timed out can still reach evcc after the old value was confirmed once.
func TestCurrentIsRestoredAfterLatePost(t *testing.T) {
	h, d := startTest(t, 16)
	d.confirm = time.Hour
	h.fail = "maxcurrent"
	if err := d.tick(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
	h.fail = ""
	h.lps[0].MaxCurrent = 10
	ticks(t, d, 1)
	h.wantMax(16)
	if _, err := os.Stat(d.restoreFile); err != nil {
		t.Errorf("restore file removed before the value was confirmed: %v", err)
	}
}

// The feature was switched off while the current was lowered.
func TestRestoreWithoutConfiguration(t *testing.T) {
	h, d := startTest(t, 16)
	h.onRead = func() {
		if h.lps[0].MaxCurrent == 10 {
			h.fail = "maxcurrent"
		}
	}
	d.tick(context.Background())
	h.fail = ""
	finishRestore(d.restoreFile, 0, 0)
	h.wantMax(16)
	if _, err := os.Stat(d.restoreFile); !os.IsNotExist(err) {
		t.Errorf("restore file left behind: %v", err)
	}
	finishRestore(d.restoreFile, 0, 0) // nothing to do
}

// Switched sockets reject alwayscharge.
func TestSocketRejectsAlwaysCharge(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 10, 10, 10, "")}, map[int]float64{0: 1}, map[int]string{0: "VINB"})
	h.fail = "alwayscharge"
	ticks(t, d, 2)
	reads := h.reads
	ticks(t, d, 2)
	wantVehicles(t, h, "db:2")
	if h.reads != reads {
		t.Error("the car was not marked as identified")
	}
}

func TestModeIsRestoredLater(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "")}, map[int]float64{0: 3}, map[int]string{0: "VINA"})
	h.lps[0].Mode = "now"
	h.fail = "/mode/"
	ticks(t, d, 1)
	if err := d.tick(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
	h.fail = ""
	ticks(t, d, 1)
	if h.lps[0].Mode != "now" {
		t.Errorf("mode is %q, want now", h.lps[0].Mode)
	}
}

func TestAlwaysChargeOnceSurvivesSwap(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "db:2"), lp(true, 10, 10, 10, "db:1")}, map[int]float64{0: 3, 1: 1}, map[int]string{0: "VINA", 1: "VINB"})
	h.lps[0].AlwaysCharge, h.lps[1].AlwaysCharge = "once", "once"
	ticks(t, d, 2)
	wantVehicles(t, h, "db:1", "db:2")
	if h.lps[0].AlwaysCharge != "once" || h.lps[1].AlwaysCharge != "once" {
		t.Errorf("always charge is %q and %q", h.lps[0].AlwaysCharge, h.lps[1].AlwaysCharge)
	}
}

// The wallbox follows the sun with a known car; the socket must still be identified.
func TestKnownCarMayVary(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, ""), lp(false, 10, 10, 10, "")}, map[int]float64{0: 3, 1: 1}, map[int]string{0: "VINA", 1: "VINB"})
	ticks(t, d, 2)
	h.lps[1].Charging = true
	h.onRead = func() { h.lps[0].OfferedCurrent = 26 - h.lps[0].OfferedCurrent } // 16 <-> 10 A
	ticks(t, d, 2)
	wantVehicles(t, h, "db:1", "db:2")
}

func TestIdentifiesAgainAfterEvccRestart(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "")}, map[int]float64{0: 3}, map[int]string{0: "VINA"})
	ticks(t, d, 2)
	h.lps[0].VehicleName, h.lps[0].Detecting = "", true
	ticks(t, d, 2)
	wantVehicles(t, h, "db:1")
}

// A full guest car that tops up again and again must not restart the reading each time.
func TestPausesDoNotResetTheLimit(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "")}, map[int]float64{0: 3}, map[int]string{0: "GUEST"})
	for range 20 {
		h.lps[0].Charging = true
		ticks(t, d, 2)
		h.lps[0].Charging = false
		ticks(t, d, 2)
	}
	if h.reads != 2*maxRounds {
		t.Errorf("%d reads, want %d", h.reads, 2*maxRounds)
	}
	d.progress[0].chargedAt = time.Now().Add(-idleReset)
	ticks(t, d, 1)
	h.lps[0].Charging = true
	ticks(t, d, 1)
	if h.reads == 2*maxRounds {
		t.Error("not read again after a long break")
	}
}

// evcc guessed right but keeps looking: settle it once instead of reading the cars again and again.
func TestStopsEvccGuessing(t *testing.T) {
	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "db:1")}, map[int]float64{0: 3}, map[int]string{0: "VINA"})
	h.lps[0].Detecting = true
	ticks(t, d, 5)
	wantVehicles(t, h, "db:1")
	if h.reads != 4 {
		t.Errorf("%d reads, want 4", h.reads)
	}
}

// evcc's power and the whole kW the car reported, measured with two real cars.
func TestFits(t *testing.T) {
	for _, tc := range []struct {
		watts, car float64
		want       bool
	}{
		{11414, 11, true}, {11196, 10, true}, {11275, 10, true}, {11150, 10, true}, {11500, 10, true},
		{2258, 2, true}, {2219, 2, true},
		{11275, 2, false}, {2242, 10, false},
		{4140, 3, true}, {4140, 4, true}, {4140, 2, false}, {2300, 3, false}, // slowest wallbox and socket
	} {
		if got := fits(loadpoint{ChargePower: tc.watts}, Car{PowerKW: tc.car}); got != tc.want {
			t.Errorf("%v W and a car at %v kW: got %v", tc.watts, tc.car, got)
		}
	}
}
