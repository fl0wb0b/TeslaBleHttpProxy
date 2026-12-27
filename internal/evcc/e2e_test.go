package evcc

import (
	"context"
	"testing"
	"time"

	"github.com/wimaha/TeslaBleHttpProxy/config"
	"github.com/wimaha/TeslaBleHttpProxy/internal/api/handlers"
	"github.com/wimaha/TeslaBleHttpProxy/internal/ble/control"
	"github.com/wimaha/TeslaBleHttpProxy/internal/ble/fakecar"
)

// Through the real command queue: two equal wallboxes, and a third car that sleeps.
func TestThroughCommandQueue(t *testing.T) {
	config.AppConfig = &config.Config{VehicleDataCacheTime: 60}
	cars := map[string]*fakecar.Car{}
	for _, vin := range []string{"VINA", "VINB", "VINC"} {
		cars[vin] = fakecar.New(vin)
	}
	cars["VINA"].Charging, cars["VINB"].Charging, cars["VINC"].Asleep = true, true, true

	bc := control.New(fakecar.PrivateKey(), func(ctx context.Context, vin string) (control.Car, bool, error) {
		c, retry, err := cars[vin].Dial(ctx, vin)
		if err != nil {
			return nil, retry, err
		}
		return c, false, nil
	})
	bc.Timing = control.Timing{LoopDelay: time.Millisecond, RetryDelay: time.Millisecond, ConnectionTimeout: 20 * time.Millisecond}
	go bc.Loop()
	previous := control.Replace(bc)
	t.Cleanup(func() {
		control.Replace(previous)
		bc.Stop()
	})

	h, d := setup(t, []*loadpoint{lp(true, 16, 6, 16, "db:1"), lp(true, 16, 6, 16, "db:2")},
		map[int]float64{0: 3, 1: 3}, map[int]string{0: "VINB", 1: "VINA"})
	real := New(d.url, nil, handlers.ReadChargeState)
	d.names["VINC"] = "db:3"
	d.read = func(ctx context.Context, vin string) (Car, error) {
		for i, v := range h.plugged {
			cars[v].Do(func(c *fakecar.Car) { c.ChargingAmps = int32(h.amps(i)) })
		}
		return real.read(ctx, vin)
	}

	ticks(t, d, 5)
	wantVehicles(t, h, "db:2", "db:1")
	if h.lps[0].MaxCurrent != 16 {
		t.Errorf("max current is %v, want 16", h.lps[0].MaxCurrent)
	}
	cars["VINC"].Do(func(c *fakecar.Car) {
		if !c.Asleep {
			t.Error("the sleeping car was woken")
		}
	})
}
