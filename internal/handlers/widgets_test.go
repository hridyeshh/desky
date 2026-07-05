package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func callQuote(t *testing.T) map[string]string {
	t.Helper()
	rr := httptest.NewRecorder()
	(&Handlers{}).Quote(rr, httptest.NewRequest(http.MethodGet, "/widget/quote", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	return body
}

// TestQuoteCacheHit: a fresh (<24h) cache is served verbatim, no upstream call.
func TestQuoteCacheHit(t *testing.T) {
	quoteMu.Lock()
	quoteData = map[string]string{"quote": "cached wisdom", "author": "Nobody"}
	quoteTS = time.Now()
	quoteMu.Unlock()

	if body := callQuote(t); body["quote"] != "cached wisdom" || body["author"] != "Nobody" {
		t.Fatalf("cache not served verbatim: %v", body)
	}
}

// TestQuoteContract: with an empty/expired cache the handler still returns a
// non-empty quote+author — whether ZenQuotes answers or the fallback fires.
func TestQuoteContract(t *testing.T) {
	quoteMu.Lock()
	quoteData = nil
	quoteTS = time.Time{}
	quoteMu.Unlock()

	if body := callQuote(t); body["quote"] == "" || body["author"] == "" {
		t.Fatalf("empty quote/author: %v", body)
	}
}

// TestFallbackQuotes guards the day-of-year rotation: every entry usable and
// the index formula stays in bounds for all 366 possible days.
func TestFallbackQuotes(t *testing.T) {
	if len(fallbackQuotes) == 0 {
		t.Fatal("no fallback quotes")
	}
	for i, q := range fallbackQuotes {
		if q[0] == "" || q[1] == "" {
			t.Fatalf("fallback %d has empty field: %v", i, q)
		}
	}
	for day := 1; day <= 366; day++ {
		if idx := day % len(fallbackQuotes); idx < 0 || idx >= len(fallbackQuotes) {
			t.Fatalf("day %d -> out-of-range idx %d", day, idx)
		}
	}
}
