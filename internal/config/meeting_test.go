package config

import (
	"slices"
	"testing"
)

// What the meeting's voice and its backend are told, word for word. They ask
// for speech, not for short answers: in the office test of 2026-12-22 a
// request to read issues and say what they are about got a high-level summary.
const (
	meetingWords = `You are Wispr, the voice of Ghost Wispr, in an office meeting.

Speak only when someone calls Wispr. Yield immediately when interrupted. Stop when someone says "Wispr, stop". Keep answers fit for speech. Speak held results only when someone asks for them.`
	meetingBackendWords = "You are Wispr's backend for an office meeting."
)

var meetingTools = []string{"transcript", "past_meetings", "wispr_state", "dispatch_search", "dispatch_read", "people", "agents", "ask_agent", "tell_agent", "file_issue", "comment", "ask_person", "put_notes", "undo"}

// TestTheMeetingIsTheDefaultVoice fails if the voice is not told the meeting's
// words and given its tools where a configuration names none, or if a
// configuration's own do not win. Blank instructions are none; an empty list
// of tools, and blank backend instructions, are the configuration's own.
func TestTheMeetingIsTheDefaultVoice(t *testing.T) {
	for _, tc := range []struct {
		name, yaml            string
		instructions, backend string
		tools                 []string
	}{
		{"nothing", "log_level: info\n", meetingWords, meetingBackendWords, meetingTools},
		{"instructions", "voice: {instructions: Hi.}\n", "Hi.", meetingBackendWords, meetingTools},
		{"blank instructions", "voice: {instructions: \" \\n\"}\n", meetingWords, meetingBackendWords, meetingTools},
		{"tools", "voice: {tools: [undo]}\n", meetingWords, meetingBackendWords, []string{"undo"}},
		{"no tools", "voice: {tools: []}\n", meetingWords, meetingBackendWords, nil},
		{"backend instructions", "voice: {gptlive: {backend_instructions: Work.}}\n", meetingWords, "Work.", meetingTools},
		{"blank backend instructions", "voice: {gptlive: {backend_instructions: ''}}\n", meetingWords, "", meetingTools},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			cfg, _, err := Load(writeConfig(t, tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Voice.Instructions; got != tc.instructions {
				t.Errorf("the voice is told\n%s\nwant\n%s", got, tc.instructions)
			}
			if got := cfg.Voice.GPTLive.BackendInstructions; got != tc.backend {
				t.Errorf("the backend is told %q, want %q", got, tc.backend)
			}
			if got := cfg.Voice.Tools; !slices.Equal(got, tc.tools) {
				t.Errorf("the voice has %q, want %q", got, tc.tools)
			}
		})
	}
}
