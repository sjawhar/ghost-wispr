//go:build callfault

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// mainDelegationScope is the delegated scope that settingsFromEnv reads from
// mainTestEnv: BRIDGE_DELEGATION_SCOPE, which the callfault build requires
// (the sign-in contract, section 1).
const mainDelegationScope = "https://www.googleapis.com/auth/meetings.space.created"

// mainMeasureSocketAnswer is serveBridge's answer to a POST at measure_bot's
// socket path: 405, as the callfault build mounts that socket there for GET
// alone.
const mainMeasureSocketAnswer = http.StatusMethodNotAllowed

// faultLog is a botLogs read by severity too.
type faultLog struct{ botLogs }

func (l *faultLog) logger() *slog.Logger { return newLogger(l, "bridge", slog.LevelDebug) }

// faultLine is one line of a faultLog: its severity, its message, and the
// line whole.
type faultLine struct {
	Severity, Message, Raw string
}

func (l *faultLog) lines(t *testing.T) []faultLine {
	t.Helper()
	var out []faultLine
	for raw := range strings.Lines(l.String()) {
		var rec struct{ Severity, Message string }
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", raw, err)
		}
		out = append(out, faultLine{Severity: rec.Severity, Message: rec.Message, Raw: raw})
	}
	return out
}

// waitLines waits, in real time, until at least n lines begin with
// prefix, and gives them.
func (l *faultLog) waitLines(t *testing.T, prefix string, n int) []faultLine {
	t.Helper()
	var got []faultLine
	clockWaitFor(t, func() bool {
		got = got[:0]
		for _, line := range l.lines(t) {
			if strings.HasPrefix(line.Message, prefix) {
				got = append(got, line)
			}
		}
		return len(got) >= n
	}, "%d log lines that begin with %q", n, prefix)
	return got
}

// faultNoMeetURL fails the test when a log line holds the run spec's Meet
// link: a bridge line holds only counts, ids, times and states (C9).
func faultNoMeetURL(t *testing.T, l *faultLog) {
	t.Helper()
	for _, line := range l.lines(t) {
		if strings.Contains(line.Raw, strings.TrimPrefix(faultMeetURL, "https://")) {
			t.Fatalf("a log line holds the Meet link: %s", line.Raw)
		}
	}
}

// faultRun is one run of the callfault build's applyRunSpec: the deps it
// set, its fake clock, its log, the exits it asked for, and its answer.
type faultRun struct {
	deps  bridgeDeps
	clock *fakeClock
	log   *faultLog
	exits chan int
	stop  bool
	err   error
}

// faultApply runs applyRunSpec on s and env with a fake clock at faultStart,
// and, unless env names one, an exit that the test reads.
func faultApply(t *testing.T, s *settings, env faultEnv) *faultRun {
	t.Helper()
	return faultApplyAt(t, faultStart, s, env)
}

// faultApplyAt is faultApply for a bridge that starts at start.
func faultApplyAt(t *testing.T, start time.Time, s *settings, env faultEnv) *faultRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &faultRun{clock: newFakeClock(start), log: &faultLog{}, exits: make(chan int, 1)}
	r.deps = bridgeDeps{Clock: r.clock, Log: r.log.logger()}
	if env.exit == nil {
		env.exit = func(code int) { r.exits <- code }
	}
	r.stop, r.err = applyRunSpec(ctx, s, &r.deps, env)
	return r
}

// The fault exit_bridge ends the bridge's process fault_after_s after its
// start, and not before (c-cloudrun-first reads the instance id that the
// next start logs).
func TestExitBridgeEndsTheProcessAfterFaultAfterS(t *testing.T) {
	spec := faultSpec(faultStart.Add(time.Hour), "exit_bridge")
	spec["fault_after_s"] = 600
	r := faultApply(t, &settings{RunSpecFile: faultWriteSpec(t, spec)}, faultEnv{})
	if r.stop || r.err != nil {
		t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil", r.stop, r.err)
	}

	next, ok := r.clock.Next()
	if !ok || !next.Equal(faultStart.Add(600*time.Second)) {
		t.Fatalf("the clock's next waiter is at %v (%v), want the start + 600 s", next, ok)
	}
	r.clock.Advance(599 * time.Second)
	select {
	case code := <-r.exits:
		t.Fatalf("the bridge exited with %d at 599 s", code)
	default:
	}
	r.clock.Advance(time.Second)
	select {
	case code := <-r.exits:
		if code != 1 {
			t.Fatalf("the bridge exited with %d, want 1", code)
		}
	case <-time.After(clockWaitLimit):
		t.Fatal("the bridge did not exit at 600 s")
	}
	lines := r.log.waitLines(t, "FAULT exit_bridge", 1)
	if lines[0].Message != "FAULT exit_bridge after_s=600" || lines[0].Severity != "ERROR" {
		t.Fatalf("exit line = %s %q, want ERROR %q", lines[0].Severity, lines[0].Message, "FAULT exit_bridge after_s=600")
	}
}

// The exit of exit_bridge is fault_after_s after the bridge's start, the
// reading against which readRunSpec judged the run spec: a time, not a span
// from a later point. With a clock that moves 1 s right after each reading
// (steppingClock), the exit still waits until the start + 600 s, not 601 s.
// Control: the exit made as a span from its own call again fails it.
func TestExitBridgeKeepsItsTimeWhenTheClockMoves(t *testing.T) {
	spec := faultSpec(faultStart.Add(time.Hour), "exit_bridge")
	spec["fault_after_s"] = 600
	clk := newFakeClock(faultStart)
	log := &faultLog{}
	deps := bridgeDeps{Clock: &steppingClock{fakeClock: clk, step: time.Second}, Log: log.logger()}
	stop, err := applyRunSpec(t.Context(), &settings{RunSpecFile: faultWriteSpec(t, spec)}, &deps, faultEnv{exit: func(int) {}})
	if stop || err != nil {
		t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil", stop, err)
	}
	if next, ok := clk.Next(); !ok || !next.Equal(faultStart.Add(600*time.Second)) {
		t.Fatalf("the exit waits until the start + %v (%v), want + 600 s", next.Sub(faultStart), ok)
	}
}

// Each of the faults that change the bot's life sets its own flag of
// faultSet and no other; every run spec sets LeaveAt to its end time, and
// UseLogin to its use_login, on by default (the sign-in contract, section
// 3); and none of them starts a probe or an exit.
func TestEachBotFaultSetsOnlyItsFlag(t *testing.T) {
	end := faultStart.Add(90 * time.Minute)
	for _, tc := range []struct {
		fault    string
		useLogin any // the run spec's use_login; nil: none
		want     faultSet
	}{
		{"", nil, faultSet{LeaveAt: end, UseLogin: true}},
		{"", false, faultSet{LeaveAt: end}},
		{"", true, faultSet{LeaveAt: end, UseLogin: true}},
		{"chat_check_always_passes", nil, faultSet{ChatCheckAlwaysPasses: true, LeaveAt: end, UseLogin: true}},
		{"notice_join_only", nil, faultSet{NoticeJoinOnly: true, LeaveAt: end, UseLogin: true}},
		{"long_lines", false, faultSet{LongLines: true, LeaveAt: end}},
	} {
		t.Run(fmt.Sprintf("fault=%s use_login=%v", tc.fault, tc.useLogin), func(t *testing.T) {
			var faults []string
			if tc.fault != "" {
				faults = []string{tc.fault}
			}
			spec := faultSpec(end, faults...)
			if tc.useLogin != nil {
				spec["use_login"] = tc.useLogin
			}
			r := faultApply(t, &settings{RunSpecFile: faultWriteSpec(t, spec)}, faultEnv{})
			if r.stop || r.err != nil {
				t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil", r.stop, r.err)
			}
			if r.deps.Faults != tc.want {
				t.Fatalf("faults = %+v, want %+v", r.deps.Faults, tc.want)
			}
			if r.deps.Link != nil {
				t.Fatalf("link = %v, want none: only fake_pi links in slice 3", r.deps.Link)
			}
			if next, ok := r.clock.Next(); ok {
				t.Fatalf("a waiter on the clock at %v: only exit_bridge and fake_pi wait", next)
			}
			lines := r.log.lines(t)
			if len(lines) != 1 || !strings.HasPrefix(lines[0].Message, "RUN-SPEC faults=") {
				t.Fatalf("log = %v, want the one RUN-SPEC line", lines)
			}
		})
	}
}

// faultAccountMetadata is Cloud Run's metadata server for the instance id;
// it answers 404 to a read of the instance's account, which the delegation's
// probe makes first, and counts those reads. It gives its URL.
func faultAccountMetadata(t *testing.T, instance string) (string, func() int) {
	t.Helper()
	var mu sync.Mutex
	accountReads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Metadata-Flavor") != "Google":
			http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
		case r.URL.Path == "/computeMetadata/v1/instance/id":
			_, _ = fmt.Fprint(w, instance)
		case r.URL.Path == "/computeMetadata/v1/instance/service-accounts/default/email":
			mu.Lock()
			accountReads++
			mu.Unlock()
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() int {
		mu.Lock()
		defer mu.Unlock()
		return accountReads
	}
}

// A test bridge that starts with a run spec whose end time has passed makes
// no bot and no link, so a count set to 1 by hand replays nothing (spec, "The
// test pool"); it stays up, idle, until its context ends, and calls nothing
// outside the instance: no delegation probe. It still logs BRIDGE-START with
// its instance first, which c-cloudrun-first reads. The control, the same
// start with an end time ahead, makes the run spec's bot through the fake
// Pi, logs BRIDGE-START once, and probes its delegation once, reading the
// instance's account from the bridge's metadata URL: so the test sees a bot,
// a link and a probe when there is one.
func TestAnExpiredRunSpecMakesNoBotAndNoLink(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  time.Time
		bot  bool
	}{
		{"an end time ahead (control)", faultStart.Add(time.Hour), true},
		{"an end time that passed", faultStart.Add(-time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newFakeClock(faultStart)
			api := newFakeAttendee(clk)
			log := &faultLog{}
			md, accountReads := faultAccountMetadata(t, "faultinstance7")
			s := settings{RunSpecFile: faultWriteSpec(t, faultSpec(tc.end, "fake_pi")), BridgeKey: []byte("bridge-key"),
				MetadataURL: md, DelegationScope: mainDelegationScope, CalendarUser: dwdBotUser}
			deps := bridgeDeps{API: api, Clock: clk, Log: log.logger(), Sockets: &botSockets{}}
			probes := func() []string {
				var out []string
				for _, l := range log.lines(t) {
					if strings.HasPrefix(l.Message, "DELEGATION-SCOPE ") {
						out = append(out, l.Message)
					}
				}
				return out
			}

			b := faultStartBridge(t, &s, &deps)
			if tc.bot {
				clockWaitFor(t, func() bool { return len(api.createdSettings()) == 1 }, "the run spec's bot")
				clockWaitFor(t, func() bool { return len(probes()) > 0 }, "the delegation's probe")
			}
			b.stillRunning(t)
			if err := b.stop(t); err != nil {
				t.Fatalf("startBridge: %v", err)
			}

			created := api.createdSettings()
			if !tc.bot {
				if len(created) != 0 || len(api.allCalls()) != 0 || deps.Link != nil {
					t.Fatalf("an expired run spec: bots %+v, Attendee calls %v, link %v; want none", created, api.allCalls(), deps.Link)
				}
				if n := accountReads(); n != 0 {
					t.Fatalf("an expired run spec read the instance's account %d times: it probed the delegation", n)
				}
				lines := log.lines(t)
				if len(lines) != 2 || lines[0].Message != "BRIDGE-START instance=faultinstance7" || lines[1].Message != "RUN-SPEC-REFUSED reason=expired" {
					t.Fatalf("log = %v, want BRIDGE-START with the instance, then RUN-SPEC-REFUSED reason=expired", lines)
				}
				return
			}
			if p := probes(); len(p) != 1 || !strings.HasPrefix(p[0], "DELEGATION-SCOPE meetings.space.created=refused:") || accountReads() == 0 {
				t.Fatalf("probes %q after %d reads of the account at the bridge's metadata URL; want one, refused, after a read there", p, accountReads())
			}
			if _, ok := deps.Link.(*fakePi); !ok {
				t.Fatalf("link = %#v, want the fake Pi", deps.Link)
			}
			if len(created) != 1 || created[0].MeetingURL != faultMeetURL || created[0].BotName != "Ghost Wispr test (recording)" {
				t.Fatalf("bots made = %+v, want one bot of the run spec's Meet link named by the fake Pi", created)
			}
			var msgs []string
			for _, l := range log.lines(t) {
				msgs = append(msgs, l.Message)
			}
			if len(msgs) == 0 || msgs[0] != "BRIDGE-START instance=faultinstance7" || botLifeStartLines(msgs) != 1 {
				t.Fatalf("log = %q, want BRIDGE-START with the instance first and once", msgs)
			}
			faultNoMeetURL(t, log)
		})
	}
}

// C8's alert_lines_once gives c-alerts (4) one line for each of two alerts
// in a test pool run: the first webhook is refused as if its signature were
// wrong, with one marked WEBHOOK-REFUSED reason=signature line at WARNING,
// and the bridge writes one marked POOL-PATCH-FAILED count=0 status=403
// permission=fault line at ERROR. Attendee's retry of the refused delivery,
// correctly signed, is taken. Control: a run without the fault takes the
// first delivery, and writes neither line.
func TestAlertLinesOnceRefusesOneWebhookAndWritesOnePatchLine(t *testing.T) {
	const (
		refused = "WEBHOOK-REFUSED reason=signature"
		patch   = "POOL-PATCH-FAILED count=0 status=403 permission=fault"
	)
	// run applies a run spec of faults with the webhook receiver in the
	// bridge's deps, then posts one webhook, correctly signed, and Attendee's
	// retry of it. It gives each post's status, the webhooks the receiver
	// took, and the run's log.
	run := func(t *testing.T, faults ...string) ([]int, int, *faultLog) {
		t.Helper()
		log := &faultLog{}
		events := make(chan webhookEvent, 4)
		recv, err := newWebhookReceiver(webhookTestSecret, events, log.logger())
		if err != nil {
			t.Fatal(err)
		}
		deps := bridgeDeps{Clock: newFakeClock(faultStart), Log: log.logger(), Receiver: recv}
		s := settings{RunSpecFile: faultWriteSpec(t, faultSpec(faultStart.Add(time.Hour), faults...))}
		if stop, err := applyRunSpec(t.Context(), &s, &deps, faultEnv{exit: func(int) { t.Error("the bridge exited") }}); stop || err != nil {
			t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil", stop, err)
		}
		body, signature := webhookSignedLog(t, "alert-lines-once")
		var codes []int
		for range 2 {
			codes = append(codes, webhookPost(t, recv, body, signature))
		}
		return codes, len(webhookTaken(events)), log
	}
	// count gives how many of the log's lines have the message msg, and fails
	// the test when one of them is not a marked bridge line at severity.
	count := func(t *testing.T, log *faultLog, msg, severity string) int {
		t.Helper()
		n := 0
		for _, line := range log.lines(t) {
			if line.Message != msg {
				continue
			}
			n++
			var m map[string]any
			if err := json.Unmarshal([]byte(line.Raw), &m); err != nil {
				t.Fatalf("a line is not one JSON object: %s", line.Raw)
			}
			if err := loglineMark(m, "bridge"); err != nil || line.Severity != severity {
				t.Errorf("the line %q = %s, want a marked bridge line at %s (%v)", msg, line.Raw, severity, err)
			}
		}
		return n
	}
	t.Run("alert_lines_once", func(t *testing.T) {
		codes, taken, log := run(t, "alert_lines_once")
		if want := []int{http.StatusUnauthorized, http.StatusOK}; !slices.Equal(codes, want) || taken != 1 {
			t.Fatalf("the delivery and its retry answered %v, %d taken; want %v, 1: the first refused as unsigned, the retry taken", codes, taken, want)
		}
		if n := count(t, log, refused, "WARNING"); n != 1 {
			t.Fatalf("%q lines = %d, want 1", refused, n)
		}
		if n := count(t, log, patch, "ERROR"); n != 1 {
			t.Fatalf("%q lines = %d, want 1", patch, n)
		}
	})
	t.Run("no fault (control)", func(t *testing.T) {
		codes, taken, log := run(t)
		if want := []int{http.StatusOK, http.StatusOK}; !slices.Equal(codes, want) || taken != 1 {
			t.Fatalf("the delivery and its retry answered %v, %d taken; want %v, 1: the first taken, the retry a repeat", codes, taken, want)
		}
		for _, msg := range []string{refused, patch} {
			for _, line := range log.lines(t) {
				if strings.HasPrefix(line.Message, strings.Fields(msg)[0]) {
					t.Fatalf("a run without the fault wrote %s", line.Raw)
				}
			}
		}
	})
}
