package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeModel stands in for the Anthropic API for one test and keeps what it was
// sent, headers included.
func fakeModel(t *testing.T, status int, reply string) (sent *[]map[string]any) {
	t.Helper()
	sent = &[]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		body["key"], body["version"] = r.Header.Get("x-api-key"), r.Header.Get("anthropic-version")
		*sent = append(*sent, body)
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	real := anthropicURL
	anthropicURL = srv.URL
	t.Cleanup(func() { anthropicURL = real; srv.Close() })
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	return sent
}

func TestAskModelRequest(t *testing.T) {
	sent := fakeModel(t, 200, `{"content":[{"type":"thinking","thinking":""},{"type":"text","text":"Paris."}],"stop_reason":"end_turn"}`)

	answer, _, _, err := askModel("what is the capital of france", "", "")
	if err != nil || answer != "Paris." {
		t.Fatalf("askModel = %q, %v", answer, err)
	}
	body := (*sent)[0]
	if body["model"] != voiceModel || body["key"] != "test-key" || body["version"] == "" {
		t.Errorf("wrong request: model %v, key %v, version %v", body["model"], body["key"], body["version"])
	}
	// A cent a search, so an uncapped one is the only way a question gets dear.
	search := body["tools"].([]any)[0].(map[string]any)
	if search["name"] != "web_search" || search["max_uses"] == nil {
		t.Errorf("first tool = %v, want a capped web_search", search)
	}
}

// What the model says before it searches is not part of the answer, and all of
// the answer is read aloud.
func TestSearchPreambleIsDropped(t *testing.T) {
	fakeModel(t, 200, `{"content":[{"type":"text","text":"Let me look that up."},
		{"type":"server_tool_use","name":"web_search","input":{"query":"delhi weather"}},
		{"type":"web_search_tool_result","content":[]},
		{"type":"text","text":"It is "},{"type":"text","text":"18 degrees."}],"stop_reason":"end_turn"}`)

	if answer, _, _, err := askModel("weather in delhi", "", ""); err != nil || answer != "It is 18 degrees." {
		t.Errorf("askModel = %q, %v", answer, err)
	}
}

// The log line is all there is to go on when the desk shows its error face.
func TestAskModelFailuresSayWhy(t *testing.T) {
	tests := []struct {
		name   string
		status int
		reply  string
		want   string
	}{
		{"no credit", 400, `{"type":"error","error":{"message":"Your credit balance is too low"}}`, "credit balance is too low"},
		{"not json", 502, `<html>bad gateway</html>`, "502"},
		{"refused", 200, `{"content":[],"stop_reason":"refusal"}`, "refusal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeModel(t, tt.status, tt.reply)
			if _, _, _, err := askModel("who wrote dune", "", ""); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestAskModelDecisions(t *testing.T) {
	tests := []struct {
		name, reply string
		check       func(error) bool
	}{
		{"not for me", `{"content":[{"type":"tool_use","name":"not_for_me","input":{}}]}`,
			func(err error) bool { return errors.Is(err, errNotForMe) }},
		{"called", `{"content":[{"type":"tool_use","name":"listen","input":{}}]}`,
			func(err error) bool { return errors.Is(err, errCalled) }},
		{"refused scene", `{"content":[{"type":"tool_use","name":"set_light","input":{"on":true,"scene":"dusky"}}]}`,
			func(err error) bool { var refused *actionError; return errors.As(err, &refused) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeModel(t, 200, tt.reply)
			if _, _, _, err := askModel("why did you do that", "why did you do that", ""); !tt.check(err) {
				t.Errorf("err = %v", err)
			}
		})
	}
}
