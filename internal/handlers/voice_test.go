package handlers

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// Claude's tool input reaches hardware, so it is validated like any other
// untrusted input. A wrong number here does not return a wrong answer — it sends
// a UDP packet to a bulb. The Pi forwards params blind, which makes this the
// only place a bad one can still be stopped.
func TestParseBulbAction(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want map[string]any
	}{
		{"off", `{"on":false}`, map[string]any{"state": false}},
		// Brightness omitted means "leave it alone", not "full brightness":
		// dimming stays off the payload so bare "on" restores the bulb's own
		// last state rather than snapping to a default.
		{"bare on restores last state", `{"on":true}`, map[string]any{"state": true}},
		{"brightness", `{"on":true,"brightness":30}`, map[string]any{"state": true, "dimming": 30}},
		{"full brightness", `{"on":true,"brightness":100}`, map[string]any{"state": true, "dimming": 100}},
		// "Dim it to zero" is how people say "off".
		{"brightness zero means off", `{"on":true,"brightness":0}`, map[string]any{"state": false}},
		// Clamps: on a bounded scale "too big" has one sane reading.
		{"brightness clamps to 100", `{"on":true,"brightness":150}`, map[string]any{"state": true, "dimming": 100}},
		{"brightness 1 is honoured", `{"on":true,"brightness":1}`, map[string]any{"state": true, "dimming": 1}},

		{"scene by name", `{"on":true,"scene":"cozy"}`, map[string]any{"state": true, "sceneId": 6}},
		{"first scene", `{"on":true,"scene":"ocean"}`, map[string]any{"state": true, "sceneId": 1}},
		{"last scene", `{"on":true,"scene":"steampunk"}`, map[string]any{"state": true, "sceneId": 32}},
		// The enum constrains Claude but does not bind it.
		{"scene name case and space forgiven", `{"on":true,"scene":" Mojito "}`, map[string]any{"state": true, "sceneId": 25}},
		// Multi-word names are the ones most likely to come back reworded, so
		// pin one exactly.
		{"multi-word scene", `{"on":true,"scene":"golden white"}`, map[string]any{"state": true, "sceneId": 30}},

		{"rgb", `{"on":true,"rgb":[255,0,128]}`, map[string]any{"state": true, "r": 255, "g": 0, "b": 128}},
		{"rgb black is a valid colour", `{"on":true,"rgb":[0,0,0]}`, map[string]any{"state": true, "r": 0, "g": 0, "b": 0}},

		{"temp", `{"on":true,"temp":2700}`, map[string]any{"state": true, "temp": 2700}},
		{"temp clamps up to min", `{"on":true,"temp":1000}`, map[string]any{"state": true, "temp": minTemp}},
		{"temp clamps down to max", `{"on":true,"temp":99000}`, map[string]any{"state": true, "temp": maxTemp}},

		// Brightness composes with every colour mode — WiZ takes dimming
		// alongside sceneId, rgb or temp.
		{"brightness with scene", `{"on":true,"scene":"party","brightness":40}`,
			map[string]any{"state": true, "sceneId": 4, "dimming": 40}},
		{"brightness with rgb", `{"on":true,"rgb":[10,20,30],"brightness":55}`,
			map[string]any{"state": true, "r": 10, "g": 20, "b": 30, "dimming": 55}},
		{"brightness with temp", `{"on":true,"temp":4000,"brightness":60}`,
			map[string]any{"state": true, "temp": 4000, "dimming": 60}},

		// Off is off: anything else would only decide how the bulb looks the next
		// time somebody switches it on.
		{"off drops brightness", `{"on":false,"brightness":80}`, map[string]any{"state": false}},
		{"off drops scene", `{"on":false,"scene":"party"}`, map[string]any{"state": false}},
		{"off drops rgb", `{"on":false,"rgb":[1,2,3]}`, map[string]any{"state": false}},
		{"zero brightness drops its colour too", `{"on":true,"brightness":0,"temp":3000}`,
			map[string]any{"state": false}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseBulbAction(json.RawMessage(tt.in))
			if err != nil {
				t.Fatalf("parseBulbAction(%s) unexpected error: %v", tt.in, err)
			}
			if got.Action != "bulb" || got.Method != setPilotMethod {
				t.Errorf("parseBulbAction(%s) envelope = %q/%q, want \"bulb\"/%q",
					tt.in, got.Action, got.Method, setPilotMethod)
			}
			if !reflect.DeepEqual(got.Params, tt.want) {
				t.Errorf("parseBulbAction(%s) params = %v, want %v", tt.in, got.Params, tt.want)
			}
		})
	}
}

// A refusal has to keep the packet off the network *and* carry something worth
// saying out loud — Byte's error face alone does not tell you the scene name was
// wrong.
func TestParseBulbActionRefusals(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"missing on", `{"brightness":50}`},
		{"malformed json", `{"on":`},
		{"wrong type for on", `{"on":"yes"}`},
		{"wrong type for brightness", `{"on":true,"brightness":"30"}`},
		{"negative brightness", `{"on":true,"brightness":-5}`},
		{"unknown scene", `{"on":true,"scene":"discotheque"}`},
		{"rgb too short", `{"on":true,"rgb":[255,0]}`},
		{"rgb too long", `{"on":true,"rgb":[255,0,0,0]}`},
		{"rgb channel over 255", `{"on":true,"rgb":[256,0,0]}`},
		{"rgb channel negative", `{"on":true,"rgb":[-1,0,0]}`},
		// sceneId, rgb and temp all set the colour mode and the firmware has no
		// defined behaviour for two at once. Silently preferring one would have
		// the light do a thing Desky then misreports.
		{"scene and rgb together", `{"on":true,"scene":"cozy","rgb":[1,2,3]}`},
		{"scene and temp together", `{"on":true,"scene":"cozy","temp":3000}`},
		{"rgb and temp together", `{"on":true,"rgb":[1,2,3],"temp":3000}`},
		{"all three together", `{"on":true,"scene":"cozy","rgb":[1,2,3],"temp":3000}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseBulbAction(json.RawMessage(tt.in))
			if err == nil {
				t.Fatalf("parseBulbAction(%s) = %+v, want refusal", tt.in, got)
			}
			if got != nil {
				t.Errorf("parseBulbAction(%s) returned an action alongside its refusal: %+v", tt.in, got)
			}
			// answerQuestion tells a refusal from a dead API with errors.As, and
			// speaks only the former. A refusal that does not unwrap gets a 500
			// and says nothing at all.
			var refused *actionError
			if !errors.As(err, &refused) {
				t.Fatalf("parseBulbAction(%s) error %v is not an *actionError", tt.in, err)
			}
			if refused.spoken == "" {
				t.Errorf("parseBulbAction(%s) refused without anything to say aloud", tt.in)
			}
		})
	}
}

// The Pi speaks whatever lands in `answer`, and a tool_use turn often carries no
// text at all — an empty one changes the light in silence, which reads as a
// failure to whoever asked.
func TestConfirmBulb(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"off", `{"on":false}`, "Lights off."},
		{"bare on", `{"on":true}`, "Lights on."},
		{"brightness", `{"on":true,"brightness":30}`, "Brightness set to 30 percent."},
		{"scene", `{"on":true,"scene":"cozy"}`, "Cozy scene on."},
		{"multi-word scene", `{"on":true,"scene":"golden white"}`, "Golden white scene on."},
		{"colour", `{"on":true,"rgb":[255,0,128]}`, "Colour set."},
		{"warm temp", `{"on":true,"temp":2700}`, "Warm white on."},
		{"cool temp", `{"on":true,"temp":6000}`, "Cool white on."},
		{"neutral temp", `{"on":true,"temp":4000}`, "White light on."},
		// A scene is what was actually asked for; the brightness riding along
		// with it is a detail nobody needs read back.
		{"scene leads over brightness", `{"on":true,"scene":"party","brightness":40}`, "Party scene on."},
		// Clamped values must be spoken as clamped, not as asked.
		{"speaks the clamped value", `{"on":true,"brightness":150}`, "Brightness set to 100 percent."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := parseBulbAction(json.RawMessage(tt.in))
			if err != nil {
				t.Fatalf("parseBulbAction(%s): %v", tt.in, err)
			}
			if got := confirmBulb(a); got != tt.want {
				t.Errorf("confirmBulb(%s) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// The action crosses to the Pi as JSON and is forwarded to the bulb untouched, so
// the envelope and the param names are a contract with both light.py and the WiZ
// firmware. A renamed key here is a silent no-op on the bulb.
func TestBulbActionWireFormat(t *testing.T) {
	a, err := parseBulbAction(json.RawMessage(`{"on":true,"scene":"cozy","brightness":40}`))
	if err != nil {
		t.Fatalf("parseBulbAction: %v", err)
	}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var got struct {
		Action string         `json:"action"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Action != "bulb" {
		t.Errorf("action = %q, want \"bulb\"", got.Action)
	}
	if got.Method != "setPilot" {
		t.Errorf("method = %q, want \"setPilot\"", got.Method)
	}
	// Numbers survive the JSON round trip as float64, which is exactly what
	// Python's json.loads gives light.py too.
	want := map[string]any{"state": true, "sceneId": float64(6), "dimming": float64(40)}
	if !reflect.DeepEqual(got.Params, want) {
		t.Errorf("params = %v, want %v", got.Params, want)
	}
}

// light.py forwards params to the bulb but refuses any key it does not
// recognise, so the set of keys this file can emit is a contract with the Pi.
// Adding a param here without adding it to INT_PARAMS in light.py would produce
// a command the backend thinks it sent and the Pi silently dropped — this test is
// where that gets caught, since the two live in different languages and repos.
func TestBulbParamKeysAreKnownToThePi(t *testing.T) {
	// Mirrors INT_PARAMS in display/voice/light.py, plus "state".
	allowed := map[string]bool{
		"state": true, "dimming": true, "sceneId": true,
		"r": true, "g": true, "b": true, "temp": true,
	}

	// Every branch that can put a key into params.
	inputs := []string{
		`{"on":true}`,
		`{"on":false}`,
		`{"on":true,"brightness":40}`,
		`{"on":true,"scene":"cozy"}`,
		`{"on":true,"rgb":[1,2,3]}`,
		`{"on":true,"temp":3000}`,
		`{"on":true,"scene":"party","brightness":40}`,
		`{"on":true,"rgb":[1,2,3],"brightness":40}`,
		`{"on":true,"temp":3000,"brightness":40}`,
	}
	for _, in := range inputs {
		a, err := parseBulbAction(json.RawMessage(in))
		if err != nil {
			t.Fatalf("parseBulbAction(%s): %v", in, err)
		}
		for k := range a.Params {
			if !allowed[k] {
				t.Errorf("parseBulbAction(%s) emitted param %q, which light.py will refuse", in, k)
			}
		}
	}
}

// Claude picks a scene by name out of the enum, so the names it is offered and
// the ids it gets back have to stay in step. An entry inserted in the wrong place
// silently shifts every scene after it.
func TestSceneTable(t *testing.T) {
	if len(lightScenes) != 32 {
		t.Fatalf("got %d scenes, want the 32 the firmware defines", len(lightScenes))
	}
	// Spot-check both ends and a middle entry against the firmware's numbering.
	for name, want := range map[string]int{
		"ocean": 1, "cozy": 6, "warm white": 11, "tv time": 18, "mojito": 25, "steampunk": 32,
	} {
		if got := sceneID(name); got != want {
			t.Errorf("sceneID(%q) = %d, want %d", name, got, want)
		}
	}
	if got := sceneID("not a scene"); got != 0 {
		t.Errorf("sceneID of an unknown name = %d, want 0", got)
	}
	seen := map[string]bool{}
	for _, s := range lightScenes {
		if seen[s] {
			t.Errorf("duplicate scene name %q — one of them is unreachable", s)
		}
		seen[s] = true
	}
}

// Whisper answers a silent clip with a confident stock phrase rather than an
// empty string, so a false wake-word trigger would otherwise reach Claude as a
// real question and Byte would answer something nobody asked.
func TestCleanTranscript(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace only", "  \n ", ""},
		{"silence filler", "Thank you.", ""},
		{"silence filler no punctuation", "you", ""},
		{"silence filler mixed case", "THANKS FOR WATCHING!", ""},
		{"filler with surrounding space", "  Bye.  ", ""},
		{"real question kept", "will it rain in bengaluru today?", "will it rain in bengaluru today?"},
		{"real question trimmed", "  what time is it?\n", "what time is it?"},
		// "ok" alone is filler, but a question that merely starts with it is not.
		{"filler word inside real question", "ok what is the weather", "ok what is the weather"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanTranscript(tt.in); got != tt.want {
				t.Errorf("cleanTranscript(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// The recording starts before the trigger fires, so the wake word is nearly
// always the first thing Whisper hears.
func TestStripWakeWord(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "hey desky what is the weather", "what is the weather"},
		{"comma after", "Hey Desky, what is the weather?", "what is the weather?"},
		{"split spelling", "hey desk key what time is it", "what time is it"},
		{"no greeting", "desky how tall is everest", "how tall is everest"},
		{"alternate greeting", "ok desky play music", "play music"},
		{"wake word only", "hey desky", ""},
		{"wake word only with punctuation", "Hey, Desky!", ""},
		{"absent leaves text untouched", "what is the weather", "what is the weather"},
		// The pattern is anchored and narrow on purpose: "key" starting a real
		// question must survive, or we would silently truncate what was asked.
		{"question starting with key", "key facts about mars", "key facts about mars"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripWakeWord(tt.in); got != tt.want {
				t.Errorf("stripWakeWord(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// Whisper answers unintelligible audio with confident nonsense rather than an
// error, so without a floor Claude answers a question nobody asked.
func TestHasSubstance(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"single short word", "key", false},
		{"two very short words", "uh huh", false},
		{"real question", "what is the weather", true},
		{"short real question", "what time", true},
		{"long single word is still one word", "supercalifragilistic", false},
		{"multibyte counted by rune not byte", "¿qué hora es?", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasSubstance(tt.in); got != tt.want {
				t.Errorf("hasSubstance(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}
