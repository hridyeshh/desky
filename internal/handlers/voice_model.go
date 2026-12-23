package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// One model for everything. There used to be a split, cheap for recall and
// dearer for reasoning, but Haiku 5.5 costs less than the cheap half of it did.
// Whisper and the spoken voice are not here: Groq does those, see transcribe
// and synthesize.
const voiceModel = "claude-haiku-5-5"

// voiceMaxTokens: a 2-4 sentence answer needs ~200, but thinking and search
// queries come out of the same budget, and a cap sized for the answer alone cuts
// the reply off before a word of it is written. Only tokens used are billed.
const voiceMaxTokens = 2000

// The Pi waits 90s, and a transcription has to fit in there as well.
const voiceModelTimeout = 60 * time.Second

// A var so tests can point it at a fake.
var anthropicURL = "https://api.anthropic.com/v1/messages"

// webSearchTool runs on Anthropic's side: the results and the answer come back
// in the same reply, with nothing for us to execute. Searches are most of the
// bill at a cent each, hence the cap. It also keeps the turn far below the
// number of steps at which the API pauses and wants to be asked to go on.
//
// ponytail: pause_turn is not resumed, it ends as an "empty answer" error naming
// it. Resume it if max_uses ever goes up.
var webSearchTool = map[string]any{"type": "web_search_20250305", "name": "web_search", "max_uses": 2}

type modelReply struct {
	Content    []contentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// contentBlock covers the block types we care about: "text" for the answer,
// "web_search_tool_result" for detecting an actual search, and "tool_use" for a
// set_light call, whose arguments arrive in Input.
type contentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// callModel sends one message and returns the reply. Web search is always
// offered; tools are the ones we carry out ourselves.
func callModel(system, content string, tools []map[string]any) (*modelReply, error) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return nil, fmt.Errorf("ANTHROPIC_API_KEY not configured")
	}

	body, err := json.Marshal(map[string]any{
		"model":      voiceModel,
		"max_tokens": voiceMaxTokens,
		// Somebody is standing there waiting for the answer to be read out.
		"output_config": map[string]any{"effort": "low"},
		"system":        system,
		"messages":      []map[string]any{{"role": "user", "content": content}},
		"tools":         append([]map[string]any{webSearchTool}, tools...),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	httpReq, err := http.NewRequest(http.MethodPost, anthropicURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", apiKey)
	httpReq.Header.Set("anthropic-version", "2026-10-21")

	client := &http.Client{Timeout: voiceModelTimeout}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic unreachable: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var reply modelReply
	perr := json.Unmarshal(raw, &reply)
	if reply.Error != nil {
		return nil, fmt.Errorf("anthropic returned %d: %s", resp.StatusCode, reply.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropic returned %d", resp.StatusCode)
	}
	if perr != nil {
		return nil, fmt.Errorf("parse response: %w", perr)
	}
	return &reply, nil
}
