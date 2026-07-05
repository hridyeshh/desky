package handlers

import (
	"net/http"
	"time"

	"desky/internal/db"
)

// petHappinessFloor is the lowest happiness can decay to — a fun companion
// with no real punishment.
const petHappinessFloor = 10

// petDecay returns happiness lost given hours since the pet was last fed:
//
//	0–12h : none
//	12–24h: 1 per hour past 12
//	24h+  : 2 per hour past 24 (on top of the 12 lost in the 12–24 band)
func petDecay(hours float64) int {
	switch {
	case hours <= 12:
		return 0
	case hours <= 24:
		return int(hours - 12)
	default:
		return 12 + int((hours-24)*2)
	}
}

// petState maps happiness to a mood label.
func petState(happiness int) string {
	switch {
	case happiness >= 80:
		return "happy"
	case happiness >= 50:
		return "content"
	case happiness >= 20:
		return "sad"
	default:
		return "sleepy"
	}
}

// currentHappiness applies time-based decay to the stored baseline, clamped
// to [floor, 100].
func currentHappiness(p db.Pet) int {
	h := p.Happiness - petDecay(time.Since(p.LastFed).Hours())
	if h < petHappinessFloor {
		h = petHappinessFloor
	}
	if h > 100 {
		h = 100
	}
	return h
}

// petPayload builds the response body for a pet.
func petPayload(p db.Pet) map[string]any {
	happ := currentHappiness(p)
	return map[string]any{
		"name":            p.Name,
		"happiness":       happ,
		"state":           petState(happ),
		"hours_since_fed": int(time.Since(p.LastFed).Hours()),
	}
}

// Pet returns the current pet state with decayed happiness.
func (h *Handlers) Pet(w http.ResponseWriter, r *http.Request) {
	p, err := h.DB.GetPet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read pet")
		return
	}
	writeJSON(w, http.StatusOK, petPayload(p))
}

// FeedPet resets the feed clock and bumps happiness by 20 (max 100), applied
// to the current decayed value so feeding reflects actual care.
func (h *Handlers) FeedPet(w http.ResponseWriter, r *http.Request) {
	p, err := h.DB.GetPet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read pet")
		return
	}

	newHappiness := currentHappiness(p) + 20
	if newHappiness > 100 {
		newHappiness = 100
	}

	fed, err := h.DB.FeedPet(newHappiness)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not feed pet")
		return
	}
	writeJSON(w, http.StatusOK, petPayload(fed))
}
