package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

const agentProbeUsage = "usage: ghost-wispr agent-probe --reply TEXT [--envoy URL] [--print] [--tell TEXT] [--tell-to SESSION] [--wait SECONDS]\n" +
	"       ghost-wispr agent-probe --listen --tell-to SESSION [--envoy URL] [--print] [--wait SECONDS]"

type agentProbe struct {
	session  probeSender
	out      io.Writer
	outMu    sync.Mutex
	messages chan *envoy.Message
	reply    string
	print    bool
	wait     time.Duration
	sender   string
}

// probeSender is what the probe needs of its Envoy session: a send. An
// *envoy.Session is one.
type probeSender interface {
	Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error)
}

// emit writes one step line: its step, its time on the wall clock (at) and
// CLOCK_MONOTONIC read with it (at_mono_ns, which the acceptance driver
// compares with its own reads of that clock), and fields.
func (p *agentProbe) emit(step string, fields map[string]any) {
	now := monoclock.Now()
	line := map[string]any{"step": step, "at": now.Wall.UTC().Format(time.RFC3339Nano)}
	if now.Mono > 0 {
		line["at_mono_ns"] = now.Mono
	}
	for k, v := range fields {
		line[k] = v
	}
	data, _ := json.Marshal(line)
	p.outMu.Lock()
	defer p.outMu.Unlock()
	_, _ = fmt.Fprintf(p.out, "%s\n", data)
}

// send sends text to to, as a reply to inReplyTo when that is not empty, and
// returns the event id the hub gave the message.
func (p *agentProbe) send(ctx context.Context, to, text, inReplyTo string) (string, error) {
	result, err := p.session.Send(ctx, &envoy.SendRequest{Target: to, Message: text, InReplyTo: inReplyTo, Reply: envoy.ReplyNone, IdempotencyKey: uuid.NewString()})
	return result.EventID, err
}

func (p *agentProbe) answer(ctx context.Context) error {
	timer := time.NewTimer(p.wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("no request within %v", p.wait)
	case m := <-p.messages:
		p.sender = m.SourceSession
		p.emitReceived(m)
		if _, err := p.send(ctx, m.SourceSession, p.reply, m.EventID); err != nil {
			return err
		}
		p.emit("replied", map[string]any{"to": m.SourceSession, "in_reply_to": m.EventID})
		return nil
	}
}

func (p *agentProbe) tell(ctx context.Context, target, text string) error {
	event, err := p.send(ctx, target, text, "")
	if err != nil {
		return err
	}
	p.emit("told", map[string]any{"to": target, "event": event})
	return nil
}

// emitReceived writes the received line for m: who sent it, which event it
// is, which event it replies to (empty when it replies to none), and its text
// when the probe prints.
func (p *agentProbe) emitReceived(m *envoy.Message) {
	fields := map[string]any{"from": m.SourceSession, "event": m.EventID, "in_reply_to": m.InReplyTo}
	if p.print {
		fields["text"] = m.Text
	}
	p.emit("received", fields)
}

// listen keeps one agent identity for a whole acceptance step: it sends each
// line of in to target from this session, so a join and the leave that
// follows it come from one Envoy session, and it prints every message the
// session receives without replying to any. It ends at the end of in, at a
// signal, or when the wait passes; an end of in at a read that failed returns
// that read's error.
func (p *agentProbe) listen(ctx context.Context, target string, in io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, p.wait)
	defer cancel()
	lines := make(chan string)
	// scanErr is written before the close of lines and read after it, so the
	// close orders the two.
	var scanErr error
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			text := strings.TrimSpace(scanner.Text())
			if text == "" {
				continue
			}
			select {
			case lines <- text:
			case <-ctx.Done():
				return
			}
		}
		scanErr = scanner.Err()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case text, open := <-lines:
			if !open {
				return scanErr
			}
			event, err := p.send(ctx, target, text, "")
			if err != nil {
				return err
			}
			// The told line names the message's event, so a step can tell
			// the replies to this message from other messages.
			told := map[string]any{"to": target, "event": event}
			if p.print {
				told["text"] = text
			}
			p.emit("told", told)
		case m := <-p.messages:
			p.emitReceived(m)
		}
	}
}

func runAgentProbeCommand(ctx context.Context, args []string, configPath string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-probe", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	url := flags.String("envoy", "", "")
	reply := flags.String("reply", "", "")
	print := flags.Bool("print", false, "")
	tell := flags.String("tell", "", "")
	tellTo := flags.String("tell-to", "", "")
	wait := flags.Int("wait", 120, "")
	listen := flags.Bool("listen", false, "")
	badFlags := flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *wait <= 0
	if *listen {
		// A listening probe needs no reply text: it answers nothing. It
		// needs the session its lines go to, since it sends them itself.
		badFlags = badFlags || *reply != "" || *tell != "" || *tellTo == ""
	} else {
		badFlags = badFlags || *reply == "" || (*tellTo != "" && *tell == "")
	}
	if badFlags {
		_, _ = fmt.Fprintln(stderr, agentProbeUsage)
		return 2
	}
	fail := func(err error) int { _, _ = fmt.Fprintf(stderr, "agent-probe: %v\n", err); return 1 }
	if *url == "" {
		store, _, err := loadRuntimeConfig(configPath)
		if err != nil {
			return fail(err)
		}
		*url = store.Get().Voice.EnvoyURL
	}
	listener, err := envoy.NewListener(*url, nil)
	if err != nil {
		return fail(err)
	}
	// A listening probe takes message after message, and Envoy's delivery
	// waits while one sits in the channel.
	p := &agentProbe{out: stdout, reply: *reply, print: *print, wait: time.Duration(*wait) * time.Second, messages: make(chan *envoy.Message, 16)}
	host, _ := os.Hostname()
	session, err := envoy.OpenSession(ctx, listener, &envoy.SessionConfig{
		SessionID: uuid.NewString(), Title: "Ghost Wispr test agent", Dir: "ghost-wispr", Host: host,
		Plugin: "ghost-wispr-agent-probe", PluginVersion: Version, Capabilities: []string{"btw"},
		Deliver: func(ctx context.Context, m *envoy.Message) error {
			select {
			case p.messages <- m:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	if err != nil {
		return fail(err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = session.Close(closeCtx)
	}()
	p.session = session
	p.emit("registered", map[string]any{"session": session.ID()})
	if *listen {
		// A signal ends the step's probe as the end of its input does, so a
		// step that stops it reads no failure.
		signalled, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := p.listen(signalled, *tellTo, os.Stdin); err != nil {
			return fail(err)
		}
		return 0
	}
	if *tellTo != "" {
		if err := p.tell(ctx, *tellTo, *tell); err != nil {
			return fail(err)
		}
		return 0
	}
	if err := p.answer(ctx); err != nil {
		return fail(err)
	}
	if *tell != "" {
		if err := p.tell(ctx, p.sender, *tell); err != nil {
			return fail(err)
		}
	}
	return 0
}
