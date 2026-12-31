package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestAgentProbeStepsCarryTheMonotonicClock fails if a step line has no
// at_mono_ns on CLOCK_MONOTONIC, or loses its step or its wall time (at): the
// acceptance driver compares when the test agent received and replied with
// its own reads of that clock, which a step of the wall clock does not move.
func TestAgentProbeStepsCarryTheMonotonicClock(t *testing.T) {
	var ts unix.Timespec
	monotonic := func() int64 {
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
			t.Fatal(err)
		}
		return ts.Nano()
	}
	var out bytes.Buffer
	p := &agentProbe{out: &out}
	before := monotonic()
	p.emit("received", map[string]any{"event": "e1"})
	after := monotonic()
	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, out.Bytes())
	}
	mono, ok := line["at_mono_ns"].(float64)
	if !ok || int64(mono) < before-1_000_000 || int64(mono) > after+1_000_000 {
		t.Fatalf("at_mono_ns %v, want CLOCK_MONOTONIC between %d and %d: %s", line["at_mono_ns"], before, after, out.Bytes())
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(line["at"])); err != nil || line["step"] != "received" {
		t.Fatalf("the step line lost its step or its wall time: %s", out.Bytes())
	}
}

func TestAgentProbeRepliesToFirstMessageAndPrintsOnlyWhenAsked(t *testing.T) {
	for _, print := range []bool{false, true} {
		var output bytes.Buffer
		s := &adapterSession{id: "probe"}
		p := &agentProbe{session: s, out: &output, print: print, reply: "Ready", messages: make(chan *envoy.Message, 1), wait: time.Second}
		p.messages <- &envoy.Message{EventID: "request-1", SourceSession: "pi", Text: "private question"}
		if err := p.answer(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(s.sent) != 1 || s.sent[0].InReplyTo != "request-1" || s.sent[0].Target != "pi" || s.sent[0].Reply != envoy.ReplyNone || s.sent[0].Message != "Ready" {
			t.Fatalf("reply = %+v", s.sent)
		}
		if strings.Contains(output.String(), "private question") != print {
			t.Fatalf("print=%v output=%q", print, output.String())
		}
		var line map[string]any
		if err := json.Unmarshal(bytes.Split(output.Bytes(), []byte("\n"))[0], &line); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentProbeTellIsUnsolicited(t *testing.T) {
	var output bytes.Buffer
	s := &adapterSession{id: "probe"}
	p := &agentProbe{session: s, out: &output}
	if err := p.tell(context.Background(), "pi", "News"); err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 1 || s.sent[0].InReplyTo != "" || s.sent[0].Target != "pi" || s.sent[0].Reply != envoy.ReplyNone || s.sent[0].Message != "News" {
		t.Fatalf("tell = %+v", s.sent)
	}
}

// TestAgentProbeListenKeepsOneIdentityForTheWholeStep fails if a listening
// probe does not send each line of its input from its own session, or does
// not print each message it receives: the agent-join step joins and leaves
// from one Envoy session, so a JOIN and the LEAVE after it must carry one
// source.
func TestAgentProbeListenKeepsOneIdentityForTheWholeStep(t *testing.T) {
	var output bytes.Buffer
	s := &adapterSession{id: "probe"}
	p := &agentProbe{session: s, out: &output, print: true, messages: make(chan *envoy.Message, 4), wait: 5 * time.Second}
	if err := p.listen(context.Background(), "pi", strings.NewReader("JOIN\n\n  LEAVE  \n")); err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 2 {
		t.Fatalf("the probe sent %+v, want JOIN and LEAVE and nothing for the blank line", s.sent)
	}
	for i, want := range []string{"JOIN", "LEAVE"} {
		if s.sent[i].Message != want || s.sent[i].Target != "pi" || s.sent[i].InReplyTo != "" || s.sent[i].Reply != envoy.ReplyNone {
			t.Errorf("send %d = %+v, want %q to pi, unsolicited", i, s.sent[i], want)
		}
	}
	if s.sent[0].IdempotencyKey == s.sent[1].IdempotencyKey {
		t.Errorf("both sends carry the key %q, so Envoy would store one of them", s.sent[0].IdempotencyKey)
	}
}

// TestAgentProbeListenAnswersNoMessage fails if a listening probe replies to
// a message it receives: the step reads the unit's pointers, and a reply to
// one would reach the room as a held result.
func TestAgentProbeListenAnswersNoMessage(t *testing.T) {
	var output probeOutput
	s := &adapterSession{id: "probe"}
	p := &agentProbe{session: s, out: &output, print: true, reply: "Ready", messages: make(chan *envoy.Message, 4), wait: 5 * time.Second}
	p.messages <- &envoy.Message{EventID: "pointer-1", SourceSession: "pi", Text: "Ghost Wispr: 2 new lines"}
	input, writer := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- p.listen(context.Background(), "pi", input) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "pointer-1") {
		if time.Now().After(deadline) {
			t.Fatalf("the probe printed no received line in 5 s: %q", output.String())
		}
		time.Sleep(time.Millisecond)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 0 {
		t.Errorf("the probe answered the message with %+v, want no send", s.sent)
	}
	if !strings.Contains(output.String(), "Ghost Wispr: 2 new lines") {
		t.Errorf("the received line holds no text, so the step cannot read the pointer: %q", output.String())
	}
}

// TestAgentProbeListenReportsAnInputItCannotRead fails if a listening probe
// ends without an error when its input fails: the step that drives it would
// read the probe's exit as a clean end of its lines. The send of the first
// line holds the probe until the input has failed, so the probe finds the end
// of its input only after the failure.
func TestAgentProbeListenReportsAnInputItCannotRead(t *testing.T) {
	readFault := errors.New("read fault")
	input := &failingInput{lines: strings.NewReader("JOIN\n"), err: readFault, failed: make(chan struct{})}
	s := &holdingSession{release: input.failed}
	p := &agentProbe{session: s, out: io.Discard, messages: make(chan *envoy.Message), wait: 5 * time.Second}
	if err := p.listen(context.Background(), "pi", input); !errors.Is(err, readFault) {
		t.Fatalf("listen returned %v after its input failed with %q, want that failure", err, readFault)
	}
	if sent := s.sends(); len(sent) != 1 || sent[0].Message != "JOIN" {
		t.Fatalf("the probe sent %+v, want the JOIN before the failure", sent)
	}
}

// TestAgentProbeListenNeedsTheSessionItSendsTo fails if the usage lets a
// listening probe start with no target, or with a reply text it never uses.
func TestAgentProbeListenNeedsTheSessionItSendsTo(t *testing.T) {
	for _, args := range [][]string{
		{"agent-probe", "--listen"},
		{"agent-probe", "--listen", "--reply", "Ready", "--tell-to", "pi"},
	} {
		var out, errOut bytes.Buffer
		if code := runAgentProbeCommand(context.Background(), args, "", &out, &errOut); code != 2 {
			t.Errorf("%v gave %d, want the usage and 2: %s", args[1:], code, errOut.String())
		}
	}
}

// TestAgentProbeToldLineNamesTheEventItSent fails if a told line does not
// carry the event id the hub gave that message: the unheard-notice step finds
// the replies to its message by that id, so a missing or wrong id hides the
// reply or counts another message as one.
func TestAgentProbeToldLineNamesTheEventItSent(t *testing.T) {
	var output bytes.Buffer
	s := &numberingSession{}
	p := &agentProbe{session: s, out: &output, messages: make(chan *envoy.Message, 4), wait: 5 * time.Second}
	if err := p.listen(context.Background(), "pi", strings.NewReader("first\nsecond\n")); err != nil {
		t.Fatal(err)
	}
	if err := p.tell(context.Background(), "pi", "third"); err != nil {
		t.Fatal(err)
	}
	var events []any
	for _, line := range probeLines(t, output.Bytes()) {
		if line["step"] == "told" {
			events = append(events, line["event"])
		}
	}
	if fmt.Sprint(events) != "[event-1 event-2 event-3]" {
		t.Fatalf("told lines name the events %v, want event-1, event-2 and event-3, one for each send: %s", events, output.Bytes())
	}
}

// TestAgentProbeReceivedLineNamesTheEventItRepliesTo fails if a received line
// does not carry in_reply_to, or carries it with another value than the
// message's: the unheard-notice step counts a reply by it, and reads a line
// with no in_reply_to as a build that cannot show which message it answers.
func TestAgentProbeReceivedLineNamesTheEventItRepliesTo(t *testing.T) {
	var output bytes.Buffer
	p := &agentProbe{out: &output}
	p.emitReceived(&envoy.Message{EventID: "notice-1", SourceSession: "pi", InReplyTo: "event-1", Text: "private notice"})
	p.emitReceived(&envoy.Message{EventID: "pointer-1", SourceSession: "pi", Text: "private pointer"})
	lines := probeLines(t, output.Bytes())
	if len(lines) != 2 {
		t.Fatalf("want two received lines: %s", output.Bytes())
	}
	for i, want := range []string{"event-1", ""} {
		got, ok := lines[i]["in_reply_to"]
		if !ok || got != want {
			t.Errorf("received line %d has in_reply_to %v (present %v), want %q: %s", i, got, ok, want, output.Bytes())
		}
	}
	if strings.Contains(output.String(), "private") {
		t.Errorf("a probe that does not print wrote a message's text: %s", output.Bytes())
	}
}

// probeLines parses each line the probe wrote.
func probeLines(t *testing.T, out []byte) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		var line map[string]any
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		lines = append(lines, line)
	}
	return lines
}

// probeOutput is the buffer the probe's goroutine writes and a test reads.
type probeOutput struct{ lockedBuffer }

func (b *probeOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// failingInput reads lines and then fails with err where they end, and closes
// failed when it does.
type failingInput struct {
	lines  io.Reader
	err    error
	failed chan struct{}
	once   sync.Once
}

func (r *failingInput) Read(b []byte) (int, error) {
	n, err := r.lines.Read(b)
	if errors.Is(err, io.EOF) {
		r.once.Do(func() { close(r.failed) })
		return n, r.err
	}
	return n, err
}

// holdingSession holds each send until release is closed, and 20 ms past it:
// what the probe's reader does after the input fails waits on nothing, so it
// is done before the send returns.
type holdingSession struct {
	adapterSession
	release chan struct{}
}

func (s *holdingSession) Send(ctx context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	<-s.release
	time.Sleep(20 * time.Millisecond)
	return s.adapterSession.Send(ctx, r)
}

// numberingSession gives each send its own event id, event-1 first, as the
// hub gives each message its own.
type numberingSession struct{ adapterSession }

func (s *numberingSession) Send(ctx context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	result, err := s.adapterSession.Send(ctx, r)
	result.EventID = fmt.Sprintf("event-%d", len(s.sends()))
	return result, err
}
