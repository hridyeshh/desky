package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"desky/internal/db"
)

// The two kinds of scheduled item. They are stored identically and fire
// identically; what differs is what the Pi does at the moment they go off — an
// alarm rings until answered, a reminder says its piece and stops.
const (
	kindAlarm    = "alarm"
	kindReminder = "reminder"
)

// How long a fired alarm keeps counting as ringing. This is the cap that ends a
// ring nobody answered, and until the desk encoder is running it is also the
// only thing that reliably ends one at all — the phone can dismiss, but only
// while the app is open, and nothing wakes a backgrounded iOS app for this.
const alarmRingCap = 600

// Default snooze. Nine minutes because that is what bedside clocks have done
// since the mechanical ones, and the familiarity is the whole argument — there
// is nothing else special about nine.
const defaultSnoozeMinutes = 9

// days is a 7-bit weekday mask, so 127 is every day and 0 is "once, then
// disable itself".
const maxDaysMask = 1<<7 - 1

// nextOccurrence resolves an alarm rule to the next instant it should ring,
// strictly after `from`.
//
// This is the only weekday arithmetic in the system. The Pi is handed the
// resulting epoch and never computes one, so there is no second implementation
// to drift — which matters more than usual here, because two copies would only
// disagree on the days nobody tests.
func nextOccurrence(hour, minute, days int, from time.Time) time.Time {
	from = from.In(istLocation)
	// Eight days, not seven: today may already be past the alarm's time, so a
	// weekly mask can need the same weekday a full week out.
	for d := 0; d < 8; d++ {
		t := time.Date(from.Year(), from.Month(), from.Day()+d, hour, minute, 0, 0, istLocation)
		if !t.After(from) {
			continue
		}
		if days == 0 || days&(1<<uint(t.Weekday())) != 0 {
			return t
		}
	}
	// Unreachable for a mask validated by validAlarm: 1-127 always matches some
	// weekday inside eight days, and 0 is taken on the first or second pass.
	return from
}

// validAlarm rejects a rule that could not describe a time of day.
func validAlarm(hour, minute, days int) error {
	if hour < 0 || hour > 23 {
		return fmt.Errorf("hour must be 0-23, got %d", hour)
	}
	if minute < 0 || minute > 59 {
		return fmt.Errorf("minute must be 0-59, got %d", minute)
	}
	if days < 0 || days > maxDaysMask {
		return fmt.Errorf("days must be a 0-%d weekday mask, got %d", maxDaysMask, days)
	}
	return nil
}

// broadcastScheduled pushes the whole list over the SSE hub.
//
// The list, not the change: the Pi holds the schedule and fires from it, so what
// it needs is the current set, and a client that missed one event is corrected
// by the next rather than left applying a diff to state it never had.
func (h *Handlers) broadcastScheduled() {
	list, err := h.DB.ListScheduled(alarmRingCap)
	if err != nil {
		log.Printf("scheduled: list for broadcast: %v", err)
		return
	}
	if b, err := json.Marshal(map[string]any{"scheduled": list}); err == nil {
		h.Hub.broadcast(string(b))
	}
}

// scheduledRequest is the body for POST /scheduled and PUT /scheduled/{id}.
// Pointers throughout so a PUT can carry only what changed — and so
// "enabled: false" is distinguishable from "enabled not mentioned".
type scheduledRequest struct {
	Kind    *string `json:"kind"`
	Hour    *int    `json:"hour"`
	Minute  *int    `json:"minute"`
	Days    *int    `json:"days"`
	Label   *string `json:"label"`
	Enabled *bool   `json:"enabled"`
}

// itemID pulls the {id} path wildcard, or writes the error and returns false.
func itemID(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "invalid scheduled item id")
		return 0, false
	}
	return id, true
}

// notFound reports whether err is a missing row, writing 404 if so.
func notFound(w http.ResponseWriter, err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "no such scheduled item")
		return true
	}
	return false
}

// ListScheduled handles GET /scheduled. Serves the phone and, on boot or
// reconnect, the Pi.
func (h *Handlers) ListScheduled(w http.ResponseWriter, r *http.Request) {
	list, err := h.DB.ListScheduled(alarmRingCap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list scheduled items")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// CreateScheduled handles POST /scheduled.
func (h *Handlers) CreateScheduled(w http.ResponseWriter, r *http.Request) {
	var req scheduledRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Hour == nil || req.Minute == nil {
		writeError(w, http.StatusBadRequest, "hour and minute are required")
		return
	}
	kind, days, label := kindAlarm, 0, ""
	if req.Kind != nil {
		kind = *req.Kind
	}
	if kind != kindAlarm && kind != kindReminder {
		writeError(w, http.StatusBadRequest, `kind must be "alarm" or "reminder"`)
		return
	}
	if req.Days != nil {
		days = *req.Days
	}
	if req.Label != nil {
		label = *req.Label
	}
	// A reminder is one-shot by definition: it exists to say one thing once, and
	// a repeating one is an alarm wearing the wrong name.
	if kind == kindReminder {
		days = 0
	}
	if err := validAlarm(*req.Hour, *req.Minute, days); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	id, err := h.DB.CreateItem(kind, *req.Hour, *req.Minute, days, label,
		nextOccurrence(*req.Hour, *req.Minute, days, time.Now()))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create scheduled item")
		return
	}
	h.broadcastScheduled()

	s, err := h.DB.GetItem(id, alarmRingCap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back scheduled item")
		return
	}
	writeJSON(w, http.StatusCreated, s)
}

// UpdateScheduled handles PUT /scheduled/{id}. Any edit re-arms the item, since
// the rule it was last armed against may no longer be the rule.
func (h *Handlers) UpdateScheduled(w http.ResponseWriter, r *http.Request) {
	id, ok := itemID(w, r)
	if !ok {
		return
	}
	var req scheduledRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// Merge onto the stored rule before recomputing: a PUT that only toggles
	// `enabled` still needs the existing hour/minute/days to arm against.
	cur, err := h.DB.GetItem(id, alarmRingCap)
	if err != nil {
		if notFound(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read scheduled item")
		return
	}
	hour, minute, days := cur.Hour, cur.Minute, cur.Days
	if req.Hour != nil {
		hour = *req.Hour
	}
	if req.Minute != nil {
		minute = *req.Minute
	}
	if req.Days != nil {
		days = *req.Days
	}
	if cur.Kind == kindReminder {
		days = 0
	}
	if err := validAlarm(hour, minute, days); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	err = h.DB.UpdateItem(id, req.Hour, req.Minute, req.Days, req.Label, req.Enabled,
		nextOccurrence(hour, minute, days, time.Now()))
	if err != nil {
		if notFound(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "could not update scheduled item")
		return
	}
	h.broadcastScheduled()

	s, err := h.DB.GetItem(id, alarmRingCap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back scheduled item")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// DeleteScheduled handles DELETE /scheduled/{id}.
func (h *Handlers) DeleteScheduled(w http.ResponseWriter, r *http.Request) {
	id, ok := itemID(w, r)
	if !ok {
		return
	}
	if err := h.DB.DeleteItem(id); err != nil {
		if notFound(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "could not delete scheduled item")
		return
	}
	h.broadcastScheduled()
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// ScheduledFired handles POST /scheduled/{id}/fired: the Pi reporting that it
// has rung an alarm or spoken a reminder.
//
// The Pi decides this, not the server — it fires from its own clock so that a
// network or Railway outage at 07:00 costs nothing. This call is the server
// learning about it afterwards, which is what advances a recurring alarm to its
// next day and puts the row into the ringing state the phone looks for.
func (h *Handlers) ScheduledFired(w http.ResponseWriter, r *http.Request) {
	id, ok := itemID(w, r)
	if !ok {
		return
	}
	s, err := h.DB.GetItem(id, alarmRingCap)
	if err != nil {
		if notFound(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read scheduled item")
		return
	}

	took, err := h.DB.MarkFired(id, nextOccurrence(s.Hour, s.Minute, s.Days, time.Now()), s.Days != 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not record fired item")
		return
	}
	if took {
		log.Printf("%s %d fired | %02d:%02d | days: %07b | label: %q",
			s.Kind, id, s.Hour, s.Minute, s.Days, s.Label)
		h.broadcastScheduled()
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "fired", "advanced": took})
}

// DismissScheduled handles POST /scheduled/{id}/dismiss, from the phone or the
// desk encoder. The Pi stops ringing when the broadcast that follows tells it
// this alarm is no longer ringing.
func (h *Handlers) DismissScheduled(w http.ResponseWriter, r *http.Request) {
	id, ok := itemID(w, r)
	if !ok {
		return
	}
	if err := h.DB.DismissItem(id); err != nil {
		if notFound(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "could not dismiss scheduled item")
		return
	}
	h.broadcastScheduled()
	writeJSON(w, http.StatusOK, map[string]string{"status": "dismissed"})
}

// snoozeRequest is the optional body for POST /scheduled/{id}/snooze.
type snoozeRequest struct {
	Minutes *int `json:"minutes"`
}

// SnoozeScheduled handles POST /scheduled/{id}/snooze: stop ringing now, ring
// again in a few minutes.
//
// Server-side rather than a local re-arm on the Pi, so a snooze survives a
// reboot and one writer decides when the alarm next goes off.
func (h *Handlers) SnoozeScheduled(w http.ResponseWriter, r *http.Request) {
	id, ok := itemID(w, r)
	if !ok {
		return
	}
	minutes := defaultSnoozeMinutes
	// An empty body is the ordinary case — the encoder sends none — so a decode
	// failure only matters when something was actually sent.
	var req snoozeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err == nil && req.Minutes != nil {
		minutes = *req.Minutes
	}
	if minutes < 1 || minutes > 60 {
		writeError(w, http.StatusBadRequest, "minutes must be between 1 and 60")
		return
	}

	if err := h.DB.SnoozeItem(id, time.Now().Add(time.Duration(minutes)*time.Minute)); err != nil {
		if notFound(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "could not snooze scheduled item")
		return
	}
	h.broadcastScheduled()
	writeJSON(w, http.StatusOK, map[string]any{"status": "snoozed", "minutes": minutes})
}

// storeItem turns a validated set_alarm or set_reminder call into a stored row
// and pushes it to the Pi. Returns the row so the spoken confirmation can read
// back what was saved rather than what was asked for.
//
// Unlike a light action, this does not ride the response body: the item lives on
// the server, so the Pi receives it the way it receives everything else — over
// the SSE stream, where a reconnect replays it.
func (h *Handlers) storeItem(spec *scheduledSpec) (db.ScheduledItem, error) {
	// A spec that already knows its instant keeps it. Only a relative reminder
	// does, and only because deriving one back from Hour/Minute cannot: "in a
	// week" and "in a minute" reduce to the same clock reading, so nextOccurrence
	// would put both inside the next 24 hours. Everything else — every alarm,
	// every reminder given as a clock time — genuinely is a rule about a time of
	// day, and wants the weekday arithmetic.
	fireAt := spec.FireAt
	if fireAt.IsZero() {
		fireAt = nextOccurrence(spec.Hour, spec.Minute, spec.Days, time.Now())
	}
	id, err := h.DB.CreateItem(spec.Kind, spec.Hour, spec.Minute, spec.Days, spec.Label, fireAt)
	if err != nil {
		return db.ScheduledItem{}, err
	}
	h.broadcastScheduled()
	return h.DB.GetItem(id, alarmRingCap)
}
