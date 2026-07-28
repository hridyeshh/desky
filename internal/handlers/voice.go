package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"desky/internal/db"
)

// voiceModel is the Claude model backing "Hey Desky". No other Claude usage
// exists in this codebase, so this is the single source of truth.
const voiceModel = "claude-sonnet-4-6"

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
	"definitions, math, or anything in your training data, answer directly without searching."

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

	answer, err := askClaude(question)
	if err != nil {
		log.Printf("voice: claude call failed: %v", err)
		// Never leave state stuck on 'thinking'. 'error' shows Byte's error
		// face; the reaper clears it back to 'idle' a few seconds later.
		if errState, derr := h.DB.SetVoiceError(); derr == nil {
			h.broadcastVoice(errState)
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

	writeJSON(w, http.StatusOK, map[string]string{
		"question": v.Question,
		"answer":   v.Answer,
		"state":    v.State,
	})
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

// contentBlock covers the block types we care about: "text" for the answer and
// "server_tool_use" / "web_search_tool_result" for detecting an actual search.
type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Name string `json:"name"`
}

// askClaude sends the question to the Anthropic Messages API with the web
// search tool enabled and returns the concatenated text answer. It follows
// pause_turn continuations so a web search that hits the server-tool loop limit
// still resolves to a final answer.
func askClaude(question string) (string, error) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return "", fmt.Errorf("ANTHROPIC_API_KEY not configured")
	}

	messages := []map[string]any{
		{"role": "user", "content": question},
	}
	client := &http.Client{Timeout: 60 * time.Second}

	// Usage is accumulated across pause_turn continuations so the log line
	// reflects the whole request, not just the final leg.
	var inputTokens, outputTokens int
	searchUsed := false

	// pause_turn continuations: re-send with the assistant turn appended until
	// the model finishes. Bounded so a misbehaving loop can't hang the request.
	for i := 0; i < 5; i++ {
		body, err := json.Marshal(map[string]any{
			"model":      voiceModel,
			"max_tokens": voiceMaxTokens,
			"system":     voiceSystemPrompt,
			"messages":   messages,
			"tools": []map[string]any{
				{"type": "web_search_20260209", "name": "web_search"},
			},
		})
		if err != nil {
			return "", fmt.Errorf("marshal request: %w", err)
		}

		httpReq, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
		if err != nil {
			return "", fmt.Errorf("build request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("x-api-key", apiKey)
		httpReq.Header.Set("anthropic-version", "2023-06-01")

		resp, err := client.Do(httpReq)
		if err != nil {
			return "", fmt.Errorf("anthropic unreachable: %w", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var parsed anthropicResponse
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return "", fmt.Errorf("parse response (status %d): %w", resp.StatusCode, err)
		}
		if resp.StatusCode != http.StatusOK {
			if parsed.Error != nil {
				return "", fmt.Errorf("anthropic error (%d): %s", resp.StatusCode, parsed.Error.Message)
			}
			return "", fmt.Errorf("anthropic returned %d", resp.StatusCode)
		}

		inputTokens += parsed.Usage.InputTokens
		outputTokens += parsed.Usage.OutputTokens

		var blocks []contentBlock
		if err := json.Unmarshal(parsed.Content, &blocks); err != nil {
			return "", fmt.Errorf("parse content blocks: %w", err)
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

		var sb strings.Builder
		for _, b := range blocks {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
		answer := strings.TrimSpace(sb.String())
		if answer == "" {
			return "", fmt.Errorf("empty answer from claude")
		}
		log.Printf("voice usage | question: %s | search_used: %t | input_tokens: %d | output_tokens: %d",
			question, searchUsed, inputTokens, outputTokens)
		return answer, nil
	}

	return "", fmt.Errorf("claude did not finish after pause_turn continuations")
}
