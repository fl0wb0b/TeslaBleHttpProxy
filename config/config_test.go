package config

import "testing"

func TestEvccVehicles(t *testing.T) {
	const a, b = "5YJ3E1EA1JF000001", "5YJ3E1EA1JF000002"
	for _, tc := range []struct {
		url, vehicles string
		want          int
	}{
		{"http://evcc:7070", a + "=db:1, " + b + "=db:2,", 2},
		{"", "", 0},
		{"http://evcc:7070", "", 0},
		{"", a + "=db:1", 0},
		{"http://evcc:7070", a, 0},
		{"http://evcc:7070", "short=db:1", 0},
		{"http://evcc:7070", a + "=db:1," + b + "=db:1", 0},
	} {
		t.Setenv("evccUrl", tc.url)
		t.Setenv("evccVehicles", tc.vehicles)
		c := LoadConfig()
		if len(c.EvccVehicles) != tc.want || (c.EvccUrl != "") != (tc.want > 0) {
			t.Errorf("%q %q: got url %q and %d vehicles, want %d", tc.url, tc.vehicles, c.EvccUrl, len(c.EvccVehicles), tc.want)
		}
	}
}
