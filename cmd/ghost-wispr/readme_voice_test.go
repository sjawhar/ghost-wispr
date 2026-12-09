package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestReadmeStatesVoiceConsent fails if the README leaves out the three
// capture states and what the unit captures and sends in each, what leaves
// the unit on GPT-Live and on the Deepgram voice and when, or what a deletion
// cannot recall: a write or a message to an agent leaves the unit, and an
// agent keeps what it read through the API. It also fails if the office Pi
// turns the voice on with no posted recording rule saying that a question to
// an agent leaves the unit, or turns the paused listener on.
func TestReadmeStatesVoiceConsent(t *testing.T) {
	readme := readmeText(t)
	for _, words := range []string{
		"The voice hears the room only while the light reads red",
		"While capture is paused, nothing of the voice hears the room: no wake phrase is read",
		"In listening, only the paused listener hears it, on the unit, for the start",
		// The three states, and what each captures and sends.
		"| recording | red | not muted | open | Audio passes the capture gate to the recording, Deepgram and, during an exchange, the voice |",
		"| listening | off | not muted | open, for the paused listener only | Only the paused listener hears the room",
		"It stores, sends and logs nothing: no audio reaches the recording, Deepgram or a voice",
		"| closed | off | muted | closed | Nothing |",
		"The Jabra's mute button closes the microphone from recording and from listening",
		"`POST /api/close` and the page's Close microphone close it from every state",
		"A pause saved before the listener comes back closed",
		"A saved listening comes back closed at start-up until the Jabra's button is",
		"The service unit sets `LimitCORE=0` and `MemorySwapMax=0`",
		"Every pause, light hold, press of the Jabra's Mute button and shutdown closes the voice's sessions at once",
		// GPT-Live: what leaves the unit, and when.
		"GPT-Live (`voice.engine: gptlive`) sends room audio to OpenAI's GPT-Live during an exchange only",
		"from the wake phrase on: nothing said before the wake phrase goes",
		"When a session opens, the last 2 minutes of the transcript, the conversation the unit saved of this recording session and its held results go to OpenAI with it",
		"Any part of the transcript the backend reads with `transcript`",
		"The backend's search words go to OpenAI's web search",
		"Between exchanges the session stays open with its input muted: no room audio goes",
		"A pause, a light hold, a press of the Jabra's Mute button and shutdown close GPT-Live's session within 500 ms",
		"a backend response already running when someone pauses can finish at OpenAI",
		// The Deepgram voice: what leaves the unit, and when.
		"The Deepgram voice (`voice.engine: dgagent`) sends room audio to Deepgram's Voice Agent during an exchange only",
		"When a session opens, the last 2 minutes of the transcript, the saved conversation and the held results go to Deepgram, and at each function call its result goes too",
		"Deepgram sends all of it, with the room's words it transcribes, to the maker of the think model it runs: by default OpenAI, or Google when the fallback runs",
		"(`open_ai/gpt-5.6-luna` by default, with `google/gemini-3.5-flash` behind it when it fails a turn)",
		"Between exchanges no room audio goes to the Voice Agent",
		// Either voice: Dispatch, the agents, and what a deletion cannot recall.
		"On either voice, Dispatch search words, reads and writes go to Dispatch, with the unit's own token, and what Dispatch returns goes to the voice's model",
		"A message to an agent (`ask_agent`, `tell_agent`) goes through Envoy to the agent's session",
		"The agent reads the message with its own model, so the message also reaches that model's vendor",
		"A write leaves the unit, and so does a message to an agent: deleting a segment or the session recalls neither",
		"An agent that read the transcript through the unit's API keeps what it read",
		"Any agent can tell the meeting something: it sends the unit's Envoy session a message",
		"The message becomes a held result of the meeting that records now",
		// The record and its deletion.
		"Deleting a session erases its record",
		"A segment delete erases each heard and said row of the record whose words",
		// The writes.
		"A requested write sends its text to Dispatch; deleting the local recording or transcript does not recall it",
		"For meeting notes, the transcript so far goes to the configured summarization provider, and the resulting summary goes to Dispatch",
		"The read-back and outcome sentences go to the text-to-speech provider `tts.model` names",
		"Before each Dispatch write or undo, Wispr speaks one sentence saying what it will do and where,",
		"without reading the content, then waits 10 seconds from the end of the sentence.",
		"A pause or light hold cancels a waiting write without speaking.",
		// An ask waits on the person the room chose, and a new issue goes to nobody.
		"For an ask, the Pi resolves the person's name or email against Dispatch's people directory.",
		"It sends the matched person's directory email as the ask's recipient. The ask waits on that person,",
		"and Wispr reports success only when Dispatch confirms them as its recipient. A new issue has no",
		"assignee and no route; if Dispatch does not confirm both empty, Wispr reports the write as",
		"| `voice.backend_model` (`GHOST_WISPR_VOICE_BACKEND_MODEL`) | `gpt-6-luna` |",
		"| `voice.engine` (`GHOST_WISPR_VOICE_ENGINE`) | `gptlive` |",
		"| `voice.gptlive.model` | `openai/gpt-live-1.1` with no `providers` |",
		// Held results, and the sounds.
		"a held result plays the answer sound, a rising three-note sound played twice, and the blink(1)'s LED 2 flashes green for 60 seconds",
		"The voice says a held result only when someone asks for it",
		"Every gate closing, a pause or a light hold, ends the recording session, and an ended session's held results are never spoken: they stay in writing on that session's page",
		"a single high note when capture starts recording",
		"a falling two-note sound when Wispr cannot do what was asked",
		"the live Deepgram request carries them, and Dispatch's project keys, as Nova-3 keyterms",
		// The settings page.
		"The settings page turns the voice on or off and picks the voice and the text-to-speech provider, with no restart",
		"With the voice off, the unit reads no wake phrase and closes its voice Envoy session",
		// Vendor errors.
		"A speech vendor's error message that quotes the text to speak is left out of the journal",
	} {
		if !strings.Contains(readme, words) {
			t.Errorf("the README does not say %q", words)
		}
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pi", "files", "ghost-wispr.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var pi struct {
		RecordingRules []string `yaml:"recording_rules"`
		Voice          struct {
			Enabled        bool `yaml:"enabled"`
			PausedListener bool `yaml:"paused_listener"`
		} `yaml:"voice"`
	}
	if err := yaml.Unmarshal(raw, &pi); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rule := range pi.RecordingRules {
		if strings.Contains(rule, "Wispr") && strings.Contains(rule, "leaves the unit") {
			found = true
		}
	}
	if pi.Voice.Enabled && !found {
		t.Errorf("the Pi turns the voice on, but no recording rule says that a question to an agent leaves the unit: %q", pi.RecordingRules)
	}
	if pi.Voice.PausedListener {
		t.Error("the Pi turns the paused listener on before its false-wake limit is measured")
	}
}
