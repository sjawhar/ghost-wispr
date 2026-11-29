package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
)

// authLogLinesFile holds the authorization's log lines as the authorizer
// writes them, one "name<TAB>message" a line. deploy/pi/auth_report_test.sh
// builds its fixture journal from these lines alone, so a change of the
// lines' form fails this test until the file changes, and the file's change
// fails the report's test until auth-report.sh reads the new form.
const authLogLinesFile = "testdata/auth-log-lines.txt"

// TestTheAuthLogLinesAreTheReportsFixture fails if the authorizer, in observe
// mode, does not write exactly the lines of authLogLinesFile for its
// requests: the quiet and the busy hour's AUTH-COUNT; AUTH-WOULD-REFUSE for
// nobody from the tailnet and from a pod, for eleven tailnet callers of one
// route, for an unlisted account, for a member whose login the log quotes,
// and for an invalid token; and AUTH-REFUSED for nobody on /call. The table
// has no member row, so the member is refused.
func TestTheAuthLogLinesAreTheReportsFixture(t *testing.T) {
	keys := newKeyServer(t)
	log := &lockedBuffer{}
	table := testTable(false)
	table.Rows = slices.DeleteFunc(slices.Clone(table.Rows), func(r config.AuthRow) bool { return r.Kind == config.PrincipalMember })
	a := NewAuthorizer(table, testAudience, keys.validator(t), slog.New(slog.NewJSONHandler(log, nil)), time.Now)
	mux := http.NewServeMux()
	for _, pattern := range []string{"GET /call", "GET /api/status", "GET /api/sessions", "GET /api/sessions/{id}"} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	}
	h := a.Wrap(mux, mux)
	var got []string
	take := func(name string, do func()) {
		t.Helper()
		before := len(log.messages(t))
		do()
		lines := log.messages(t)[before:]
		if len(lines) != 1 {
			t.Fatalf("%s logged %q, want one line", name, lines)
		}
		got = append(got, name+"\t"+lines[0])
	}
	send := func(c caller, target string) func() {
		return func() { h.ServeHTTP(httptest.NewRecorder(), c.request(http.MethodGet, target, nil)) }
	}
	take("count-quiet", a.LogCount)
	take("would-nobody-1", send(viaServe("100.64.1.2"), "/api/status"))
	take("would-nobody-2", send(viaServe("100.64.1.3"), "/api/status"))
	take("would-nobody-pod", send(viaServe(podAddr), "/api/sessions/s1"))
	for i := 1; i <= 11; i++ {
		take(fmt.Sprintf("would-nobody-many-%02d", i), send(viaServe(fmt.Sprintf("100.64.3.%d", i)), "/api/sessions"))
	}
	take("would-account", send(viaServe("100.64.2.2").withToken(keys.rs256(t, idClaims("dev-x@example-project.iam.gserviceaccount.com"))), "/api/sessions"))
	take("would-member-quoted", send(viaServe(tailnetAddr).withLogin("o'neil smith@example.com"), "/api/status"))
	take("would-invalid", send(viaServe("100.64.4.4").withToken("not-a-token"), "/api/status"))
	take("refused-call", send(viaServe(callAddr), "/call"))
	take("count-busy", a.LogCount)

	data, err := os.ReadFile(authLogLinesFile)
	if err != nil {
		t.Fatalf("read %s: %v; the authorizer writes:\n%s", authLogLinesFile, err, strings.Join(got, "\n"))
	}
	var want []string
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimRight(line, "\n"); line != "" && !strings.HasPrefix(line, "#") {
			want = append(want, line)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s holds\n%s\nbut the authorizer writes\n%s", authLogLinesFile, strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
}

// TestTheCountIsLoggedWhenItsContextEnds fails if RunCounts ends without an
// AUTH-COUNT line of the requests since its last line: a unit's stop, as the
// nightly update's restart, would lose up to an hour of counts, and the
// observe report would read that hour as unobserved.
func TestTheCountIsLoggedWhenItsContextEnds(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		rig.authz.RunCounts(ctx, time.Hour)
		close(done)
	}()
	rig.want(t, "the Pi", thePi(), "/api/status", http.StatusOK)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the count's loop did not end with its context")
	}
	counts := withPrefix(rig.log.messages(t), "AUTH-COUNT")
	if len(counts) != 1 || !strings.HasPrefix(counts[0], "AUTH-COUNT served=pi:1,") {
		t.Fatalf("at the end of its context the count logged %q, want one AUTH-COUNT with the Pi's request", counts)
	}
}

// appMessages are the messages of the app logger's JSON lines in b
// (logging.New writes the message under "message").
func appMessages(t *testing.T, b *lockedBuffer) []string {
	t.Helper()
	var messages []string
	for line := range strings.Lines(b.String()) {
		var record struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("a log line is not JSON: %q", line)
		}
		messages = append(messages, record.Message)
	}
	return messages
}

// TestTheAuthLinesAreWrittenAtEveryLogLevel fails if a log_level, set at the
// start or changed while the unit runs, drops one kind of AUTH- line and
// keeps another: the observe report counts a day whose AUTH-COUNT lines
// cover it, so a would-refuse line dropped between two counts would read as
// a caller the table admits. The logger is the app's (logging.New on a
// level the settings change).
func TestTheAuthLinesAreWrittenAtEveryLogLevel(t *testing.T) {
	keys := newKeyServer(t)
	for _, name := range []string{"debug", "info", "warn", "error"} {
		t.Run(name, func(t *testing.T) {
			level := new(slog.LevelVar)
			level.Set(logging.ParseLevel(name))
			log := &lockedBuffer{}
			a := NewAuthorizer(testTable(false), testAudience, keys.validator(t), logging.New(log, level), time.Now)
			mux := http.NewServeMux()
			for _, pattern := range []string{"GET /call", "GET /api/status"} {
				mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			}
			h := a.Wrap(mux, mux)
			send := func(c caller, target string) {
				h.ServeHTTP(httptest.NewRecorder(), c.request(http.MethodGet, target, nil))
			}
			a.LogCount()
			level.Set(logging.ParseLevel("error")) // the highest log_level, for a while inside the hour
			send(viaServe("100.64.1.2"), "/api/status")
			level.Set(logging.ParseLevel(name))
			send(viaServe(callAddr), "/call")
			a.LogCount()
			var got []string
			for _, m := range appMessages(t, log) {
				if kind, _, _ := strings.Cut(m, " "); strings.HasPrefix(kind, "AUTH-") {
					got = append(got, kind)
				}
			}
			if want := []string{"AUTH-COUNT", "AUTH-WOULD-REFUSE", "AUTH-REFUSED", "AUTH-COUNT"}; !slices.Equal(got, want) {
				t.Errorf("at log_level %s the AUTH- lines are %q, want %q", name, got, want)
			}
		})
	}
}
