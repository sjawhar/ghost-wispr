package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestMainListsTheAgentsOfAMeetingOnItsPage fails if main builds its server
// with no roster hook (server.ControlHooks.JoinedAgents, joinedAgentsOf): the
// route answers 500 for a unit with no hook, so every meeting's page would
// say its agents could not be read. Every other test of the page builds its
// hooks itself, so a line that main dropped passes them all. This test runs
// main in a process of its own, as TestMainGivesItsRosterToTheVoiceAndItsLink
// does, and reaches it as agents and a reader do: agent-1 and agent-2 join
// through the unit's Envoy session, agent-1 leaves, and the meeting's page is
// read through the unit's API. The page lists agent-1 with the title Envoy
// gives it, then with its leave time and the reason "leave message".
//
// It fails too if main does not send an open page the /ws event
// joined_agents_updated (storage.SetJoinedAgentsChanged) after agent-1's
// JOIN, after its LEAVE, and at the meeting's end, which ends agent-2's join:
// an open page reads its list again at that event and at no other time.
//
// The unit keeps no meeting with fewer lines than one
// (min_session_segments), so the end discards this meeting, which stored
// none, and its page must then be gone: a discarded recorder session has no
// page (R2).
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
	// The unit's Envoy session subscribes before it is open, and a JOIN that
	// arrives in between finds no session to read the agent's title through:
	// the join is stored with no title, which a later read fills in, as
	// designed. The first read of the page below wants the title, so the
	// agents speak only once the session is open.
	unit.waitFor(t, "the unit's Envoy session to open", func() bool {
		return strings.Contains(unit.out.String(), "envoy: session is open")
	})
	events := unit.watchEvents(t)
	id := unit.startMeeting(t)
	page := "/api/sessions/" + id + "/joined-agents"

	before := events.countOf(id)
	unit.tell(t, nats, subject, "agent-1", "JOIN")
	status, body, err := unit.call(http.MethodGet, page)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET %s after agent-1's JOIN = %d %s (%v), want 200: main gives its server no roster hook", page, status, body, err)
	}
	agents := pageAgentsOf(t, body)
	if len(agents) != 1 || agents[0].Agent != "agent-1" || agents[0].Title != "Title of agent-1" || agents[0].JoinedAt == "" || agents[0].LeftAt != nil {
		t.Fatalf("the page of %s lists %s after agent-1's JOIN, want agent-1 alone, titled %q, joined and not left", id, body, "Title of agent-1")
	}
	events.waitMore(t, unit, id, before, "agent-1's JOIN")

	before = events.countOf(id)
	unit.tell(t, nats, subject, "agent-2", "JOIN")
	unit.waitFor(t, "the page of "+id+" to list agent-2", func() bool {
		status, body, err := unit.call(http.MethodGet, page)
		return err == nil && status == http.StatusOK && len(pageAgentsOf(t, body)) == 2
	})
	// The events count by session, so agent-2's JOIN event must be in before
	// the count the LEAVE is checked against is taken: arriving late, it
	// would stand for a LEAVE that sent none.
	events.waitMore(t, unit, id, before, "agent-2's JOIN")

	before = events.countOf(id)
	unit.tell(t, nats, subject, "agent-1", "LEAVE")
	unit.waitFor(t, "the page of "+id+" to show agent-1's leave", func() bool {
		status, body, err := unit.call(http.MethodGet, page)
		if err != nil || status != http.StatusOK {
			return false
		}
		for _, a := range pageAgentsOf(t, body) {
			if a.Agent == "agent-1" {
				return a.LeftAt != nil && a.LeaveReason == "leave message"
			}
		}
		return false
	})
	events.waitMore(t, unit, id, before, "agent-1's LEAVE")

	before = events.countOf(id)
	unit.stopMeeting(t)
	events.waitMore(t, unit, id, before, "the meeting's end, which ends agent-2's join")
	unit.waitFor(t, "the page of "+id+", discarded at its end with no line, to be gone", func() bool {
		status, body, err := unit.call(http.MethodGet, page)
		return err == nil && status == http.StatusNotFound && strings.Contains(string(body), "discarded")
	})
}

// tell delivers text from agent to the unit's Envoy session on subject, and
// waits for the unit to answer it done.
func (u *mainChild) tell(t *testing.T, nats *relayNATS, subject, agent, text string) {
	t.Helper()
	reply := nats.deliver(t, subject, agent, text)
	u.waitFor(t, "the unit's answer to "+agent+"'s "+text, func() bool { return answered(nats.answersTo(reply)) })
	if got := nats.answersTo(reply); !slices.Contains(got, "done") {
		t.Fatalf("main answered %s's %s %q, not done", agent, text, got)
	}
}

// pageEvents counts the /ws events joined_agents_updated that the unit sent
// an open page, by the session each names.
type pageEvents struct {
	mu    sync.Mutex
	count map[string]int
}

// watchEvents opens the unit's /ws as a page does and counts its
// joined_agents_updated events until the test ends. It returns once the unit
// said the socket is connected: the unit subscribes the socket to its events
// before it says so, so no event sent after the return is lost.
func (u *mainChild) watchEvents(t *testing.T) *pageEvents {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+u.addr+"/ws", nil)
	if err != nil {
		t.Fatalf("open the unit's /ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(testWait))
	for connected := false; !connected; {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("the unit's /ws said no connection frame: %v", err)
		}
		var frame struct {
			Type string `json:"type"`
		}
		connected = json.Unmarshal(data, &frame) == nil && frame.Type == "connection"
	}
	_ = conn.SetReadDeadline(time.Time{})
	events := &pageEvents{count: map[string]int{}}
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var event struct {
				Type      string `json:"type"`
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(data, &event) == nil && event.Type == "joined_agents_updated" {
				events.mu.Lock()
				events.count[event.SessionID]++
				events.mu.Unlock()
			}
		}
	}()
	return events
}

func (e *pageEvents) countOf(sessionID string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.count[sessionID]
}

// waitMore waits until the unit has sent an event for sessionID beyond the
// before it had sent when what was done.
func (e *pageEvents) waitMore(t *testing.T, u *mainChild, sessionID string, before int, what string) {
	t.Helper()
	u.waitFor(t, "a joined_agents_updated event for "+sessionID+" after "+what, func() bool {
		return e.countOf(sessionID) > before
	})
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
