package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

const agentProbeUsage = "usage: ghost-wispr agent-probe --reply TEXT [--envoy URL] [--print] [--tell TEXT] [--tell-to SESSION] [--wait SECONDS]"

type agentProbe struct {
	session  probeSender
	out      io.Writer
	messages chan *envoy.Message
	reply    string
	print    bool
	wait     time.Duration
	sender   string
}

func (p *agentProbe) emit(step string, fields map[string]any) {
	(&joinedProbe{out: p.out}).emit(step, fields)
}

func (p *agentProbe) send(ctx context.Context, to, text, inReplyTo string) error {
	_, err := p.session.Send(ctx, &envoy.SendRequest{Target: to, Message: text, InReplyTo: inReplyTo, Reply: envoy.ReplyNone, IdempotencyKey: uuid.NewString()})
	return err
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
		fields := map[string]any{"from": m.SourceSession, "event": m.EventID}
		if p.print {
			fields["text"] = m.Text
		}
		p.emit("received", fields)
		if err := p.send(ctx, m.SourceSession, p.reply, m.EventID); err != nil {
			return err
		}
		p.emit("replied", map[string]any{"to": m.SourceSession, "in_reply_to": m.EventID})
		return nil
	}
}

func (p *agentProbe) tell(ctx context.Context, target, text string) error {
	if err := p.send(ctx, target, text, ""); err != nil {
		return err
	}
	p.emit("told", map[string]any{"to": target})
	return nil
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
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 || *reply == "" || *wait <= 0 || (*tellTo != "" && *tell == "") {
		_, _ = fmt.Fprintln(stderr, agentProbeUsage)
		return 2
	}
	fail := func(err error) int { _, _ = fmt.Fprintf(stderr, "agent-probe: %v\n", err); return 1 }
	if *url == "" {
		store, _, err := loadRuntimeConfig(configPath)
		if err != nil {
			return fail(err)
		}
		*url = store.Get().Concierge.EnvoyURL
	}
	listener, err := envoy.NewListener(*url, nil)
	if err != nil {
		return fail(err)
	}
	p := &agentProbe{out: stdout, reply: *reply, print: *print, wait: time.Duration(*wait) * time.Second, messages: make(chan *envoy.Message, 1)}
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
