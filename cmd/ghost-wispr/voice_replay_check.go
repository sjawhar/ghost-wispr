package main

import (
	"bytes"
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

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// replayCorpus is the requests a replay checks and the agents' recorded
// replies it plays. It holds a company's words, so it is kept outside the
// repository.
type replayCorpus struct {
	Requests []corpusRequest `json:"requests"`
	Replies  []corpusReply   `json:"replies"`
}

// corpusRequest is one request the room made of Wispr: its recorder session,
// the stored times of the segments it owns (every segment of its session
// stored from From to To), its words, what it needs ("", "write" or
// "research"), every outcome it accepts, what a useful answer holds, and
// what useful means here, for the judge.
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
}

// corpusOutcome is one outcome a request accepts: an act of a kind to a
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
// when it arrived, the issue its question named, the replying session, and
// its text.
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
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var corpus replayCorpus
	if err := decoder.Decode(&corpus); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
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
	for i, r := range corpus.Replies {
		if r.Session == "" || r.At.IsZero() || r.From == "" || r.Text == "" {
			return nil, fmt.Errorf("%s: reply %d needs a session, an at, a from and a text", path, i+1)
		}
	}
	return &corpus, nil
}

// check refuses an outcome that is not exactly one kind, or a target that
// names nothing or more than one thing.
func (o *corpusOutcome) check() error {
	kinds := 0
	for _, set := range []bool{o.Act != "", o.SpeakHeld != nil, o.SayNothing, o.Answer} {
		if set {
			kinds++
		}
	}
	switch {
	case kinds != 1:
		return errors.New("an outcome is exactly one of act, speak_held, say_nothing and answer")
	case o.Act != "" && (o.Target == nil || o.Target.names() != 1):
		return errors.New("an act needs a target of one of issue, session, title and role")
	case o.Act == "" && o.Target != nil:
		return errors.New("only an act has a target")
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

// requestSpans is each request's span on the playback's clock, for the
// requests whose first segment played: from when its first owned segment's
// first result played, until the earliest of the next request of its
// session beginning, its deadline (its to plus requestSpanMax, a time of the
// recording's clock mapped as every other is), and its session's replay end
// (its last final plus the tail, as mapped): nothing after its own meeting
// is its.
func requestSpans(requests []*corpusRequest, owned map[*corpusRequest][]int, plans map[string]*replayPlan) map[*corpusRequest][2]time.Time {
	spans := map[*corpusRequest][2]time.Time{}
	for _, req := range requests {
		p := plans[req.Session]
		if p == nil || p.start.IsZero() || len(owned[req]) == 0 {
			continue
		}
		first := owned[req][0]
		from, to := p.resultAt(first), p.wall(req.To.Add(requestSpanMax))
		if end := p.start.Add(p.end()); end.Before(to) {
			to = end
		}
		for _, other := range requests {
			if other == req || other.Session != req.Session || len(owned[other]) == 0 || owned[other][0] <= first {
				continue
			}
			if at := p.resultAt(owned[other][0]); at.Before(to) {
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
// to (exclusive), on the playback's clock, as the code check and the judge
// read it: the dry sends, the registry lookups, the ledger's tasks of its
// session and the texts the voice was given. Each list may hold more than
// the span.
type requestRun struct {
	from, to   time.Time
	sends      []envoySend
	lookups    []envoyLookup
	tasks      []storage.VoiceTask
	spoken     []spokenText
	heldSpeaks []heldSpeak
	heard      []heardHeld
}

func (r *requestRun) holds(t time.Time) bool { return !t.Before(r.from) && t.Before(r.to) }

// played are the texts of the span the speaker played a frame of.
func (r *requestRun) played() []string {
	var texts []string
	for _, s := range r.spoken {
		if !s.Played.IsZero() && r.holds(s.Played) {
			texts = append(texts, fmt.Sprintf("%q", s.Text))
		}
	}
	return texts
}

// verdict is a request found useful or not, and why.
type verdict struct {
	Useful bool   `json:"useful"`
	Why    string `json:"why"`
}

// codeCheck marks a request useful when one outcome it accepts holds in its
// span, read from the ledger and the recorded calls, never from the
// Concierge's internals.
func codeCheck(req *corpusRequest, run *requestRun) verdict {
	var failed []string
	for i := range req.Outcomes {
		o := &req.Outcomes[i]
		ok, why := run.outcomeHolds(o)
		if ok {
			return verdict{Useful: true, Why: fmt.Sprintf("outcome %d (%s) holds: %s", i+1, o, why)}
		}
		failed = append(failed, fmt.Sprintf("outcome %d (%s): %s", i+1, o, why))
	}
	return verdict{Why: strings.Join(failed, "; ")}
}

// outcomeHolds reports whether o holds in the run's span, and why or why
// not. Speech is what the speaker played: a text synthesised and never
// played was not said.
func (r *requestRun) outcomeHolds(o *corpusOutcome) (bool, string) {
	played := r.played()
	switch {
	case o.SayNothing:
		if len(played) == 0 {
			return true, "no text was played in its span"
		}
		return false, "it played " + strings.Join(played, ", ")
	case o.Answer:
		if len(played) > 0 {
			return true, "it played " + strings.Join(played, ", ")
		}
		return false, "no text was played in its span"
	case o.SpeakHeld != nil:
		return r.heldSpoken(o.SpeakHeld)
	}
	return r.actHolds(o)
}

// heldSpoken reports whether a task of target's issue, or to its session,
// was spoken in the span: first, as the ledger's spoken_at says, which the
// Supervisor records once its speech played; or again, as the Supervisor
// reports each held answer it took heard once the speech it gave it to
// played to its end (heard), the same report spoken_at comes of, which a
// repeat does not move. The speech is the one the Supervisor selected, so
// the voice's own words in it, an introduction or two texts joined, do not
// matter. The Concierge's log line of a repeat (heldSpeaks) comes as the
// text is queued, and only says why none was heard.
func (r *requestRun) heldSpoken(target *corpusTarget) (bool, string) {
	key := strings.ToUpper(target.Issue)
	matches := func(task *storage.VoiceTask) bool {
		return (key != "" && task.IssueKey == key) || (target.Session != "" && task.Holder == "session:"+target.Session)
	}
	taskOf := func(id string) *storage.VoiceTask {
		for i := range r.tasks {
			if task := &r.tasks[i]; task.ID == id && matches(task) {
				return task
			}
		}
		return nil
	}
	for i := range r.tasks {
		task := &r.tasks[i]
		if task.SpokenAt != nil && r.holds(*task.SpokenAt) && matches(task) {
			return true, fmt.Sprintf("the answer of task %s (%s) was spoken", task.ID, task.IssueKey)
		}
	}
	for _, heard := range r.heard {
		if task := taskOf(heard.Task); task != nil && r.holds(heard.At) {
			return true, fmt.Sprintf("the answer of task %s (%s) was spoken again: the speech the Supervisor gave it to played to its end", task.ID, task.IssueKey)
		}
	}
	for _, speak := range r.heldSpeaks {
		if taskOf(speak.Task) != nil && r.holds(speak.At) {
			return false, "a held answer of " + target.String() + " was queued to be spoken again, and the speech the Supervisor gave it to did not play to its end in its span"
		}
	}
	return false, "no held answer of " + target.String() + " was spoken in its span"
}

// replayActs are the acts the replay records and the code check matches: a
// question (ask_agent) and a notice that takes a reply (tell_agent), each to
// a session or a role.
var replayActs = []string{"ask_agent", "tell_agent"}

// actHolds reports whether an act of o's kind reached o's target in the span:
// ask_agent, a question, or tell_agent, a notice that takes a reply. A
// notice that asks none ends, replaces or cancels a question, and is no act.
func (r *requestRun) actHolds(o *corpusOutcome) (bool, string) {
	var acts []string
	for i := range r.sends {
		send := &r.sends[i]
		if !r.holds(send.At) {
			continue
		}
		to := send.Target
		if send.Role != "" {
			to = "role " + send.Role + " (" + send.Target + ")"
		}
		acts = append(acts, send.act()+" to "+to)
		if send.act() == o.Act && r.reaches(send, o.Target) {
			return true, fmt.Sprintf("a dry %s to %s", send.act(), to)
		}
	}
	why := "no act in its span"
	if len(acts) > 0 {
		why = "its span's sends were " + strings.Join(acts, ", ")
	}
	if !slices.Contains(replayActs, o.Act) {
		why += "; and the replay records no act of kind " + o.Act + " yet"
	}
	return false, why
}

// issueKeys finds whole issue keys in a text, by word boundaries: ABC-123
// is not ABC-12.
var issueKeys = regexp.MustCompile(`\b[A-Z][A-Z0-9]*-[0-9]+\b`)

// reaches reports whether send went to target: an issue its ledger task
// names, or, for a task that names none, that its text names as a whole key;
// a session by id; or a session whose registry title, as known when the send
// began (envoySend.Title), holds the title's words.
func (r *requestRun) reaches(send *envoySend, target *corpusTarget) bool {
	switch {
	case target.Issue != "":
		key := strings.ToUpper(target.Issue)
		if i := slices.IndexFunc(r.tasks, func(t storage.VoiceTask) bool { return t.ID == send.EventID }); i >= 0 && r.tasks[i].IssueKey != "" {
			return r.tasks[i].IssueKey == key
		}
		return slices.Contains(issueKeys.FindAllString(strings.ToUpper(send.Text), -1), key)
	case target.Session != "":
		return send.Target == target.Session
	case target.Role != "":
		return send.Role == target.Role
	case target.Title != "":
		title := strings.ToLower(send.Title)
		return send.TitleRead && title != "" && strings.Contains(title, strings.ToLower(target.Title))
	}
	return false
}

// A request's result: useful, not useful, or, when the judge failed or gave
// no reason, unjudged.
const (
	resultUseful      = "USEFUL"
	resultNotUseful   = "NOT USEFUL"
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

// requestResult is a request's result: with no judge, the code check's; with
// one that failed, unjudged; else useful when both say so.
func requestResult(code verdict, judge *judgeReport) string {
	switch {
	case judge != nil && judge.failed():
		return resultJudgeFailed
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
const judgePrompt = `You judge a meeting voice named Wispr on one request the room made of it. You get the room's words, the two minutes of transcript before them, what Wispr said and when (and whether the speaker played it whole, cut it, or never played it), what it did (its Dispatch reads and its Envoy calls, which were not sent), the outcomes the request accepts, the facts a useful answer holds, and a note on what useful means for this request. Mark it useful only when what Wispr said or did gives the room what it asked for: one of the accepted outcomes, and, where it answers, the facts. Answer only with the JSON object {"useful": true or false, "why": "one sentence"}.`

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

// replayJudge is the model judge, of another maker than the Concierge's
// model, built from the config's providers as cmd/ear-corpus builds its
// judge.
type replayJudge struct {
	generator   concierge.Generator
	model       string
	temperature *float32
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

// newReplayJudge builds the judge on ref, a provider/model of cfg. It refuses
// a model whose maker it cannot tell, the judge's or the Concierge's (it
// fails closed), and one the Concierge's model's maker also makes.
func newReplayJudge(ctx context.Context, cfg *config.Config, ref string) (*replayJudge, error) {
	judged, err := cfg.ResolveModel(config.RoleConcierge, cfg.Concierge.Model)
	if err != nil {
		return nil, err
	}
	m, err := cfg.ResolveModel(config.RoleConcierge, ref)
	if err != nil {
		return nil, err
	}
	conciergeMaker, ok := makerOf(judged.Model)
	if !ok {
		return nil, fmt.Errorf("cannot tell the maker of the Concierge's model %s, so cannot tell the judge is another maker's", cfg.Concierge.Model)
	}
	judgeMaker, ok := makerOf(m.Model)
	switch {
	case !ok:
		return nil, fmt.Errorf("cannot tell the maker of the judge %s; judge with a model the replay knows the maker of", ref)
	case judgeMaker == conciergeMaker:
		return nil, fmt.Errorf("the judge %s and the Concierge's model %s are both of the maker %s; judge with another maker's", ref, cfg.Concierge.Model, judgeMaker)
	}
	p, _, err := unitProviders.of(cfg).Model(cfg, config.RoleConcierge, ref)
	if err != nil {
		return nil, err
	}
	if err := p.Ready(); err != nil {
		return nil, err
	}
	generator, err := concierge.NewGenerator(ctx, p)
	if err != nil {
		return nil, err
	}
	j := &replayJudge{generator: generator, model: m.Model}
	// 0, so a request gets the same verdict each run, but none on an OpenAI
	// API provider, whose reasoning models refuse any but 1 (cmd/ear-corpus).
	if m.Config.API != config.APIOpenAI {
		j.temperature = genai.Ptr[float32](0)
	}
	return j, nil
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
	request := &genai.GenerateContentConfig{
		SystemInstruction:  genai.NewContentFromText(judgePrompt, genai.RoleUser),
		Temperature:        j.temperature,
		ResponseMIMEType:   "application/json",
		ResponseJsonSchema: judgeSchema,
	}
	var answer strings.Builder
	for response, err := range j.generator.GenerateContentStream(ctx, j.model, []*genai.Content{genai.NewContentFromText(b.String(), genai.RoleUser)}, request) {
		if err != nil {
			return verdict{}, quietModelError(err)
		}
		if response == nil || len(response.Candidates) == 0 || response.Candidates[0].Content == nil {
			continue
		}
		for _, part := range response.Candidates[0].Content.Parts {
			if !part.Thought {
				answer.WriteString(part.Text)
			}
		}
	}
	var got struct {
		Useful *bool  `json:"useful"`
		Why    string `json:"why"`
	}
	decoder := json.NewDecoder(strings.NewReader(answer.String()))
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

// quietModelError is a model error without the server's message, which may
// quote the request: an API error keeps its code and status, and a transport
// error loses the URL, which can hold a key.
func quietModelError(err error) error {
	var refused genai.APIError
	var refusedPointer *genai.APIError
	var transport *url.Error
	switch {
	case errors.As(err, &refused):
		return fmt.Errorf("the model answered %d %s", refused.Code, refused.Status)
	case errors.As(err, &refusedPointer):
		return fmt.Errorf("the model answered %d %s", refusedPointer.Code, refusedPointer.Status)
	case errors.As(err, &transport):
		return transport.Err
	}
	return err
}
