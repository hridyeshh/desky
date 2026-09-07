package db

import (
	"testing"
	"time"
)

// The night window wraps midnight, which is the whole reason this is worth a
// test: the obvious `start <= h && h < end` spelling yields an empty window for
// 22:00-07:00, and the boundaries are where an off-by-one would hide.
func TestNightActive(t *testing.T) {
	ist := func(h, m int) time.Time {
		return time.Date(2026, 9, 8, h, m, 0, 0, istLocation)
	}

	cases := []struct {
		name string
		mode string
		now  time.Time
		want bool
	}{
		{"auto, an hour before the window", "auto", ist(21, 0), false},
		{"auto, one minute before", "auto", ist(21, 59), false},
		{"auto, the moment it opens", "auto", ist(22, 0), true},
		{"auto, late evening", "auto", ist(23, 30), true},
		{"auto, across midnight", "auto", ist(0, 0), true},
		{"auto, deep night", "auto", ist(3, 0), true},
		{"auto, one minute before it closes", "auto", ist(6, 59), true},
		{"auto, the moment it closes", "auto", ist(7, 0), false},
		{"auto, midday", "auto", ist(12, 0), false},

		// Overrides ignore the clock entirely, in both directions.
		{"on wins at midday", "on", ist(12, 0), true},
		{"off wins at midnight", "off", ist(2, 0), false},

		// An unrecognised value must not strand the display in permanent night;
		// the schedule is the safe reading of a mode nobody set.
		{"empty mode falls back to the schedule", "", ist(3, 0), true},
		{"empty mode falls back to the schedule by day", "", ist(12, 0), false},

		// Railway runs in UTC. 17:00Z is 22:30 IST, so a server reading its own
		// wall clock without converting would call this a day.
		{"UTC input is converted to IST", "auto", time.Date(2026, 9, 8, 17, 0, 0, 0, time.UTC), true},
		{"UTC input by day", "auto", time.Date(2026, 9, 8, 4, 0, 0, 0, time.UTC), false},
	}

	for _, c := range cases {
		if got := nightActive(c.mode, c.now); got != c.want {
			t.Errorf("%s: nightActive(%q, %s) = %v, want %v",
				c.name, c.mode, c.now.In(istLocation).Format("15:04 MST"), got, c.want)
		}
	}
}
