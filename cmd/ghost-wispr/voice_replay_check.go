package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
)

// replayCorpus is the requests a replay checks. It holds a company's words,
// so it is kept outside the repository. The agents' recorded replies come
// with --replies (readReplies), and a corpus that carries replies is
// refused, so none is read as delivered when it was not.
type replayCorpus struct {
	Requests []corpusRequest `json:"requests"`
	Replies  json.RawMessage `json:"replies"`
}

// corpusRequest is one request the room made of Wispr: its recorder session,
// the stored times of the segments it owns (every segment of its session
// stored from From to To), its words, what it needs ("", "write" or
// "research"), every outcome it accepts, what a useful answer holds, and
// what useful means here, for the judge. wake, set by the replay, says its
// words hold the wake word (holdsWakeWord).
type corpusRequest struct {
	ID       string          `json:"id"`
	Session  string          `json:"session"`
	From     time.Time       `json:"from"`
	To       time.Time       `json:"to"`
	Said     string          `json:"said"`
	Needs    string          `json:"needs"`
	Outcomes []corpusOutcome `json:"outcomes"`
	Facts    []string        `json:"facts"`
	Note     string          `json:"note"`
	wake     bool
}

// corpusOutcome is one outcome a request accepts: an act of a function to a
// target, a held answer spoken, nothing said, or an answer said.
type corpusOutcome struct {
	Act        string        `json:"act,omitempty"`
	Target     *corpusTarget `json:"target,omitempty"`
	SpeakHeld  *corpusTarget `json:"speak_held,omitempty"`
	SayNothing bool          `json:"say_nothing,omitempty"`
	Answer     bool          `json:"answer,omitempty"`
}

// corpusTarget names whom an act reaches, by one of: an issue, a session
// id, words of its Envoy title, or a role.
type corpusTarget struct {
	Issue   string `json:"issue,omitempty"`
	Session string `json:"session,omitempty"`
	Title   string `json:"title,omitempty"`
	Role    string `json:"role,omitempty"`
}

// corpusReply is an agent's real reply of the meeting: its recorder session,
// when it arrived, on the recording's clock, the issue its question named,
// the replying session, and its text.
type corpusReply struct {
	Session string    `json:"session"`
	At      time.Time `json:"at"`
	Issue   string    `json:"issue"`
	From    string    `json:"from"`
	Text    string    `json:"text"`
}

// readCorpus reads and checks the corpus at path; any field it does not know
// is refused, so a misspelt one is never read as absent.
func readCorpus(path string) (*replayCorpus, error) {
	var corpus replayCorpus
	if err := decodeStrict(path, &corpus); err != nil {
		return nil, err
	}
	if replies := bytes.TrimSpace(corpus.Replies); len(replies) > 0 && !bytes.Equal(replies, []byte("null")) && !bytes.Equal(replies, []byte("[]")) {
		return nil, fmt.Errorf("%s holds replies: a replay delivers the replies of --replies FILE, which may be this file", path)
	}
	seen := map[string]bool{}
	for i := range corpus.Requests {
		req := &corpus.Requests[i]
		switch {
		case req.ID == "" || req.Session == "":
			return nil, fmt.Errorf("%s: request %d has no id or no session", path, i+1)
		case seen[req.ID]:
			return nil, fmt.Errorf("%s: two requests are %q", path, req.ID)
		case req.From.IsZero() || req.To.Before(req.From):
			return nil, fmt.Errorf("%s: request %s needs a from no later than its to", path, req.ID)
		}
		seen[req.ID] = true
		for j := range req.Outcomes {
			if err := req.Outcomes[j].check(); err != nil {
				return nil, fmt.Errorf("%s: request %s, outcome %d: %w", path, req.ID, j+1, err)
			}
		}
	}
	return &corpus, nil
}

// readReplies reads and checks the replies at path: {"replies": [...]}, as
// a corpus carried them; any other member is ignored, so a corpus file can
// be given as its replies.
func readReplies(path string) ([]corpusReply, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		Replies []corpusReply `json:"replies"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, r := range file.Replies {
		if r.Session == "" || r.At.IsZero() || r.From == "" || r.Text == "" {
			return nil, fmt.Errorf("%s: reply %d needs a session, an at, a from and a text", path, i+1)
		}
	}
	return file.Replies, nil
}

// decodeStrict decodes the JSON document at path into v, refusing a field v
// does not know.
func decodeStrict(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// replayActs are the functions whose acts the replay sees, with the targets
// one can reach: a send or a publish (ask_agent, tell_agent) reaches any
// target; a Dispatch write (file_issue, file_item, comment, put_notes,
// ask_person) an issue, or file_issue's and file_item's project; undo either.
var replayActs = map[string]struct{ writeOnly bool }{
	"ask_agent": {}, "tell_agent": {}, "undo": {},
	"file_issue": {writeOnly: true}, "file_item": {writeOnly: true}, "comment": {writeOnly: true}, "put_notes": {writeOnly: true}, "ask_person": {writeOnly: true},
}

// check refuses an outcome that is not exactly one kind, a target that
// names nothing or more than one thing, or an outcome no replay can see
// hold: an act of a function that makes none, or a write to anything but an
// issue.
func (o *corpusOutcome) check() error {
	kinds := 0
	for _, set := range []bool{o.Act != "", o.SpeakHeld != nil, o.SayNothing, o.Answer} {
		if set {
			kinds++
		}
	}
	act, known := replayActs[o.Act]
	switch {
	case kinds != 1:
		return errors.New("an outcome is exactly one of act, speak_held, say_nothing and answer")
	case o.Act != "" && (o.Target == nil || o.Target.names() != 1):
		return errors.New("an act needs a target of one of issue, session, title and role")
	case o.Act == "" && o.Target != nil:
		return errors.New("only an act has a target")
	case o.Act != "" && !known:
		return fmt.Errorf("act %q is no function whose act the replay sees: give ask_agent, tell_agent, undo, file_issue, file_item, comment, put_notes or ask_person", o.Act)
	case act.writeOnly && o.Target.Issue == "":
		return fmt.Errorf("a %s act writes to Dispatch, so its target is an issue (for file_issue and file_item, its project)", o.Act)
	case o.SpeakHeld != nil && (o.SpeakHeld.names() != 1 || o.SpeakHeld.Title != "" || o.SpeakHeld.Role != ""):
		return errors.New("speak_held names one issue or one session")
	}
	return nil
}

func (t *corpusTarget) names() int {
	n := 0
	for _, s := range []string{t.Issue, t.Session, t.Title, t.Role} {
		if s != "" {
			n++
		}
	}
	return n
}

func (t *corpusTarget) String() string {
	switch {
	case t.Issue != "":
		return "issue " + t.Issue
	case t.Session != "":
		return "session " + t.Session
	case t.Title != "":
		return fmt.Sprintf("the session titled %q", t.Title)
	}
	return "role " + t.Role
}

func (o *corpusOutcome) String() string {
	switch {
	case o.Act != "":
		return o.Act + " to " + o.Target.String()
	case o.SpeakHeld != nil:
		return "speak the held answer of " + o.SpeakHeld.String()
	case o.SayNothing:
		return "say nothing"
	}
	return "an answer"
}

// ownSegments is each request's segments: those of its session, among the
// segments that play, stored from its from to its to, in order. Two requests
// of one session whose first owned segment is the same are refused, naming
// both: one span would hold both, and one act serve both. unknown names the
// first request that owns no segment that plays, which no reading of the
// replay can mark: another session's segments are no evidence of its
// silence.
func ownSegments(requests []*corpusRequest, sessions []*replaySession) (owned map[*corpusRequest][]int, unknown string, err error) {
	bySession := map[string]*replaySession{}
	for _, s := range sessions {
		bySession[s.ID] = s
	}
	owned = map[*corpusRequest][]int{}
	opener := map[[2]string]*corpusRequest{} // session and first segment
	for _, req := range requests {
		session := bySession[req.Session]
		if session == nil {
			continue
		}
		for i := range session.Segments {
			if stored := session.Segments[i].Timestamp; !stored.Before(req.From) && !stored.After(req.To) {
				owned[req] = append(owned[req], i)
			}
		}
		if len(owned[req]) == 0 {
			if unknown == "" {
				unknown = fmt.Sprintf("request %s owns no segment that plays: no segment of session %s in the window was stored from %s to %s",
					req.ID, req.Session, utcText(req.From), utcText(req.To))
			}
			continue
		}
		key := [2]string{req.Session, fmt.Sprint(owned[req][0])}
		if other := opener[key]; other != nil {
			return nil, "", fmt.Errorf("requests %s and %s of session %s both begin at its segment stored %s; give each request a segment of its own",
				other.ID, req.ID, req.Session, utcText(session.Segments[owned[req][0]].Timestamp))
		}
		opener[key] = req
	}
	return owned, unknown, nil
}

// requestSpanMax is how long after its to a request owns what happened, on
// the recording's clock, unless the next request of its session begins
// sooner.
const requestSpanMax = 60 * time.Second

// requestSpans is each request's span on the replay's clock, for the
// requests whose first segment played: from when its first owned segment's
// audio played, until the earliest of the next request of its session
// beginning, its deadline (its to plus requestSpanMax, a time of the
// recording's clock), and its session's playback end: nothing after its own
// meeting is its.
func requestSpans(requests []*corpusRequest, owned map[*corpusRequest][]int, plans map[string]*replayPlan) map[*corpusRequest][2]time.Time {
	spans := map[*corpusRequest][2]time.Time{}
	for _, req := range requests {
		p := plans[req.Session]
		if p == nil || p.start.IsZero() || len(owned[req]) == 0 {
			continue
		}
		first := owned[req][0]
		from, to := p.saidAt(first), p.wall(req.To.Add(requestSpanMax))
		if end := p.start.Add(p.end()); end.Before(to) {
			to = end
		}
		for _, other := range requests {
			if other == req || other.Session != req.Session || len(owned[other]) == 0 || owned[other][0] <= first {
				continue
			}
			if at := p.saidAt(owned[other][0]); at.Before(to) {
				to = at
			}
		}
		if to.Before(from) {
			to = from
		}
		spans[req] = [2]time.Time{from, to}
	}
	return spans
}

// requestRun is what the replay saw in one request's span, from (inclusive)
// to (exclusive), on the replay's clock, as the code check and the judge
// read it: the dry sends and publishes, the registry reads, the dry
// Dispatch writes, the voice's speeches, and the recorded replies delivered
// to its meeting. Each list may hold more than the span.
type requestRun struct {
	from, to time.Time
	sends    []envoySend
	lookups  []envoyLookup
	writes   []dispatchWrite
	spoken   []spokenText
	replies  []replyEntry
}

func (r *requestRun) holds(t time.Time) bool { return !t.Before(r.from) && t.Before(r.to) }

// holding is whether an outcome holds in a request's span, or a speech
// played in it: yes, no, or UNKNOWN, when the speaker played a speech inside
// another speech that lay across the span's edge, so that the replay cannot
// tell on which side of it the speech played.
type holding int

const (
	holdsNot holding = iota
	holdsYes
	holdsUnknown
)

// playedIn is whether the speaker played s in the span, at or after since:
// a speech it started there then; one that played inside another speech
// (Joined), which has no start of its own, when that speech lay wholly in
// the span after since, not when wholly outside it, and UNKNOWN when it lay
// across its edge or the log never saw it. A speech the speaker neither
// started nor joined to another did not play: its words alone are not said.
func (r *requestRun) playedIn(s *spokenText, since time.Time) holding {
	from := r.from
	if since.After(from) {
		from = since
	}
	switch {
	case !s.Played.IsZero() && !s.Played.Before(from) && s.Played.Before(r.to):
		return holdsYes
	case !s.Played.IsZero(), !s.Joined:
		return holdsNot
	case s.JoinedFrom.IsZero() || s.JoinedTo.IsZero():
		return holdsUnknown
	case !s.JoinedTo.After(from) || !s.JoinedFrom.Before(r.to):
		return holdsNot
	case !s.JoinedFrom.Before(from) && s.JoinedTo.Before(r.to):
		return holdsYes
	}
	return holdsUnknown
}

// spoke is what the speaker played in the span at or after since
// (playedIn), each quoted: heard, the speeches it played whose words the
// voice delivered confirmed, by those words (spokenText.Heard); unheard,
// those it played with no word confirmed heard (held, unknown or never
// decided), by all their words; and those it may have played (UNKNOWN),
// unsureHeard with words confirmed heard and unsure with none.
type spoke struct {
	heard, unheard, unsureHeard, unsure []string
}

// played reads, as spoke says, what the speaker played in the span at or
// after since.
func (r *requestRun) played(since time.Time) spoke {
	var out spoke
	for i := range r.spoken {
		s := &r.spoken[i]
		switch in := r.playedIn(s, since); {
		case in == holdsYes && s.Heard != "":
			out.heard = append(out.heard, fmt.Sprintf("%q", s.Heard))
		case in == holdsYes:
			out.unheard = append(out.unheard, fmt.Sprintf("%q", s.Text))
		case in == holdsUnknown && s.Heard != "":
			out.unsureHeard = append(out.unsureHeard, fmt.Sprintf("%q", s.Heard))
		case in == holdsUnknown:
			out.unsure = append(out.unsure, fmt.Sprintf("%q", s.Text))
		}
	}
	return out
}

// answered is whether the room heard an answer of the speeches s holds:
// words the voice delivered confirmed, as the loop records a said row as
// heard. Words it played and never confirmed heard (held, unknown) are no
// answer the room heard; words it may have played across the span's edge
// make it UNKNOWN. what names what holds or why none does.
func (s *spoke) answered(what string) (holding, string) {
	switch {
	case len(s.heard) > 0:
		return holdsYes, what + "the room heard " + strings.Join(s.heard, ", ")
	case len(s.unsureHeard) > 0:
		return holdsUnknown, what + "it played " + strings.Join(s.unsureHeard, ", ") + " inside another speech that lay across its span's edge, so the replay cannot tell whether it played in its span"
	case len(s.unheard) > 0:
		return holdsNot, what + "it played " + strings.Join(s.unheard, ", ") + ", and the voice confirmed none of its words heard"
	}
	return holdsNot, what + "no speech was played in its span"
}

// verdict is a request found useful or not, and why. Unknown says the code
// check could not tell (a speech it cannot place in the span, holding).
type verdict struct {
	Useful  bool   `json:"useful"`
	Unknown bool   `json:"unknown,omitempty"`
	Why     string `json:"why"`
}

// codeCheck marks a request useful when one outcome it accepts holds in its
// span, read from the dry acts, the recorded replies, the speaker and how
// the voice delivered its words (K1's Delivered, which the voice record
// reads too), never from the voice's internals; UNKNOWN when none holds and
// one may.
func codeCheck(req *corpusRequest, run *requestRun) verdict {
	var failed, unsure []string
	for i := range req.Outcomes {
		o := &req.Outcomes[i]
		switch got, why := run.outcomeHolds(o); got {
		case holdsYes:
			return verdict{Useful: true, Why: fmt.Sprintf("outcome %d (%s) holds: %s", i+1, o, why)}
		case holdsUnknown:
			unsure = append(unsure, fmt.Sprintf("outcome %d (%s): UNKNOWN: %s", i+1, o, why))
		default:
			failed = append(failed, fmt.Sprintf("outcome %d (%s): %s", i+1, o, why))
		}
	}
	if len(unsure) > 0 {
		return verdict{Unknown: true, Why: strings.Join(append(unsure, failed...), "; ")}
	}
	return verdict{Why: strings.Join(failed, "; ")}
}

// replayUnmeasured says, for the header, what of an outcome the code check
// cannot read, which the judge reads.
const replayUnmeasured = "speak_held holds when, after a reply of its session (or about its issue) was delivered to the meeting and held, a speech played in the request's span whose words the room heard; which held answer the speech says the code check cannot read, and the judge reads it"

// outcomeHolds reports whether o holds in the run's span, and why or why
// not. Speech is what the speaker played: words the voice said and the
// speaker never played were not said, and a speech that played inside
// another one that lay across the span's edge makes a speech outcome
// UNKNOWN. An answer is words the room heard: those the voice delivered
// confirmed (K1), as the loop records them heard; silence is no speech
// played at all, since a played speech's words not confirmed heard may
// still have reached the room.
func (r *requestRun) outcomeHolds(o *corpusOutcome) (holding, string) {
	switch {
	case o.Answer:
		s := r.played(time.Time{})
		return s.answered("")
	case o.SayNothing:
		s := r.played(time.Time{})
		played := slices.Concat(s.heard, s.unheard)
		switch {
		case len(played) > 0:
			return holdsNot, "it played " + strings.Join(played, ", ")
		case len(s.unsureHeard)+len(s.unsure) > 0:
			return holdsUnknown, "it played " + strings.Join(slices.Concat(s.unsureHeard, s.unsure), ", ") + " inside another speech that lay across its span's edge, so the replay cannot tell whether it played in its span"
		}
		return holdsYes, "no speech was played in its span"
	case o.SpeakHeld != nil:
		return r.heldHolds(o.SpeakHeld)
	}
	ok, why := r.actHolds(o)
	if ok {
		return holdsYes, why
	}
	return holdsNot, why
}

// heldHolds reports whether a held answer of target played in the span: a
// recorded reply of target's session, or about target's issue, delivered to
// the request's meeting and held there, then, at or after its arrival, a
// speech the speaker played in the span, whose words the room heard
// (spoke.answered), the request being what asked for it. Which held answer
// the speech says the code check cannot read; the judge reads it.
func (r *requestRun) heldHolds(target *corpusTarget) (holding, string) {
	var reply *replyEntry
	for i := range r.replies {
		e := &r.replies[i]
		of := (target.Session != "" && e.Reply.From == target.Session) || (target.Issue != "" && strings.EqualFold(e.Reply.Issue, target.Issue))
		if of && e.Delivered && e.Held && e.At.Before(r.to) && (reply == nil || e.At.Before(reply.At)) {
			reply = e
		}
	}
	if reply == nil {
		return holdsNot, fmt.Sprintf("no reply of %s was delivered to its meeting and held before its span ended", target)
	}
	s := r.played(reply.At)
	return s.answered(fmt.Sprintf("the reply of %s was held from %s; after it, ", target, utcText(reply.At)))
}

// actHolds reports whether an act of o's function reached o's target in the
// span: a dry send or publish (ask_agent, tell_agent, undo), a dry Dispatch
// write (file_issue, file_item, comment, ask_person, undo), or a request for
// a meeting's notes, or an undo of one, the voice record holds made
// (put_notes, undo; writesOf).
func (r *requestRun) actHolds(o *corpusOutcome) (bool, string) {
	var acts []string
	for i := range r.sends {
		send := &r.sends[i]
		if !r.holds(send.At) {
			continue
		}
		acts = append(acts, send.act()+" to "+send.Target)
		if send.act() == o.Act && r.reaches(send, o.Target) {
			return true, fmt.Sprintf("a dry %s %s to %s", send.act(), send.kind(), send.Target)
		}
	}
	for i := range r.writes {
		write := &r.writes[i]
		if !r.holds(write.At) {
			continue
		}
		acts = append(acts, write.Name+" to "+write.Target)
		if write.Name == o.Act && o.Target.Issue != "" && strings.EqualFold(write.Target, o.Target.Issue) {
			return true, fmt.Sprintf("a dry %s write to %s", write.Name, write.Target)
		}
	}
	why := "no act in its span"
	if len(acts) > 0 {
		why = "its span's acts were " + strings.Join(acts, ", ")
	}
	if o.Act == "tell_agent" {
		why += "; no tell_agent reached the target"
	}
	return false, why
}

// issueKeys finds whole issue keys in a text, by word boundaries: ABC-123
// is not ABC-12.
var issueKeys = regexp.MustCompile(`\b[A-Z][A-Z0-9]*-[0-9]+\b`)

// reaches reports whether send went to target: an issue its text names as a
// whole key; a session by id; a session whose registry title, as known when
// the send began (envoySend.Title), holds the title's words; or a role, by
// its publish.
func (r *requestRun) reaches(send *envoySend, target *corpusTarget) bool {
	switch {
	case target.Issue != "":
		return slices.Contains(issueKeys.FindAllString(strings.ToUpper(send.Text), -1), strings.ToUpper(target.Issue))
	case target.Session != "":
		return send.Role == "" && send.Target == target.Session
	case target.Title != "":
		title := strings.ToLower(send.Title)
		return send.Role == "" && send.TitleRead && title != "" && strings.Contains(title, strings.ToLower(target.Title))
	case target.Role != "":
		return send.Role == target.Role
	}
	return false
}

// A request's result: useful, not useful, UNKNOWN when the code check could
// not tell (verdict.Unknown), or, when the judge failed or gave no reason,
// unjudged.
const (
	resultUseful      = "USEFUL"
	resultNotUseful   = "NOT USEFUL"
	resultUnknown     = "UNKNOWN"
	resultJudgeFailed = "JUDGE FAILED"
)

// judgeReport is the judge's verdict on a request, or why it gave none.
type judgeReport struct {
	verdict
	Error string `json:"error,omitempty"`
}

// failed reports whether the judge gave no verdict: an error, or no reason.
func (j *judgeReport) failed() bool {
	return j.Error != "" || strings.TrimSpace(j.Why) == ""
}

// requestResult is a request's result: with a judge that failed, unjudged;
// with a code check that could not tell, UNKNOWN, whatever the judge says;
// else useful when the code check says so, and the judge too when there is
// one.
func requestResult(code verdict, judge *judgeReport) string {
	switch {
	case judge != nil && judge.failed():
		return resultJudgeFailed
	case code.Unknown:
		return resultUnknown
	case code.Useful && (judge == nil || judge.Useful):
		return resultUseful
	}
	return resultNotUseful
}

// usefulOf reports whether a request is useful (requestResult).
func usefulOf(code verdict, judge *judgeReport) bool {
	return requestResult(code, judge) == resultUseful
}

// judgePrompt is what the judge is: a reader of one request and what Wispr
// did with it.
const judgePrompt = `You judge a meeting voice named Wispr on one request the room made of it. You get the room's words, the two minutes of transcript before them, what Wispr said and when (whether the speaker played it whole, cut it, played it inside another speech, or never played it, and whether the room heard its words: each is confirmed heard, held back from the room, or not confirmed heard, and only words confirmed heard count as said to the room), what it did (its Dispatch reads, and its Dispatch writes and Envoy messages, which were not sent), the outcomes the request accepts, the facts a useful answer holds, and a note on what useful means for this request. Mark it useful only when what the room heard Wispr say, or what Wispr did, gives the room what it asked for: one of the accepted outcomes, and, where it answers, the facts. Answer only with the JSON object {"useful": true or false, "why": "one sentence"}.`

// judgeSchema is the fixed shape of the judge's answer.
var judgeSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"useful": map[string]any{"type": "boolean"},
		"why":    map[string]any{"type": "string"},
	},
	"required":             []any{"useful", "why"},
	"additionalProperties": false,
}

// replayJudge is the model judge, built from the config's providers as the
// unit's summary client is (llm.NewClient, under config.RoleSummarization),
// of another maker (maker) than each default model of the voices the replay
// runs, and asking at temperature 0 where its provider takes one
// (judgeTemperature); temperature says which, for the header.
type replayJudge struct {
	client      llm.Client
	maker       string
	temperature string
}

// judgeInput is what the judge reads of one request, as the report writes it.
type judgeInput struct {
	Said     string
	Before   []string // the transcript of the two minutes before, a line each
	Spoken   []string // what Wispr said, with times and whether it played
	Did      []string // its reads and acts, with times
	Outcomes []corpusOutcome
	Facts    []string
	Note     string
}

// modelMakers names who makes a model by the first word of its name, after
// any provider path. A chat model and a reasoning model of one maker are one
// maker's.
var modelMakers = []struct{ prefix, maker string }{
	{"gemini", "Google"}, {"gemma", "Google"}, {"palm", "Google"},
	{"gpt", "OpenAI"}, {"chatgpt", "OpenAI"}, {"o1", "OpenAI"}, {"o3", "OpenAI"}, {"o4", "OpenAI"}, {"codex", "OpenAI"},
	{"claude", "Anthropic"},
	{"llama", "Meta"},
	{"mistral", "Mistral AI"}, {"mixtral", "Mistral AI"}, {"codestral", "Mistral AI"},
	{"grok", "xAI"},
	{"deepseek", "DeepSeek"},
	{"qwen", "Alibaba"},
	{"command", "Cohere"},
}

// makerOf is who makes model, by modelMakers; false when no prefix names it.
// A prefix names a model when the name is it, or goes on with no letter.
func makerOf(model string) (string, bool) {
	name := strings.ToLower(model[strings.LastIndex(model, "/")+1:])
	for _, m := range modelMakers {
		if rest, ok := strings.CutPrefix(name, m.prefix); ok && (rest == "" || rest[0] < 'a' || rest[0] > 'z') {
			return m.maker, true
		}
	}
	return "", false
}

// defaultModel is a default model of a voice the replay runs: its setting
// and the model it names.
type defaultModel struct{ setting, model string }

// defaultModels are the default models of the voices of engines, as cfg
// names them: voice.backend_model for GPT-Live, voice.dgagent.think_model
// (the voice's default when it names none) for Deepgram.
func defaultModels(cfg *config.Config, engines []string) []defaultModel {
	var models []defaultModel
	for _, engine := range engines {
		switch engine {
		case config.VoiceEngineGPTLive:
			models = append(models, defaultModel{"voice.backend_model", cfg.Voice.BackendModel})
		case config.VoiceEngineDGAgent:
			models = append(models, defaultModel{"voice.dgagent.think_model", cmp.Or(cfg.Voice.DGAgent.ThinkModel, dgagent.DefaultThinkModel)})
		}
	}
	return models
}

// judgeTemperature is what the judge asks at on a provider of api, and how
// the header says it: temperature 0, so a request gets the same verdict
// each run; on an OpenAI API provider none, since the model gateway's
// reasoning models there refuse any temperature but 1 (HTTP 400, "Only
// temperature=1 is supported"), as cmd/ear-corpus's judge found.
func judgeTemperature(api string) ([]llm.Option, string) {
	if api == config.APIOpenAI {
		return nil, "at its provider's default temperature: an OpenAI API provider's reasoning models take none but 1"
	}
	return []llm.Option{llm.WithTemperature(0)}, "at temperature 0"
}

// newReplayJudge builds the judge on ref, a provider/model of cfg, resolved
// as summarization.model is. It refuses a judge whose maker it cannot tell,
// or one that shares the maker of a default model of a voice of engines
// (defaultModels), and fails closed: a default model whose maker it cannot
// tell refuses the judge too. A model a run only compares may share the
// judge's maker; the report names it beside that run's score
// (sharedMaker).
func newReplayJudge(cfg *config.Config, ref string, engines []string) (*replayJudge, error) {
	m, err := cfg.ResolveModel(config.RoleSummarization, ref)
	if err != nil {
		return nil, err
	}
	judgeMaker, ok := makerOf(m.Model)
	if !ok {
		return nil, fmt.Errorf("cannot tell the maker of the judge %s; judge with a model the replay knows the maker of", ref)
	}
	for _, d := range defaultModels(cfg, engines) {
		maker, ok := makerOf(d.model)
		switch {
		case !ok:
			return nil, fmt.Errorf("cannot tell the maker of %s %s, so cannot tell the judge %s is another maker's", d.setting, d.model, ref)
		case maker == judgeMaker:
			return nil, fmt.Errorf("the judge %s and %s %s are both of the maker %s; judge with another maker's", ref, d.setting, d.model, judgeMaker)
		}
	}
	p, model, err := unitProviders.of(cfg).Model(cfg, config.RoleSummarization, ref)
	if err != nil {
		return nil, err
	}
	if err := p.Ready(); err != nil {
		return nil, err
	}
	options, temperature := judgeTemperature(p.API)
	client, err := llm.NewClient(p, model, options...)
	if err != nil {
		return nil, err
	}
	return &replayJudge{client: client, maker: judgeMaker, temperature: temperature}, nil
}

// sharedMaker is what the report says beside the score of a run that
// compares model: the maker model shares with the judge, "unknown" when
// the replay cannot tell model's maker, "" when the judge is another
// maker's.
func (j *replayJudge) sharedMaker(model string) string {
	maker, ok := makerOf(model)
	switch {
	case !ok:
		return "unknown"
	case maker == j.maker:
		return maker
	}
	return ""
}

// judge asks the judge about in, and returns its verdict. An answer that is
// no {useful, why} object, or gives no reason, is no verdict.
func (j *replayJudge) judge(ctx context.Context, in *judgeInput) (verdict, error) {
	outcomes, err := json.Marshal(in.Outcomes)
	if err != nil {
		return verdict{}, err
	}
	var b strings.Builder
	section := func(name string, lines []string) {
		fmt.Fprintf(&b, "%s:\n", name)
		if len(lines) == 0 {
			b.WriteString("(none)\n")
		}
		for _, line := range lines {
			fmt.Fprintf(&b, "%s\n", line)
		}
		b.WriteString("\n")
	}
	section("The room's words", []string{in.Said})
	section("The transcript of the two minutes before them", in.Before)
	section("What Wispr said", in.Spoken)
	section("What Wispr did", in.Did)
	section("The outcomes the request accepts (JSON)", []string{string(outcomes)})
	section("The facts a useful answer holds", in.Facts)
	section("What useful means here", []string{in.Note})
	answer, err := j.client.CompleteJSON(ctx, []llm.Message{{Role: "system", Content: judgePrompt}, {Role: "user", Content: b.String()}}, judgeSchema)
	if err != nil {
		return verdict{}, quietModelError(err)
	}
	var got struct {
		Useful *bool  `json:"useful"`
		Why    string `json:"why"`
	}
	decoder := json.NewDecoder(bytes.NewReader(answer))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil || got.Useful == nil {
		return verdict{}, errors.New(`the judge's answer is not {"useful": true|false, "why": "..."}`)
	}
	// Only white space may follow the one verdict object. A stray ] or }
	// is no element More would see, so the input must end here.
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return verdict{}, errors.New("the judge's answer holds more than its one verdict object")
	}
	if strings.TrimSpace(got.Why) == "" {
		return verdict{}, errors.New("the judge gave no reason for its verdict")
	}
	return verdict{Useful: *got.Useful, Why: got.Why}, nil
}

// quietModelError is a model error without a URL, which can hold a key: a
// transport error loses it. The text clients' own errors keep none of the
// provider's words (providererr).
func quietModelError(err error) error {
	var transport *url.Error
	if errors.As(err, &transport) {
		return transport.Err
	}
	return err
}
