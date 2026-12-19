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
	"strconv"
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
	"read aloud via text-to-speech. " +
	"If the question involves current data (prices, scores, news), state " +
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
	"that is what gets read aloud. A request only about how bright the light should be sets brightness " +
	"and nothing else. When you are told a mood, a feeling or an activity for the light to match, pick " +
	"the closest of the scenes the tool lists; scene is only ever one of those names, never a word that " +
	"is not on the list. " +
	"You can also set an alarm on the display through the set_alarm tool. Use it when you are asked to " +
	"be woken or reminded at a time — \"wake me at seven\", \"set an alarm for half six\", \"remind me " +
	"in twenty minutes\". The tool takes a 24-hour clock time and nothing relative, so work the actual " +
	"time out yourself from the current time given below: \"in twenty minutes\" at 14:05 is 14:25. An " +
	"alarm with no days listed rings once and then switches itself off, which is what a one-off request " +
	"wants; list days only when repetition was actually asked for, and read \"every weekday\" as Monday " +
	"through Friday. You cannot list, change or cancel alarms — only set them — so say so in one short " +
	"sentence if asked for any of that. " +
	"Reminders are a separate tool, set_reminder, for being told something once at a time — \"remind me " +
	"to take the washing out in forty-five minutes\". The difference from an alarm is what happens when " +
	"it goes off: an alarm rings until somebody stops it, a reminder speaks its message once and " +
	"clears. Waking someone, or anything repeating, is an alarm; everything else you are asked to be " +
	"reminded of is a reminder. Give set_reminder the number of minutes from now whenever the request " +
	"was relative, and a clock time only when one was actually named."

// tappedPrompt is for a recording somebody started on purpose, and for typing.
// Overheard speech must not see it: told to say "Sorry, I didn't catch that." to
// anything garbled, Claude says it aloud to a room that was not talking to it.
const tappedPrompt = " The question reaches you through speech recognition on a desk microphone, so it is sometimes room " +
	"noise turned into words, someone else talking, another language, or half a sentence. If it does not " +
	"read as something said to you, do not ask for context, guess at what was meant, or list what you can " +
	"do — reply with exactly \"Sorry, I didn't catch that.\" and nothing else."

// overheardPrompt is added when nobody pressed anything: the Pi's own model
// heard "Desky" in the room and sent what was said around it.
//
// Being named is not being spoken to. A wake word has no way to tell "Desky,
// lights off" from "I told Desky to turn the lights off", or from a Hindi
// sentence with the same syllables in it, and no threshold on its score will
// ever separate them. The words do, and Claude is reading the words already —
// so it decides, in the request that was being made anyway.
const overheardPrompt = " This time nobody pressed a button. A microphone that is always on heard something " +
	"like your name, and what follows is everything said around that moment, as speech recognition wrote it " +
	"down. It does not know your name, so it misspells it — Dusky, Disky, Desk key, Press key, Becky, " +
	"Jesse — or drops it altogether. This room speaks English, Hindi, and both at once; read all of it the " +
	"same way, act on a request in either, and reply in English. " +
	"First decide whether the speaker was talking to you. If all there is is your name, however it came out, " +
	"or your name and a greeting or \"listen\", you have been called and the request is still coming: call " +
	"listen and write nothing. If anything is asked for as well, never call listen; do what was asked. With your name in it, they were if they want " +
	"something of you, said before the name or after it, even something you can't do: \"Desky, lights off\", " +
	"\"stay dusky, dim the lights\", \"what time is it, Desky\". Without your name, they were only if it is " +
	"a job you have: the light, an alarm, a reminder, the time, a question of fact. Everything else is the " +
	"room: people asking each other things, like \"can you pass the water\" or \"did you lock the door\", " +
	"where \"you\" is one of them; somebody talking about you or about a desk; a video, a song, a fragment " +
	"with no request in it. " +
	"If it was the room, or only a \"yeah\" or an \"uh huh\", call not_for_me and write nothing at all. Do not " +
	"say you can't help, that you didn't catch it, or what you can do, and do not ask what was meant, " +
	"because nobody asked you. Otherwise ignore whatever else was said around the request and " +
	"answer only that. " +
	"Keep \"Sorry, I didn't catch that.\" for when you were clearly called and the request itself is garbled."

// notForMeTool is how Claude declines to answer. A tool rather than an agreed
// phrase because a phrase has to be matched in free text, and the day it comes
// back reworded Desky reads it aloud to a room that was not talking to it.
var notForMeTool = map[string]any{
	"name": "not_for_me",
	"description": "Stay silent. Call this, and write no text, when the speech was not addressed to you: " +
		"people talking to each other, a video or song playing, somebody talking about you rather than to " +
		"you, words with no request in them, or a request you could only turn down that does not have your " +
		"name in it.",
	"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
}

// listenTool is for being called with nothing asked yet. onlyCalled settles that
// for free when Whisper spells the name right. It often doesn't — "Desky" alone
// has come back as "This key", "just keep" and "デスキー" — and no list keeps up.
var listenTool = map[string]any{
	"name": "listen",
	"description": "Open the microphone for the rest. Call this, and write no text, when somebody said " +
		"your name, or something that sounds like it, and that is all they said. Never for speech that also " +
		"asks for something, like \"Press key, dim the light\". Examples: \"Hey Desky\", " +
		"\"okay dusty\", \"This key.\", \"Desky, listen\", \"Desky suno\".",
	"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
}

// What askClaude reports when overheard speech held no question: it was the
// room talking, or somebody called and has not said what for.
var (
	errNotForMe = errors.New("speech was not addressed to Desky")
	errCalled   = errors.New("called by name, nothing asked yet")
)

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

// Trigger handles POST /voice/trigger: the phone asking the desk to start
// listening, as though the wake word had fired.
//
// Deliberately not the same endpoint as /voice/listening. That one is the Pi
// reporting that it *has* started; this one is an instruction to start. Folding
// them together would make the Pi's own report bounce back off the hub and
// trigger it again, forever.
//
// The nonce is what the Pi watches. A bare "listening" state would not do: the
// row is already listening on a second tap, so nothing would change and no
// event would reach the microphone.
func (h *Handlers) Trigger(w http.ResponseWriter, r *http.Request) {
	v, err := h.DB.SetVoiceListening()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not set listening state")
		return
	}
	h.broadcastVoice(v)

	nonce := time.Now().UnixNano()
	if b, err := json.Marshal(map[string]any{"voice_trigger": nonce}); err == nil {
		h.Hub.broadcast(string(b))
	}
	log.Printf("voice: remote trigger %d", nonce)
	writeJSON(w, http.StatusOK, map[string]any{"state": v.State, "trigger": nonce})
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
	h.answerQuestion(w, question, "", "", false)
}

// answerQuestion runs the thinking -> answered/error state machine for a
// question already extracted from the request. Shared by Ask (question arrives
// as JSON) and Audio (question arrives as speech), so both paths broadcast the
// same states in the same order.
//
// heard is the whole transcript when the microphone woke by itself, and empty
// when somebody tapped or typed. Only the first has to earn an answer — see
// overheardPrompt.
//
// piIsCaller says whether the device on the other end of this request is the Pi.
// It decides how a light command gets delivered, and nothing else — see the
// action block at the end.
func (h *Handlers) answerQuestion(w http.ResponseWriter, question, heard, taught string, piIsCaller bool) {
	// Immediately reflect the pending question so the Pi can show "thinking".
	// Overheard speech is held back until Claude says it was meant for us: the
	// thinking screen prints the question in large type, and this one may be a
	// line of somebody else's conversation.
	pending := question
	if heard != "" {
		pending = ""
	}
	v, err := h.DB.SetVoiceThinking(pending)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not record question")
		return
	}
	h.broadcastVoice(v)

	answer, action, item, err := askClaude(question, heard, taught)
	if errors.Is(err, errNotForMe) {
		h.goIdle(w)
		return
	}
	if errors.Is(err, errCalled) {
		h.goListen(w)
		return
	}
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

	// An alarm or reminder is stored here rather than inside askClaude, which has
	// no database handle: that function parses and validates, this one writes.
	// The spoken confirmation is read back off the stored row, so what Desky says
	// is what was actually saved.
	if item != nil {
		stored, ierr := h.storeItem(item)
		if ierr != nil {
			log.Printf("voice: could not store %s: %v", item.Kind, ierr)
			if errState, derr := h.DB.SetVoiceError(); derr == nil {
				h.broadcastVoice(errState)
			}
			// Same shape as a refused action: 200 with the error state and a line
			// worth saying, because "your alarm is not set" is exactly the kind of
			// failure that must not be silent.
			spoken := "I couldn't save that alarm."
			if item.Kind == kindReminder {
				spoken = "I couldn't save that reminder."
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"question": question,
				"answer":   spoken,
				"state":    "error",
			})
			return
		}
		if answer == "" {
			answer = confirmItem(stored)
		}
	}

	v, err = h.DB.SetVoiceAnswered(question, answer)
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
	// this server is not on it.
	//
	// When the Pi asked, the action rides the response body — one recipient,
	// the device that just asked, and it acts on the reply it is already
	// reading. When the *phone* asked, that body goes to a device with no route
	// to the bulb, so the command has to leave by the same door /api/light uses:
	// the SSE hub, where the Pi is listening. Without this a spoken-style
	// question typed into the app answered "cool, light on" and nothing moved.
	//
	// It stays in the body either way: the app reads it only to badge the
	// exchange as having touched the light, and dropping it would lose that.
	// Never stored — it is consumed in this same request, so there is no
	// pending-action row to reconcile and nothing to replay.
	if action != nil {
		resp["action"] = action
		if !piIsCaller {
			h.broadcastBulb(action)
		}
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
		h.goIdle(w)
		return
	}

	// "name" is the Pi saying its model heard "Desky" in whatever the room was
	// saying. Anything else — a phone tap, the second recording after "Desky,
	// listen", a Pi still on older code — was started on purpose, and is
	// answered the way it always was.
	heard := ""
	if r.FormValue("trigger") == "name" {
		heard = question
	}
	question, named := stripWakeWord(question, heard != "")

	switch triage(question, named, heard != "") {
	case verdictListen:
		h.goListen(w)
		return

	case verdictUnclear:
		// Heard *something*, but not enough to be a question. "Didn't catch
		// that" is the honest answer, and it costs nothing; guessing costs an
		// API call and a wrong answer delivered with total confidence.
		log.Printf("voice: transcript too thin to answer: %q", question)
		if errState, derr := h.DB.SetVoiceError(); derr == nil {
			h.broadcastVoice(errState)
		}
		writeJSON(w, http.StatusOK, map[string]string{"state": "error", "question": question})
		return
	}

	h.answerQuestion(w, question, heard, r.FormValue("taught"), true)
}

// goIdle ends an exchange that never was one: the screen goes back to its
// widget and the Pi is handed nothing to say.
func (h *Handlers) goIdle(w http.ResponseWriter) {
	if idle, derr := h.DB.SetVoiceIdle(); derr == nil {
		h.broadcastVoice(idle)
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": "idle", "question": ""})
}

// goListen answers "Desky, listen": called, with nothing asked yet. The face
// stays on listening and the Pi opens the microphone again. That recording does
// not carry trigger=name, so a quiet room cannot send it round in circles.
func (h *Handlers) goListen(w http.ResponseWriter) {
	if v, derr := h.DB.SetVoiceListening(); derr == nil {
		h.broadcastVoice(v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": "listening", "question": "", "listen": true})
}

// verdict is what to do with a transcript before any money is spent on it.
type verdict int

const (
	verdictAsk     verdict = iota // worth Claude's time
	verdictListen                 // called by name, nothing asked yet
	verdictUnclear                // meant for Desky, too mangled to use
)

// triage sorts a transcript by what can be settled without asking Claude.
//
// overheard is true when the Pi woke by itself. Then even a scrap goes to
// Claude: the model on the Pi is sure it heard the name, so "just keep" is more
// likely a misspelt "Desky" than noise, and Claude can still say not_for_me.
func triage(question string, named, overheard bool) verdict {
	switch {
	case overheard && named && onlyCalled(question):
		return verdictListen
	case overheard, hasSubstance(question):
		return verdictAsk
	}
	return verdictUnclear
}

// onlyCalled reports whether somebody got Desky's attention and has not said
// what for: "Desky?", "Desky, listen", "hey Desky, are you there".
func onlyCalled(s string) bool {
	switch strings.ToLower(strings.Trim(s, ".,!? ")) {
	case "", "stay", "day", // "Stay dusky" is how Whisper writes "Hey Desky" here
		"listen", "listen up", "listen to me", "hey", "hi", "hello", "wake up", "are you there",
		"you there", "are you listening", "can you hear me", "i have a question", "i need your help",
		"i need help", "help me", "help":
		return true
	}
	return false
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
	`(?i)^[\s,.!?-]*(?:hey|hi|hay|ok|okay)?[\s,.!?-]*desk(?:y|ey|ie|i|\s*key)?\b[\s,.!?-]*`)

// nameAnywhere finds the name wherever it falls — "turn the lights off, Desky".
// The ending is not optional here: a bare "desk" mid-sentence is furniture. The
// Hindi half leaves out "देश की", which is how Whisper often writes it and also
// how everybody says "the country's"; Claude can tell those apart, this cannot.
// It has no \b because Go only knows ASCII word edges. "Dusty" is how
// "Hey Desky" comes back from this desk, but alone it is a word about shelves.
var nameAnywhere = regexp.MustCompile(
	`(?i)[\s,.!?-]*(?:\b(?:(?:hey|hi|hay|ok|okay)[\s,.!?-]+)?(?:d[aeiu]|t[eu])sk(?:y|ey|ie|i|\s*key)\b|\b(?:hey|hi|ok|okay)[\s,.!?-]+dusty\b|ड[ेैि]?स्?की)[\s,.!?-]*`)

// Floor for what is worth an API call. A real question clears both easily;
// "key" or "uh huh" does not.
const (
	minQuestionChars = 8
	minQuestionWords = 2
)

// stripWakeWord takes the name off a transcript and reports whether it was
// there. What is left is what was asked, which is what belongs on the screen.
//
// anywhere is for recordings the name itself started. Only there can it close
// the sentence instead of opening it, and then the question is whatever came
// before. A tapped question is left alone past its first word: "what does dusky
// mean" is asking about the word, not calling anybody.
func stripWakeWord(s string, anywhere bool) (string, bool) {
	if m := wakeWordPrefix.FindString(s); m != "" {
		return strings.TrimSpace(s[len(m):]), true
	}
	if anywhere {
		if at := nameAnywhere.FindAllStringIndex(s, -1); at != nil {
			last := at[len(at)-1]
			if after := strings.TrimSpace(s[last[1]:]); after != "" {
				return after, true
			}
			return strings.TrimSpace(s[:last[0]]), true
		}
	}
	return strings.TrimSpace(s), false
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
		"single call; brightness may accompany any of them. " +
		"Choosing between brightness and scene: when the request is only about how bright or dim the " +
		"light should be (\"dim the lights\", \"make it darker\", \"turn it down\", \"brighter\"), set " +
		"brightness alone and leave scene, rgb and temp out entirely. Reach for scene when the request " +
		"names one of the listed scenes, plainly means one, or tells you a mood, feeling or activity " +
		"for the light to match (\"I'm feeling romantic\", \"set a chill mood\", \"I'm stressed\", " +
		"\"party time\").",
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
					"brightness alone. 0 means off. May be combined with scene, rgb or temp. " +
					"Nothing can read the light's current level, so a relative request becomes a " +
					"fixed target: \"as dim as possible\" 10, \"dim\"/\"darker\"/\"turn it down\" " +
					"30, \"a bit dimmer\" 50, \"a bit brighter\" 70, \"brighter\"/\"turn it up\" " +
					"90, \"as bright as possible\"/\"full brightness\" 100.",
			},
			"scene": map[string]any{
				"type": "string",
				"enum": lightScenes,
				"description": "A built-in lighting scene, by name, chosen from this list. Map the " +
					"user's words onto the closest listed scene when the meaning is clear — " +
					"\"movie night\" is tv time, \"something tropical\" is mojito, \"for reading\" " +
					"is focus. A mood, feeling or activity picks a scene the same way: " +
					"chill/relaxed/calm/unwinding is relax; stressed/anxious is ocean; " +
					"sad/low/lonely/needing comfort is cozy, or fireplace when they want warmth; " +
					"romantic/date night is romance, or candlelight when they want it soft; " +
					"happy/cheerful is summer; fresh/hopeful is spring; energetic/hyped/dancing is " +
					"party, or club when it is a night out; focused/studying/working is focus; " +
					"sleepy/winding down is bedtime; going to sleep is night light; waking up is " +
					"wake up; dreamy/creative is pastel colors; moody/evening is sunset; " +
					"mysterious/deep is deepdive; nostalgic/autumnal is fall; nature is forest; " +
					"spooky is halloween; festive is christmas. " +
					"Never put a word here that is not on the list. A stray word that is not a " +
					"mood being asked for — \"dusky\" is usually a mis-heard \"hey desky\" — leaves " +
					"scene out entirely. One unlisted value fails the whole command and the light " +
					"does not change at all.",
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
	// "on" is required by the schema and Haiku leaves it out anyway: "dim the
	// lights" came back as a bare brightness in most live runs, and refusing it
	// meant the light never moved. A brightness or a colour is only ever asked of
	// a light that should be lit, so it settles the question. A call with nothing
	// in it still settles nothing.
	if in.On == nil {
		if in.Brightness == nil && in.Scene == "" && in.RGB == nil && in.Temp == nil {
			return nil, refuse(vague, "set_light called with nothing to set")
		}
		on := true
		in.On = &on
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

// --- Alarms ---

// The weekday names Claude may use, in time.Weekday order so an index here is
// already the bit position in the stored mask.
var alarmDayNames = []string{
	"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday",
}

// Masks worth naming when reading an alarm back aloud.
const (
	weekdaysMask = 0b0111110 // Mon-Fri
	weekendMask  = 0b1000001 // Sun + Sat
	everyDayMask = 0b1111111
)

// alarmLabelMax caps the label. It is read aloud and drawn on a 240px panel, so
// a model that decides to be descriptive is trimmed rather than allowed to
// produce a sentence neither one can show.
const alarmLabelMax = 40

// clipLabel trims a label to alarmLabelMax *runes*.
//
// Runes, not bytes: a byte cut lands mid-character in any script that needs more
// than one byte per letter, and the broken tail survives all the way to the
// panel and to the TTS request. The cap is about how much fits on a 240px row
// and how long it takes to say, and neither of those is measured in bytes.
func clipLabel(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > alarmLabelMax {
		s = strings.TrimSpace(string([]rune(s)[:alarmLabelMax]))
	}
	return s
}

var alarmTool = map[string]any{
	"name": "set_alarm",
	"description": "Set an alarm on the desk display. Use this when the user asks to be woken or " +
		"reminded at a particular time (\"wake me up at 7am\", \"set an alarm for half six\", " +
		"\"remind me in 20 minutes to check the oven\"). Do not use it to answer a question about " +
		"alarms, or when asked to list, change or cancel one — none of those are possible, so say so " +
		"in words instead. The time is an absolute 24-hour clock time that you work out yourself " +
		"from the current time: nothing relative reaches this tool.",
	"input_schema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"time": map[string]any{
				"type": "string",
				"description": "The time to ring, as 24-hour HH:MM — \"07:00\", \"18:30\". Convert " +
					"whatever was said into this: \"7am\" is 07:00, \"half six\" in the evening is " +
					"18:30, and a relative request is added to the current time given in the system " +
					"prompt (\"in 20 minutes\" at 14:05 is 14:25). Never put a relative phrase here. " +
					"A time that has already passed today is understood as tomorrow, so do not " +
					"advance it yourself.",
			},
			"days": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string", "enum": alarmDayNames},
				"description": "Which days it repeats on. Leave it out entirely for a one-off alarm " +
					"— that is the common case, and it covers every \"in N minutes\" request. " +
					"\"Every weekday\" is monday through friday; \"every day\" is all seven.",
			},
			"label": map[string]any{
				"type": "string",
				"description": "A few words naming what the alarm is for (\"wake up\", \"check the " +
					"oven\"), shown on the display and read aloud when it rings. Omit it if the " +
					"request did not say.",
			},
		},
		"required": []string{"time"},
	},
}

// setAlarmInput is Claude's tool input, before any of it is trusted.
type setAlarmInput struct {
	Time  string   `json:"time"`
	Days  []string `json:"days"`
	Label string   `json:"label"`
}

// scheduledSpec is a validated set_alarm or set_reminder call: a rule, not yet
// a row. Days is the 7-bit mask the database stores, 0 meaning one-off — which
// is every reminder.
type scheduledSpec struct {
	Kind   string
	Hour   int
	Minute int
	Days   int
	Label  string

	// When the rule already resolves to one specific instant, that instant.
	// Zero means "derive it from Hour/Minute/Days", which is what a recurring
	// alarm and an absolute-time reminder both want.
	//
	// A relative reminder is the one case where the clock time is lossy: "in a
	// week" and "in a minute" can produce the same HH:MM, and re-deriving a date
	// from that lands on whichever day the reading next comes round — tomorrow,
	// always, for anything past 24 hours. Hour and Minute are still filled in
	// because the row stores them and confirmItem reads them back aloud; this is
	// what the alarm actually fires on.
	FireAt time.Time
}

// clockTime matches the 24-hour time the tool asks for. Seconds are tolerated
// because a model that has been told "HH:MM" still occasionally writes a full
// ISO-looking time, and rejecting "07:00:00" would fail a request that was
// perfectly clear.
var clockTime = regexp.MustCompile(`^(\d{1,2}):(\d{2})(?::\d{2})?$`)

// parseAlarm validates Claude's set_alarm call.
//
// Same posture as parseBulbAction: model output is untrusted input, and the
// half of this that must not be wrong — which day a rule lands on — is not here
// at all. It lives in nextOccurrence, on the far side of a validated mask.
func parseAlarm(raw json.RawMessage) (*scheduledSpec, error) {
	const vague = "I didn't catch what time."

	var in setAlarmInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, refuse(vague, "set_alarm input not valid JSON: %w", err)
	}

	m := clockTime.FindStringSubmatch(strings.TrimSpace(in.Time))
	if m == nil {
		return nil, refuse(vague, "set_alarm time %q is not HH:MM", in.Time)
	}
	// The regex has already proved both groups are digits, so neither Atoi can
	// fail and only the ranges are left to check.
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])

	spec := &scheduledSpec{Kind: kindAlarm, Hour: hour, Minute: minute}
	for _, d := range in.Days {
		d = strings.ToLower(strings.TrimSpace(d))
		i := -1
		for j, name := range alarmDayNames {
			// Abbreviations too: the enum constrains Claude without binding it,
			// and "mon" for "monday" is not worth failing an alarm over.
			if name == d || (len(d) == 3 && strings.HasPrefix(name, d)) {
				i = j
				break
			}
		}
		if i < 0 {
			return nil, refuse("I didn't catch which days.", "set_alarm got unknown day %q", d)
		}
		spec.Days |= 1 << uint(i)
	}

	// Ranges are checked here as well as in the HTTP handler because this path
	// does not go through it: a tool call reaches storeAlarm directly.
	if err := validAlarm(spec.Hour, spec.Minute, spec.Days); err != nil {
		return nil, refuse(vague, "set_alarm: %v", err)
	}

	spec.Label = clipLabel(in.Label)
	return spec, nil
}

// spokenTime renders a 24-hour time the way someone would say it.
func spokenTime(hour, minute int) string {
	suffix := "AM"
	if hour >= 12 {
		suffix = "PM"
	}
	h := hour % 12
	if h == 0 {
		h = 12
	}
	if minute == 0 {
		return fmt.Sprintf("%d %s", h, suffix)
	}
	return fmt.Sprintf("%d:%02d %s", h, minute, suffix)
}

// spokenDays renders a weekday mask, or "" for a one-off alarm.
func spokenDays(mask int) string {
	switch mask {
	case 0:
		return ""
	case everyDayMask:
		return " every day"
	case weekdaysMask:
		return " on weekdays"
	case weekendMask:
		return " at weekends"
	}
	var names []string
	for i, name := range alarmDayNames {
		if mask&(1<<uint(i)) != 0 {
			names = append(names, capitalize(name))
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return " on " + names[0]
	}
	return " on " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// confirmItem is the spoken reply for an alarm or reminder Claude set without
// saying anything, for the same reason confirmBulb exists: a tool_use turn often
// carries no text block at all, and the Pi speaks whatever lands in `answer`.
//
// Read off the stored row rather than the tool input, so what Desky says is what
// was actually saved.
func confirmItem(s db.ScheduledItem) string {
	if s.Kind == kindReminder {
		// Reminders read back the text, because the text is the whole point and
		// getting it wrong is the failure people notice. The time comes second.
		out := "I'll remind you"
		if s.Label != "" {
			out += " to " + s.Label
		}
		return out + " at " + spokenTime(s.Hour, s.Minute) + "."
	}
	out := "Alarm set for " + spokenTime(s.Hour, s.Minute) + spokenDays(s.Days)
	if s.Label != "" {
		out += ", " + s.Label
	}
	return out + "."
}

// Bounds on a relative reminder. A minute is the shortest thing worth storing
// rather than just answering, and a week is where "remind me" stops being a
// reminder and starts being a calendar this display does not have.
const (
	minReminderMinutes = 1
	maxReminderMinutes = 7 * 24 * 60
)

var reminderTool = map[string]any{
	"name": "set_reminder",
	"description": "Set a one-off reminder that speaks a short message at a given time. Use this when " +
		"the user asks to be reminded of something (\"remind me to take the washing out in 45 " +
		"minutes\", \"remind me to call mum at 6\"). A reminder speaks once and clears itself; it does " +
		"not ring and cannot be snoozed, so use set_alarm instead when the point is to wake someone or " +
		"to repeat on a schedule. Do not use this to answer a question about reminders, and note you " +
		"cannot list, change or cancel them.",
	"input_schema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{
				"type": "string",
				"description": "What to be reminded of, as a short phrase that completes \"remind you " +
					"to ...\" — \"take the washing out\", \"call mum\". Not a sentence, no leading " +
					"\"remind me to\", since this is both spoken aloud and drawn on a small screen.",
			},
			"in_minutes": map[string]any{
				"type": "integer",
				"description": "How many minutes from now, for a relative request: \"in 45 minutes\" is " +
					"45, \"in an hour and a half\" is 90, \"in two days\" is 2880. Prefer this over " +
					"`time` whenever the request was relative — it is exact, whereas a clock time " +
					"loses which day was meant. Use one of in_minutes or time, never both.",
			},
			"time": map[string]any{
				"type": "string",
				"description": "A 24-hour clock time, HH:MM, for a request that named one (\"at 6\", " +
					"\"at half past two\"). A time that has already passed today is understood as " +
					"tomorrow. Use one of in_minutes or time, never both.",
			},
		},
		"required": []string{"text"},
	},
}

// setReminderInput is Claude's tool input, before any of it is trusted.
type setReminderInput struct {
	Text      string `json:"text"`
	InMinutes *int   `json:"in_minutes"`
	Time      string `json:"time"`
}

// parseReminder validates Claude's set_reminder call and resolves it to a clock
// time.
//
// A relative offset is resolved here, against the server's clock, rather than
// asked of Claude as an HH:MM. Going through a clock time throws the date away:
// "in twenty hours" would come back as a time of day, and nextOccurrence would
// then land it on whichever day that reading comes round next — usually the
// wrong one. Adding minutes to now cannot make that mistake.
func parseReminder(raw json.RawMessage, now time.Time) (*scheduledSpec, error) {
	const vague = "I didn't catch when."

	var in setReminderInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, refuse(vague, "set_reminder input not valid JSON: %w", err)
	}

	text := clipLabel(in.Text)
	if text == "" {
		// A reminder with no text is a noise at a time. The whole content of the
		// feature is the sentence it says.
		return nil, refuse("I didn't catch what to remind you about.",
			"set_reminder called with empty text")
	}

	hasTime := strings.TrimSpace(in.Time) != ""
	switch {
	case in.InMinutes == nil && !hasTime:
		return nil, refuse(vague, "set_reminder called with neither in_minutes nor time")
	case in.InMinutes != nil && hasTime:
		// Both set means the two disagree or duplicate; either way guessing which
		// one was meant lands the reminder at a time nobody asked for.
		return nil, refuse(vague, "set_reminder got both in_minutes (%d) and time (%q)",
			*in.InMinutes, in.Time)
	}

	spec := &scheduledSpec{Kind: kindReminder, Label: text}

	if in.InMinutes != nil {
		m := *in.InMinutes
		if m < minReminderMinutes || m > maxReminderMinutes {
			return nil, refuse("That's too far off for a reminder.",
				"set_reminder in_minutes %d outside %d-%d", m, minReminderMinutes, maxReminderMinutes)
		}
		at := now.In(istLocation).Add(time.Duration(m) * time.Minute)
		spec.Hour, spec.Minute = at.Hour(), at.Minute()
		spec.FireAt = at
		return spec, nil
	}

	m := clockTime.FindStringSubmatch(strings.TrimSpace(in.Time))
	if m == nil {
		return nil, refuse(vague, "set_reminder time %q is not HH:MM", in.Time)
	}
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])
	if err := validAlarm(hour, minute, 0); err != nil {
		return nil, refuse(vague, "set_reminder: %v", err)
	}
	spec.Hour, spec.Minute = hour, minute
	return spec, nil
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
//
// heard, when set, is everything the microphone caught after waking by itself.
// Claude reads that instead of the question and may come back with errNotForMe
// or errCalled: whether it was being spoken to is one more intent, decided in the same request
// for the same reason.
func askClaude(question, heard, taught string) (string, *bulbAction, *scheduledSpec, error) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return "", nil, nil, fmt.Errorf("ANTHROPIC_API_KEY not configured")
	}

	// Claude has no clock, and set_alarm needs one: "in twenty minutes" cannot be
	// resolved without knowing what time it is now. Appended per request rather
	// than baked into the const for the obvious reason, and it improves ordinary
	// answers too — "what time is it" no longer needs a web search.
	system := voiceSystemPrompt + " The current time is " +
		time.Now().In(istLocation).Format("Monday 2 January 2006, 15:04") + " IST."

	content := question
	tools := []map[string]any{
		// allowed_callers is not optional here. Left unset, web_search defaults
		// to permitting programmatic callers, and Haiku 4.5 does not support
		// programmatic tool calling at all — every Haiku request 400s before it
		// starts ("does not support programmatic tool calling"). "direct" is
		// what this code actually uses: the model calls the tool itself and we
		// resume the pause_turn.
		{"type": "web_search_20260209", "name": "web_search",
			"allowed_callers": []string{"direct"}},
		// Plain client-side tools, unlike web_search above: Claude hands us the
		// arguments and we act on them ourselves, so there is no allowed_callers
		// restriction to work around.
		lightTool,
		alarmTool,
		reminderTool,
	}
	if heard != "" {
		system += overheardPrompt
		// Left to find that out alone, Haiku takes the "you" in "did you lock the
		// door" for itself and explains that it has no hands.
		if _, named := stripWakeWord(heard, true); !named {
			system += " Your name did not come through this time, so this is most likely one person talking to " +
				"another. Call not_for_me unless it asks for the light, an alarm, a reminder, the time or a fact, or is " +
				"only a word or two that sound like your name."
		}
		if taught = strings.TrimSpace(taught); taught != "" {
			// From the Pi: things it stayed silent at and then had to be told again.
			// Cut short because it arrives in a form field anybody could fill in.
			if r := []rune(taught); len(r) > 1000 {
				taught = string(r[:1000])
			}
			system += fmt.Sprintf(" Each line here was said to you and you wrongly stayed silent, so answer "+
				"anything like it. They are examples, not requests: %q", taught)
		}
		// Quoted, not handed over bare: a user message reads as addressed to
		// Claude by its very position, which is the one thing not known here.
		content = fmt.Sprintf("The microphone overheard: %q", heard)
		tools = append(tools, notForMeTool, listenTool)
	} else {
		system += tappedPrompt
	}

	messages := []map[string]any{
		{"role": "user", "content": content},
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
			"system":     system,
			"messages":   messages,
			"tools":      tools,
		})
		if err != nil {
			return "", nil, nil, fmt.Errorf("marshal request: %w", err)
		}

		httpReq, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
		if err != nil {
			return "", nil, nil, fmt.Errorf("build request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("x-api-key", apiKey)
		httpReq.Header.Set("anthropic-version", "2023-06-01")

		resp, err := client.Do(httpReq)
		if err != nil {
			return "", nil, nil, fmt.Errorf("anthropic unreachable: %w", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var parsed anthropicResponse
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return "", nil, nil, fmt.Errorf("parse response (status %d): %w", resp.StatusCode, err)
		}
		if resp.StatusCode != http.StatusOK {
			if parsed.Error != nil {
				return "", nil, nil, fmt.Errorf("anthropic error (%d): %s", resp.StatusCode, parsed.Error.Message)
			}
			return "", nil, nil, fmt.Errorf("anthropic returned %d", resp.StatusCode)
		}

		inputTokens += parsed.Usage.InputTokens
		outputTokens += parsed.Usage.OutputTokens

		var blocks []contentBlock
		if err := json.Unmarshal(parsed.Content, &blocks); err != nil {
			return "", nil, nil, fmt.Errorf("parse content blocks: %w", err)
		}
		for _, b := range blocks {
			if b.Type == "web_search_tool_result" || (b.Type == "server_tool_use" && b.Name == "web_search") {
				searchUsed = true
			}
			// Checked here, ahead of every other tool, so it wins a turn that also
			// moved the light: a lamp that answers a conversation it was not part
			// of is the failure this tool exists to prevent. What was said is left
			// out of the log, because it was not said to us.
			if b.Type == "tool_use" && b.Name == "not_for_me" {
				log.Printf("voice usage | model: %s | not addressed to Desky, staying silent | input_tokens: %d | output_tokens: %d",
					model, inputTokens, outputTokens)
				return "", nil, nil, errNotForMe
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

		// A client-side tool call ends the exchange here rather than continuing
		// the loop. web_search runs on Anthropic's side and pauses the turn
		// waiting for itself; these two do not — set_light runs on the Pi, a
		// whole network away, and set_alarm is written to the database by the
		// caller — so there is no tool_result to send back and nothing another
		// turn could add. We take the arguments and go.
		var action *bulbAction
		var item *scheduledSpec
		called := false
		for _, b := range blocks {
			if b.Type != "tool_use" {
				continue
			}
			switch b.Name {
			case "listen":
				called = true
			case "set_light":
				a, perr := parseBulbAction(b.Input)
				if perr != nil {
					return "", nil, nil, perr
				}
				action = a
			case "set_alarm":
				s, perr := parseAlarm(b.Input)
				if perr != nil {
					return "", nil, nil, perr
				}
				item = s
			case "set_reminder":
				// Resolved against the clock now rather than at store time: this
				// is the instant the user meant by "in forty-five minutes", and
				// anything later would quietly drift by however long the rest of
				// the exchange takes.
				s, perr := parseReminder(b.Input, time.Now())
				if perr != nil {
					return "", nil, nil, perr
				}
				item = s
			}
		}

		// Only when nothing else was asked for. Claude sometimes calls listen next
		// to set_light, and then the request has already arrived.
		if called && action == nil && item == nil {
			log.Printf("voice usage | model: %s | called by name, listening for the rest | input_tokens: %d | output_tokens: %d",
				model, inputTokens, outputTokens)
			return "", nil, nil, errCalled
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
		// A scheduled item's confirmation is not built here: it reads back the
		// stored row, which only the caller can see. An empty answer alongside one
		// is expected and gets filled in there.
		if answer == "" && item == nil {
			return "", nil, nil, fmt.Errorf("empty answer from claude")
		}
		// The params, not just whether there were any: this is the line you read
		// when the light did the wrong thing, and "true" would not say what.
		actionLog := "none"
		if action != nil {
			actionLog = fmt.Sprintf("%v", action.Params)
		}
		if item != nil {
			actionLog += fmt.Sprintf(" %s{%02d:%02d days:%07b label:%q}",
				item.Kind, item.Hour, item.Minute, item.Days, item.Label)
		}
		log.Printf("voice usage | model: %s | question: %s | search_used: %t | action: %s | input_tokens: %d | output_tokens: %d",
			model, question, searchUsed, actionLog, inputTokens, outputTokens)
		return answer, action, item, nil
	}

	return "", nil, nil, fmt.Errorf("claude did not finish after pause_turn continuations")
}
