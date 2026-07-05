package handlers

import (
	"testing"
	"time"

	"desky/internal/db"
)

func TestPetDecay(t *testing.T) {
	cases := []struct {
		hours float64
		want  int
	}{
		{0, 0},
		{12, 0},
		{13, 1},  // 1/hr in the 12–24 band
		{24, 12}, // full band lost
		{25, 14}, // +2/hr past 24
		{30, 24}, // 12 + 6*2
	}
	for _, c := range cases {
		if got := petDecay(c.hours); got != c.want {
			t.Errorf("petDecay(%v) = %d, want %d", c.hours, got, c.want)
		}
	}
}

func TestPetState(t *testing.T) {
	cases := []struct {
		happiness int
		want      string
	}{
		{100, "happy"}, {80, "happy"},
		{79, "content"}, {50, "content"},
		{49, "sad"}, {20, "sad"},
		{19, "sleepy"}, {0, "sleepy"},
	}
	for _, c := range cases {
		if got := petState(c.happiness); got != c.want {
			t.Errorf("petState(%d) = %q, want %q", c.happiness, got, c.want)
		}
	}
}

func TestCurrentHappinessClamps(t *testing.T) {
	// Fed 40h ago from baseline 80 → decay 12 + 16*2 = 44 → 36, above floor.
	if got := currentHappiness(db.Pet{Happiness: 80, LastFed: time.Now().Add(-40 * time.Hour)}); got != 36 {
		t.Errorf("decayed happiness = %d, want 36", got)
	}
	// Extreme neglect floors at 10, never below.
	if got := currentHappiness(db.Pet{Happiness: 80, LastFed: time.Now().Add(-500 * time.Hour)}); got != petHappinessFloor {
		t.Errorf("floor = %d, want %d", got, petHappinessFloor)
	}
	// Just fed → no decay, unchanged.
	if got := currentHappiness(db.Pet{Happiness: 95, LastFed: time.Now()}); got != 95 {
		t.Errorf("fresh happiness = %d, want 95", got)
	}
}
