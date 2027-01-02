package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestMainListsTheAgentsOfAMeetingOnItsPage fails if main builds its server
// with no roster hook (server.ControlHooks.JoinedAgents, joinedAgentsOf): the
// route answers 500 for a unit with no hook, so every meeting's page would
// say its agents could not be read. Every other test of the page builds its
// hooks itself, so a line that main dropped passes them all. This test runs
// main in a process of its own, as TestMainGivesItsRosterToTheVoiceAndItsLink
// does, and reaches it as an agent and a reader do: agent-1 joins and leaves
// through the unit's Envoy session, and the meeting's page is read through
// the unit's API. The page lists agent-1 with the title Envoy gives it, then
// with its leave time and the reason "leave message". The unit keeps no
// meeting with fewer lines than one (min_session_segments), so the end
// discards this meeting, which stored none, and its page must then be gone:
// a discarded recorder session has no page (R2).
func TestMainListsTheAgentsOfAMeetingOnItsPage(t *testing.T) {
	if os.Getenv(ownProcessEnv) == t.Name() {
		// The child: main as the unit runs it, with the stand-ins that
		// TestMainGivesItsRosterToTheVoiceAndItsLink's child uses, for the
		// same reasons: no embedded page, and no capture device.
		staticFiles = fstest.MapFS{"static/index.html": {Data: []byte("ok")}}
		captureDeviceExists = func(string) bool { return false }
		os.Args = os.Args[:1]
		main()
		return
	}
	runParallel(t)

	nats, host := listenRelayNATS(t)
	hub := listenJoinedHub(t, host)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "ghost-wispr.yaml")
	unitConfig := strings.Join([]string{
		"db_path: " + filepath.Join(dir, "ghost-wispr.db"),
		"audio_dir: " + filepath.Join(dir, "audio"),
		"public_url: https://unit.example.test",
		"speaker_enabled: true",
		"gc_enabled: false",
		"silence_timeout: 1h",
		"min_session_segments: 1",
		"voice:",
		"  enabled: true",
		"  envoy_url: " + hub.server.URL,
		"",
	}, "\n")
	if err := os.WriteFile(configPath, []byte(unitConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	unit := startMainChild(t, configPath, freeAddress(t, host))

	subject := nats.waitSubscription(t, unit, envoy.DeliverSubjectPrefix)
	unit.waitAPI(t)
	id := unit.startMeeting(t)
	page := "/api/sessions/" + id + "/joined-agents"

	unit.tell(t, nats, subject, "JOIN")
	status, body, err := unit.call(http.MethodGet, page)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET %s after agent-1's JOIN = %d %s (%v), want 200: main gives its server no roster hook", page, status, body, err)
	}
	agents := pageAgentsOf(t, body)
	if len(agents) != 1 || agents[0].Agent != "agent-1" || agents[0].Title != "Title of agent-1" || agents[0].JoinedAt == "" || agents[0].LeftAt != nil {
		t.Fatalf("the page of %s lists %s after agent-1's JOIN, want agent-1 alone, titled %q, joined and not left", id, body, "Title of agent-1")
	}

	unit.tell(t, nats, subject, "LEAVE")
	unit.waitFor(t, "the page of "+id+" to show agent-1's leave", func() bool {
		status, body, err := unit.call(http.MethodGet, page)
		if err != nil || status != http.StatusOK {
			return false
		}
		agents := pageAgentsOf(t, body)
		return len(agents) == 1 && agents[0].LeftAt != nil && agents[0].LeaveReason == "leave message"
	})

	unit.stopMeeting(t)
	unit.waitFor(t, "the page of "+id+", discarded at its end with no line, to be gone", func() bool {
		status, body, err := unit.call(http.MethodGet, page)
		return err == nil && status == http.StatusNotFound && strings.Contains(string(body), "discarded")
	})
}

// tell delivers text from agent-1 to the unit's Envoy session on subject,
// and waits for the unit to answer it done.
func (u *mainChild) tell(t *testing.T, nats *relayNATS, subject, text string) {
	t.Helper()
	reply := nats.deliver(t, subject, "agent-1", text)
	u.waitFor(t, "the unit's answer to agent-1's "+text, func() bool { return answered(nats.answersTo(reply)) })
	if got := nats.answersTo(reply); !slices.Contains(got, "done") {
		t.Fatalf("main answered agent-1's %s %q, not done", text, got)
	}
}

// pageAgent is one agent as the joined-agents route serves it.
type pageAgent struct {
	Agent       string  `json:"agent"`
	Title       string  `json:"title"`
	JoinedAt    string  `json:"joined_at"`
	LeftAt      *string `json:"left_at"`
	LeaveReason string  `json:"leave_reason"`
}

// pageAgentsOf is the list of agents a joined-agents answer holds.
func pageAgentsOf(t *testing.T, body []byte) []pageAgent {
	t.Helper()
	var agents []pageAgent
	if err := json.Unmarshal(body, &agents); err != nil {
		t.Fatalf("the page's agents %s: %v", body, err)
	}
	return agents
}
