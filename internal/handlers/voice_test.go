package handlers

import "testing"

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
