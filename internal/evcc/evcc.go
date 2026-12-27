// Package evcc tells evcc which car charges at which loadpoint, by comparing the power each car
// reports with the power evcc measures. See
// docs/superpowers/specs/2026-12-28-evcc-vehicle-detection-design.md.
package evcc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wimaha/TeslaBleHttpProxy/internal/api/models"
	"github.com/wimaha/TeslaBleHttpProxy/internal/logging"
)

const (
	interval     = time.Minute
	toleranceKW  = 1.1              // charging losses and rounding, still tells 6 A on three phases from a 2.3 kW socket
	stableW      = 500              // a loadpoint that changes by more than this during a round is not compared
	testAfter    = 5                // unclear rounds before the current test
	maxRounds    = 10               // rounds until a loadpoint is left alone until it stops charging
	testReduceA  = 6                // current test: lower by this
	testMinDropA = 4                // current test: not worth it below this
	minPowerW    = 1000             // below this a car only tops up, which says nothing
	idleReset    = 30 * time.Minute // a break this long counts as a new charge
	restoreFile  = "key/evcc-maxcurrent.json"
	confirmTime  = 2 * time.Minute // evcc saves its settings once a minute
)

// Car is what a car says about its own charging.
type Car struct {
	Charging bool
	PowerKW  float64
	Amps     float64
}

// loadpoint is the part of a loadpoint in evcc's /api/state that is used here.
type loadpoint struct {
	Title          string  `json:"title"`
	Heating        bool    `json:"chargerFeatureHeating"`
	Connected      bool    `json:"connected"`
	Charging       bool    `json:"charging"`
	ChargePower    float64 `json:"chargePower"`
	OfferedCurrent float64 `json:"offeredCurrent"`
	MinCurrent     float64 `json:"minCurrent"`
	MaxCurrent     float64 `json:"maxCurrent"`
	VehicleName    string  `json:"vehicleName"`
	Mode           string  `json:"mode"`
	AlwaysCharge   string  `json:"alwaysCharge"`
	Detecting      bool    `json:"vehicleDetectionActive"`
}

// progress is what the detector knows about one loadpoint.
type progress struct {
	vin       string    // identified car
	last      string    // car found in the previous round
	mode      string    // mode still to be put back after an assignment
	chargedAt time.Time // last seen charging
	rounds    int       // rounds in which cars were read, until a long break
	unclear   int       // rounds in a row without a clear car
	tested    bool      // current test done since the car was plugged in
}

// restore is a lowered max current that has to be put back, also after a restart.
type restore struct {
	Url       string  `json:"url"`
	Loadpoint int     `json:"loadpoint"`
	Lowered   float64 `json:"lowered"`
	Original  float64 `json:"original"`
}

type Detector struct {
	url         string
	names       map[string]string // VIN -> vehicle name in evcc
	read        func(ctx context.Context, vin string) (Car, error)
	client      http.Client
	settle      time.Duration // wait in the current test until car and evcc show the new current
	confirm     time.Duration // how long evcc must show the old current until it is taken as restored
	restoredAt  time.Time     // since when it does
	restoreFile string
	progress    map[int]*progress
}

// New returns a detector for the evcc at url. names maps VINs to vehicle names in evcc. read must
// return fresh data and must not wake the car.
func New(url string, names map[string]string, read func(ctx context.Context, vin string) (models.ChargeState, error)) *Detector {
	return &Detector{
		url:   strings.TrimRight(url, "/"),
		names: names,
		read: func(ctx context.Context, vin string) (Car, error) {
			cs, err := read(ctx, vin)
			return Car{Charging: cs.ChargingState == "Charging", PowerKW: float64(cs.ChargerPower), Amps: float64(cs.ChargerActualCurrent)}, err
		},
		client:      http.Client{Timeout: 10 * time.Second},
		settle:      90 * time.Second,
		confirm:     confirmTime,
		restoreFile: restoreFile,
		progress:    map[int]*progress{},
	}
}

// Run checks once a minute and never returns.
func (d *Detector) Run() {
	for {
		if err := d.tick(context.Background()); err != nil {
			logging.Warn("evcc vehicle detection failed, trying again", "error", err)
		}
		time.Sleep(interval)
	}
}

// FinishRestore puts back a current that a test left lowered, for when the detection is off now.
func FinishRestore() {
	finishRestore(restoreFile, interval, confirmTime)
}

func finishRestore(file string, wait, confirm time.Duration) {
	data, err := os.ReadFile(file)
	if err != nil {
		return
	}
	var r restore
	json.Unmarshal(data, &r) // restoreCurrent reports a damaged file
	d := New(r.Url, nil, nil)
	d.restoreFile, d.confirm = file, confirm
	for d.restoring() {
		if err := d.restoreCurrent(context.Background()); err != nil {
			logging.Warn("evcc vehicle detection: max current not restored, trying again", "error", err)
		}
		time.Sleep(wait)
	}
}

func (d *Detector) tick(ctx context.Context) error {
	if err := d.restoreCurrent(ctx); err != nil {
		logging.Warn("evcc vehicle detection: max current not restored, trying again", "error", err)
	}
	before, err := d.state(ctx)
	if err != nil {
		return err
	}

	pending := false
	for i, lp := range before {
		p := d.progress[i]
		if p == nil {
			p = &progress{}
			d.progress[i] = p
		}
		if !lp.Connected {
			p.tested, p.rounds = false, 0
		}
		if lp.Charging {
			p.chargedAt = time.Now()
		} else {
			p.vin, p.last, p.mode, p.unclear = "", "", "", 0
			if time.Since(p.chargedAt) >= idleReset { // some sockets never report unplugging
				p.rounds = 0
			}
		}
		if lp.Detecting { // evcc restarted and is guessing again
			p.vin = ""
		}
		pending = pending || d.unidentified(i, lp) && p.rounds < maxRounds
	}
	if !pending {
		return nil
	}

	cars := d.readCars(ctx)
	after, err := d.state(ctx)
	if err != nil {
		return err
	}
	stable := d.unchanged(before, after, -1)
	for i, lp := range before {
		if p := d.progress[i]; d.unidentified(i, lp) {
			p.rounds++
			if !stable {
				p.last = ""
			}
		}
	}
	if !stable {
		logging.Debug("evcc vehicle detection: charging power is changing, measuring again")
		return nil
	}

	pairs := d.match(after, cars)
	for i, lp := range after {
		p := d.progress[i]
		if !d.unidentified(i, lp) {
			continue
		}
		vin := pairs[i]
		if vin != "" && vin == p.last {
			if err := d.assign(ctx, i, vin); err != nil {
				return err
			}
		}
		p.last = vin
		if p.unclear++; vin != "" {
			p.unclear = 0
		}
	}
	if d.restoring() {
		return nil // one test at a time
	}
	for i, lp := range after {
		if p := d.progress[i]; d.unidentified(i, lp) && pairs[i] == "" && p.unclear >= testAfter && !p.tested && d.testable(lp, cars) {
			return d.currentTest(ctx, i, after, cars)
		}
	}
	return nil
}

func (d *Detector) unidentified(i int, lp loadpoint) bool {
	return lp.Charging && !lp.Heating && lp.ChargePower >= minPowerW && d.progress[i].vin == ""
}

// readCars reads every car that is not identified yet and returns those that charge. A car that is
// asleep or away does not charge here.
func (d *Detector) readCars(ctx context.Context) map[string]Car {
	identified := map[string]bool{}
	for _, p := range d.progress {
		identified[p.vin] = true
	}
	cars := map[string]Car{}
	for _, vin := range slices.Sorted(maps.Keys(d.names)) {
		if identified[vin] {
			continue
		}
		car, err := d.read(ctx, vin)
		if err != nil {
			logging.Debug("evcc vehicle detection: car not read", "VIN", vin, "error", err)
		} else if car.Charging {
			cars[vin] = car
		}
	}
	return cars
}

// fits compares the powers. Cars cut off the decimals, so 10 means 10 to 11 kW.
func fits(lp loadpoint, car Car) bool {
	return math.Abs(lp.ChargePower/1000-(car.PowerKW+0.5)) <= toleranceKW
}

// match returns the car for each loadpoint where only that car fits and it fits nowhere else.
func (d *Detector) match(lps []loadpoint, cars map[string]Car) map[int]string {
	carsAt, lpsOf := map[int][]string{}, map[string]int{}
	for i, lp := range lps {
		if !d.unidentified(i, lp) {
			continue
		}
		for vin, car := range cars {
			if fits(lp, car) {
				carsAt[i] = append(carsAt[i], vin)
				lpsOf[vin]++
			}
		}
	}
	pairs := map[int]string{}
	for i, vins := range carsAt {
		if len(vins) == 1 && lpsOf[vins[0]] == 1 {
			pairs[i] = vins[0]
		}
	}
	return pairs
}

// unchanged reports whether every loadpoint without a known car, except skip (-1: none), still
// charges as before.
func (d *Detector) unchanged(a, b []loadpoint, skip int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if i == skip || a[i].Heating || d.progress[i].vin != "" {
			continue
		}
		if a[i].Charging != b[i].Charging || math.Abs(a[i].ChargePower-b[i].ChargePower) > stableW {
			return false
		}
	}
	return true
}

// assign sets the car in evcc and keeps the loadpoint's mode, which evcc replaces with the vehicle's.
func (d *Detector) assign(ctx context.Context, i int, vin string) error {
	lps, err := d.state(ctx)
	if err != nil {
		return err
	}
	if i >= len(lps) {
		return fmt.Errorf("loadpoint %d is gone", i+1)
	}
	name, lp, p := d.names[vin], lps[i], d.progress[i]
	if lp.VehicleName != name || lp.Detecting { // setting it also stops evcc from guessing on
		// evcc forgets the new owner of a car that is still set elsewhere, so free it first.
		for j, other := range lps {
			if j != i && other.VehicleName == name {
				if err := d.send(ctx, http.MethodDelete, j, "vehicle"); err != nil {
					return err
				}
				d.keepAlwaysCharge(ctx, j, other)
			}
		}
		if err := d.send(ctx, http.MethodPost, i, "vehicle", name); err != nil {
			return err
		}
		p.mode = lp.Mode
		d.keepAlwaysCharge(ctx, i, lp)
		logging.Info("evcc vehicle detection: car assigned", "Loadpoint", lp.Title, "Vehicle", name, "Before", lp.VehicleName)
	}
	if p.mode != "" {
		if err := d.send(ctx, http.MethodPost, i, "mode", p.mode); err != nil {
			return err
		}
	}
	p.vin, p.mode = vin, ""
	return nil
}

// keepAlwaysCharge puts back what evcc resets when the vehicle changes. Chargers that can only be
// switched on and off reject it, so a failure is no reason to stop.
func (d *Detector) keepAlwaysCharge(ctx context.Context, i int, lp loadpoint) {
	if lp.AlwaysCharge == "" {
		return
	}
	if err := d.send(ctx, http.MethodPost, i, "alwayscharge", lp.AlwaysCharge); err != nil {
		logging.Debug("evcc vehicle detection: always charge not put back", "Loadpoint", lp.Title, "error", err)
	}
}

// testCurrents returns the current before and during a test, the latter in whole amps, because
// evcc rounds what it reports.
func testCurrents(lp loadpoint) (now, lowered float64) {
	now = min(lp.OfferedCurrent, lp.MaxCurrent)
	return now, math.Ceil(max(lp.MinCurrent, now-testReduceA))
}

func (d *Detector) testable(lp loadpoint, cars map[string]Car) bool {
	for _, car := range cars {
		if fits(lp, car) {
			now, lowered := testCurrents(lp)
			return now-lowered >= testMinDropA
		}
	}
	return false
}

// currentTest lowers the current of loadpoint i for a moment: the car whose current drops is there.
func (d *Detector) currentTest(ctx context.Context, i int, before []loadpoint, cars map[string]Car) error {
	lp := before[i]
	now, lowered := testCurrents(lp)
	drop := now - lowered
	d.progress[i].tested = true
	logging.Info("evcc vehicle detection: cars charge alike, lowering the current for a moment", "Loadpoint", lp.Title, "From", lp.MaxCurrent, "To", lowered)

	// Saved first, so a restart during the test cannot leave the current lowered.
	data, err := json.Marshal(restore{Url: d.url, Loadpoint: i, Lowered: lowered, Original: lp.MaxCurrent})
	if err != nil {
		return err
	}
	if err := writeSynced(d.restoreFile, data); err != nil {
		return err
	}
	var carsAfter map[string]Car
	var after []loadpoint
	if err = d.send(ctx, http.MethodPost, i, "maxcurrent", formatAmps(lowered)); err == nil {
		time.Sleep(d.settle)
		carsAfter = d.readCars(ctx)
		after, err = d.state(ctx)
	}
	if err := errors.Join(err, d.restoreCurrent(ctx)); err != nil {
		return err
	}

	// Only trust it if this loadpoint reacted and nothing else changed.
	if !d.unchanged(before, after, i) || !after[i].Charging || lp.ChargePower-after[i].ChargePower < drop/2*230 {
		logging.Info("evcc vehicle detection: current test unclear", "Loadpoint", lp.Title)
		return nil
	}
	var dropped []string
	for vin, car := range cars {
		now, ok := carsAfter[vin]
		if !ok { // not readable or stopped: it could be the one
			dropped = nil
			break
		}
		if car.Amps-now.Amps >= drop/2 {
			dropped = append(dropped, vin)
		}
	}
	if len(dropped) != 1 {
		logging.Info("evcc vehicle detection: current test unclear", "Loadpoint", lp.Title)
		return nil
	}
	if err := d.assign(ctx, i, dropped[0]); err != nil {
		return err
	}

	// With this car known, the others may be clear now.
	delete(cars, dropped[0])
	for j, vin := range d.match(before, cars) {
		if err := d.assign(ctx, j, vin); err != nil {
			return err
		}
	}
	return nil
}

// writeSynced writes the file so that a power cut leaves either all of it or nothing.
func writeSynced(name string, data []byte) error {
	f, err := os.Create(name + ".tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

// restoring reports whether a lowered current is not confirmed as restored yet.
func (d *Detector) restoring() bool {
	_, err := os.Stat(d.restoreFile)
	return !errors.Is(err, os.ErrNotExist)
}

// restoreCurrent puts back a max current lowered by a test, unless it was changed since. It keeps
// watching for a while: evcc can restart with the lowered value, or get a delayed request.
func (d *Detector) restoreCurrent(ctx context.Context) error {
	data, err := os.ReadFile(d.restoreFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var r restore
	if err := json.Unmarshal(data, &r); err != nil {
		logging.Error("evcc vehicle detection: ignoring damaged file, check the max current in evcc", "File", d.restoreFile, "error", err)
		return os.Remove(d.restoreFile)
	}
	lps, err := d.state(ctx)
	if err != nil {
		return err
	}
	if r.Loadpoint < 0 || r.Loadpoint >= len(lps) || lps[r.Loadpoint].MaxCurrent == 0 {
		return fmt.Errorf("evcc does not show loadpoint %d", r.Loadpoint+1)
	}
	if math.Abs(lps[r.Loadpoint].MaxCurrent-r.Lowered) < 0.01 {
		d.restoredAt = time.Time{}
		if err := d.send(ctx, http.MethodPost, r.Loadpoint, "maxcurrent", formatAmps(r.Original)); err != nil {
			return fmt.Errorf("max current of loadpoint %d is still lowered: %w", r.Loadpoint+1, err)
		}
		return nil
	}
	if d.restoredAt.IsZero() {
		d.restoredAt = time.Now()
	}
	if time.Since(d.restoredAt) < d.confirm {
		return nil
	}
	d.restoredAt = time.Time{}
	return os.Remove(d.restoreFile)
}

func formatAmps(a float64) string {
	return strconv.FormatFloat(a, 'f', -1, 64)
}

func (d *Detector) state(ctx context.Context) ([]loadpoint, error) {
	var state struct {
		Loadpoints []loadpoint `json:"loadpoints"`
	}
	if err := d.do(ctx, http.MethodGet, "/api/state", &state); err != nil {
		return nil, err
	}
	return state.Loadpoints, nil
}

// send calls /api/loadpoints/<i+1>/<parts>; evcc counts loadpoints from 1.
func (d *Detector) send(ctx context.Context, method string, i int, parts ...string) error {
	path := "/api/loadpoints/" + strconv.Itoa(i+1)
	for _, part := range parts {
		path += "/" + url.PathEscape(part)
	}
	return d.do(ctx, method, path, nil)
}

func (d *Detector) do(ctx context.Context, method, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, d.url+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("evcc answered %s to %s %s", resp.Status, method, path)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(result)
}
