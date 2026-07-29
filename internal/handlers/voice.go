package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"desky/internal/db"
)

// The two Claude models backing "Hey Desky". No other Claude usage exists in
// this codebase, so this is the single source of truth.
//
// Haiku is the default because the questions a desk display actually gets are
// mostly recall — a definition, a date, a conversion — and it answers those as
// well as Sonnet for a fraction of the cost and latency, which is audible when
// the answer is also being read aloud. pickModel escalates the rest.
const (
	voiceModelFast  = "claude-haiku-4-5-20251001"
	voiceModelSmart = "claude-sonnet-4-6"
)

// Questions whose answer changes with the clock. These need a web search, and a
// search turn is exactly where the cheap model is a false economy: it has to
// pick the query, read the results and summarise, and a wrong query wastes the
// whole round trip.
//
// Bare years match too ("who won in 2019"): a dated question is answered from
// the training set, but which side of the cutoff it falls on is not something
// this regex can know, so it escalates.
var voiceTimeSensitive = regexp.MustCompile(`(?i)\b(today|tonight|tomorrow|yesterday|now|currently|current|latest|recent|recently|news|headline|price|prices|cost|stock|stocks|market|score|scores|standings|weather|forecast|temperature|rain|traffic|open|closed|release[ds]?|launch(ed|ing)?|update[ds]?|version|who won|winner|live|this (week|month|year|morning|evening)|last (week|month|year|night)|20[2-9]\d)\b`)

// Questions that need reasoning rather than recall: a comparison, a
// justification, arithmetic, or advice weighing more than one thing.
var voiceNeedsThinking = regexp.MustCompile(`(?i)(\bwhy\b|\bhow (do|does|did|can|could|would|should|might)\b|\bexplain\b|\bcompare\b|\bcomparison\b|\bdifference between\b|\bversus\b|\bvs\.?|\bpros and cons\b|\btrade-?offs?\b|\bshould i\b|\bwhich (is|one) (is )?(better|best|faster|cheaper|safer)\b|\bcalculate\b|\bsolve\b|\bconvert\b|\bhow many\b|\bhow much\b|\bstep by step\b|\bwhat if\b|\bwrite\b|\bplan\b)`)

// pickModel routes a question to the cheapest model that can answer it well.
// Deliberately biased toward Haiku: an unmatched question is plain recall,
// which is the case Haiku exists for.
func pickModel(question string) string {
	if voiceTimeSensitive.MatchString(question) || voiceNeedsThinking.MatchString(question) {
		return voiceModelSmart
	}
	return voiceModelFast
}

// How long each transient state lingers before the reaper flips it back to
// 'idle' and the screen reverts to its normally configured widget. An answer
// stays up long enough to read; an error clears fast; 'listening' only needs a
// backstop for a false wake-word trigger that never sends a question.
const (
	voiceIdleAfter      = 25 // seconds in 'answered'
	voiceErrorIdleAfter = 4  // seconds in 'error'
	voiceListenTimeout  = 20 // seconds in 'listening' with no follow-up
)

// voiceMaxTokens caps output per API leg. A 2-4 sentence answer needs ~150,
// but when the model searches, its search queries share the same budget and a
// 150 cap truncates the leg before any answer text is written. Billing is by
// actual tokens used, so the headroom is free for the common short answer.
const voiceMaxTokens = 400

// voiceSystemPrompt constrains Claude's answer to plain text suitable for a
// 240x320 screen and text-to-speech: no markdown, short, no data-freshness
// disclaimers unless relevant.
const voiceSystemPrompt = "You are Desky, a voice assistant on a small desk display. " +
	"Answer the question directly and conversationally, in plain text only — no markdown formatting, " +
	"no headers, no bold/italic asterisks, no bullet points, no emoji, no horizontal rules. " +
	"Keep your answer to 2-4 short sentences maximum, since this will be shown on a small screen and " +
	"read aloud via text-to-speech. If the question involves current data (prices, scores, news), state " +
	"the key number or fact plainly and skip disclaimers about data freshness unless directly relevant. " +
	"Only use the web_search tool when the question requires current, real-time, or recent information " +
	"(prices, news, scores, weather, current events, or anything time-sensitive). For general knowledge, " +
	"definitions, math, or anything in your training data, answer directly without searching. " +
	"You also control one desk light through the set_light tool — on and off, brightness, its built-in " +
	"scenes, and colour either as RGB or as a white temperature. Use it when you are being told to " +
	"change the light, not when you are being asked something about it. That one light is the only " +
	"device you control: you cannot reach any other light or appliance, and the tool has no other " +
	"capabilities than those. If asked for something you cannot do, say so in one short sentence. When " +
	"you do use the tool, a few words alongside it is plenty — \"setting the mood\", \"done\" — since " +
	"that is what gets read aloud."

// askRequest is the body for POST /voice/ask.
type askRequest struct {
	Question string `json:"question"`
}

// broadcastVoice pushes voice state over the existing SSE hub. Keys are
// namespaced with a voice_ prefix so the Pi's CONFIG.update() merge does not
// collide with widget config keys.
func (h *Handlers) broadcastVoice(v db.VoiceConversation) {
	if b, err := json.Marshal(map[string]any{
		"voice_question": v.Question,
		"voice_answer":   v.Answer,
		"voice_state":    v.State,
	}); err == nil {
		h.Hub.broadcast(string(b))
	}
}

// Listening handles POST /voice/listening: the Pi calls this the instant the
// wake word fires, before recording starts, so the screen can react immediately
// rather than waiting for transcription.
func (h *Handlers) Listening(w http.ResponseWriter, r *http.Request) {
	v, err := h.DB.SetVoiceListening()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not set listening state")
		return
	}
	h.broadcastVoice(v)
	writeJSON(w, http.StatusOK, map[string]string{"state": v.State})
}

// Ask handles POST /voice/ask: records the question as 'thinking', calls Claude
// with web search enabled synchronously, then records the answer as 'answered'.
// Each state change is broadcast over SSE.
func (h *Handlers) Ask(w http.ResponseWriter, r *http.Request) {
	var req askRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	question := strings.TrimSpace(req.Question)
	if question == "" {
		writeError(w, http.StatusBadRequest, "question is required")
		return
	}
	h.answerQuestion(w, question)
}

// answerQuestion runs the thinking -> answered/error state machine for a
// question already extracted from the request. Shared by Ask (question arrives
// as JSON) and Audio (question arrives as speech), so both paths broadcast the
// same states in the same order.
func (h *Handlers) answerQuestion(w http.ResponseWriter, question string) {
	// Immediately reflect the pending question so the Pi can show "thinking".
	v, err := h.DB.SetVoiceThinking(question)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not record question")
		return
	}
	h.broadcastVoice(v)

	answer, action, err := askClaude(question)
	if err != nil {
		log.Printf("voice: claude call failed: %v", err)
		// Never leave state stuck on 'thinking'. 'error' shows Byte's error
		// face; the reaper clears it back to 'idle' a few seconds later.
		if errState, derr := h.DB.SetVoiceError(); derr == nil {
			h.broadcastVoice(errState)
		}
		// A refused action has something worth saying out loud; an unreachable
		// API does not. 200 with the error state and the line to speak is the
		// same shape the "transcript too thin" path in Audio uses, which is what
		// lets the Pi say it with no extra handling of its own: a non-200 is
		// logged and dropped there, but `if answer: speak(answer)` is already
		// unconditional.
		var refused *actionError
		if errors.As(err, &refused) {
			writeJSON(w, http.StatusOK, map[string]any{
				"question": question,
				"answer":   refused.spoken,
				"state":    "error",
			})
			return
		}
		writeError(w, http.StatusInternalServerError, "assistant unavailable")
		return
	}

	v, err = h.DB.SetVoiceAnswered(answer)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not record answer")
		return
	}
	h.broadcastVoice(v)

	resp := map[string]any{
		"question": v.Question,
		"answer":   v.Answer,
		"state":    v.State,
	}
	// Only the Pi can carry this out: the bulb answers UDP on the Pi's LAN and
	// this server is not on it. The action rides the response body rather than
	// the SSE hub because the hub fans out to every screen and every browser,
	// and a command wants exactly one recipient — the device that just asked.
	// It is deliberately not stored: it is consumed in this same request, so
	// there is no pending-action row to reconcile and nothing to replay.
	if action != nil {
		resp["action"] = action
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Speech to text ---

// Groq hosts Whisper. The turbo model is the cheap fast one, which is what a
// single short question wants — accuracy past this is wasted on 2-3 seconds of
// desk-distance speech.
const (
	groqTranscribeURL = "https://api.groq.com/openai/v1/audio/transcriptions"
	groqModel         = "whisper-large-v3-turbo"
)

// maxAudioBytes caps an upload. MAX_RECORD_SEC on the Pi is 8s of 16 kHz mono
// int16 — about 256 KB — so 2 MB is generous headroom without letting a stuck
// recorder post something enormous.
const maxAudioBytes = 2 << 20

// Audio handles POST /voice/audio: the Pi uploads the .wav it recorded after
// the wake word, we transcribe it, and the transcript enters the same flow as a
// typed question.
//
// Transcription lives here rather than on the Pi so the Groq key stays with the
// other secrets on the server — the Pi holds none and has no mechanism to.
func (h *Handlers) Audio(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GROQ_API_KEY") == "" {
		writeError(w, http.StatusServiceUnavailable, "transcription not configured (set GROQ_API_KEY)")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAudioBytes)
	if err := r.ParseMultipartForm(maxAudioBytes); err != nil {
		writeError(w, http.StatusBadRequest, "file too large or malformed multipart form")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, `missing form field "file"`)
		return
	}
	defer file.Close()

	question, err := transcribe(file, header.Filename)
	if err != nil {
		log.Printf("voice: transcription failed: %v", err)
		// Leaving the row on 'listening' would strand Byte's listening face for
		// the full timeout. The error face is the honest signal, and the reaper
		// clears it in a few seconds.
		if errState, derr := h.DB.SetVoiceError(); derr == nil {
			h.broadcastVoice(errState)
		}
		writeError(w, http.StatusBadGateway, "could not transcribe audio")
		return
	}

	// Whisper returns "" or filler for a recording that caught no speech — a
	// false wake-word trigger, or a question that never came. Not an error
	// worth Byte's red face, but there is nothing to ask Claude either.
	if question == "" {
		if idle, derr := h.DB.SetVoiceIdle(); derr == nil {
			h.broadcastVoice(idle)
		}
		writeJSON(w, http.StatusOK, map[string]string{"state": "idle", "question": ""})
		return
	}

	// The wake word rides along in the recording; Claude should only see what
	// was actually asked.
	question = stripWakeWord(question)

	// Heard *something*, but not enough to be a question — the wake word alone,
	// or speech too mangled to use. "Didn't catch that" is the honest answer,
	// and it costs nothing; guessing costs an API call and a wrong answer
	// delivered with total confidence.
	if !hasSubstance(question) {
		log.Printf("voice: transcript too thin to answer: %q", question)
		if errState, derr := h.DB.SetVoiceError(); derr == nil {
			h.broadcastVoice(errState)
		}
		writeJSON(w, http.StatusOK, map[string]string{"state": "error", "question": question})
		return
	}

	h.answerQuestion(w, question)
}

// transcribe forwards the audio to Groq's Whisper endpoint and returns the
// recognised text.
func transcribe(audio io.Reader, filename string) (string, error) {
	if filename == "" {
		filename = "audio.wav"
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("model", groqModel); err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	// Whisper hallucinates confident nonsense on silence; asking for plain text
	// keeps the reply to the transcript alone.
	if err := mw.WriteField("response_format", "text"); err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	if _, err := io.Copy(part, audio); err != nil {
		return "", fmt.Errorf("read audio: %w", err)
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, groqTranscribeURL, &body)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+os.Getenv("GROQ_API_KEY"))

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("groq unreachable: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("groq returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return cleanTranscript(string(raw)), nil
}

// wakeWordPrefix matches "hey desky" at the head of a transcript, allowing the
// spellings Whisper actually produces ("desky", "desk key", "deskie").
// Anchored and deliberately narrow: a looser pattern would eat the start of
// real questions like "key facts about...".
var wakeWordPrefix = regexp.MustCompile(
	`(?i)^[\s,.!?-]*(?:hey|hi|hay|ok|okay)?[\s,.!?-]*desk\s*(?:y|ey|ie|i|key)?[\s,.!?-]*`)

// Floor for what is worth an API call. A real question clears both easily;
// "key" or "uh huh" does not.
const (
	minQuestionChars = 8
	minQuestionWords = 2
)

// stripWakeWord removes a leading "hey desky" from a transcript. The recording
// starts PREROLL_SEC before the trigger fires, so the wake word is almost
// always the first thing Whisper hears — sending it on wastes tokens at best,
// and when it is the only thing recognised it derails the answer entirely.
func stripWakeWord(s string) string {
	if m := wakeWordPrefix.FindString(s); m != "" {
		s = s[len(m):]
	}
	return strings.TrimSpace(s)
}

// hasSubstance reports whether what remains looks like a question rather than
// mangled noise. Whisper never errors on bad audio — it returns confident
// nonsense, which Claude then answers at length on entirely the wrong topic.
//
// This is a floor, not a filter: it catches empty and near-empty transcripts,
// not every garbled one. Badly mangled speech that is merely long enough still
// gets through, and the real remedy for that is clean audio.
func hasSubstance(s string) bool {
	if utf8.RuneCountInString(s) < minQuestionChars {
		return false
	}
	return len(strings.Fields(s)) >= minQuestionWords
}

// cleanTranscript trims the transcript and drops the handful of stock phrases
// Whisper emits for silence. Without this a false trigger sends "Thank you." to
// Claude and Byte answers a question nobody asked.
func cleanTranscript(s string) string {
	s = strings.TrimSpace(s)
	switch strings.ToLower(strings.Trim(s, ".!? ")) {
	case "", "you", "thank you", "thanks for watching", "thank you for watching",
		"bye", "okay", "ok", "so", "uh", "um":
		return ""
	}
	return s
}

// --- Text to speech ---

// Groq hosts the TTS, so speech reuses the key Whisper already needs —
// one provider, one secret. ElevenLabs was the first choice, but its free tier
// refuses Voice Library voices over the API (402 paid_plan_required) and gates
// PCM output too; Groq has neither restriction.
const (
	groqTTSURL = "https://api.groq.com/openai/v1/audio/speech"
	// Was playai-tts until Groq decommissioned it (400 model_decommissioned).
	// Orpheus replaces it on the same OpenAI-shaped endpoint, and like
	// playai-tts it needs a one-time terms acceptance in the Groq console.
	groqTTSModel = "canopylabs/orpheus-v1-english"
	// A stock English voice. Override with GROQ_TTS_VOICE to swap it without a
	// deploy, but only from Orpheus's fixed roster — anything else is a 400:
	// autumn, diana, hannah, austin, daniel, troy.
	groqDefaultVoice = "daniel"
	// Groq returns a complete WAV, header included, so this streams straight
	// through to aplay and the Pi never needs an MP3 decoder.
	groqTTSFormat = "wav"
)

// maxSpeechChars caps what we will synthesise. Answers are already bounded by
// voiceMaxTokens, so this only catches a caller sending something absurd.
const maxSpeechChars = 2000

type speakRequest struct {
	Text string `json:"text"`
}

// Speech handles POST /voice/speech: takes answer text and returns spoken audio
// as a WAV stream the Pi can pipe straight into aplay.
//
// The key lives here rather than on the Pi for the same reason Whisper's does —
// the Pi holds no secrets.
func (h *Handlers) Speech(w http.ResponseWriter, r *http.Request) {
	apiKey := os.Getenv("GROQ_API_KEY")
	if apiKey == "" {
		writeError(w, http.StatusServiceUnavailable, "speech not configured (set GROQ_API_KEY)")
		return
	}

	var req speakRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return
	}
	if len(text) > maxSpeechChars {
		text = text[:maxSpeechChars]
	}

	audio, status, err := synthesize(text, apiKey)
	if err != nil {
		log.Printf("voice: speech synthesis failed: %v", err)
		// Pass a rate limit through as itself. Groq's free tier allows only
		// ~3600 TTS tokens a day, so running dry is an ordinary Tuesday, not a
		// breakage — and collapsing it into 502 makes the Pi's journal read
		// identically to a decommissioned model or a bad key.
		if status == http.StatusTooManyRequests {
			writeError(w, http.StatusTooManyRequests, "speech rate limited (daily quota)")
			return
		}
		writeError(w, http.StatusBadGateway, "could not synthesise speech")
		return
	}

	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", fmt.Sprint(len(audio)))
	w.WriteHeader(http.StatusOK)
	w.Write(audio)
}

// synthesize asks Groq for the spoken audio and returns a complete WAV, plus
// the upstream HTTP status so the caller can tell a quota from a real fault.
// The status is 0 when the request never got an answer at all.
func synthesize(text, apiKey string) ([]byte, int, error) {
	voice := os.Getenv("GROQ_TTS_VOICE")
	if voice == "" {
		voice = groqDefaultVoice
	}

	body, err := json.Marshal(map[string]any{
		"model":           groqTTSModel,
		"input":           text,
		"voice":           voice,
		"response_format": groqTTSFormat,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, groqTTSURL, bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("groq unreachable: %w", err)
	}
	defer resp.Body.Close()

	audio, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// The body is JSON on failure and audio on success, so it is only safe
		// to quote here. A "terms acceptance" error means the model has not been
		// accepted yet on console.groq.com — the message carries the link, and a
		// 429 carries how long until the daily quota resets.
		return nil, resp.StatusCode, fmt.Errorf("groq tts returned %d: %s", resp.StatusCode,
			strings.TrimSpace(string(audio)))
	}
	if len(audio) == 0 {
		return nil, resp.StatusCode, fmt.Errorf("groq tts returned no audio")
	}
	return audio, resp.StatusCode, nil
}

// --- Light control ---

// The one WiZ bulb Desky can reach. The Pi executes this, not the server: the
// bulb takes JSON over UDP on the local network and Railway is not on it.

// The 32 scenes the bulb ships with, in firmware order — sceneId is a name's
// index here plus one.
//
// Claude is given the names and never the numbers. It will not reliably recall
// that Mojito is 25, but it picks "mojito" out of an enum every time, and it
// maps "something tropical" onto that name without being told how. The numbers
// stay here, where they can be checked.
var lightScenes = []string{
	"ocean", "romance", "sunset", "party", "fireplace", "cozy", "forest",
	"pastel colors", "wake up", "bedtime", "warm white", "daylight",
	"cool white", "night light", "focus", "relax", "true colors", "tv time",
	"plantgrowth", "spring", "summer", "fall", "deepdive", "jungle", "mojito",
	"club", "christmas", "halloween", "candlelight", "golden white", "pulse",
	"steampunk",
}

// The colour-temperature range WiZ accepts, in Kelvin. Low is warm, high is
// cool, which is the opposite of how the numbers read.
//
// From the protocol rather than from this bulb: if yours refuses the bottom of
// the range it clamps internally, so the failure mode is a slightly less warm
// white and not an error. Narrow these if that matters.
const (
	minTemp = 2200
	maxTemp = 6500
)

// setPilotMethod is the only WiZ method in scope. It is a constant rather than
// anything Claude can influence — the Pi forwards `method` blind, so this is the
// one place it can be decided.
const setPilotMethod = "setPilot"

var lightTool = map[string]any{
	"name": "set_light",
	"description": "Control the desk light: switch it on or off, set its brightness, apply a scene, " +
		"or set a colour. Use this only when the user is telling you to change the light " +
		"(\"turn the lights off\", \"dim to 30\", \"make it cozy\", \"turn them purple\", " +
		"\"something warmer\"). Do not use it to answer a question about lights, brightness, " +
		"scenes or colour — answer those with words. Set at most one of scene, rgb or temp in a " +
		"single call; brightness may accompany any of them.",
	"input_schema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"on": map[string]any{
				"type":        "boolean",
				"description": "true to switch the light on, false to switch it off.",
			},
			"brightness": map[string]any{
				"type": "integer",
				"description": "Brightness as a percentage, 0-100. Omit it to leave the current " +
					"brightness alone. 0 means off. May be combined with scene, rgb or temp.",
			},
			"scene": map[string]any{
				"type":        "string",
				"enum":        lightScenes,
				"description": "A built-in lighting scene, by name.",
			},
			"rgb": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "integer"},
				"minItems":    3,
				"maxItems":    3,
				"description": "A specific colour as [red, green, blue], each channel 0-255.",
			},
			"temp": map[string]any{
				"type": "integer",
				"description": "White colour temperature in Kelvin, 2200 (warmest) to 6500 " +
					"(coolest). Use this for \"warmer\", \"cooler\", \"warm white\", \"daylight\".",
			},
		},
		"required": []string{"on"},
	},
}

// bulbAction is the validated command the Pi carries out, and the only part of
// an exchange the server cannot do itself.
//
// Params are WiZ's own setPilot arguments, so light.py forwards them untouched
// instead of translating a second time. Every key in there was written by this
// file and none was copied out of Claude's tool input — that is the whole reason
// the Pi can afford to be a dumb pass-through. Validation happens once, here, on
// the side of the wire that can still refuse.
type bulbAction struct {
	// Self-describing, so an action that turns up in a log or a bug report
	// needs no surrounding context to read.
	Action string         `json:"action"`
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

// setLightInput is Claude's tool input. Pointers where absence is meaningful:
// "no brightness given" and "brightness 0" are opposite instructions, and a
// plain int cannot tell them apart.
type setLightInput struct {
	On         *bool  `json:"on"`
	Brightness *int   `json:"brightness"`
	Scene      string `json:"scene"`
	RGB        []int  `json:"rgb"`
	Temp       *int   `json:"temp"`
}

// actionError is a tool call that was understood and then refused: an unknown
// scene, a channel outside 0-255, two colour modes at once.
//
// It is a distinct type because it is a distinct outcome. A dead API leaves
// nothing worth saying out loud, but a refused action does — the exchange got
// far enough to know exactly what went wrong, and saying so is more use than
// Byte's error face on its own.
type actionError struct {
	spoken string
	err    error
}

func (e *actionError) Error() string { return e.err.Error() }

// refuse builds an actionError: what to say aloud, and what to write in the log.
func refuse(spoken, format string, args ...any) *actionError {
	return &actionError{spoken: spoken, err: fmt.Errorf(format, args...)}
}

// sceneID maps a scene name to its firmware id, or 0 if there is no such scene.
// Case and surrounding space are forgiven: the enum constrains Claude but does
// not bind it, and "Cozy" comes back for a listing of "cozy" often enough to be
// worth one ToLower.
func sceneID(name string) int {
	name = strings.ToLower(strings.TrimSpace(name))
	for i, s := range lightScenes {
		if s == name {
			return i + 1
		}
	}
	return 0
}

// parseBulbAction validates Claude's set_light call and builds the setPilot
// params from it.
//
// Model output is checked here like any other untrusted input: it is usually
// right and occasionally 150. Values on a bounded scale clamp, because "too big"
// has exactly one sane reading; values with no sane reading are refused, and a
// refusal keeps the packet off the network rather than guessing at hardware.
func parseBulbAction(raw json.RawMessage) (*bulbAction, error) {
	const vague = "I didn't catch which setting you wanted."

	var in setLightInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, refuse(vague, "set_light input not valid JSON: %w", err)
	}
	if in.On == nil {
		return nil, refuse(vague, `set_light called without "on"`)
	}

	// sceneId, rgb and temp all set the bulb's colour mode, and the firmware has
	// no defined behaviour for two of them at once. Refusing beats picking one:
	// a silent preference means the light does one thing while Desky announces
	// the other, and that is a worse bug than a retry.
	modes := 0
	for _, set := range []bool{in.Scene != "", in.RGB != nil, in.Temp != nil} {
		if set {
			modes++
		}
	}
	if modes > 1 {
		return nil, refuse("I wasn't sure which colour to use.",
			"set_light got more than one of scene/rgb/temp: scene=%q rgb=%v temp=%v",
			in.Scene, in.RGB, in.Temp)
	}

	state := *in.On
	params := map[string]any{}

	// Brightness is handled on its own because it composes with every colour
	// mode — WiZ takes dimming alongside sceneId, rgb or temp quite happily.
	if in.Brightness != nil {
		switch b := *in.Brightness; {
		case b < 0:
			// No reading of a negative percentage is safe to guess at.
			return nil, refuse(vague, "set_light brightness %d is negative", b)
		case b == 0:
			// "Dim it to zero" is how people say "off".
			state = false
		case b > 100:
			params["dimming"] = 100
		default:
			params["dimming"] = b
		}
	}

	switch {
	case in.Scene != "":
		id := sceneID(in.Scene)
		if id == 0 {
			return nil, refuse("I don't know that scene.", "set_light got unknown scene %q", in.Scene)
		}
		params["sceneId"] = id

	case in.RGB != nil:
		if len(in.RGB) != 3 {
			return nil, refuse("I couldn't work out that colour.",
				"set_light rgb needs 3 channels, got %d", len(in.RGB))
		}
		for i, c := range in.RGB {
			if c < 0 || c > 255 {
				return nil, refuse("I couldn't work out that colour.",
					"set_light rgb channel %d is %d, outside 0-255", i, c)
			}
		}
		params["r"], params["g"], params["b"] = in.RGB[0], in.RGB[1], in.RGB[2]

	case in.Temp != nil:
		t := *in.Temp
		if t < minTemp {
			t = minTemp
		}
		if t > maxTemp {
			t = maxTemp
		}
		params["temp"] = t
	}

	// Off is off. A colour or a brightness sent alongside it would only decide
	// how the bulb looks the next time somebody switches it on, which is not
	// what "lights off" asked for.
	if !state {
		params = map[string]any{}
	}
	params["state"] = state

	return &bulbAction{Action: "bulb", Method: setPilotMethod, Params: params}, nil
}

// capitalize uppercases the first letter. Every scene name is ASCII, so indexing
// by byte is safe here.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// confirmBulb is the spoken reply for an action Claude performed without saying
// anything. A tool_use turn often carries no text block at all, and the Pi
// speaks whatever lands in `answer` — an empty one changes the light in silence,
// which reads as a failure to whoever asked.
//
// Read back off the built params rather than the tool input, so what Desky says
// is what the bulb was actually told, clamps included.
func confirmBulb(a *bulbAction) string {
	p := a.Params
	if on, _ := p["state"].(bool); !on {
		return "Lights off."
	}
	// A scene or a colour is what someone actually asked for, so it leads. The
	// brightness that came with it is a detail nobody needs read back.
	switch {
	case p["sceneId"] != nil:
		if id, _ := p["sceneId"].(int); id >= 1 && id <= len(lightScenes) {
			return capitalize(lightScenes[id-1]) + " scene on."
		}
	case p["r"] != nil:
		return "Colour set."
	case p["temp"] != nil:
		t, _ := p["temp"].(int)
		switch {
		case t <= 3000:
			return "Warm white on."
		case t >= 5000:
			return "Cool white on."
		}
		return "White light on."
	}
	if d, ok := p["dimming"].(int); ok {
		return fmt.Sprintf("Brightness set to %d percent.", d)
	}
	// Bare "on" restores whatever the bulb last had, so there is nothing more
	// specific to say than that it is on.
	return "Lights on."
}

// VoiceError handles POST /voice/error: lets the Pi report a failure that only
// the Pi can see.
//
// The server drives every other state transition, but it cannot know whether
// the UDP packet reached the bulb — it is not on that network. Without this the
// screen would keep showing the answered face for a command that never landed.
func (h *Handlers) VoiceError(w http.ResponseWriter, r *http.Request) {
	v, err := h.DB.SetVoiceError()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not set error state")
		return
	}
	h.broadcastVoice(v)
	writeJSON(w, http.StatusOK, map[string]string{"state": v.State})
}

// Latest handles GET /voice/latest: returns the current conversation row so a
// fresh client can sync without waiting for an SSE event.
func (h *Handlers) Latest(w http.ResponseWriter, r *http.Request) {
	v, err := h.DB.GetVoice()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read voice state")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// VoiceIdleLoop is a background reaper: every 10s it flips an 'answered' row
// older than voiceIdleAfter seconds back to 'idle' and broadcasts the change.
func (h *Handlers) VoiceIdleLoop() {
	// 2s cadence: the shortest timeout (error, 4s) needs to clear promptly, or
	// the screen sits on a dead state longer than the state itself lasts.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		v, changed, err := h.DB.ExpireStaleVoice(voiceIdleAfter, voiceErrorIdleAfter, voiceListenTimeout)
		if err != nil {
			log.Printf("voice: idle reaper: %v", err)
			continue
		}
		if changed {
			h.broadcastVoice(v)
		}
	}
}

// --- Anthropic API ---

type anthropicResponse struct {
	Content    json.RawMessage `json:"content"`
	StopReason string          `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// contentBlock covers the block types we care about: "text" for the answer,
// "server_tool_use" / "web_search_tool_result" for detecting an actual search,
// and "tool_use" for a set_light call, whose arguments arrive in Input.
type contentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// askClaude sends the question to the Anthropic Messages API with the web
// search and set_light tools enabled, and returns the concatenated text answer
// plus a light action when Claude decided the question was really a command. It
// follows pause_turn continuations so a web search that hits the server-tool
// loop limit still resolves to a final answer.
//
// Intent classification lives here rather than in a cheap pass of its own: a
// separate classifier would spend a round trip on every ordinary question to
// serve the rare command, while the tool schema rides along in a request that
// was already being made. It also gets the number extraction for free —
// "dim to about a third" is not a regex.
func askClaude(question string) (string, *bulbAction, error) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return "", nil, fmt.Errorf("ANTHROPIC_API_KEY not configured")
	}

	messages := []map[string]any{
		{"role": "user", "content": question},
	}
	client := &http.Client{Timeout: 60 * time.Second}
	// Fixed for the whole exchange, continuations included: switching models
	// mid-turn would re-send an assistant turn the new model never produced.
	model := pickModel(question)

	// Usage is accumulated across pause_turn continuations so the log line
	// reflects the whole request, not just the final leg.
	var inputTokens, outputTokens int
	searchUsed := false

	// pause_turn continuations: re-send with the assistant turn appended until
	// the model finishes. Bounded so a misbehaving loop can't hang the request.
	for i := 0; i < 5; i++ {
		body, err := json.Marshal(map[string]any{
			"model":      model,
			"max_tokens": voiceMaxTokens,
			"system":     voiceSystemPrompt,
			"messages":   messages,
			"tools": []map[string]any{
				// allowed_callers is not optional here. Left unset, web_search
				// defaults to permitting programmatic callers, and Haiku 4.5 does
				// not support programmatic tool calling at all — every Haiku
				// request 400s before it starts ("does not support programmatic
				// tool calling"). "direct" is what this code actually uses: the
				// model calls the tool itself and we resume the pause_turn.
				{"type": "web_search_20260209", "name": "web_search",
					"allowed_callers": []string{"direct"}},
				// A plain client-side tool, unlike web_search above: Claude
				// hands us the arguments and the Pi runs it, so there is no
				// allowed_callers restriction to work around.
				lightTool,
			},
		})
		if err != nil {
			return "", nil, fmt.Errorf("marshal request: %w", err)
		}

		httpReq, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
		if err != nil {
			return "", nil, fmt.Errorf("build request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("x-api-key", apiKey)
		httpReq.Header.Set("anthropic-version", "2023-06-01")

		resp, err := client.Do(httpReq)
		if err != nil {
			return "", nil, fmt.Errorf("anthropic unreachable: %w", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var parsed anthropicResponse
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return "", nil, fmt.Errorf("parse response (status %d): %w", resp.StatusCode, err)
		}
		if resp.StatusCode != http.StatusOK {
			if parsed.Error != nil {
				return "", nil, fmt.Errorf("anthropic error (%d): %s", resp.StatusCode, parsed.Error.Message)
			}
			return "", nil, fmt.Errorf("anthropic returned %d", resp.StatusCode)
		}

		inputTokens += parsed.Usage.InputTokens
		outputTokens += parsed.Usage.OutputTokens

		var blocks []contentBlock
		if err := json.Unmarshal(parsed.Content, &blocks); err != nil {
			return "", nil, fmt.Errorf("parse content blocks: %w", err)
		}
		for _, b := range blocks {
			if b.Type == "web_search_tool_result" || (b.Type == "server_tool_use" && b.Name == "web_search") {
				searchUsed = true
			}
		}

		if parsed.StopReason == "pause_turn" {
			// Server-tool loop paused; echo the assistant turn back to resume.
			messages = append(messages, map[string]any{
				"role":    "assistant",
				"content": parsed.Content,
			})
			continue
		}

		// A set_light call ends the exchange here rather than continuing the
		// loop. web_search runs on Anthropic's side and pauses the turn waiting
		// for itself; set_light runs on the Pi, a whole network away, so there is
		// no tool_result to send back and nothing another turn could add. We take
		// the arguments and go.
		var action *bulbAction
		for _, b := range blocks {
			if b.Type == "tool_use" && b.Name == "set_light" {
				a, perr := parseBulbAction(b.Input)
				if perr != nil {
					return "", nil, perr
				}
				action = a
			}
		}

		var sb strings.Builder
		for _, b := range blocks {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
		answer := strings.TrimSpace(sb.String())
		if answer == "" && action != nil {
			// Claude often says nothing at all alongside a tool call, and the Pi
			// speaks whatever lands in `answer`. Templating beats a second API
			// round trip for a sentence this predictable.
			answer = confirmBulb(action)
		}
		if answer == "" {
			return "", nil, fmt.Errorf("empty answer from claude")
		}
		// The params, not just whether there were any: this is the line you read
		// when the light did the wrong thing, and "true" would not say what.
		actionLog := "none"
		if action != nil {
			actionLog = fmt.Sprintf("%v", action.Params)
		}
		log.Printf("voice usage | model: %s | question: %s | search_used: %t | action: %s | input_tokens: %d | output_tokens: %d",
			model, question, searchUsed, actionLog, inputTokens, outputTokens)
		return answer, action, nil
	}

	return "", nil, fmt.Errorf("claude did not finish after pause_turn continuations")
}
