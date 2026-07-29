package handlers

import "testing"

// Routing bugs are invisible in production: both models answer, and the only
// symptom is the bill. So the split is pinned here instead.
func TestPickModel(t *testing.T) {
	smart := []string{
		// Time-sensitive: needs a search, and a search turn is where the cheap
		// model costs more than it saves.
		"what is the weather today",
		"what is tesla stock price",
		"who won the match last night",
		"any news about the election",
		"what is the latest iphone",
		"will it rain tomorrow",
		"what time does the store open",
		"who won the world cup in 2022",
		// Reasoning rather than recall.
		"why is the sky blue",
		"how does a transformer work",
		"explain quantum entanglement",
		"compare python and go",
		"what is the difference between tcp and udp",
		"should i buy an ebike",
		"how many minutes in a fortnight",
		"convert 40 celsius to fahrenheit",
	}
	for _, q := range smart {
		if got := pickModel(q); got != voiceModelSmart {
			t.Errorf("pickModel(%q) = %s, want %s", q, got, voiceModelSmart)
		}
	}

	// Plain recall — the case Haiku exists for, and the one that was paying
	// Sonnet rates before pickModel existed.
	fast := []string{
		"what is the capital of france",
		"when did the berlin wall fall",
		"who wrote dune",
		"what does api stand for",
		"how tall is mount everest",
		"tell me a joke",
		"what is photosynthesis",
		"spell necessary",
	}
	for _, q := range fast {
		if got := pickModel(q); got != voiceModelFast {
			t.Errorf("pickModel(%q) = %s, want %s", q, got, voiceModelFast)
		}
	}
}
