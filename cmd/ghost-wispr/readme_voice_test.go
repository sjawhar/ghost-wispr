package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestReadmeStatesVoiceConsent fails if the README's voice section, or the
// office Pi's posted recording rules, leave out what the meeting voice hears,
// where the room's words go, or what a deletion cannot recall: a question sent
// to an agent leaves the unit (plan "Decisions": deletion; dispatch://INFRA-4592).
func TestReadmeStatesVoiceConsent(t *testing.T) {
	readme := readmeText(t)
	for _, words := range []string{
		"The voice hears the room only while the light reads red",
		"While capture is paused, nothing of the voice hears the room: no wake phrase is read",
		"In listening, only the paused listener hears it, on the unit, for the start",
		// R1, R2 and R20: the three states, and what each captures and sends.
		"| recording | red | not muted | open | Audio passes the capture gate to the recording, Deepgram and, during an exchange, the voice |",
		"| listening | off | not muted | open, for the paused listener only | Only the paused listener hears the room",
		"It stores, sends and logs nothing: no audio reaches the recording, Deepgram or a voice",
		"| closed | off | muted | closed | Nothing |",
		"The Jabra's mute button closes the microphone from recording and from listening",
		"`POST /api/close` and the page's Close microphone close it from every state",
		"A pause saved before the listener comes back closed",
		"A saved listening comes back closed at start-up until the Jabra's button is",
		"The service unit sets `LimitCORE=0` and `MemorySwapMax=0`",
		"Voice A, text-to-speech (`voice.engine: tts`), sends no room audio anywhere",
		"The asker's words after the wake phrase go to the Concierge's model",
		"The text Wispr speaks goes to the text-to-speech provider",
		"A question sent to an agent leaves the unit, and deleting the segment or the session cannot recall it",
		"Deleting a session erases its questions and the answers the agents wrote",
		"An agent's written answer may quote the asker, and only a session delete erases it: a segment delete does not",
		"The `voice_tasks` ledger of questions sent to agents holds none of the room's words",
		// The question log (dispatch://INFRA-5782).
		"The unit keeps each question to Wispr, its answer and how it ended, and deletes them with its session or with a segment its words were heard in.",
		"A segment delete erases each question whose words",
		"Every pause, light hold, press of the Jabra's Mute button, \"Wispr, stop\" and shutdown stop the voice at once",
		"With `voice.engine: dgagent` (voice C, a voice agent), during an exchange only",
		"hands the turn, with the same transcript, to OpenAI's gpt-4.1-mini",
		"a held answer also opens voice C without one",
		"Between exchanges nothing goes to the Voice Agent",
		"Voice B, speech-to-speech (`voice.engine: gptlive`), sends room audio to OpenAI's GPT-Live",
		"from the wake phrase to the end of the exchange: nothing said before the wake phrase goes",
		"a held answer also opens voice B without one",
		"Between exchanges nothing goes to OpenAI",
		"up to about 1.4 s of them never played",
		"matching calls and commands can be ignored for up to 30 s while Wispr speaks or its echo can still be heard",
		// R7 and R10: when an answer may speak, and the sounds.
		"It speaks by itself only when nobody has spoken since the question and the light still reads red",
		"Every gate closing, a pause or a light hold, ends the recording session, and an ended session's answers are never spoken: they stay in writing on that session's page",
		"Wispr plays a rising three-note sound twice after a second in which nobody speaks",
		"For 6 s after Wispr's answer, anything said with no wake phrase goes to the model as a follow-up, question or not",
		"when it was people talking to each other, says nothing and ends the exchange",
		"A follow-up may be side talk, so nothing is read ahead for it while it is said",
		"the live Deepgram request carries them, and Dispatch's project keys, as Nova-3 keyterms",
		"\"In for\" reads as INFRA only before a number of three or more digits",
		"\"Wispr, never mind\" cancels the newest question to an agent that has not answered yet; with no such question, it drops the meeting's newest answer still waiting, which then never sounds or speaks",
		"the blink(1)'s LED 2 flashes green while the unit records",
		"a single high note when capture starts recording",
		"a falling two-note sound when Wispr cannot do what was asked",
		// R13: the settings page.
		"The settings page turns the voice on or off and picks the voice and the text-to-speech provider, with no restart",
		"With the voice off, the unit reads no wake phrase and runs no Concierge",
		// R20: every text recipient, and vendor errors.
		"so the question also reaches that model's vendor",
		"A speech vendor's error message that quotes the text to speak is left out of the journal",
		"`voice_tasks_changed`",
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
