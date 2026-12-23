package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
)

// SetLight handles POST /api/light: the phone changing the desk lamp.
//
// The body is the same shape as the model's set_light tool input —
// {"on":true,"brightness":40,"scene":"cozy"} — and it goes through the very
// same parseBulbAction. That is the point: the Pi forwards setPilot params to
// the bulb untouched, which is only safe because every key in them was written
// here. Accepting params from the phone directly would hand an unvalidated
// dictionary to a device on the LAN; accepting intent and rebuilding them keeps
// one validator for both callers.
//
// Unlike the assistant's path, the action does not ride the response. The model's
// does because the Pi is the caller there and can act on it; here the caller is
// a phone that cannot reach the bulb, so this goes out over the SSE hub to the
// device that can.
func (h *Handlers) SetLight(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body")
		return
	}
	if !json.Valid(raw) {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	action, err := parseBulbAction(raw)
	if err != nil {
		// A refused action already carries the sentence worth saying; on this
		// path nobody is listening, so it becomes the HTTP error instead.
		var refused *actionError
		if errors.As(err, &refused) {
			log.Printf("light: refused: %v", err)
			writeError(w, http.StatusBadRequest, refused.spoken)
			return
		}
		writeError(w, http.StatusBadRequest, "could not read light command")
		return
	}

	h.broadcastBulb(action)
	log.Printf("light: %v", action.Params)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "sent",
		"params": action.Params,
	})
}

// broadcastBulb pushes a bulb command to the Pi over the existing SSE hub.
//
// Namespaced under one key rather than spread across the top level, for the
// reason the voice_ prefix exists: the Pi merges every event into CONFIG, and a
// bare "params" or "method" would collide with widget config. One key is also
// one thing for the Pi to pop back off before that merge.
func (h *Handlers) broadcastBulb(action *bulbAction) {
	if b, err := json.Marshal(map[string]any{"bulb_action": action}); err == nil {
		h.Hub.broadcast(string(b))
	}
}
