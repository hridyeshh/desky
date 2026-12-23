package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"desky/internal/db"
)

// Live testing turned up "dim the lights" coming back as an invented scene name
// ("dusky", off a mis-transcribed wake word) rather than as a brightness. The
// three tests below sit at increasing distance from that bug: the first pins the
// shape a brightness-only call must have, the second guards the prompt text that
// steers the model towards it, and only the third — which needs a real API call —
// can actually observe the routing decision that broke.

// A brightness-only request must not carry a colour mode. Nothing in
// parseBulbAction would add one, which is the point: this fails loudly if some
// later change starts defaulting a scene or a temperature in.
func TestBrightnessOnlyStaysBrightnessOnly(t *testing.T) {
	a, err := parseBulbAction(json.RawMessage(`{"on":true,"brightness":30}`))
	if err != nil {
		t.Fatalf("parseBulbAction: %v", err)
	}
	if got, ok := a.Params["dimming"].(int); !ok || got != 30 {
		t.Errorf("dimming = %v, want 30", a.Params["dimming"])
	}
	for _, k := range []string{"sceneId", "r", "g", "b", "temp"} {
		if _, present := a.Params[k]; present {
			t.Errorf("brightness-only call leaked %q into params: %v", k, a.Params)
		}
	}
}

// The routing rules live in prompt text, which no amount of Go can verify is
// *effective* — but it can verify the text is still there. Trimming the tool
// description is a silent regression otherwise: nothing fails, the model just
// starts guessing again.
func TestLightToolExplainsBrightnessVsScene(t *testing.T) {
	desc, _ := lightTool["description"].(string)
	for _, want := range []string{
		"brightness alone",
		"leave scene, rgb and temp out entirely",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("set_light description no longer says %q", want)
		}
	}

	props, _ := lightTool["input_schema"].(map[string]any)["properties"].(map[string]any)

	scene, _ := props["scene"].(map[string]any)["description"].(string)
	// The rule that the reported bug actually needed: an unrecognised mood word
	// must not be passed off as a scene.
	if !strings.Contains(scene, "Never put a word here that is not on the list") {
		t.Error("scene description lost its anti-invention rule")
	}
	// Semantic mapping onto a listed name has to stay allowed, or "movie night"
	// stops working while we are busy forbidding "dusky".
	if !strings.Contains(scene, "closest listed scene") {
		t.Error("scene description lost permission to map meaning onto a listed name")
	}
	// A mood is a request for a scene, not for a brightness: "set a chill mood"
	// has to land on relax, which is what the guide is there to say.
	if !strings.Contains(scene, "chill/relaxed/calm/unwinding is relax") {
		t.Error("scene description lost its mood-to-scene guide")
	}

	brightness, _ := props["brightness"].(map[string]any)["description"].(string)
	// Without the ladder a relative request has no magnitude to land on, which is
	// how "dim the lights" ends up looking for a scene instead.
	for _, want := range []string{"relative request becomes a", "30", "90"} {
		if !strings.Contains(brightness, want) {
			t.Errorf("brightness description no longer mentions %q", want)
		}
	}
}

// The only test here that could have caught the reported bug, because the
// decision it checks happens inside the model and not in this package. Costs real
// tokens, so it is off unless switched on deliberately:
//
//	DESKY_LIVE_TEST=1 go test -run TestLiveToolRouting -v ./internal/handlers/
func TestLiveToolRouting(t *testing.T) {
	if os.Getenv("DESKY_LIVE_TEST") == "" || os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("set DESKY_LIVE_TEST=1 and ANTHROPIC_API_KEY to run (costs real tokens)")
	}

	tests := []struct {
		name    string
		ask     string
		wantKey string
		banKey  string
	}{
		{"bare dim", "dim the lights", "dimming", "sceneId"},
		{"bare brighten", "make it brighter", "dimming", "sceneId"},
		{"darker", "make it darker in here", "dimming", "sceneId"},
		// The transcript that actually failed. An unrecognised mood word sitting
		// next to a brightness request must not become a scene.
		{"unrecognised mood word", "stay dusky, dim the lights", "dimming", "sceneId"},
		// Forbidding invention must not break scenes that were working.
		{"named scene still routes", "make it cozy", "sceneId", "dimming"},
		{"scene by meaning", "set it up for movie night", "sceneId", ""},
		// A mood the user asks the light to match picks a scene.
		{"mood picks a scene", "I'm feeling romantic, set the mood", "sceneId", ""},
		{"chill mood", "set a chill mood", "sceneId", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// "dusky" only ever reaches the model out of a recording the name
			// started, and there it is told that is how its name gets spelled.
			heard := ""
			if strings.Contains(tt.ask, "dusky") {
				heard = tt.ask
			}
			_, action, _, err := askModel(tt.ask, heard, "")
			if err != nil {
				t.Fatalf("askModel(%q): %v", tt.ask, err)
			}
			if action == nil {
				t.Fatalf("askModel(%q) produced no action at all", tt.ask)
			}
			if _, ok := action.Params[tt.wantKey]; !ok {
				t.Errorf("%q: want %s in params, got %v", tt.ask, tt.wantKey, action.Params)
			}
			if tt.banKey != "" {
				if _, ok := action.Params[tt.banKey]; ok {
					t.Errorf("%q: %s should be absent, got %v", tt.ask, tt.banKey, action.Params)
				}
			}
		})
	}
}

// The half of the wake word no model on the Pi can do: telling "Desky, lights
// off" from talk that merely has the name in it. Also decided inside the model, so
// also live:
//
//	DESKY_LIVE_TEST=1 go test -run TestLiveAddressee -v ./internal/handlers/
func TestLiveAddressee(t *testing.T) {
	if os.Getenv("DESKY_LIVE_TEST") == "" || os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("set DESKY_LIVE_TEST=1 and ANTHROPIC_API_KEY to run (costs real tokens)")
	}

	tests := []struct {
		heard string
		forUs bool
	}{
		{"Desky, turn on the lights.", true},
		{"Turn off the lights, Desky.", true},
		{"What time is it, Desky?", true},
		{"Desky, do this for me, remind me to call mom at six.", true},
		{"Yeah so I told him we'd be late. Desky, wake me up at seven.", true},
		{"Desky, light band kar do.", true},
		// What Whisper really wrote for "Hey Desky" on this desk.
		{"Stay dusky, set a chill mood.", true},
		{"Press key, brighten the light and set a warm wood.", true},
		{"Turn on the focus mode.", true},
		// Called by name for something it cannot do: say so, rather than ignore it.
		{"Desky, send an email to my boss.", true},

		// The name, without being called.
		{"I told Desky to turn off the lights yesterday and it actually worked.", false},
		{"So this is Desky, it's a little desk assistant I built.", false},
		{"Kal Desky ne light band kar di thi.", false},
		// Things that sound like the name, and the room they came from.
		{"The desk is messy, can you clean it before they come?", false},
		{"Becky, are you coming for dinner tonight?", false},
		{"Did you send that email to the team yet?", false},
		{"Where did you put my keys? Can you check the kitchen?", false},
		{"Yeah, no, I think we should leave around five.", false},
		{"And in today's news, the prime minister said on Monday that prices will fall.", false},
		{"अरे सुनो ना, कल दस बजे मिलते हैं, दस मिनट पहले आ जाना", false},
	}

	for _, tt := range tests {
		t.Run(tt.heard, func(t *testing.T) {
			t.Parallel()
			question, _ := stripWakeWord(tt.heard, true)
			answer, action, item, err := askModel(question, tt.heard, "")
			if err != nil && !errors.Is(err, errNotForMe) {
				t.Fatalf("askModel: %v", err) // errCalled too: every line here asks for something or nothing
			}
			if got := err == nil; got != tt.forUs {
				t.Errorf("answered = %v, want %v (said %q, action %v, item %v)", got, tt.forUs, answer, action, item)
			}
		})
	}
}

// TestLiveCalled is the name on its own, spelled the ways Whisper really spells
// it. These must reopen the microphone; the last two must not.
func TestLiveCalled(t *testing.T) {
	if os.Getenv("DESKY_LIVE_TEST") == "" || os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("set DESKY_LIVE_TEST=1 and ANTHROPIC_API_KEY to run (costs real tokens)")
	}
	tests := []struct {
		heard string
		want  error
	}{
		{"This key", errCalled},
		{"okay dusty", errCalled},
		{"Hey Despy.", errCalled},
		{"デスキー", errCalled},
		{"देसी सुनो", errCalled},
		{"All right, yeah.", errNotForMe},
		{"uh huh", errNotForMe},
	}
	for _, tt := range tests {
		t.Run(tt.heard, func(t *testing.T) {
			t.Parallel()
			question, _ := stripWakeWord(tt.heard, true)
			if answer, _, _, err := askModel(question, tt.heard, ""); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v (said %q)", err, tt.want, answer)
			}
		})
	}
}

// TestLiveAnswers is one question per kind of answer: recall, a web search, and
// an explanation. They are read aloud, and a model that has just read web pages
// likes to answer with bold text and links.
func TestLiveAnswers(t *testing.T) {
	if os.Getenv("DESKY_LIVE_TEST") == "" || os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("set DESKY_LIVE_TEST=1 and ANTHROPIC_API_KEY to run (costs real tokens)")
	}
	for _, q := range []string{"who wrote dune", "what is the weather in delhi today", "why is the sky blue"} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			answer, _, _, err := askModel(q, "", "")
			if err != nil {
				t.Fatalf("askModel: %v", err)
			}
			if strings.ContainsAny(answer, "*#[") || strings.Contains(answer, "http") || len(answer) > 600 {
				t.Errorf("not fit to be read aloud: %q", answer)
			}
		})
	}
}

// The model's tool input reaches hardware, so it is validated like any other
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
		// What Haiku sends for "dim the lights" more often than not.
		{"on left out with brightness", `{"brightness":30}`, map[string]any{"state": true, "dimming": 30}},
		{"on left out with scene", `{"scene":"tv time"}`, map[string]any{"state": true, "sceneId": 18}},
		{"on left out, brightness zero is still off", `{"brightness":0}`, map[string]any{"state": false}},
		// "Dim it to zero" is how people say "off".
		{"brightness zero means off", `{"on":true,"brightness":0}`, map[string]any{"state": false}},
		// Clamps: on a bounded scale "too big" has one sane reading.
		{"brightness clamps to 100", `{"on":true,"brightness":150}`, map[string]any{"state": true, "dimming": 100}},
		{"brightness 1 is honoured", `{"on":true,"brightness":1}`, map[string]any{"state": true, "dimming": 1}},

		{"scene by name", `{"on":true,"scene":"cozy"}`, map[string]any{"state": true, "sceneId": 6}},
		{"first scene", `{"on":true,"scene":"ocean"}`, map[string]any{"state": true, "sceneId": 1}},
		{"last scene", `{"on":true,"scene":"steampunk"}`, map[string]any{"state": true, "sceneId": 32}},
		// The enum constrains the model but does not bind it.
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
		{"nothing to set", `{}`},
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

// The model picks a scene by name out of the enum, so the names it is offered and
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
// empty string, so a false wake-word trigger would otherwise reach the model as a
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

// The recording starts before the trigger fires, so the name is usually the first
// thing Whisper hears — unless it was said last.
func TestStripWakeWord(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		anywhere bool
		want     string
		named    bool
	}{
		{"plain", "hey desky what is the weather", false, "what is the weather", true},
		{"comma after", "Hey Desky, what is the weather?", false, "what is the weather?", true},
		{"split spelling", "hey desk key what time is it", false, "what time is it", true},
		{"no greeting", "desky how tall is everest", false, "how tall is everest", true},
		{"alternate greeting", "ok desky play music", false, "play music", true},
		{"wake word only", "hey desky", false, "", true},
		{"wake word only with punctuation", "Hey, Desky!", false, "", true},
		{"absent leaves text untouched", "what is the weather", false, "what is the weather", false},
		// The pattern is anchored and narrow on purpose: "key" starting a real
		// question must survive, or we would silently truncate what was asked.
		{"question starting with key", "key facts about mars", false, "key facts about mars", false},
		// The optional endings used to eat into whatever came next: "top is
		// frozen", and "s it raining" out of "is it raining".
		{"word that only starts like it", "desktop is frozen", false, "desktop is frozen", false},
		{"next word stays whole", "Desk is it raining", false, "is it raining", true},

		{"name last", "Turn off the lights, Desky.", true, "Turn off the lights", true},
		{"name in the middle", "So anyway. Hey Desky, lights off.", true, "lights off.", true},
		{"misspelled mid-sentence", "Stay dusky, set a chill mood.", true, "set a chill mood.", true},
		{"furniture is not a name", "put it on my desk please", true, "put it on my desk please", false},
		// A tap: nobody called anybody, and the word itself is the question.
		{"tapped question about the word", "what does dusky mean", false, "what does dusky mean", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, named := stripWakeWord(tt.in, tt.anywhere)
			if got != tt.want || named != tt.named {
				t.Errorf("stripWakeWord(%q, %v) = %q, %v, want %q, %v",
					tt.in, tt.anywhere, got, named, tt.want, tt.named)
			}
		})
	}
}

// What gets settled before the model is asked anything. The two that matter most
// are opposites: "Desky, listen" must not come back as an error, and "yeah" from
// across the room must not come back as anything.
func TestTriage(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		overheard bool
		want      verdict
	}{
		{"just the name", "Desky.", true, verdictListen},
		{"told to listen", "Desky, listen.", true, verdictListen},
		{"told to listen, name last", "Listen up, Desky!", true, verdictListen},
		{"are you there", "Hey Desky, are you there?", true, verdictListen},
		{"one word command", "Desky, stop.", true, verdictAsk},
		{"command", "Desky, turn on the lights.", true, verdictAsk},
		{"name lost, sentence is for the model to judge", "Press key, brighten the light.", true, verdictAsk},
		{"a scrap may be the name misspelt", "just keep", true, verdictAsk},
		{"called, as Whisper writes it here", "Stay dusky.", true, verdictListen},
		{"called, heard as dusty", "Hey Dusty.", true, verdictListen},
		{"dusty is also just a word", "it's so dusty in here", true, verdictAsk},
		{"called in Hindi", "डेस्की", true, verdictListen},
		{"the country's is not the name", "देश की मदद करो", true, verdictAsk},
		// Started on purpose: too thin is worth an error face, and "listen" must
		// not send the Pi round again or a quiet room would loop.
		{"tap, too thin", "key", false, verdictUnclear},
		{"tap, told to listen", "Desky, listen.", false, verdictUnclear},
		{"tap, question", "what time is it", false, verdictAsk},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			question, named := stripWakeWord(tt.in, tt.overheard)
			if got := triage(question, named, tt.overheard); got != tt.want {
				t.Errorf("triage(%q, named=%v, overheard=%v) = %d, want %d",
					question, named, tt.overheard, got, tt.want)
			}
		})
	}
}

// Whisper answers unintelligible audio with confident nonsense rather than an
// error, so without a floor the model answers a question nobody asked.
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
		{"multibyte question is long enough", "¿qué hora es?", true},
		// The case that separates a rune count from a byte count. Seven runes is
		// under the floor; eleven bytes is over it, so a byte-counting
		// implementation would let this through. "¿qué hora es?" cannot show the
		// difference — it clears eight either way.
		{"short multibyte is not substance", "é é é é", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasSubstance(tt.in); got != tt.want {
				t.Errorf("hasSubstance(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// --- Alarms ---

// The split that matters for alarms: the model turns language into a clock time,
// and Go turns a clock time into a date. These test the second half, because it
// is the half that must never be wrong — an alarm on the wrong day is worse than
// no alarm, and unlike a misheard question nobody finds out until it is too late.

func TestParseAlarm(t *testing.T) {
	tests := []struct {
		name         string
		in           string
		hour, minute int
		days         int
		label        string
	}{
		{"plain morning", `{"time":"07:00"}`, 7, 0, 0, ""},
		{"single digit hour", `{"time":"7:00"}`, 7, 0, 0, ""},
		{"seconds tolerated", `{"time":"07:00:00"}`, 7, 0, 0, ""},
		{"evening", `{"time":"18:30"}`, 18, 30, 0, ""},
		{"midnight", `{"time":"00:00"}`, 0, 0, 0, ""},
		{"last minute of the day", `{"time":"23:59"}`, 23, 59, 0, ""},
		{"label kept", `{"time":"07:00","label":"wake up"}`, 7, 0, 0, "wake up"},
		{"label trimmed", `{"time":"07:00","label":"  wake up  "}`, 7, 0, 0, "wake up"},
		// Bit 0 is Sunday, matching time.Weekday(), so Monday is bit 1 = 2.
		{"one day", `{"time":"07:00","days":["monday"]}`, 7, 0, 0b0000010, ""},
		{"weekdays", `{"time":"07:00","days":["monday","tuesday","wednesday","thursday","friday"]}`,
			7, 0, weekdaysMask, ""},
		{"every day", `{"time":"07:00","days":["sunday","monday","tuesday","wednesday","thursday","friday","saturday"]}`,
			7, 0, everyDayMask, ""},
		{"weekend", `{"time":"09:00","days":["saturday","sunday"]}`, 9, 0, weekendMask, ""},
		// The enum constrains the model without binding it; these turn up anyway.
		{"abbreviations", `{"time":"07:00","days":["mon","wed","fri"]}`, 7, 0, 0b0101010, ""},
		{"mixed case", `{"time":"07:00","days":["Monday"," TUESDAY "]}`, 7, 0, 0b0000110, ""},
		{"empty days is one-off", `{"time":"07:00","days":[]}`, 7, 0, 0, ""},
		{"duplicate days set one bit", `{"time":"07:00","days":["monday","monday"]}`, 7, 0, 0b0000010, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseAlarm(json.RawMessage(tt.in))
			if err != nil {
				t.Fatalf("parseAlarm(%s): %v", tt.in, err)
			}
			// An alarm stored under the wrong kind is a reminder: it speaks once
			// and never rings, which is the one thing an alarm has to do.
			if got.Kind != kindAlarm {
				t.Errorf("kind = %q, want %q", got.Kind, kindAlarm)
			}
			// A rule about a time of day, so it resolves through the weekday
			// arithmetic rather than carrying an instant of its own.
			if !got.FireAt.IsZero() {
				t.Errorf("FireAt = %s, want zero — an alarm is a recurring rule", got.FireAt)
			}
			if got.Hour != tt.hour || got.Minute != tt.minute {
				t.Errorf("time = %02d:%02d, want %02d:%02d", got.Hour, got.Minute, tt.hour, tt.minute)
			}
			if got.Days != tt.days {
				t.Errorf("days = %07b, want %07b", got.Days, tt.days)
			}
			if got.Label != tt.label {
				t.Errorf("label = %q, want %q", got.Label, tt.label)
			}
		})
	}
}

// A refused alarm has to say something out loud. Silence here means the user
// believes an alarm is set when it is not, which is the one failure this feature
// cannot have.
func TestParseAlarmRefusals(t *testing.T) {
	for _, in := range []string{
		`{}`,                       // no time at all
		`{"time":""}`,              // empty
		`{"time":"7am"}`,           // relative/spoken, not HH:MM
		`{"time":"in 20 minutes"}`, // the thing the prompt forbids
		`{"time":"7"}`,             // no minutes
		`{"time":"24:00"}`,         // hour out of range
		`{"time":"07:60"}`,         // minute out of range
		`{"time":"-1:00"}`,         // not digits
		`{"time":"07:00","days":["funday"]}`,
		`{"time":"07:00","days":["mo"]}`, // too short to be an abbreviation
		`not json`,
	} {
		t.Run(in, func(t *testing.T) {
			_, err := parseAlarm(json.RawMessage(in))
			if err == nil {
				t.Fatalf("parseAlarm(%s) was accepted", in)
			}
			var refused *actionError
			if !errors.As(err, &refused) {
				t.Fatalf("parseAlarm(%s) returned %T, want *actionError", in, err)
			}
			if refused.spoken == "" {
				t.Errorf("parseAlarm(%s) refused with nothing to say aloud", in)
			}
		})
	}
}

// The calendar arithmetic. Every case is anchored to a fixed instant, because a
// test that asks "is this in the future" passes at 3pm and fails at midnight.
func TestNextOccurrence(t *testing.T) {
	at := func(s string) time.Time {
		ts, err := time.ParseInLocation("2006-01-02 15:04", s, istLocation)
		if err != nil {
			t.Fatalf("bad fixture %q: %v", s, err)
		}
		return ts
	}

	tests := []struct {
		name         string
		hour, minute int
		days         int
		from         string
		want         string
	}{
		// 2026-07-30 is a Thursday.
		{"later today", 7, 0, 0, "2026-07-30 05:00", "2026-07-30 07:00"},
		// The rollforward that makes "wake me at 7" work when said at bedtime.
		{"already past, so tomorrow", 7, 0, 0, "2026-07-30 23:00", "2026-07-31 07:00"},
		// Exactly now does not count: an alarm must ring strictly in the future,
		// or firing one would immediately re-arm it to the same instant.
		{"exactly now rolls forward", 7, 0, 0, "2026-07-30 07:00", "2026-07-31 07:00"},
		{"one second past", 7, 0, 0, "2026-07-30 07:01", "2026-07-31 07:00"},
		{"crosses month end", 7, 0, 0, "2026-07-31 23:00", "2026-08-01 07:00"},
		{"crosses year end", 7, 0, 0, "2026-12-31 23:00", "2027-01-01 07:00"},

		// Weekday masks. Thursday 30 July -> Friday is the next weekday.
		{"weekdays from thursday morning", 7, 0, weekdaysMask, "2026-07-30 05:00", "2026-07-30 07:00"},
		{"weekdays from thursday night", 7, 0, weekdaysMask, "2026-07-30 23:00", "2026-07-31 07:00"},
		// Friday night skips the weekend entirely — the case a naive +1 day gets
		// wrong, and the reason this arithmetic lives in one place.
		{"weekdays from friday night skips to monday", 7, 0, weekdaysMask, "2026-07-31 23:00", "2026-08-03 07:00"},
		{"weekend from friday", 9, 0, weekendMask, "2026-07-31 23:00", "2026-08-01 09:00"},
		// A single weekday, asked for on that same weekday but too late: a full
		// week out, which is why the search runs to eight days and not seven.
		{"same weekday, too late, is next week", 7, 0, 0b0000010, "2026-08-03 23:00", "2026-08-10 07:00"},
		{"every day behaves like one-off timing", 7, 0, everyDayMask, "2026-07-30 23:00", "2026-07-31 07:00"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nextOccurrence(tt.hour, tt.minute, tt.days, at(tt.from))
			if want := at(tt.want); !got.Equal(want) {
				t.Errorf("nextOccurrence(%02d:%02d, %07b, %s) = %s, want %s",
					tt.hour, tt.minute, tt.days, tt.from,
					got.Format("2006-01-02 15:04 Mon"), want.Format("2006-01-02 15:04 Mon"))
			}
		})
	}
}

// nextOccurrence must always return an instant in the future, for every minute
// of the day and every mask. A rule that resolves to the past would fire the
// moment the Pi saw it and then keep firing.
func TestNextOccurrenceIsAlwaysFuture(t *testing.T) {
	from := time.Date(2026, 7, 30, 23, 59, 0, 0, istLocation)
	for days := 0; days <= maxDaysMask; days++ {
		for hour := 0; hour < 24; hour++ {
			for _, minute := range []int{0, 30, 59} {
				got := nextOccurrence(hour, minute, days, from)
				if !got.After(from) {
					t.Fatalf("nextOccurrence(%02d:%02d, %07b) = %s, not after %s",
						hour, minute, days, got, from)
				}
				if got.Hour() != hour || got.Minute() != minute {
					t.Fatalf("nextOccurrence(%02d:%02d, %07b) landed on %s",
						hour, minute, days, got.Format("15:04"))
				}
			}
		}
	}
}

// What gets read aloud. This is the only confirmation the user gets that the
// alarm they asked for is the alarm that was stored.
func TestConfirmAlarm(t *testing.T) {
	tests := []struct {
		alarm db.ScheduledItem
		want  string
	}{
		{db.ScheduledItem{Hour: 7, Minute: 0}, "Alarm set for 7 AM."},
		{db.ScheduledItem{Hour: 7, Minute: 30}, "Alarm set for 7:30 AM."},
		{db.ScheduledItem{Hour: 0, Minute: 0}, "Alarm set for 12 AM."},
		{db.ScheduledItem{Hour: 12, Minute: 0}, "Alarm set for 12 PM."},
		{db.ScheduledItem{Hour: 13, Minute: 5}, "Alarm set for 1:05 PM."},
		{db.ScheduledItem{Hour: 23, Minute: 59}, "Alarm set for 11:59 PM."},
		{db.ScheduledItem{Hour: 7, Minute: 0, Days: weekdaysMask}, "Alarm set for 7 AM on weekdays."},
		{db.ScheduledItem{Hour: 9, Minute: 0, Days: weekendMask}, "Alarm set for 9 AM at weekends."},
		{db.ScheduledItem{Hour: 7, Minute: 0, Days: everyDayMask}, "Alarm set for 7 AM every day."},
		{db.ScheduledItem{Hour: 7, Minute: 0, Days: 0b0000010}, "Alarm set for 7 AM on Monday."},
		{db.ScheduledItem{Hour: 7, Minute: 0, Days: 0b0101010}, "Alarm set for 7 AM on Monday, Wednesday and Friday."},
		{db.ScheduledItem{Hour: 7, Minute: 0, Label: "wake up"}, "Alarm set for 7 AM, wake up."},
		{db.ScheduledItem{Hour: 7, Minute: 0, Days: weekdaysMask, Label: "gym"},
			"Alarm set for 7 AM on weekdays, gym."},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := confirmItem(tt.alarm); got != tt.want {
				t.Errorf("confirmItem = %q, want %q", got, tt.want)
			}
		})
	}
}

// Prompt text again, same reasoning as TestLightToolExplainsBrightnessVsScene:
// Go cannot check that the wording works, only that it is still there. The rule
// it guards is the one the whole design rests on — the model does the language, Go
// does the calendar — and losing it means relative phrases start arriving in a
// field that only parses HH:MM.
func TestAlarmToolDescribesAbsoluteTime(t *testing.T) {
	props, _ := alarmTool["input_schema"].(map[string]any)["properties"].(map[string]any)

	tm, _ := props["time"].(map[string]any)["description"].(string)
	for _, want := range []string{
		"24-hour HH:MM",
		"Never put a relative phrase here",
		"already passed today is understood as tomorrow",
	} {
		if !strings.Contains(tm, want) {
			t.Errorf("set_alarm time description no longer says %q", want)
		}
	}

	days, _ := props["days"].(map[string]any)["description"].(string)
	if !strings.Contains(days, "one-off") {
		t.Error("set_alarm days description lost the one-off default")
	}

	// required must stay time-only: an alarm with no days is the common case, and
	// requiring them would make every "wake me at 7" a repeating alarm.
	req, _ := alarmTool["input_schema"].(map[string]any)["required"].([]string)
	if !reflect.DeepEqual(req, []string{"time"}) {
		t.Errorf("set_alarm required = %v, want [time]", req)
	}
}

// --- Reminders ---

// The reason set_reminder takes minutes instead of a clock time. Resolving the
// offset here, against a real instant, is what keeps "in twenty hours" on the
// right day — routing it through HH:MM would throw the date away and let
// nextOccurrence land it on whichever day that reading comes round next.
func TestParseReminder(t *testing.T) {
	// 2026-07-30 is a Thursday. 23:50 is chosen so the short offsets cross
	// midnight, which is exactly where a clock-time round trip goes wrong.
	now := time.Date(2026, 7, 30, 23, 50, 0, 0, istLocation)

	// fireAt is what storeItem will actually write to next_at, so the assertion
	// below is on the instant the alarm rings — not on the clock reading, which
	// is the same for "in a minute" and "in a week" and was hiding a six-day
	// error behind two passing cases.
	fireAt := func(spec *scheduledSpec) time.Time {
		if !spec.FireAt.IsZero() {
			return spec.FireAt
		}
		return nextOccurrence(spec.Hour, spec.Minute, spec.Days, now)
	}

	tests := []struct {
		name string
		in   string
		// want is the full instant, in IST.
		want  string
		label string
	}{
		{"relative", `{"text":"do laundry","in_minutes":45}`, "2026-07-31 00:35", "do laundry"},
		{"relative within the hour", `{"text":"tea","in_minutes":5}`, "2026-07-30 23:55", "tea"},
		{"relative one minute", `{"text":"x y","in_minutes":1}`, "2026-07-30 23:51", "x y"},
		// Twenty hours out. A clock time could not express which day this is.
		{"relative twenty hours", `{"text":"call back","in_minutes":1200}`, "2026-07-31 19:50", "call back"},
		// The case that was wrong for six days: 10080 minutes is exactly a week,
		// so it lands on the same clock reading as `now` and a rederived date
		// puts it tomorrow.
		{"relative a week", `{"text":"bins","in_minutes":10080}`, "2026-08-06 23:50", "bins"},
		// Just past 24 hours — the first offset a clock reading cannot express,
		// and the near edge of the same bug.
		{"relative just over a day", `{"text":"vet","in_minutes":1441}`, "2026-07-31 23:51", "vet"},
		// An absolute time is a rule about a time of day and is meant to roll
		// forward to the next one, which is why it keeps the weekday arithmetic.
		{"absolute", `{"text":"call mum","time":"18:00"}`, "2026-07-31 18:00", "call mum"},
		{"absolute single digit hour", `{"text":"call mum","time":"6:05"}`, "2026-07-31 06:05", "call mum"},
		{"text trimmed", `{"text":"  do laundry  ","in_minutes":45}`, "2026-07-31 00:35", "do laundry"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseReminder(json.RawMessage(tt.in), now)
			if err != nil {
				t.Fatalf("parseReminder(%s): %v", tt.in, err)
			}
			if got.Kind != kindReminder {
				t.Errorf("kind = %q, want %q", got.Kind, kindReminder)
			}
			// A repeating reminder is a contradiction: it says one thing once.
			if got.Days != 0 {
				t.Errorf("days = %07b, want 0 — reminders are one-shot", got.Days)
			}
			want, err := time.ParseInLocation("2006-01-02 15:04", tt.want, istLocation)
			if err != nil {
				t.Fatalf("bad fixture %q: %v", tt.want, err)
			}
			if at := fireAt(got); !at.Equal(want) {
				t.Errorf("fires at %s, want %s",
					at.Format("2006-01-02 15:04 Mon"), want.Format("2006-01-02 15:04 Mon"))
			}
			// The row still stores the clock reading, and confirmItem speaks it.
			if got.Hour != want.Hour() || got.Minute != want.Minute() {
				t.Errorf("stored clock time = %02d:%02d, want %02d:%02d",
					got.Hour, got.Minute, want.Hour(), want.Minute())
			}
			if got.Label != tt.label {
				t.Errorf("label = %q, want %q", got.Label, tt.label)
			}
		})
	}
}

// A long message is truncated rather than refused — a reminder that arrives
// clipped still does its job, and one that never got set does not.
func TestParseReminderTruncatesLongText(t *testing.T) {
	// Devanagari, not "aaaa...": in ASCII a byte cut and a rune cut are the same
	// cut, so an ASCII fixture cannot tell a correct implementation from one that
	// slices the string in half through a character. The broken tail would go
	// out to the TTS request and onto the panel.
	for _, long := range []string{
		strings.Repeat("a", alarmLabelMax+40),
		strings.Repeat("नमस्ते ", alarmLabelMax),
		strings.Repeat("🔔", alarmLabelMax+5),
	} {
		got, err := parseReminder(
			json.RawMessage(fmt.Sprintf(`{"text":%q,"in_minutes":5}`, long)), time.Now())
		if err != nil {
			t.Fatalf("parseReminder(%.20q…): %v", long, err)
		}
		if n := utf8.RuneCountInString(got.Label); n > alarmLabelMax {
			t.Errorf("label is %d runes, want <= %d", n, alarmLabelMax)
		}
		if !utf8.ValidString(got.Label) {
			t.Errorf("label %q was cut mid-character", got.Label)
		}
	}
}

// Alarm labels go through the same clip, and are read aloud the same way.
func TestParseAlarmTruncatesLongLabel(t *testing.T) {
	long := strings.Repeat("नमस्ते ", alarmLabelMax)
	got, err := parseAlarm(json.RawMessage(fmt.Sprintf(`{"time":"07:00","label":%q}`, long)))
	if err != nil {
		t.Fatalf("parseAlarm: %v", err)
	}
	if n := utf8.RuneCountInString(got.Label); n > alarmLabelMax {
		t.Errorf("label is %d runes, want <= %d", n, alarmLabelMax)
	}
	if !utf8.ValidString(got.Label) {
		t.Errorf("label %q was cut mid-character", got.Label)
	}
}

func TestParseReminderRefusals(t *testing.T) {
	for _, in := range []string{
		`{"in_minutes":45}`,                                    // no text: a noise at a time
		`{"text":"","in_minutes":45}`,                          // empty text
		`{"text":"   ","in_minutes":45}`,                       // whitespace is empty
		`{"text":"do laundry"}`,                                // neither when
		`{"text":"do laundry","in_minutes":45,"time":"18:00"}`, // both whens
		`{"text":"do laundry","in_minutes":0}`,                 // now is not later
		`{"text":"do laundry","in_minutes":-5}`,                // the past
		`{"text":"do laundry","in_minutes":10081}`,             // past a week
		`{"text":"do laundry","time":"25:00"}`,                 // not a time of day
		`{"text":"do laundry","time":"in a bit"}`,              // relative, which this field is not
		`not json`,
	} {
		t.Run(in, func(t *testing.T) {
			_, err := parseReminder(json.RawMessage(in), time.Now())
			if err == nil {
				t.Fatalf("parseReminder(%s) was accepted", in)
			}
			var refused *actionError
			if !errors.As(err, &refused) {
				t.Fatalf("parseReminder(%s) returned %T, want *actionError", in, err)
			}
			// Silence is the one unacceptable failure: it leaves someone believing
			// a reminder is set when it is not.
			if refused.spoken == "" {
				t.Errorf("parseReminder(%s) refused with nothing to say aloud", in)
			}
		})
	}
}

// A reminder reads its text back, because the text is the point and mishearing
// it is the failure people actually notice.
func TestConfirmItemReminder(t *testing.T) {
	tests := []struct {
		item db.ScheduledItem
		want string
	}{
		{db.ScheduledItem{Kind: kindReminder, Hour: 0, Minute: 35, Label: "do laundry"},
			"I'll remind you to do laundry at 12:35 AM."},
		{db.ScheduledItem{Kind: kindReminder, Hour: 18, Minute: 0, Label: "call mum"},
			"I'll remind you to call mum at 6 PM."},
		// Days must never leak into a reminder's confirmation, even if a row
		// somehow carried them: "every weekday" from something that fires once
		// would be a lie about what was stored.
		{db.ScheduledItem{Kind: kindReminder, Hour: 7, Minute: 0, Days: weekdaysMask, Label: "x"},
			"I'll remind you to x at 7 AM."},
		{db.ScheduledItem{Kind: kindReminder, Hour: 9, Minute: 5}, "I'll remind you at 9:05 AM."},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := confirmItem(tt.item); got != tt.want {
				t.Errorf("confirmItem = %q, want %q", got, tt.want)
			}
		})
	}
}

// Prompt text, same reasoning as the set_alarm and set_light guards: Go cannot
// check the wording works, only that it is still there. The rule at stake is the
// one that keeps relative requests off the clock-time field.
func TestReminderToolPrefersMinutes(t *testing.T) {
	props, _ := reminderTool["input_schema"].(map[string]any)["properties"].(map[string]any)

	mins, _ := props["in_minutes"].(map[string]any)["description"].(string)
	for _, want := range []string{"Prefer this over", "never both"} {
		if !strings.Contains(mins, want) {
			t.Errorf("set_reminder in_minutes description no longer says %q", want)
		}
	}

	// The description has to keep alarms and reminders apart, or every "wake me"
	// becomes a reminder that speaks once and lets you sleep through it.
	desc, _ := reminderTool["description"].(string)
	for _, want := range []string{"does not ring", "use set_alarm instead"} {
		if !strings.Contains(desc, want) {
			t.Errorf("set_reminder description no longer says %q", want)
		}
	}

	// text is the only required field: the two time fields are alternatives, and
	// requiring either would make one of the two phrasings impossible.
	req, _ := reminderTool["input_schema"].(map[string]any)["required"].([]string)
	if !reflect.DeepEqual(req, []string{"text"}) {
		t.Errorf("set_reminder required = %v, want [text]", req)
	}
}

// A light command that came in over /voice/ask has to leave over the SSE hub:
// the phone that asked has no route to the bulb, and the Pi is not in that
// request at all. This checks the envelope the Pi pops the command out of —
// `bulb_action`, matching _apply_event_data in display/main.py — because a
// rename on this side is invisible until a spoken "cool, light on" is followed
// by a light that does not move.
func TestBroadcastBulbEnvelopeReachesSubscribers(t *testing.T) {
	h := &Handlers{Hub: NewHub()}
	ch := h.Hub.register()
	defer h.Hub.unregister(ch)

	a, err := parseBulbAction(json.RawMessage(`{"on":true}`))
	if err != nil {
		t.Fatalf("parseBulbAction: %v", err)
	}
	h.broadcastBulb(a)

	select {
	case msg := <-ch:
		var got struct {
			Action *struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			} `json:"bulb_action"`
		}
		if err := json.Unmarshal([]byte(msg), &got); err != nil {
			t.Fatalf("unmarshal %q: %v", msg, err)
		}
		if got.Action == nil {
			t.Fatalf("no bulb_action key in %q", msg)
		}
		if got.Action.Method != "setPilot" {
			t.Errorf("method = %q, want \"setPilot\"", got.Action.Method)
		}
		if got.Action.Params["state"] != true {
			t.Errorf("params = %v, want state:true", got.Action.Params)
		}
	default:
		t.Fatal("nothing on the hub — the Pi would never hear the command")
	}
}
