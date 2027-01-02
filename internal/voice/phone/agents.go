package phone

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// agentOut is one agent session as the voice reads it.
type agentOut struct {
	Session string `json:"session"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Active  string `json:"last_activity,omitempty"`
}

// maxAgents is the most sessions a search lists, and maxNamed the most it
// lists when none match.
const (
	maxAgents = 12
	maxNamed  = 80
)

// findAgents are the sessions whose titles match most of query's words, live
// ones first, then the most recently active; matched is false when none
// does, and then they are the live agents with a name of their own (a
// Legion role session's title names its issue), for the voice to pick by
// sound.
func findAgents(all []Agent, query string) (found []Agent, matched bool) {
	words := strings.Fields(norm(query))
	best := 0
	for i := range all {
		title := strings.Fields(norm(all[i].Title))
		score := 0
		for _, w := range words {
			if slices.ContainsFunc(title, func(t string) bool { return sameWord(w, t) }) {
				score++
			}
		}
		if score == 0 || score < best {
			continue
		}
		if score > best {
			best, found = score, nil
		}
		found = append(found, all[i])
	}
	if matched = best > 0; !matched {
		for i := range all {
			if a := &all[i]; a.State == "live" && strings.TrimSpace(a.Title) != "" && !strings.HasPrefix(a.Title, "Legion ") {
				found = append(found, *a)
			}
		}
	}
	slices.SortStableFunc(found, func(a, b Agent) int {
		if (a.State == "live") != (b.State == "live") {
			if a.State == "live" {
				return -1
			}
			return 1
		}
		return strings.Compare(b.LastActivity, a.LastActivity)
	})
	return found, matched
}

// sameWord reports whether a word said, w, can be word t of a title: the
// same, or one the start of the other, as "watcher" is heard for "WATCH".
func sameWord(w, t string) bool {
	return w == t || len(w) >= 4 && len(t) >= 4 && (strings.HasPrefix(w, t) || strings.HasPrefix(t, w))
}

// maxNames is the most names a call's speech-to-text is given to listen
// for: Deepgram takes 100 key terms, and reads each call's.
const maxNames = 75

// Names are the words the voice's speech-to-text is to know when Sami says
// one: the first names of the people in Dispatch, then the names the live
// sessions' titles begin with, such as Watch of "WATCH: oversee the fleet",
// the most recently active first.
func (f *Functions) Names(ctx context.Context) []string {
	var names []string
	add := func(name string) {
		name = norm(name)
		if len(name) < 3 || strings.ContainsAny(name, " 0123456789") {
			return
		}
		name = strings.ToUpper(name[:1]) + name[1:]
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	var all []Agent
	var agentsErr error
	var agents sync.WaitGroup
	agents.Go(func() { all, agentsErr = f.directory(ctx) })
	people, err := f.cfg.Dispatch.People(ctx)
	if err != nil {
		f.logf("phone: no people's names to listen for: %v", err)
	}
	for _, p := range people {
		first, _, _ := strings.Cut(strings.TrimSpace(p.Name), " ")
		if first == "" {
			first, _, _ = strings.Cut(p.Email, "@")
		}
		add(first)
	}
	agents.Wait()
	if agentsErr != nil {
		f.logf("phone: no agents' names to listen for: %v", agentsErr)
	}
	named, _ := findAgents(all, "")
	for i := range named {
		if before, _, ok := strings.Cut(named[i].Title, ":"); ok {
			add(before)
		}
	}
	return names[:min(len(names), maxNames)]
}

func agentsOut(found []Agent, most int) []agentOut {
	out := []agentOut{}
	for _, a := range found[:min(len(found), most)] {
		out = append(out, agentOut{Session: a.SessionID, Title: a.Title, State: a.State, Active: a.LastActivity})
	}
	return out
}

func (f *Functions) agents(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Query string `json:"query"`
	}
	if err := decode(call, &args); err != nil {
		return refused("query is required")
	}
	all, err := f.directory(ctx)
	if err != nil {
		return failed(err)
	}
	found, matched := findAgents(all, args.Query)
	if matched {
		return jsonOut(tools.StatusOK, map[string]any{"agents": agentsOut(found, maxAgents), "matches": len(found)})
	}
	return jsonOut(tools.StatusOK, map[string]any{"matches": 0, "named_agents": agentsOut(found, maxNamed)})
}

func (f *Functions) askAgent(ctx context.Context, call *tools.Call) tools.Result {
	return f.message(ctx, call, "btw")
}

func (f *Functions) tellAgent(ctx context.Context, call *tools.Call) tools.Result {
	return f.message(ctx, call, "steer")
}

// directory is every agent session, and keeps their titles.
func (f *Functions) directory(ctx context.Context) ([]Agent, error) {
	all, err := f.cfg.Dispatch.Agents(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range all {
		f.titles[all[i].SessionID] = all[i].Title
	}
	return all, err
}

// title is the title of a session the voice has read of.
func (f *Functions) title(session string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cmp.Or(f.titles[session], "the agent")
}

// message sends an agent a message as Sami. The agent is named by its
// session's id, or by words that one live session's title alone matches
// best.
func (f *Functions) message(ctx context.Context, call *tools.Call, delivery string) tools.Result {
	var args struct {
		Agent string `json:"agent"`
		Text  string `json:"text"`
	}
	if err := decode(call, &args); err != nil || strings.TrimSpace(args.Agent) == "" || strings.TrimSpace(args.Text) == "" {
		return refused("agent and text are required")
	}
	session, text := strings.TrimSpace(args.Agent), strings.TrimSpace(args.Text)
	// A session's id needs no look-up: nothing holds the message back.
	to := Agent{SessionID: session, Title: f.title(session)}
	if len(session) < 20 || !safeID(session) {
		all, err := f.directory(ctx)
		if err != nil {
			return failed(err)
		}
		found, matched := findAgents(all, session)
		if live := slices.DeleteFunc(slices.Clone(found), func(a Agent) bool { return a.State != "live" }); matched && len(live) > 0 {
			found = live
		}
		switch {
		case !matched:
			return jsonOut(tools.StatusRefused, map[string]any{"done": false,
				"error": "Not sent yet: no agent has that name. Pick the one that sounds right from named_agents and send it again, or ask Sami which one.", "named_agents": agentsOut(found, maxNamed)})
		case len(found) > 1:
			return jsonOut(tools.StatusRefused, map[string]any{"done": false,
				"error": "Not sent yet: several agents match. Pick the one Sami means and send it again with its session, or ask which one.", "agents": agentsOut(found, maxAgents)})
		}
		to = found[0]
	}
	out := map[string]any{"to": to.Title}
	w := &written{Title: to.Title, Text: text, session: to.SessionID}
	r := f.write(call, w, out, func(ctx context.Context) error {
		sent, err := f.cfg.Dispatch.SendToAgent(ctx, to.SessionID, signed(text), delivery, "")
		if err != nil {
			return err
		}
		w.message = sent.ID
		if w.waits, err = reached(sent); err == nil && w.waits == "" {
			out["delivery"] = "delivered"
		}
		return err
	})
	if r.Status == tools.StatusOK {
		go f.watchReplies(w.message, to)
	}
	return r
}

// reached says why the agent a message was sent to does not have it yet, ""
// when it does. The error is one of a message it will not get.
func reached(sent MessageSent) (waits string, err error) {
	switch sent.State {
	case "failed":
		return "", &undelivered{cut(Plain(sent.Error), 200)}
	case "sent", "accepted":
		return "", nil
	case "queued":
		return "the agent is not running now, and Dispatch keeps the message for it", nil
	default:
		return "it is on its way", nil
	}
}

// watchReplies notes each reply the session writes in message id's
// conversation, for ReplyWatch.
func (f *Functions) watchReplies(id string, to Agent) {
	ticker := time.NewTicker(f.cfg.ReplyPoll)
	defer ticker.Stop()
	end := time.After(f.cfg.ReplyWatch)
	failure := ""
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-end:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
		replies, err := f.cfg.Dispatch.Replies(ctx, id)
		cancel()
		if err != nil {
			if err.Error() != failure {
				failure = err.Error()
				f.logf("phone: cannot read the replies to message %s, and goes on trying: %v", id, err)
			}
			continue
		}
		failure = ""
		for _, r := range replies {
			f.mu.Lock()
			seen := f.seen[r.ID]
			f.seen[r.ID] = true
			f.mu.Unlock()
			if seen {
				continue
			}
			title := to.Title
			if r.Author != nil && r.Author.Origin != nil && r.Author.Origin.SessionTitle != "" {
				title = r.Author.Origin.SessionTitle
			}
			f.cfg.Audit.Write("", "agent_reply", map[string]any{"message": id, "reply": r.ID, "session": to.SessionID, "text": r.Body})
			f.note(&Note{Kind: "agent_reply", Title: Plain(title), Text: cut(Plain(r.Body), 1500), Session: to.SessionID})
		}
	}
}

func (f *Functions) agentReplies(context.Context, *tools.Call) tools.Result {
	f.mu.Lock()
	replies := slices.Clone(f.replies)
	f.mu.Unlock()
	if replies == nil {
		replies = []Note{}
	}
	return jsonOut(tools.StatusOK, map[string]any{"replies": replies})
}
