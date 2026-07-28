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
