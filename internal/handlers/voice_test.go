package handlers

import (
	"encoding/binary"
	"testing"
)

// A wrong header makes aplay render silence or noise from perfectly good
// samples, which on the Pi is indistinguishable from a TTS failure. Cheap to
// pin down here.
func TestWavHeader(t *testing.T) {
	const dataLen = 1000
	h := wavHeader(dataLen, 22050, 1, 16)

	if len(h) != 44 {
		t.Fatalf("header is %d bytes, want 44", len(h))
	}
	if string(h[0:4]) != "RIFF" || string(h[8:12]) != "WAVE" || string(h[36:40]) != "data" {
		t.Errorf("bad chunk markers: %q %q %q", h[0:4], h[8:12], h[36:40])
	}
	// RIFF size counts everything after the first 8 bytes.
	if got := binary.LittleEndian.Uint32(h[4:]); got != 36+dataLen {
		t.Errorf("riff size = %d, want %d", got, 36+dataLen)
	}
	if got := binary.LittleEndian.Uint16(h[20:]); got != 1 {
		t.Errorf("format = %d, want 1 (uncompressed PCM)", got)
	}
	if got := binary.LittleEndian.Uint32(h[24:]); got != 22050 {
		t.Errorf("sample rate = %d, want 22050", got)
	}
	// 22050 Hz * 1 channel * 2 bytes per sample.
	if got := binary.LittleEndian.Uint32(h[28:]); got != 44100 {
		t.Errorf("byte rate = %d, want 44100", got)
	}
	if got := binary.LittleEndian.Uint16(h[32:]); got != 2 {
		t.Errorf("block align = %d, want 2", got)
	}
	if got := binary.LittleEndian.Uint32(h[40:]); got != dataLen {
		t.Errorf("data size = %d, want %d", got, dataLen)
	}
}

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
