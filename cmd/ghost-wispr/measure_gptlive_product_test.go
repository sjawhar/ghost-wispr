package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// productConfig is a unit config with Dispatch and Envoy, so that its function set declares every
// function (TestTheUnitDeclaresEveryFunctionForEachVoice), and its speaker off, so that nothing
// reads Dispatch's project keys.
func productConfig() config.Config {
	cfg := geminiKeyConfig("test")
	cfg.Voice.Engine, cfg.DispatchToken, cfg.Voice.DispatchURL, cfg.Voice.EnvoyURL = config.VoiceEngineGPTLive, "dispatch-token", "https://dispatch.example.test", "https://envoy.example.test"
	cfg.SpeakerEnabled = false
	return cfg
}

// productRun runs the instrument once over GPT-Live's test server, with -product as product says,
// on 1-list.wav, 2-back.wav and 3-list.wav, each answered with plainAnswer(4), and returns the
// session's session.start, the client events after it but its audio, in order, and the report.
// With call, the server, once the session starts and before its stream does, has GPT-Live call
// transcript in a delegation: the stream's first delta and the call, sent at one instant, would
// reach the run in either order. Call it in a testing/synctest bubble (liveRun), which product
// was made in.
func productRun(t *testing.T, product *timelineProduct, call bool) (start gptlivetest.ClientEvent, events []gptlivetest.ClientEvent, report string) {
	t.Helper()
	dir := writeQuestions(t, []string{"1-list.wav", "2-back.wav", "3-list.wav"}, 400)
	writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
	o := liveOptions(t, dir)
	o.product, o.playRate = product, timelineQuestionRate*liveSpeed
	server := gptlivetest.NewMemServer(t)
	var stdout, stderr strings.Builder
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runTimeline(t.Context(), o, fakeLiveBackends(server, newFakeListen(t), liveSpeed), &stdout, &stderr)
	}()
	conn := server.Connection(t)
	start = conn.Start(t)
	if call {
		conn.DelegationCreated("delegation-1", "response-1")
		conn.ResponseCreated("delegation-1", "response-1")
		conn.FunctionCall("delegation-1", "call-1", "transcript", json.RawMessage(`{}`))
	}
	streamLive(t, conn, liveSpeed)
	var mu sync.Mutex
	heard, closed := make(chan int, 8), make(chan struct{})
	go speakAnswersSeeing(t, conn, func(int) *liveAnswer { return plainAnswer(4) }, heard, closed, func(e gptlivetest.ClientEvent) {
		if e.Type != gptlivetest.SessionAudioAppend {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}
	})
	select {
	case <-finished:
	case <-time.After(90 * time.Second):
		t.Fatal("the run did not end")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the run ended without closing its session")
	}
	mu.Lock()
	defer mu.Unlock()
	return start, events, stdout.String() + stderr.String()
}

// sessionSteps is the mutes, unmutes, contexts (with their text) and close in events, in order.
func sessionSteps(events []gptlivetest.ClientEvent) []string {
	var steps []string
	for i := range events {
		e := &events[i]
		switch e.Type {
		case gptlivetest.SessionMute:
			steps = append(steps, "mute")
		case gptlivetest.SessionUnmute:
			steps = append(steps, "unmute")
		case gptlivetest.SessionThinking:
			steps = append(steps, "context: "+e.Content)
		case gptlivetest.SessionClose:
			steps = append(steps, "close")
		}
	}
	return steps
}

// TestTheProductModeOpensSessionsAsTheUnitDoes fails if -product does not open GPT-Live as the
// unit's voice loop does: its session.start must declare the functions the unit's function set
// declares for the same config (voiceFunctions over the unit's own record and state), as
// delegation tools beside web_search, and seed the session with the room's words of the question
// about to play (Deepgram's for its clip: "w200" for the test's tone); the session must be told at
// its open and at each wake that no earlier result is held, muted once an answer no back question
// follows has had 10 s with no loud frame, and unmuted at the next question, with no mute between
// a question and the back question after it; and a call GPT-Live makes must be answered refused,
// with nothing run. The control, without -product, declares no function and sends no seed, and
// unmutes its session once, as before -product: the default mode is unchanged. Either way the
// report gives each answer's pacing.
func TestTheProductModeOpensSessionsAsTheUnitDoes(t *testing.T) {
	runParallel(t)
	cfg := productConfig()
	logger := slog.New(slog.DiscardHandler)
	var want []string
	for _, f := range voiceFunctions(unitDispatch(&cfg, logger), voiceStore(t), nil, unitState{}, newUnitAgents(&cfg, &envoyLifetime{}, logger)).Functions() {
		want = append(want, f.Name)
	}
	if len(want) != 14 {
		t.Fatalf("control: the unit's function set for the config declares %v, want all 14 functions", want)
	}
	declared := func(start gptlivetest.ClientEvent) (functions []string, webSearch bool) {
		for _, tool := range start.Session.Delegation.Responses.Tools {
			switch tool.Type {
			case "function":
				functions = append(functions, tool.Name)
			case "web_search":
				webSearch = true
			}
		}
		return functions, webSearch
	}
	pacing := []string{"\npacing 1-list.wav (list): text ", "\npacing 2-back.wav (back): text ", "\npacing 3-list.wav (list): text ", "\npacing list: 2 answers; audio after the last text median "}

	t.Run("-product", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start, events, report := productRun(t, timelineProductFor(t.Context(), &cfg, logger), true)
			if functions, web := declared(start); !slices.Equal(functions, want) || !web {
				t.Errorf("session.start declares %v (web_search %v), want the unit's %v and web_search", functions, web, want)
			}
			seeded := slices.ContainsFunc(start.Session.Input, func(in gptlivetest.Input) bool { return strings.Contains(in.Text, "w200") })
			if !seeded {
				t.Errorf("session.start's input %+v holds no seed with the question's words, w200", start.Session.Input)
			}
			held := "context: " + voice.HeldResultsContext(nil)
			if got, wantSteps := sessionSteps(events), []string{held, "mute", "unmute", held, "mute", "close"}; !reflect.DeepEqual(got, wantSteps) {
				t.Errorf("the session's steps are %q, want %q", got, wantSteps)
			}
			refused := slices.ContainsFunc(events, func(e gptlivetest.ClientEvent) bool {
				return e.Type == gptlivetest.ResponseItemCreate && e.Item.CallID == "call-1" && strings.Contains(e.Item.Output, timelineRefusal)
			})
			if !refused || !strings.Contains(report, "refused GPT-Live's call of transcript") {
				t.Errorf("the call of transcript was not answered refused:\n%s", report)
			}
			if line := "\nsessions: opened as the unit opens them (-product): 14 functions declared (" + strings.Join(want, ", ") + ")"; !strings.Contains(report, line) {
				t.Errorf("the report lacks %q:\n%s", line, report)
			}
			for _, line := range pacing {
				if !strings.Contains(report, line) {
					t.Errorf("the report lacks %q:\n%s", line, report)
				}
			}
		})
	})
	t.Run("control: without -product", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start, events, report := productRun(t, nil, false)
			if functions, web := declared(start); len(functions) != 0 || !web {
				t.Errorf("session.start declares %v (web_search %v), want web_search alone", functions, web)
			}
			if len(start.Session.Input) != 0 {
				t.Errorf("session.start's input is %+v, want no seed", start.Session.Input)
			}
			if got, wantSteps := sessionSteps(events), []string{"unmute", "close"}; !reflect.DeepEqual(got, wantSteps) {
				t.Errorf("the session's steps are %q, want %q", got, wantSteps)
			}
			if line := "\nsessions: opened with no functions and no seed, unmuted once (without -product)\n"; !strings.Contains(report, line) {
				t.Errorf("the report lacks %q:\n%s", line, report)
			}
			for _, line := range pacing {
				if !strings.Contains(report, line) {
					t.Errorf("the report lacks %q:\n%s", line, report)
				}
			}
		})
	})
}

// TestPacingSeesAnAnswersAudioPastItsText fails if the report's pacing does not count an answer
// whose loud audio came more than G-b's 1,860 ms after its latest text (a late word, 2,400 ms
// after its fragment) as one past the guard, with its words G-b made unknown, or counts an
// answer whose audio kept up with its text, the control, as one.
func TestPacingSeesAnAnswersAudioPastItsText(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		answer *liveAnswer
		want   string
	}{
		{"a late word", &liveAnswer{words: 10, late: 5, reset: -1}, "; 1 answers with a loud frame more than 1860 ms after the latest text, which G-b fired on;"},
		{"control: no late word", plainAnswer(10), "; 0 answers with a loud frame more than 1860 ms after the latest text, which G-b fired on;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := writeQuestions(t, []string{"1-list.wav"}, 400)
				writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
				_, report, _ := liveRun(t, liveOptions(t, dir), newFakeListen(t), func(q int) *liveAnswer {
					if q == 1 {
						return tc.answer
					}
					return nil
				})
				line := ""
				for _, l := range strings.Split(report, "\n") {
					if strings.HasPrefix(l, "pacing list: ") {
						line = l
					}
				}
				if !strings.Contains(line, tc.want) {
					t.Fatalf("the kind's pacing is %q, want %q:\n%s", line, tc.want, report)
				}
				guarded := !strings.Contains(line, "; G-b 0 of ")
				if late := tc.answer.late >= 0; late != guarded {
					t.Errorf("a late word %v, yet the kind's pacing says G-b made words unknown %v:\n%s", late, guarded, line)
				}
			})
		})
	}
}

// TestARefusalWhoseContinuationFailedIsPrinted fails if -product does not print the call it
// refused before a session that ended with an error, or if it says that the refusal failed. Once
// the output went, GPT-Live's Answer gives no error: a failed response.create after it only ends
// the session, in the refusal's Answer when the call's response is complete by then, else once it
// is. The run cannot tell that from another error right before the end, so the line says what came
// in which order, the same for each. A second call, of another response, can wait behind the
// first: its refusal fails with an error of its own, and the first one's line must still come.
// Control: a session that ended without an error prints no such line.
func TestARefusalWhoseContinuationFailedIsPrinted(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		fail   bool                    // the write of response.create fails
		late   bool                    // the call's response completes only after its refusal's Answer returned
		second bool                    // a second call waits behind the first
		end    func(*gptlivetest.Conn) // ends the session when the response.create went
		want   string                  // the error right before the session's end, "" for none
	}{
		{name: "the continuation's write failed", fail: true, want: errContinuationWrite.Error()},
		{name: "the continuation's write failed, and a second call waits", fail: true, second: true, want: errContinuationWrite.Error()},
		{name: "the continuation's write failed after the answer returned", fail: true, late: true, want: errContinuationWrite.Error()},
		{name: "the continuation went, and the connection was lost after it", end: (*gptlivetest.Conn).Drop, want: gptlive.ErrDisconnected.Error()},
		{name: "the continuation went, and an error the session lived past came before its close", end: func(c *gptlivetest.Conn) {
			c.Error("recoverable_notice")
			c.SessionClosed()
		}, want: "gptlive: backend recoverable_notice"},
		{name: "control: the continuation went, and the session closed without an error", end: (*gptlivetest.Conn).SessionClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := gptlivetest.NewMemServer(t)
				barrier := make(chan struct{})
				traced := sync.OnceFunc(func() { close(barrier) })
				v, err := gptlive.New(&gptlive.Config{URL: server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2",
					Token: func(context.Context) (string, error) { return "access-token", nil },
					Trace: func(e gptlive.TraceEvent) {
						if strings.Contains(string(e.Event), "session.usage.updated") {
							traced()
						}
					},
					Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
						conn, err := server.Dial()(ctx, network, address)
						if err != nil || !tc.fail {
							return conn, err
						}
						return continuationFails{conn}, nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
				defer func() { _ = out.Close() }()
				opened := make(chan voice.Conversation, 1)
				go func() {
					params := json.RawMessage(`{"type":"object","properties":{}}`)
					conv, err := v.Open(t.Context(), &voice.Start{SessionID: "gptlive-timeline", Audio: make(chan audio.Frame), Out: out,
						Functions: []tools.Function{{Name: "transcript", Parameters: params}, {Name: "dispatch_read", Parameters: params}}})
					if err != nil {
						t.Errorf("GPT-Live did not open: %v", err)
					}
					opened <- conv
				}()
				conn := server.Connection(t)
				conn.Start(t)
				conv := <-opened
				if conv == nil {
					t.FailNow()
				}
				defer func() { _ = conv.Close() }()
				// Unless late, the response is complete once the session has read the event after it,
				// before the run takes the call: the call's answer is the last one the response waits for.
				conn.DelegationCreated("delegation-1", "response-1")
				conn.ResponseCreated("delegation-1", "response-1")
				conn.FunctionCall("delegation-1", "call-1", "transcript", json.RawMessage(`{}`))
				if !tc.late {
					conn.ResponseCompleted("delegation-1")
				}
				if tc.second {
					conn.DelegationCreated("delegation-2", "response-2")
					conn.ResponseCreated("delegation-2", "response-2")
					conn.FunctionCall("delegation-2", "call-2", "dispatch_read", json.RawMessage(`{}`))
				}
				conn.Send(map[string]any{"type": "session.usage.updated"})
				select {
				case <-barrier:
				case <-time.After(10 * time.Second):
					t.Fatal("control: the session did not read the event after the response's end")
				}
				r, err := newTimelineRecorder(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = r.close() }()
				p := &timelinePlay{o: &timelineOptions{once: true}, rec: r, room: &timelineRoom{}, stop: make(chan struct{})}
				var stderr strings.Builder
				done := make(chan struct{})
				go func() {
					defer close(done)
					p.events(t.Context(), conv, &stderr)
				}()
				if item := conn.Expect(t, gptlivetest.ResponseItemCreate).Item; item.CallID != "call-1" || !strings.Contains(item.Output, timelineRefusal) {
					t.Fatalf("control: the server got the output %+v, want the refusal of call-1", item)
				}
				if tc.late {
					time.Sleep(time.Millisecond) // the refusal's Answer returned
					conn.ResponseCompleted("delegation-1")
				}
				if !tc.fail {
					conn.Expect(t, gptlivetest.ResponseCreate)
					time.Sleep(time.Millisecond)
					tc.end(conn)
				}
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("control: the session's events did not end")
				}
				var refused, errs, failed, second, named []string
				for line := range strings.Lines(stderr.String()) {
					line = strings.TrimPrefix(strings.TrimSuffix(line, "\n"), "measure gptlive-timeline: ")
					switch {
					case strings.HasPrefix(line, "refused GPT-Live's call of transcript"):
						refused = append(refused, line)
					case strings.HasPrefix(line, "GPT-Live: "):
						errs = append(errs, line)
					case strings.HasPrefix(line, "refuse GPT-Live's call of transcript: "):
						failed = append(failed, line)
					case strings.HasPrefix(line, "refuse GPT-Live's call of dispatch_read: "):
						second = append(second, line)
					case strings.HasPrefix(line, "the session ended after GPT-Live's call of "):
						named = append(named, line)
					}
				}
				if tc.second != (len(second) == 1) {
					t.Fatalf("control: the second call's refusal failed in the lines %q, want one: %v\n%s", second, tc.second, stderr.String())
				}
				lines := 0
				if tc.want != "" {
					lines = 1
				}
				if len(refused) != 1 || len(errs) != lines || lines == 1 && !strings.Contains(errs[0], tc.want) {
					t.Fatalf("control: the refusal was printed %d times, and the session's errors %q; want once, and %d error, %q:\n%s",
						len(refused), errs, lines, tc.want, stderr.String())
				}
				if len(failed) != 0 {
					t.Errorf("the run says that the refusal failed, %q, but its output went:\n%s", failed, stderr.String())
				}
				if len(named) != lines || lines == 1 && (!strings.HasPrefix(named[0], "the session ended after GPT-Live's call of transcript was refused; ") || !strings.Contains(named[0], tc.want)) {
					t.Errorf("the session's end named the refused call in %q; want %d such lines, with the error %q:\n%s", named, lines, tc.want, stderr.String())
				}
			})
		})
	}
}

// errContinuationWrite is the failure of continuationFails's write of response.create.
var errContinuationWrite = errors.New("the write of response.create failed")

// continuationFails is a client's connection to GPT-Live's test server whose write of
// response.create fails, with nothing written, as a lost connection's can; every other write goes.
type continuationFails struct{ net.Conn }

func (c continuationFails) Write(b []byte) (int, error) {
	if maskedFrameHolds(b, `"type":"response.create"`) {
		return 0, errContinuationWrite
	}
	return c.Conn.Write(b)
}

// maskedFrameHolds says whether b is one whole masked WebSocket frame, a client's, of a payload
// of at most 125 bytes that holds text. The client writes such a frame in one write.
func maskedFrameHolds(b []byte, text string) bool {
	if len(b) < 6 || b[1]&0x80 == 0 || int(b[1]&0x7f) > 125 || len(b) != 6+int(b[1]&0x7f) {
		return false
	}
	payload := make([]byte, len(b)-6)
	for i := range payload {
		payload[i] = b[6+i] ^ b[2+i%4]
	}
	return strings.Contains(string(payload), text)
}
