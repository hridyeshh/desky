package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// validWidgets is the set of widget names allowed in any screen slot.
var validWidgets = map[string]bool{
	"clock":   true,
	"music":   true,
	"weather": true,
	"timer":   true,
	"gif":     true,
	"quote":   true,
	"pet":     true,
}

// configPatch is the request body for PUT /config. Pointers distinguish
// "absent" (nil, leave unchanged) from "set to value".
type configPatch struct {
	Screen1    *string `json:"screen1"`
	Screen2    *string `json:"screen2"`
	Screen3    *string `json:"screen3"`
	GifURL1    *string `json:"gif_url_1"`
	GifURL2    *string `json:"gif_url_2"`
	GifURL3    *string `json:"gif_url_3"`
	Brightness *int    `json:"brightness"`
	NightMode  *string `json:"night_mode"`
}

// validNightModes is the set of night_mode rules the phone may set. "auto" is
// the schedule; "on" and "off" are a deliberate override of it.
var validNightModes = map[string]bool{"auto": true, "on": true, "off": true}

// validWidget returns an error if w is not a known widget name.
func validWidget(slot string, w *string) error {
	if w == nil {
		return nil
	}
	if !validWidgets[*w] {
		return fmt.Errorf("%s: invalid widget %q", slot, *w)
	}
	return nil
}

// GetConfig returns the current screen config.
func (h *Handlers) GetConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := h.DB.GetConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read config")
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

// UpdateConfig applies a partial update to the screen config and returns the
// full updated config.
func (h *Handlers) UpdateConfig(w http.ResponseWriter, r *http.Request) {
	var patch configPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if patch.Screen1 == nil && patch.Screen2 == nil && patch.Screen3 == nil &&
		patch.GifURL1 == nil && patch.GifURL2 == nil && patch.GifURL3 == nil &&
		patch.Brightness == nil && patch.NightMode == nil {
		writeError(w, http.StatusBadRequest, "no fields provided")
		return
	}

	if patch.Brightness != nil && (*patch.Brightness < 10 || *patch.Brightness > 100) {
		writeError(w, http.StatusBadRequest, "brightness must be between 10 and 100")
		return
	}

	if patch.NightMode != nil && !validNightModes[*patch.NightMode] {
		writeError(w, http.StatusBadRequest, `night_mode must be "auto", "on" or "off"`)
		return
	}

	for _, v := range []struct {
		slot string
		val  *string
	}{
		{"screen1", patch.Screen1},
		{"screen2", patch.Screen2},
		{"screen3", patch.Screen3},
	} {
		if err := validWidget(v.slot, v.val); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	cfg, err := h.DB.UpdateConfig(
		patch.Screen1, patch.Screen2, patch.Screen3,
		patch.GifURL1, patch.GifURL2, patch.GifURL3,
		patch.Brightness, patch.NightMode,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update config")
		return
	}

	// Broadcast the new config to all SSE subscribers (non-blocking).
	if b, err := json.Marshal(cfg); err == nil {
		h.Hub.broadcast(string(b))
	}

	writeJSON(w, http.StatusOK, cfg)
}
