package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Note is something the functions learned outside a call: a queued write
// sent or failed, or an agent's reply. The call shows it on the page and
// tells the engine. A failure's note (failed, unknown) has an ID, and is
// kept until the live page acknowledges it (Ack).
type Note struct {
	ID      string    `json:"id,omitempty"`
	Kind    string    `json:"kind"` // sent, failed, unknown, agent_reply
	Act     string    `json:"act,omitempty"`
	Ask     string    `json:"ask,omitempty"` // the ask id of a queued write
	Title   string    `json:"title,omitempty"`
	Text    string    `json:"text"`
	Session string    `json:"session,omitempty"`
	At      time.Time `json:"at"`
}

// FunctionsConfig is what the phone's functions use.
type FunctionsConfig struct {
	// Set is the function set (internal/voice/tools) built with only its
	// Dispatch reader: dispatch_search, dispatch_read and people. nil
	// declares none of them.
	Set      *tools.Set
	Dispatch *Dispatch
	// GitHub, when set, declares github_pull, github_file and
	// github_job_log.
	GitHub *GitHub
	Audit  *Audit
	// QueueWait is how long a queued write waits; 0 is QueueWait.
	QueueWait time.Duration
	// ReplyPoll is how often an agent's reply is looked for, ReplyWatch for
	// how long after the message; 0 is 10 s and 30 minutes.
	ReplyPoll, ReplyWatch time.Duration
	// Decline turns decline_ask on. Off, it queues and sends nothing and
	// tells the voice to have Sami decline in Dispatch: Dispatch's decline
	// route checks no edit revision, so an edit between the read and the
	// decline could decline a question Sami never heard. Turn it on, and
	// the instructions' decline line (workRules) with it, once the route
	// takes expected_edited_at.
	Decline bool
	Logf    func(string, ...any)
}

// handler is one phone function.
type handler struct {
	function tools.Function
	run      func(context.Context, *tools.Call) tools.Result
}

// askSnap is an ask as the voice last read it to the model: what Sami was
// told. A write on the ask is bound to it, and refused when the ask has
// changed since.
type askSnap struct {
	EditedAt         *string
	Labels           []string
	RequestedVersion int
	// Docs is each document an approval asks to approve, at the version
	// asked when it was read.
	Docs []ApprovalDoc
	// Full is set once Sami has heard read_ask's read of the whole ask: for
	// an approval, each document with the version read (Told), in speeches
	// that began after the read (Heard). A review is bound to the document
	// versions of that read. A read he has not heard yet leaves it unset.
	Full bool
	// Told is, for each of Docs, whether Sami has heard it named with the
	// version read since the read.
	Told []bool
	// ReadAt is when read_ask read the ask, until Sami has heard it (Full).
	ReadAt time.Time
	// ToldAt is when Sami had heard the read whole (Full): his words for a
	// review must come after it.
	ToldAt time.Time
	// Title, Question, IssueKey and Session (its author's) are what Sami's
	// words can name the ask by (intent).
	Title, Question, IssueKey, Session string
}

// names are what Sami's words, and the voice's, name the ask by: its
// issue's title, its question and its documents.
func (s *askSnap) names() []string {
	out := []string{s.Title, s.Question}
	for i := range s.Docs {
		out = append(out, s.Docs[i].Name)
	}
	return out
}

// sameDocs holds when a and b ask to approve the same documents at the
// same versions, in any order.
func sameDocs(a, b []ApprovalDoc) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.ContainsFunc(b, func(y ApprovalDoc) bool {
			return y.ArtifactID == x.ArtifactID && y.RequestedVersion == x.RequestedVersion
		}) {
			return false
		}
	}
	return true
}

func sameEdit(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// changedSince says how the ask changed since snap, or "".
func changedSince(snap *askSnap, a *Ask) string {
	if !sameEdit(snap.EditedAt, a.EditedAt) {
		return "The ask was edited since it was read to Sami. Call read_ask and tell him what it says now before he decides."
	}
	if snap.RequestedVersion > 0 && a.Approval != nil && a.Approval.RequestedVersion != snap.RequestedVersion {
		return "A newer version was posted for approval since it was read to Sami. Call read_ask and tell him what changed before he decides."
	}
	if len(snap.Docs) > 0 && a.Approval != nil && !sameDocs(snap.Docs, a.Approval.Docs()) {
		return "The documents this approval asks for changed since it was read to Sami. Call read_ask and tell him what it asks now before he decides."
	}
	return ""
}

// stillOpen says why a queued write on ask a must not leave now, or "": the
// ask closed, or changed since snap.
func stillOpen(snap *askSnap, a *Ask) string {
	if a.State != "" && a.State != "open" {
		return "the ask is " + a.State + " now"
	}
	return changedSince(snap, a)
}

// snapshot is the ask as last read to the model.
func (f *Functions) snapshot(id string) (askSnap, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.snaps[id]
	return s, ok
}

// act is a write made at once: a comment or a message.
type act struct {
	ID, Kind, Target, Title, Text string
	CommentID, MessageID          string
	Session                       string
	At                            time.Time
	Undone                        bool
	undoing                       bool // an undo of it is on its way
}

// runningCall is a function call begun and not ended.
type runningCall struct {
	ctx       context.Context
	cancel    context.CancelFunc
	taken     bool   // Run took it
	cancelled bool   // Cancel came: no write of it is queued from then on
	act       string // the write it queued (admit)
}

// registry is one conversation's function calls: an id is its own, so an
// id a closed conversation used runs in a new one.
type registry struct {
	running map[string]*runningCall
	// done is each call id that ran, was refused or was cancelled, with the
	// write it queued: the same id is not run again.
	done map[string]string
}

func newRegistry() *registry {
	return &registry{running: map[string]*runningCall{}, done: map[string]string{}}
}

// callRef names a call in its conversation, in the context it runs under.
type callRef struct{ conv, id string }

type callRefKey struct{}

// maxPending bounds the failures kept until the page acknowledges them.
const maxPending = 20

// workersWait bounds Close's wait for the call workers.
const workersWait = 30 * time.Second

// Functions is what the phone voice can call: the function set's Dispatch
// reads and the phone's Inbox functions, declared to the engine as one list.
type Functions struct {
	cfg      FunctionsConfig
	handlers map[string]handler
	queue    *Queue
	logf     func(string, ...any)
	// workers counts the call workers running (Go); Close waits for them.
	workers sync.WaitGroup

	mu sync.Mutex
	// convs is each open conversation's registry; "" is that of calls run
	// with no conversation (Functions.Run).
	convs map[string]*registry
	nConv int
	// closing is set by Close: no worker starts from then on.
	closing bool
	// pending is each failure note the live page has not acknowledged yet.
	pending   []Note
	nNotes    int
	refs      map[string]string // ask ref (a1) to ask id
	ids       map[string]string // ask id to ref
	snaps     map[string]askSnap
	acts      []*act
	nComments int
	nMessages int
	replies   []Note
	seen      map[string]bool // reply ids already noted
	listeners map[int]func(*Note)
	nListen   int
	ctx       context.Context
	stop      context.CancelFunc
	// used is each write an utterance of Sami's authorized, by utterance,
	// action and target, and when (Authorize): it authorizes no other.
	used map[string]time.Time
	// undoTo is the write each authorized undo call takes back, as
	// Authorize resolved it from Sami's words: the call's own act is never
	// taken on its word.
	undoTo map[*tools.Call]string
}

// NewFunctions returns the phone's functions.
func NewFunctions(cfg FunctionsConfig) *Functions {
	f := &Functions{
		cfg: cfg, handlers: map[string]handler{}, convs: map[string]*registry{"": newRegistry()},
		refs: map[string]string{}, ids: map[string]string{}, snaps: map[string]askSnap{}, seen: map[string]bool{}, listeners: map[int]func(*Note){},
		logf: cfg.Logf,
	}
	if f.logf == nil {
		f.logf = logf
	}
	if f.cfg.ReplyPoll == 0 {
		f.cfg.ReplyPoll = 10 * time.Second
	}
	if f.cfg.ReplyWatch == 0 {
		f.cfg.ReplyWatch = 30 * time.Minute
	}
	f.ctx, f.stop = context.WithCancel(context.Background())
	f.queue = NewQueue(cfg.QueueWait, f.queueDone)
	f.register()
	return f
}

// Conversation is one conversation's side of the functions: its call ids
// are its own, and End drops them.
type Conversation struct {
	f   *Functions
	key string
}

// Conversation opens a conversation's registry of calls.
func (f *Functions) Conversation() *Conversation {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nConv++
	key := "conv" + strconv.Itoa(f.nConv)
	f.convs[key] = newRegistry()
	return &Conversation{f: f, key: key}
}

// Begin is Functions.Begin in the conversation.
func (c *Conversation) Begin(ctx context.Context, id string) bool { return c.f.begin(ctx, c.key, id) }

// Run is Functions.Run in the conversation.
func (c *Conversation) Run(ctx context.Context, call *tools.Call) tools.Result {
	return c.f.run(ctx, c.key, call)
}

// Cancel is Functions.Cancel in the conversation.
func (c *Conversation) Cancel(id string) (undone Pending, ok bool) { return c.f.cancel(c.key, id) }

// Refuse is Functions.Refuse in the conversation.
func (c *Conversation) Refuse(call *tools.Call, why, say string) tools.Result {
	return c.f.refuse(c.key, call, why, say)
}

// End drops the conversation's registry: its ids are free again.
func (c *Conversation) End() {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	delete(c.f.convs, c.key)
}

// Go runs fn, a call's worker, and reports true; once Close has begun it
// runs nothing and reports false. Close waits for the workers it ran.
func (f *Functions) Go(fn func()) bool {
	f.mu.Lock()
	if f.closing {
		f.mu.Unlock()
		return false
	}
	f.workers.Add(1)
	f.mu.Unlock()
	go func() {
		defer f.workers.Done()
		fn()
	}()
	return true
}

// Queue is the functions' send queue.
func (f *Functions) Queue() *Queue { return f.queue }

const noArgs = `{"type":"object","properties":{},"additionalProperties":false}`

// schema is a JSON schema of an object of string properties, the named
// ones required. Only keywords a Gemini think entry carries are used
// (dgagent.GeminiKeywords): no arrays, no enums.
func schema(properties, required string) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{` + properties + `},"required":[` + required + `],"additionalProperties":false}`)
}

func (f *Functions) register() {
	add := func(name, description string, params json.RawMessage, writes bool, run func(context.Context, *tools.Call) tools.Result) {
		f.handlers[name] = handler{function: tools.Function{Name: name, Description: description, Parameters: params, Writes: writes}, run: run}
	}
	if f.cfg.Dispatch != nil {
		add("inbox", "List the asks that wait on Sami in his Dispatch Inbox, most urgent first. Each ask has a ref (a1, a2, …) for the other functions; never say a ref, an id or a link aloud. An ask marked changed_since_read changed since it was read to Sami: call read_ask and tell him what it says now before he decides on it.", json.RawMessage(noArgs), false, f.inbox)
		add("read_ask", "Read one ask in full: its question, its options with what each does, who asks and their session, its thread, the pull requests it names, and for an approval every document it asks to approve, each with its version and what changed in it since the version Sami approved, or else since the version before, or that what changed cannot be told. Tell Sami all of it: an approval counts as told only once he has heard you name each document with its version.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox, such as a2"}`, `"ask"`), false, f.readAsk)
		add("answer_ask", "Answer a question ask with Sami's choice. option is the exact label of the option he chose, or its number; text is his own words when he gave any; one of the two is needed. The answer is queued and sent "+f.queue.Wait().String()+" after you finish saying what you queued; undo until then cancels it. After the call, say in one short sentence what you queued on which ask, and that it leaves in a few seconds unless he says undo: never that it is answered or sent.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"option":{"type":"string","description":"The chosen option's exact label or number; separate several with |"},"text":{"type":"string","description":"Sami's own words for the answer, if he gave any"}`, `"ask"`), true, f.answerAsk)
		add("review", "Approve an approval ask (decision approve), or request changes to it (decision request_changes, with reason: what Sami wants changed, in his words). The verdict is on every document the ask holds: name them all to Sami first (read_ask). The review is queued and sent "+f.queue.Wait().String()+" after you finish saying what you queued; undo until then cancels it. Say that it is queued, never that it is approved or sent.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"decision":{"type":"string","description":"approve or request_changes"},"reason":{"type":"string","description":"Sami's words; required to request changes"}`, `"ask","decision"`), true, f.review)
		if f.cfg.Decline {
			add("decline_ask", "Decline an ask: it closes with no answer, and the asking agent decides without one. Queued and sent "+f.queue.Wait().String()+" after you finish saying what you queued; undo until then cancels it.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"note":{"type":"string","description":"Sami's words, if any"}`, `"ask"`), true, f.declineAsk)
		} else {
			// It sends nothing: no write gate, so the voice always learns to
			// send Sami to Dispatch.
			add("decline_ask", "Declines are made in Dispatch, not by voice: this declines nothing, and tells you what to say when Sami asks to decline an ask.", schema(`"ask":{"type":"string","description":"The ask's ref from inbox"},"note":{"type":"string","description":"Sami's words, if any"}`, `"ask"`), false, f.declineAsk)
		}
		add("comment", "Write a comment on an issue as Sami, at once. body is what he asked to say, in his own words: a body with words he did not say is refused until you read it to him word for word and he says yes. Say after the call that it is posted; undo deletes it.", schema(`"issue":{"type":"string","description":"The issue key, from read_ask's issue_key"},"body":{"type":"string"}`, `"issue","body"`), true, f.comment)
		add("ask_agent", "Ask an agent session a question as Sami, at once: a side question; its reply comes later as a note. target is the session id, from read_ask's asked_by_session. text is Sami's own words: text with words he did not say is refused until you read it to him word for word and he says yes. Undo deletes the message.", schema(`"target":{"type":"string","description":"The session id"},"text":{"type":"string"}`, `"target","text"`), true, f.askAgent)
		add("tell_agent", "Tell an agent session to do something, as Sami, at once: it steers the session's work. target is the session id, from read_ask's asked_by_session. text is Sami's own words: text with words he did not say is refused until you read it to him word for word and he says yes. Undo deletes the message.", schema(`"target":{"type":"string","description":"The session id"},"text":{"type":"string"}`, `"target","text"`), true, f.tellAgent)
		add("agent_replies", "Read the replies agents sent to the messages Sami sent from this voice.", json.RawMessage(noArgs), false, f.agentReplies)
		add("undo", "Take back the write Sami's words name, or else his newest: a queued answer, review or decline is cancelled before it is sent, a comment deleted, a message deleted or withdrawn. Sami's words decide which: act, the write's act from its result (q1, c1, m1), is followed only when his words name that write; leave it empty for the newest.", schema(`"act":{"type":"string","description":"The act from the write's result, when Sami names that write; empty for the newest"}`, ``), true, f.undo)
	}
	if f.cfg.GitHub != nil {
		add("github_pull", "Read a GitHub pull request: title, state, body, each reviewer's latest verdict and words, and its checks with the failing ones. repo is owner/name.", schema(`"repo":{"type":"string"},"number":{"type":"integer","minimum":1}`, `"repo","number"`), false, f.githubPull)
		add("github_file", "Read a file of a GitHub repository at ref (a branch, tag or commit; empty for the default branch).", schema(`"repo":{"type":"string"},"path":{"type":"string"},"ref":{"type":"string"}`, `"repo","path"`), false, f.githubFile)
		add("github_job_log", "Read the end of a CI job's log. job is failing[].job of github_pull.", schema(`"repo":{"type":"string"},"job":{"type":"integer","minimum":1}`, `"repo","job"`), false, f.githubJobLog)
	}
}

// Functions declares the set's functions and the phone's, ordered by name.
func (f *Functions) Functions() []tools.Function {
	var out []tools.Function
	if f.cfg.Set != nil {
		for _, fn := range f.cfg.Set.Functions() {
			if _, mine := f.handlers[fn.Name]; !mine {
				out = append(out, fn)
			}
		}
	}
	for _, h := range f.handlers {
		out = append(out, h.function)
	}
	slices.SortFunc(out, func(a, b tools.Function) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Writes reports whether the function name writes or sends.
func (f *Functions) Writes(name string) bool {
	for _, fn := range f.Functions() {
		if fn.Name == name {
			return fn.Writes
		}
	}
	return false
}

// Labels is each ask's option labels, as last read to the model, by ask id.
func (f *Functions) Labels() map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]string, len(f.snaps))
	for id := range f.snaps {
		out[id] = slices.Clone(f.snaps[id].Labels)
	}
	return out
}

// Heard takes words of the voice that Sami heard to their end, of a speech
// whose first words came at began, as the voice presenting an ask, and
// returns that ask's id, or "". The ask they name best, by two words or
// more of its title, question and documents and more than any other, is
// the one presented. A read_ask read is told to Sami only by speeches he
// heard that began after the read, speak of that ask (a word of its names)
// and name no other better, and for an approval only once they have named
// each document with the version read (toldDocs). From then on a review is
// bound to the document versions of that read (askSnap.Full).
func (f *Functions) Heard(text string, began time.Time) string {
	said := nameStems(text)
	toks := strings.Fields(norm(text))
	f.mu.Lock()
	defer f.mu.Unlock()
	scores := make(map[string]int, len(f.snaps))
	best, bestN, tie := "", 0, false
	for id := range f.snaps {
		s := f.snaps[id]
		n := nameScore(said, s.names())
		scores[id] = n
		switch {
		case n > bestN:
			best, bestN, tie = id, n, false
		case n == bestN:
			tie = true
		}
	}
	named := ""
	if bestN >= 2 && !tie {
		named = best
	}
	read, readAt := "", time.Time{}
	for id := range f.snaps {
		s := f.snaps[id]
		if s.ReadAt.IsZero() || began.Before(s.ReadAt) || scores[id] == 0 || named != "" && named != id {
			continue
		}
		if read == "" || s.ReadAt.After(readAt) {
			read, readAt = id, s.ReadAt
		}
		s.Told = toldDocs(toks, s.Docs, s.Told)
		if !slices.Contains(s.Told, false) {
			s.Full, s.ReadAt, s.Told, s.ToldAt = true, time.Time{}, nil, time.Now()
		}
		f.snaps[id] = s
	}
	if named != "" {
		return named
	}
	return read
}

// toldDocs is told, which of docs Sami has heard named with the version
// read, with those words toks names so: a word of a document's name whose
// nearest number after it, or before it when none follows, is the
// version ("the checklist at version 4", "version four of the checklist").
// A document whose name holds no word that can name it is told by its
// version alone.
func toldDocs(toks []string, docs []ApprovalDoc, told []bool) []bool {
	out := make([]bool, len(docs))
	copy(out, told)
	nums := make([]string, len(toks))
	for i, t := range toks {
		if c := canon(t); strings.Trim(c, "0123456789") == "" {
			nums[i] = c
		}
	}
	nearest := func(k int) string {
		for j := k + 1; j < len(nums); j++ {
			if nums[j] != "" {
				return nums[j]
			}
		}
		for j := k - 1; j >= 0; j-- {
			if nums[j] != "" {
				return nums[j]
			}
		}
		return ""
	}
	for i := range docs {
		version := strconv.Itoa(docs[i].RequestedVersion)
		stems := nameStems(docs[i].Name)
		if len(stems) == 0 {
			out[i] = out[i] || slices.Contains(nums, version)
			continue
		}
		for k, t := range toks {
			if !out[i] && stems[stem(t)] && nearest(k) == version {
				out[i] = true
			}
		}
	}
	return out
}

// AskOf is the id of the ask a write call acted on, or "" for a write on no
// ask (a comment or a message) or one whose ask does not resolve.
func (f *Functions) AskOf(call *tools.Call, _ tools.Result) string {
	var args struct {
		Ask string `json:"ask"`
	}
	if decode(call, &args) != nil || strings.TrimSpace(args.Ask) == "" {
		return ""
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return ""
	}
	return id
}

// ActState is the state of write act: a queued write's (StateQueued and
// the rest); for a comment or a message StateSent, or StateCancelled once
// undone; "" for no such act.
func (f *Functions) ActState(act string) string {
	items := f.queue.Items()
	for i := range items {
		if items[i].Act == act {
			return items[i].State
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.acts {
		if a.ID == act {
			if a.Undone {
				return StateCancelled
			}
			return StateSent
		}
	}
	return ""
}

// Begin registers call id as the engine gives it, before anything runs it:
// a cancel that comes before Run starts still stops it. It refuses an id
// that was begun, run, refused or cancelled before, so one call is never
// made twice. It is for calls in no conversation; a call's own are its
// Conversation's.
func (f *Functions) Begin(ctx context.Context, id string) bool { return f.begin(ctx, "", id) }

func (f *Functions) begin(ctx context.Context, conv, id string) bool {
	if id == "" {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reg := f.convs[conv]
	if reg == nil {
		return false // the conversation ended
	}
	if _, done := reg.done[id]; done || reg.running[id] != nil {
		return false
	}
	c, cancel := context.WithCancel(ctx)
	reg.running[id] = &runningCall{ctx: c, cancel: cancel}
	return true
}

// take is the context a run of call id runs under, registering the call
// when no Begin did, or why it must not run.
func (f *Functions) take(ctx context.Context, conv, id string) (context.Context, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == "" {
		return ctx, "" // a call with no id cannot be cancelled or repeated
	}
	reg := f.convs[conv]
	if reg == nil {
		return nil, "The conversation of this call has ended."
	}
	r := reg.running[id]
	_, done := reg.done[id]
	switch {
	case r != nil && !r.taken:
		r.taken = true
	case r != nil || done:
		return nil, "A function call with this id was already run or cancelled."
	default:
		c, cancel := context.WithCancel(ctx)
		r = &runningCall{ctx: c, cancel: cancel, taken: true}
		reg.running[id] = r
	}
	return context.WithValue(r.ctx, callRefKey{}, callRef{conv: conv, id: id}), ""
}

// finish ends call id: it is done, and never runs again. The write it
// queued stays on its record, for a cancel that comes after its run.
func (f *Functions) finish(conv, id string) {
	f.mu.Lock()
	var r *runningCall
	if reg := f.convs[conv]; reg != nil {
		r = reg.running[id]
		delete(reg.running, id)
		if id != "" {
			act := ""
			if r != nil {
				act = r.act
			}
			reg.done[id] = act
		}
	}
	f.mu.Unlock()
	if r != nil {
		r.cancel()
	}
}

// admit is Queue.Add's check of the call that queues a write, run under
// the queue's lock: a cancelled call queues nothing, and an admitted one
// records its act, so a cancel that comes after it undoes the act.
func (f *Functions) admit(ctx context.Context) func(act string) bool {
	ref, _ := ctx.Value(callRefKey{}).(callRef)
	return func(act string) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		if reg := f.convs[ref.conv]; reg != nil && ref.id != "" {
			if r := reg.running[ref.id]; r != nil {
				if r.cancelled {
					return false
				}
				r.act = act
			}
		}
		return true
	}
}

// notQueued is a write's result when the queue refused it.
func (f *Functions) notQueued(call *tools.Call, err error) tools.Result {
	if errors.Is(err, ErrQueueClosed) {
		f.cfg.Audit.Write(call.ID, "refused_shutdown", map[string]any{"function": call.Name})
		return jsonOut(tools.StatusRefused, map[string]string{"error": err.Error() + ": nothing was queued or sent.", "say": "Tell Sami the voice is stopping and nothing was sent; he can do it in Dispatch."})
	}
	return jsonOut(tools.StatusCancelled, map[string]string{"error": err.Error() + ": nothing was queued or sent."})
}

// Refuse ends a begun call without running it, and records why. say tells
// the model what to say to Sami.
func (f *Functions) Refuse(call *tools.Call, why, say string) tools.Result {
	return f.refuse("", call, why, say)
}

func (f *Functions) refuse(conv string, call *tools.Call, why, say string) tools.Result {
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	f.cfg.Audit.Write(call.ID, "write_refused", map[string]any{"function": call.Name, "why": why})
	f.finish(conv, call.ID)
	out := map[string]string{"error": why}
	if say != "" {
		out["say"] = say
	}
	r := jsonOut(tools.StatusRefused, out)
	f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": r.Output})
	return r
}

// Run runs a call in no conversation, and records it and its result in
// the audit log.
func (f *Functions) Run(ctx context.Context, call *tools.Call) tools.Result {
	return f.run(ctx, "", call)
}

func (f *Functions) run(ctx context.Context, conv string, call *tools.Call) tools.Result {
	f.cfg.Audit.Write(call.ID, "call", map[string]any{"function": call.Name, "args": string(call.Args), "heard": call.Heard})
	ctx, why := f.take(ctx, conv, call.ID)
	if why != "" {
		r := refused(why)
		f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": r.Output})
		return r
	}
	defer f.finish(conv, call.ID)
	var r tools.Result
	if h, ok := f.handlers[call.Name]; ok {
		r = h.run(ctx, call)
	} else if f.cfg.Set != nil {
		r = f.cfg.Set.Run(ctx, *call)
	} else {
		r = jsonOut(tools.StatusError, map[string]string{"error": "no function " + call.Name})
	}
	f.cfg.Audit.Write(call.ID, "result", map[string]any{"function": call.Name, "status": string(r.Status), "output": cut(r.Output, 4000)})
	return r
}

// Cancel withdraws a call in no conversation (Conversation.Cancel).
func (f *Functions) Cancel(id string) (undone Pending, ok bool) { return f.cancel("", id) }

// cancel withdraws a call: a write at once not yet sent is not made, a
// write not yet queued is never queued (admit), and a write it queued is
// undone, still queued: the engine takes no answer of a call it withdrew,
// so the voice never tells Sami of it. A call cancelled before it was
// begun never runs. It reports the write it undid.
func (f *Functions) cancel(conv, id string) (undone Pending, ok bool) {
	f.mu.Lock()
	var r *runningCall
	act := ""
	if reg := f.convs[conv]; reg != nil {
		r = reg.running[id]
		switch {
		case r != nil:
			r.cancelled = true
			act = r.act
		case id != "":
			act = reg.done[id]
			reg.done[id] = act
		}
	}
	f.mu.Unlock()
	if r != nil {
		r.cancel()
	}
	if f.cfg.Set != nil {
		f.cfg.Set.Cancel(id)
	}
	if act == "" {
		return Pending{}, false
	}
	p, err := f.queue.Undo(act)
	if err != nil {
		return Pending{}, false
	}
	f.cfg.Audit.Write(id, "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "by": "cancel"})
	return p, true
}

// Listen calls fn with each note until remove, first with each failure the
// live page has not acknowledged (Ack): one no call was there to hear, or
// whose page went before it said it had it.
func (f *Functions) Listen(fn func(*Note)) (remove func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nListen++
	id := f.nListen
	f.listeners[id] = fn
	if pending := slices.Clone(f.pending); len(pending) > 0 {
		go func() {
			for i := range pending {
				fn(&pending[i])
			}
		}()
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.listeners, id)
	}
}

// Ack takes the live page's word that it has note id: it is not sent again.
func (f *Functions) Ack(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.pending {
		if f.pending[i].ID == id {
			f.pending = slices.Delete(f.pending, i, i+1)
			return
		}
	}
}

func (f *Functions) note(n *Note) {
	if n.At.IsZero() {
		n.At = time.Now()
	}
	f.mu.Lock()
	if n.Kind == "failed" || n.Kind == "unknown" {
		// Kept until the live page says it has it: Sami hears of it on
		// the next call when no page takes it now.
		f.nNotes++
		n.ID = "n" + strconv.Itoa(f.nNotes)
		f.pending = append(f.pending, *n)
		if len(f.pending) > maxPending {
			f.pending = f.pending[len(f.pending)-maxPending:]
		}
	}
	listeners := make([]func(*Note), 0, len(f.listeners))
	for _, fn := range f.listeners {
		listeners = append(listeners, fn)
	}
	if n.Kind == "agent_reply" {
		f.replies = append(f.replies, *n)
	}
	f.mu.Unlock()
	for _, fn := range listeners {
		fn(n)
	}
}

// Close stops the functions as the program stops: admission of new call
// workers closes, the workers running end (main cancelled their calls) or
// workersWait passes, then the writes still queued are sent, as Sami was
// told they would be, each outcome audited, and the reply watch stops. A
// write queued after the flush begins is refused (refused_shutdown).
func (f *Functions) Close() {
	f.mu.Lock()
	f.closing = true
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		f.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(workersWait):
		f.logf("phone: call workers still run after %v; the queue is sent without them", workersWait)
	}
	f.queue.Flush()
	f.stop()
}

// Turn is what a write is bound to in Sami's current turn: his own words
// since the voice last spoke (none judged echo) and when they began, the
// voice's last proposal he heard to its end before them, and the ask the
// voice last presented before them.
type Turn struct {
	Words, Proposal, Presented string
	// Since is when his words began: the utterance whose authorizations
	// are used once (Authorize). Zero takes Words for the utterance.
	Since time.Time
}

// usedFor is how long Authorize keeps an utterance's authorizations.
const usedFor = time.Hour

// Authorize says why Sami's words of turn t do not ask for write call, and
// what the voice should ask him, or "" when they do (intent). His words
// authorize one write of an action on a target: a second call on them is
// refused. An undo is bound to the write his words take back.
func (f *Functions) Authorize(call *tools.Call, t Turn) (why, say string) {
	var args struct {
		Ask, Option, Decision, Issue, Target, Act, Body, Text string
	}
	_ = decode(call, &args)
	if call.Name == "undo" {
		return f.authorizeUndo(call, args.Act, t)
	}
	target := targetInfo{Proposal: t.Proposal}
	key, title := "", ""
	switch call.Name {
	case "answer_ask", "review", "decline_ask":
		id, err := f.askID(args.Ask)
		if err != nil {
			return err.Error(), "Call inbox for the asks, then ask Sami which one he means."
		}
		snap, ok := f.snapshot(id)
		if !ok {
			return "Read the ask to Sami first (inbox or read_ask): a write is bound to what he heard.", ""
		}
		key, title = id, snap.Title
		if call.Name == "review" && snap.Full && !t.Since.IsZero() && t.Since.Before(snap.ToldAt) {
			return "Not done: Sami's words came before he had heard each document of the approval with its version.",
				"Nothing was written. Ask Sami now whether he approves, after what you told him of each document, and act on what he says."
		}
		target.Presented = id == t.Presented
		target.Names, target.Others = f.targetNames(id, func(id string, _ *askSnap) string { return id })
		if call.Name == "answer_ask" {
			options := make([]Option, len(snap.Labels))
			for i, l := range snap.Labels {
				options[i].Label = l
			}
			if labels, err := matchOptions(options, args.Option); err == nil {
				for _, l := range labels {
					target.Options = append(target.Options, chosenOption{Number: slices.Index(snap.Labels, l) + 1, Label: l})
				}
			}
		}
	case "comment", "ask_agent", "tell_agent":
		// A comment acts on an issue, a message on a session: named by the
		// asks on it, or by it.
		by := func(_ string, s *askSnap) string { return s.Session }
		key, target.Text = strings.TrimSpace(args.Target), args.Text
		if call.Name == "comment" {
			by = func(_ string, s *askSnap) string { return strings.ToUpper(s.IssueKey) }
			key, target.Text = strings.ToUpper(strings.TrimSpace(args.Issue)), args.Body
		}
		target.Names, target.Others = f.targetNames(key, by)
		f.mu.Lock()
		for id := range f.snaps {
			if s := f.snaps[id]; key != "" && by(id, &s) == key {
				title = s.Title
			}
		}
		if s, ok := f.snaps[t.Presented]; ok && key != "" {
			target.Presented = by(t.Presented, &s) == key
		}
		f.mu.Unlock()
	default:
		target.Any = true
	}
	kind := actionKind(call.Name, args.Decision)
	if ok, refusal := intent(call.Name, args.Decision, t.Words, &target); !ok {
		if refusal == whyUnbound {
			return "Not done: " + refusal + ".", readBack(call.Name, target.Text)
		}
		return "Not done: " + refusal + ".", plainly(kind, title)
	}
	// The action is the function and its kind: telling an agent and asking
	// it are two, an approval and a request for changes two.
	if !f.use(t, call.Name+" "+kind, key) {
		return "Not done: Sami's words already made this write once; one request makes one write.",
			"Nothing more was written. Ask Sami whether he wants it done again, and act when he says so."
	}
	return "", ""
}

// plainly is what the voice is told to ask Sami when his words do not ask
// for a write of kind (actionKind) on title.
func plainly(kind, title string) string {
	if title == "" {
		title = "the ask"
	}
	title = Plain(title)
	example := map[string]string{
		"approve":         "approve " + title,
		"request_changes": "request changes to " + title + ", because …",
		"answer":          "answer " + title + " with option two",
		"decline":         "decline " + title,
		"comment":         "comment on " + title + " that …",
		"message":         "tell the agent on " + title + " to …",
		"undo":            "undo that",
	}[kind]
	return "Nothing was written. Ask Sami to say plainly what to do, such as \"" + example + "\", and act only when he says it."
}

// readBack is what the voice is told when the text of comment or message
// call name is not Sami's words: read it to him, and send it on his yes.
func readBack(name, text string) string {
	ask := "Shall I tell the agent: "
	switch name {
	case "comment":
		ask = "Shall I post this comment: "
	case "ask_agent":
		ask = "Shall I ask the agent: "
	}
	return "Nothing was sent. Read Sami the exact text word for word, as a question such as \"" + ask + cut(Plain(text), 400) +
		"\", and make the call again with that same text only after he says yes."
}

// targetNames are the names of target key and of every other target, the
// asks read to the model grouped by by: an ask by its id, a comment's
// target by its issue, a message's by its session.
func (f *Functions) targetNames(key string, by func(id string, s *askSnap) string) (names []string, others [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	groups := map[string][]string{}
	for id := range f.snaps {
		s := f.snaps[id]
		if k := by(id, &s); k != "" {
			groups[k] = append(groups[k], s.names()...)
		}
	}
	for k, n := range groups {
		if k == key {
			names = n
		} else {
			others = append(others, n)
		}
	}
	return names, others
}

// use takes the authorization Sami's words of turn t give a write of
// action kind on target key: it reports false when they gave it before.
func (f *Functions) use(t Turn, kind, key string) bool {
	turn := t.Words
	if !t.Since.IsZero() {
		turn = strconv.FormatInt(t.Since.UnixNano(), 10)
	}
	k := turn + "\x00" + kind + "\x00" + key
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.used == nil {
		f.used = map[string]time.Time{}
	}
	for u, at := range f.used {
		if now.Sub(at) > usedFor {
			delete(f.used, u)
		}
	}
	if _, done := f.used[k]; done {
		return false
	}
	f.used[k] = now
	return true
}

// authorizeUndo is Authorize for undo: Sami's words must ask to take a
// write back, and decide which (resolveUndo). The call is bound to that
// write, and undo takes back no other.
func (f *Functions) authorizeUndo(call *tools.Call, act string, t Turn) (why, say string) {
	if ok, refusal := intent("undo", "", t.Words, &targetInfo{Proposal: t.Proposal, Any: true}); !ok {
		return "Not done: " + refusal + ".", plainly("undo", "")
	}
	resolved, ref, refusal := f.resolveUndo(act, t)
	if refusal != "" {
		return "Not done: " + refusal + ".", "Nothing was taken back. Tell Sami what his newest write from this voice is, and ask him which write he wants taken back."
	}
	if !f.use(t, "undo", ref) {
		return "Not done: Sami's words already took a write back; one request takes back one.",
			"Nothing more was taken back. Ask Sami whether he wants another write taken back, and which."
	}
	f.mu.Lock()
	if f.undoTo == nil {
		f.undoTo = map[*tools.Call]string{}
	}
	f.undoTo[call] = resolved
	f.mu.Unlock()
	return "", ""
}

// undoable is a write undo can take back: a queued write still queued, or a
// comment or a message not taken back. names are what Sami's words name
// it by.
type undoable struct {
	act, kind string
	names     []string
	at        time.Time
}

// undoables are the writes undo can take back, oldest first.
func (f *Functions) undoables() []*undoable {
	items := f.queue.Items()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*undoable
	for i := range items {
		p := &items[i]
		if p.State != StateQueued {
			continue
		}
		u := &undoable{act: p.Act, kind: p.Kind, names: []string{p.Title, p.Summary}, at: p.At}
		if s, ok := f.snaps[p.AskID]; ok {
			u.names = append(u.names, s.names()...)
		}
		out = append(out, u)
	}
	for _, a := range f.acts {
		if a.Undone || a.undoing {
			continue
		}
		text, _, _ := strings.Cut(a.Text, "\n\n(Sami, by voice") // its words, without its mark
		u := &undoable{act: a.ID, kind: a.Kind, names: []string{text}, at: a.At}
		for id := range f.snaps {
			s := f.snaps[id]
			if a.Kind == "comment" && strings.EqualFold(s.IssueKey, a.Target) || a.Kind == "message" && s.Session != "" && s.Session == a.Session {
				u.names = append(u.names, s.names()...)
			}
		}
		out = append(out, u)
	}
	slices.SortStableFunc(out, func(a, b *undoable) int { return a.at.Compare(b.at) })
	return out
}

// resolveUndo is the write Sami's words of turn t take back, the reference
// they make to it (its act, or "newest"), or why they take back none.
// Words that name a write, by what it is ("the comment") or by two words
// or more of what it is on, better than any other write, take back that
// one; else "undo", "undo the last one" take back the newest. act, the
// call's own, is followed only when it is the write so resolved. Words
// that first asked for another write ("approve it… no wait, cancel that")
// take back no write made before them.
func (f *Functions) resolveUndo(act string, t Turn) (resolved, ref, why string) {
	all := f.undoables()
	if len(all) == 0 {
		return "", "", "nothing written from this voice can be taken back"
	}
	act = strings.ToLower(strings.TrimSpace(act))
	named, why := identifyAct(t.Words, all)
	if why != "" {
		return "", "", why
	}
	u, ref := all[len(all)-1], "newest"
	if named != nil {
		u, ref = named, named.act
	}
	switch {
	case act != "" && act != u.act && named != nil:
		return "", "", "Sami's words name another write than the act the call gives"
	case act != "" && act != u.act:
		return "", "", "Sami's words do not name the write the call gives: they take back the newest, or the one they name"
	case !t.Since.IsZero() && u.at.Before(t.Since) && asksBeforeUndo(t.Words):
		return "", "", "Sami's words took back what they had just asked for, which was never made, not a write made before them"
	}
	return u.act, ref, ""
}

// identifyAct is the write of all that Sami's words name, or nil; why is
// set when they name a kind no write is, or two writes as well.
func identifyAct(words string, all []*undoable) (named *undoable, why string) {
	kinds := actKinds(words)
	var cands []*undoable
	for _, u := range all {
		if len(kinds) == 0 || kinds[u.kind] {
			cands = append(cands, u)
		}
	}
	if len(cands) == 0 {
		return nil, "Sami's words name a kind of write that no write from this voice is"
	}
	said := nameStems(words)
	var best *undoable
	bestN, tie := 0, false
	for _, u := range cands {
		switch n := nameScore(said, u.names); {
		case n > bestN:
			best, bestN, tie = u, n, false
		case n == bestN:
			tie = true
		}
	}
	switch {
	case bestN >= 2 && !tie:
		return best, ""
	case bestN >= 2:
		return nil, "Sami's words name more than one write as well"
	case len(kinds) > 0:
		return cands[len(cands)-1], "" // the newest of the kind he names
	}
	return nil, ""
}

func (f *Functions) queueDone(p *Pending) {
	fields := map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "summary": p.Summary}
	n := Note{Kind: "sent", Act: p.Act, Ask: p.AskID, Title: p.Title, Text: p.Summary}
	switch {
	case p.State == StateUnknown:
		fields["error"] = p.Err.Error()
		n.Kind, n.Text = "unknown", p.Summary+": Dispatch gave no clear answer (none came, a server error, or an answer that does not show it made), so it may or may not have reached Dispatch; check it in Dispatch"
		f.cfg.Audit.Write(p.Call, "unknown", fields)
	case p.Err != nil:
		fields["error"] = p.Err.Error()
		n.Kind, n.Text = "failed", p.Summary+": "+speakableError(p.Err)
		f.cfg.Audit.Write(p.Call, "failed", fields)
	default:
		f.cfg.Audit.Write(p.Call, "sent", fields)
	}
	f.note(&n)
}

// speakableError is what the voice can say of a write's failure.
func speakableError(err error) string {
	if errors.Is(err, errNotSent) {
		return strings.TrimPrefix(err.Error(), errNotSent.Error()+": ")
	}
	var h *HTTPError
	if errors.As(err, &h) {
		switch {
		case h.Code == "ASK_CLOSED":
			return "the ask closed since it was read, so Dispatch refused it"
		case h.Code == "STALE_EDIT" || h.Code == "ASK_EDITED" || h.Code == "EDITED_AT_MISMATCH" || h.Status == 409 && strings.Contains(strings.ToLower(h.Code), "edit"):
			return "the ask or a document it asks about changed since it was read, so Dispatch refused it"
		case h.Status == 401 || h.Status == 403:
			return "Dispatch refused the token (" + strconv.Itoa(h.Status) + " " + h.Code + ")"
		}
		return "Dispatch refused it (" + strconv.Itoa(h.Status) + " " + h.Code + ")"
	}
	return "Dispatch gave no clear answer, so it may or may not have reached Dispatch: " + err.Error()
}

func jsonOut(status tools.Status, v any) tools.Result {
	data, err := json.Marshal(v)
	if err != nil {
		return tools.Result{Status: tools.StatusError, Output: `{"error":"the result could not be encoded"}`}
	}
	return tools.Result{Status: status, Output: string(data)}
}

func refused(message string) tools.Result {
	return jsonOut(tools.StatusRefused, map[string]string{"error": message})
}

func failed(err error) tools.Result {
	status := tools.StatusError
	if errors.Is(err, context.Canceled) {
		status = tools.StatusCancelled
	}
	return jsonOut(status, map[string]string{"error": err.Error()})
}

func decode(call *tools.Call, into any) error {
	if len(call.Args) == 0 {
		return nil
	}
	return json.Unmarshal(call.Args, into)
}

// flexInt is an integer argument a model may send as a number or as text.
type flexInt int64

func (n *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	s = strings.TrimPrefix(s, "#")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("not a number: %s", s)
	}
	*n = flexInt(v)
	return nil
}

// mark is the line every write ends with: Sami's words as the voice heard
// them, so the asking agent knows these are his words.
func mark(heard string) string {
	heard = strings.TrimSpace(strings.ReplaceAll(heard, `"`, "'"))
	if heard == "" {
		return "(Sami, by voice)"
	}
	return `(Sami, by voice: "` + cut(heard, 400) + `")`
}

func withMark(text, heard string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return mark(heard)
	}
	return text + "\n\n" + mark(heard)
}

// refOf is the ref of ask id, made when first seen. f.mu is held.
func (f *Functions) refOfLocked(id string) string {
	if ref, ok := f.ids[id]; ok {
		return ref
	}
	ref := "a" + strconv.Itoa(len(f.ids)+1)
	f.ids[id], f.refs[ref] = ref, id
	return ref
}

// askID resolves an ask's ref (a2), or an id or id prefix as is.
func (f *Functions) askID(ref string) (string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	f.mu.Lock()
	id, ok := f.refs[ref]
	f.mu.Unlock()
	if ok {
		return id, nil
	}
	if len(ref) >= 8 && safeID(ref) {
		return ref, nil
	}
	return "", fmt.Errorf("no ask has ref %q; call inbox for the refs", ref)
}

var githubPullLink = regexp.MustCompile(`https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([0-9]+)`)

// PullRef is a pull request a text names.
type PullRef struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

func pullsIn(text string) []PullRef {
	var out []PullRef
	for _, m := range githubPullLink.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		ref := PullRef{Repo: m[1], Number: n}
		if !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return out
}

type askBrief struct {
	Ref      string    `json:"ref"`
	Kind     string    `json:"kind"`
	Issue    string    `json:"issue"`
	Project  string    `json:"project,omitempty"`
	AskedBy  string    `json:"asked_by,omitempty"`
	Urgency  string    `json:"urgency,omitempty"`
	Question string    `json:"question"`
	Options  []string  `json:"options,omitempty"`
	Pulls    []PullRef `json:"pull_requests,omitempty"`
	Replies  int       `json:"replies,omitempty"`
	// ChangedSinceRead marks an ask that changed since it was read to
	// Sami: a write on it is refused until read_ask reads it again.
	ChangedSinceRead bool `json:"changed_since_read,omitempty"`
}

func askedBy(a *Ask) string {
	if a.Author == nil {
		return ""
	}
	if a.Author.Origin != nil && a.Author.Origin.SessionTitle != "" {
		return a.Author.Origin.SessionTitle
	}
	if a.Author.Kind == "user" {
		return a.Author.ID
	}
	return "an agent"
}

// brief is ask a as the model reads it, and keeps a's snapshot: what Sami
// is told. full (read_ask) always takes the ask as it reads now, and marks
// it read: it counts as told to Sami once he has heard a speech that
// carries it (Heard), unless it reads as what he heard already. An Inbox
// read never replaces a snapshot the ask changed from: a write stays bound
// to what Sami heard, and is refused until read_ask reads the ask again.
func (f *Functions) brief(a *Ask, questionMax int, full bool) askBrief {
	f.mu.Lock()
	ref := f.refOfLocked(a.ID)
	snap := askSnap{EditedAt: a.EditedAt, Title: Plain(a.Title()), Question: Plain(a.Question), IssueKey: strings.ToUpper(a.IssueKey), Session: a.AuthorSession()}
	for _, o := range a.Options {
		snap.Labels = append(snap.Labels, o.Label)
	}
	old, had := f.snaps[a.ID]
	if had && snap.Session == "" {
		snap.Session = old.Session // an Inbox row may not name its author
	}
	if had && snap.IssueKey == "" {
		snap.IssueKey = old.IssueKey
	}
	if a.Approval != nil {
		snap.RequestedVersion = a.Approval.RequestedVersion
		snap.Docs = slices.Clone(a.Approval.Docs())
	} else if had && sameEdit(old.EditedAt, a.EditedAt) {
		// An Inbox row with no approval: keep what read_ask read.
		snap.RequestedVersion, snap.Docs = old.RequestedVersion, old.Docs
	}
	changed := false
	switch {
	case full && had && old.Full && changedSince(&old, a) == "":
		// Read again as Sami heard it: he has heard it.
		snap.Full, snap.ToldAt = true, old.ToldAt
		f.snaps[a.ID] = snap
	case full:
		snap.ReadAt = time.Now()
		f.snaps[a.ID] = snap
	case !had:
		f.snaps[a.ID] = snap
	case changedSince(&old, a) != "":
		changed = true
	default:
		// The same documents at the same versions: what Sami heard of them
		// stays, in the order Told follows.
		if len(old.Docs) > 0 {
			snap.Docs = old.Docs
		}
		snap.Full, snap.ReadAt, snap.Told, snap.ToldAt = old.Full, old.ReadAt, old.Told, old.ToldAt
		f.snaps[a.ID] = snap
	}
	f.mu.Unlock()
	b := askBrief{Ref: ref, Kind: a.Kind, Issue: Plain(a.Title()), AskedBy: Plain(askedBy(a)), Urgency: a.Urgency, Question: cut(Plain(a.Question), questionMax), Pulls: pullsIn(a.Question), ChangedSinceRead: changed}
	if project, _, ok := strings.Cut(a.IssueKey, "-"); ok {
		b.Project = project
	}
	for _, o := range a.Options {
		b.Options = append(b.Options, Plain(o.Label))
	}
	if a.Thread != nil {
		b.Replies = len(a.Thread.Replies)
	}
	return b
}

func (f *Functions) inbox(ctx context.Context, _ *tools.Call) tools.Result {
	asks, err := f.cfg.Dispatch.Inbox(ctx)
	if err != nil {
		return failed(err)
	}
	out := struct {
		Count int        `json:"count"`
		Asks  []askBrief `json:"asks"`
	}{Count: len(asks), Asks: []askBrief{}}
	for i := range asks {
		out.Asks = append(out.Asks, f.brief(&asks[i], 600, false))
	}
	return jsonOut(tools.StatusOK, out)
}

type optionOut struct {
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type replyOut struct {
	From string `json:"from"`
	Said string `json:"said"`
	At   string `json:"at,omitempty"`
}

type approvalOut struct {
	Document         string `json:"document"`
	RequestedVersion int    `json:"requested_version"`
	ApprovedVersion  int    `json:"approved_version,omitempty"`
	// Documents is every document the verdict is on, the first above too,
	// each with what changed in it.
	Documents []docOut `json:"documents"`
	// Say is what the voice must tell Sami of them.
	Say string `json:"say"`
}

// docOut is one document of an approval as read_ask tells it.
type docOut struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	// ComparedWith is the version Changes tells the document against: the
	// one Sami approved, for the primary document when Dispatch gives it,
	// else the one before.
	ComparedWith int    `json:"compared_with,omitempty"`
	Changes      string `json:"changes,omitempty"`
	// FirstVersion marks a document with no version before it.
	FirstVersion bool `json:"first_version,omitempty"`
	// Unavailable says why what changed in it cannot be told.
	Unavailable string `json:"changes_unavailable,omitempty"`
}

// docChanges is document doc of an approval as read_ask tells it: its
// version, and what changed in it since approved (the version Sami
// approved; 0 when Dispatch does not give it) or else since the version
// before, or why that cannot be told.
func (f *Functions) docChanges(ctx context.Context, doc *ApprovalDoc, approved int) docOut {
	out := docOut{Name: Plain(doc.Name), Version: doc.RequestedVersion}
	since := doc.RequestedVersion - 1
	if approved > 0 {
		since = approved
	}
	switch {
	case doc.RequestedVersion <= 0:
		out.Unavailable = "Dispatch gives no version of it"
		return out
	case since == doc.RequestedVersion:
		out.ComparedWith, out.Changes = since, "none: it is the version Sami approved"
		return out
	case since <= 0:
		out.FirstVersion = true
		return out
	}
	before, err := f.cfg.Dispatch.VersionText(ctx, doc.ArtifactID, since)
	if err != nil {
		out.Unavailable = "its version " + strconv.Itoa(since) + " could not be read"
		return out
	}
	after, err := f.cfg.Dispatch.VersionText(ctx, doc.ArtifactID, doc.RequestedVersion)
	if err != nil {
		out.Unavailable = "its version " + strconv.Itoa(doc.RequestedVersion) + " could not be read"
		return out
	}
	// Each version is made fit for the ear first, so the diff's + and -
	// marks stay.
	out.ComparedWith = since
	out.Changes = cut(lineDiff(Plain(before), Plain(after)), 3000)
	if strings.TrimSpace(out.Changes) == "" {
		out.Changes = "no line changed"
	}
	return out
}

type askFull struct {
	askBrief
	Options        []optionOut  `json:"options,omitempty"`
	IssueKey       string       `json:"issue_key"`
	AskedBySession string       `json:"asked_by_session,omitempty"`
	Thread         []replyOut   `json:"thread,omitempty"`
	Approval       *approvalOut `json:"approval,omitempty"`
}

func (f *Functions) readAsk(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask string `json:"ask"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask is required")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	full := askFull{askBrief: f.brief(&a, 5000, true), IssueKey: a.IssueKey, AskedBySession: a.AuthorSession()}
	full.askBrief.Options = nil
	for i, o := range a.Options {
		full.Options = append(full.Options, optionOut{Number: i + 1, Label: Plain(o.Label), Description: cut(Plain(o.Description), 400)})
	}
	if a.Thread != nil {
		replies := a.Thread.Replies
		if len(replies) > 6 {
			replies = replies[len(replies)-6:]
		}
		for _, r := range replies {
			from := ""
			if r.Author != nil {
				from = r.Author.ID
				if r.Author.Origin != nil && r.Author.Origin.SessionTitle != "" {
					from = r.Author.Origin.SessionTitle
				}
			}
			full.Thread = append(full.Thread, replyOut{From: Plain(from), Said: cut(Plain(r.Body), 600), At: r.CreatedAt})
		}
	}
	if ap := a.Approval; ap != nil {
		out := &approvalOut{Document: Plain(ap.Name), RequestedVersion: ap.RequestedVersion,
			Say: "Tell Sami every document, its version and what changed in it. For a document with changes_unavailable, say that what changed in it cannot be told, and why; for one with first_version, that it is new."}
		if ap.Approved != nil {
			out.ApprovedVersion = ap.Approved.Version
		}
		for _, doc := range ap.Docs() {
			approved := 0
			if doc.ArtifactID == ap.ArtifactID {
				approved = out.ApprovedVersion
			}
			out.Documents = append(out.Documents, f.docChanges(ctx, &doc, approved))
		}
		full.Approval = out
	}
	return jsonOut(tools.StatusOK, full)
}

// matchOptions maps Sami's choice to the ask's option labels: a number, an
// exact label, or the one label it begins (three letters or more). Words
// around a label do not match it: "do not ship it" is not "Ship it".
func matchOptions(options []Option, said string) ([]string, error) {
	said = strings.TrimSpace(said)
	if said == "" {
		return nil, nil
	}
	var labels []string
	for _, part := range strings.FieldsFunc(said, func(r rune) bool { return r == '|' || r == '\n' }) {
		p := strings.TrimPrefix(norm(part), "option ")
		if p == "" {
			continue
		}
		label, err := matchOption(options, p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	return labels, nil
}

var numberWords = map[string]int{"one": 1, "first": 1, "two": 2, "second": 2, "three": 3, "third": 3, "four": 4, "fourth": 4, "five": 5, "fifth": 5}

func matchOption(options []Option, p string) (string, error) {
	n, err := strconv.Atoi(p)
	if err != nil {
		n = numberWords[p]
	}
	if n >= 1 && n <= len(options) {
		return options[n-1].Label, nil
	}
	var partial []string
	for _, o := range options {
		l := norm(o.Label)
		if l == p {
			return o.Label, nil
		}
		if len(p) >= 3 && strings.HasPrefix(l, p) {
			partial = append(partial, o.Label)
		}
	}
	if len(partial) == 1 {
		return partial[0], nil
	}
	labels := make([]string, len(options))
	for i, o := range options {
		labels[i] = strconv.Itoa(i+1) + ". " + o.Label
	}
	if len(partial) > 1 {
		return "", fmt.Errorf("%q matches several options: %s. Ask Sami which one", p, strings.Join(partial, "; "))
	}
	return "", fmt.Errorf("%q matches no option. The options are: %s", p, strings.Join(labels, "; "))
}

// queued is a queued write's result. It gives the voice the write's receipt
// to say (receiptText): Sami's undo time starts when he has heard that
// receipt to its end, and only that receipt starts it (isReceipt).
func (f *Functions) queued(p *Pending, extra map[string]any) tools.Result {
	receipt := receiptText(p, f.queue.Wait())
	out := map[string]any{"queued": true, "act": p.Act, "ask": p.Title, "sends_seconds_after_you_speak": int(f.queue.Wait().Seconds()), "what": p.Summary,
		"receipt": receipt,
		"say":     "Say this receipt to Sami, in these words: \"" + receipt + "\" His undo time starts when he has heard it to its end. The write is not sent yet: never say that it was sent, answered or approved."}
	for k, v := range extra {
		out[k] = v
	}
	f.cfg.Audit.Write(p.Call, "queued", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "summary": p.Summary, "receipt": receipt})
	return jsonOut(tools.StatusOK, out)
}

func (f *Functions) answerAsk(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask    string `json:"ask"`
		Option string `json:"option"`
		Text   string `json:"text"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask is required, with option or text")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	// The answer is bound to the ask as it reads now: its id, its options and
	// its last edit, whatever Sami says or the Inbox does next.
	snap, ok := f.snapshot(id)
	if !ok {
		return refused("Read the ask to Sami first (inbox or read_ask): an answer is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if a.Kind == "approval" {
		return refused("This ask is an approval: use review.")
	}
	if why := changedSince(&snap, &a); why != "" {
		return refused(why)
	}
	labels, err := matchOptions(a.Options, args.Option)
	if err != nil {
		return refused(err.Error())
	}
	text := strings.TrimSpace(args.Text)
	if len(labels) == 0 && text == "" {
		return refused("Say which option Sami chose, or his words for the answer.")
	}
	summary := "answer " + strings.Join(labels, " and ")
	if len(labels) == 0 {
		summary = "answer in his words"
	}
	if text != "" && len(labels) > 0 {
		summary += ", with his words"
	}
	body := withMark(text, call.Heard)
	// Dispatch refuses the answer if the ask is edited before it leaves.
	editedAt := snap.EditedAt
	d := f.cfg.Dispatch
	p, err := f.queue.Add("answer_ask", a.ID, Plain(a.Title()), summary, call.ID, f.admit(ctx), func(ctx context.Context) error {
		return d.Answer(ctx, a.ID, labels, body, editedAt)
	})
	if err != nil {
		return f.notQueued(call, err)
	}
	return f.queued(&p, map[string]any{"options": labels})
}

// versionsMoved says how the documents an approval holds now differ from
// those at the versions Sami heard, or "": a review is bound to the
// versions he heard.
func versionsMoved(heard, now []ApprovalDoc) string {
	for i := range now {
		n := &now[i]
		j := slices.IndexFunc(heard, func(h ApprovalDoc) bool { return h.ArtifactID == n.ArtifactID })
		switch {
		case j < 0:
			return Plain(n.Name) + " was added to the approval since Sami heard it. Call read_ask and tell him what it asks now before he decides."
		case heard[j].RequestedVersion != n.RequestedVersion:
			return fmt.Sprintf("%s is at version %d now, and Sami heard version %d. Call read_ask and tell him what changed before he decides.",
				Plain(n.Name), n.RequestedVersion, heard[j].RequestedVersion)
		}
	}
	if len(heard) != len(now) {
		return "A document was taken out of the approval since Sami heard it. Call read_ask and tell him what it asks now before he decides."
	}
	return ""
}

// verdictLabel is the label of the approval ask's option for verdict
// (approve, changes), as the ask lists it, else Dispatch's own.
func verdictLabel(labels []string, changes bool) string {
	for _, l := range labels {
		n := norm(l)
		if !changes && n == "approve" || changes && strings.Contains(n, "change") {
			return l
		}
	}
	if changes {
		return "Request changes"
	}
	return "Approve"
}

func (f *Functions) review(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Ask      string `json:"ask"`
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask and decision are required")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	changes := false
	switch d := norm(args.Decision); {
	case strings.HasPrefix(d, "approve"):
	case strings.Contains(d, "change") || strings.HasPrefix(d, "reject"):
		changes = true
	default:
		return refused("decision is approve or request_changes")
	}
	reason := strings.TrimSpace(args.Reason)
	if changes && reason == "" {
		return refused("Ask Sami what he wants changed: request_changes needs his reason.")
	}
	// The review is bound to the document versions of the read Sami heard
	// (Heard), not to a read he has not heard yet.
	snap, ok := f.snapshot(id)
	switch {
	case ok && !snap.Full && !snap.ReadAt.IsZero():
		return refused("Sami has not heard this ask read yet: tell him each document, its version and what changed in it, and act when he decides after hearing it.")
	case !ok || !snap.Full || snap.RequestedVersion <= 0:
		return refused("Call read_ask first and tell Sami each document and version he approves and what changed: a review is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if a.Kind != "approval" || a.Approval == nil || a.Approval.ArtifactID == "" || a.Approval.RequestedVersion <= 0 {
		return refused("This ask is not an approval: use answer_ask.")
	}
	// Refused here, before anything leaves, when a document is at another
	// version than Sami heard; Dispatch's expected_edited_at check is the
	// last guard.
	if why := versionsMoved(snap.Docs, a.Approval.Docs()); why != "" {
		return refused(why)
	}
	if why := changedSince(&snap, &a); why != "" {
		return refused(why)
	}
	if reason == "" {
		reason = "Approved by voice."
	}
	body := withMark(reason, call.Heard)
	version := snap.RequestedVersion
	var docs []string
	for _, doc := range snap.Docs {
		docs = append(docs, Plain(doc.Name)+" version "+strconv.Itoa(doc.RequestedVersion))
	}
	if len(docs) == 0 {
		docs = []string{Plain(a.Approval.Name) + " version " + strconv.Itoa(version)}
	}
	summary := "approve " + strings.Join(docs, " and ")
	if changes {
		summary = "request changes to " + strings.Join(docs, " and ")
	}
	// The verdict is the approval ask's own answer: it names this ask, and
	// Dispatch takes it only while the ask is open and as Sami heard it. A
	// new version of any of its documents moves the ask and its edited_at,
	// so expected_edited_at refuses a verdict on a version he never heard
	// (409 ASK_EDITED), and a closed ask refuses it (409 ASK_CLOSED).
	label := verdictLabel(snap.Labels, changes)
	editedAt := snap.EditedAt
	d := f.cfg.Dispatch
	p, err := f.queue.Add("review", a.ID, Plain(a.Title()), summary, call.ID, f.admit(ctx), func(ctx context.Context) error {
		return d.Answer(ctx, a.ID, []string{label}, body, editedAt)
	})
	if err != nil {
		return f.notQueued(call, err)
	}
	return f.queued(&p, map[string]any{"version": version, "documents": docs})
}

func (f *Functions) declineAsk(ctx context.Context, call *tools.Call) tools.Result {
	if !f.cfg.Decline {
		f.cfg.Audit.Write(call.ID, "decline_off", map[string]any{"args": string(call.Args)})
		return jsonOut(tools.StatusRefused, map[string]string{"error": "Declines are not made by voice: nothing was declined.",
			"say": "Tell Sami to decline it in Dispatch: the voice does not decline asks."})
	}
	var args struct {
		Ask  string `json:"ask"`
		Note string `json:"note"`
	}
	if err := decode(call, &args); err != nil {
		return refused("ask is required")
	}
	id, err := f.askID(args.Ask)
	if err != nil {
		return refused(err.Error())
	}
	snap, ok := f.snapshot(id)
	if !ok {
		return refused("Read the ask to Sami first (inbox or read_ask): a decline is bound to what he heard.")
	}
	a, err := f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return failed(err)
	}
	if why := changedSince(&snap, &a); why != "" {
		return refused(why)
	}
	note := withMark(args.Note, call.Heard)
	d := f.cfg.Dispatch
	p, err := f.queue.Add("decline_ask", a.ID, Plain(a.Title()), "decline", call.ID, f.admit(ctx), func(ctx context.Context) error {
		// The decline route takes no edit guard: read the ask again just
		// before it leaves, and send nothing if it closed or changed.
		now, err := d.ReadAsk(ctx, a.ID)
		if err != nil {
			return fmt.Errorf("%w: read the ask before declining: %w", errNotSent, err)
		}
		if why := stillOpen(&snap, &now); why != "" {
			return fmt.Errorf("%w: %s, so the decline did not leave", errNotSent, why)
		}
		return d.Decline(ctx, a.ID, note)
	})
	if err != nil {
		return f.notQueued(call, err)
	}
	return f.queued(&p, nil)
}

// writeFailed is the result of a write made at once that failed: refused
// before anything was made (a check, or a 4xx), or with no clear answer (no
// answer, a timeout, a server error), which may or may not have made it.
func (f *Functions) writeFailed(call *tools.Call, fields map[string]any, err error) tools.Result {
	fields["error"] = err.Error()
	var refusal *HTTPError
	if errors.Is(err, errNotSent) || errors.As(err, &refusal) && refusal.Status < 500 {
		f.cfg.Audit.Write(call.ID, "failed", fields)
		return jsonOut(tools.StatusError, map[string]string{"error": speakableError(err)})
	}
	if errors.Is(err, context.Canceled) {
		fields["cancelled"] = true
	}
	f.cfg.Audit.Write(call.ID, "unknown", fields)
	return jsonOut(tools.StatusUnknown, map[string]string{"error": "Dispatch gave no clear answer (" + cut(err.Error(), 200) + "), so it may or may not have reached Dispatch.",
		"say": "Tell Sami it may or may not have reached Dispatch, and to check it in Dispatch."})
}

func (f *Functions) comment(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Issue string `json:"issue"`
		Body  string `json:"body"`
	}
	if err := decode(call, &args); err != nil || strings.TrimSpace(args.Issue) == "" || strings.TrimSpace(args.Body) == "" {
		return refused("issue and body are required")
	}
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	body := withMark(args.Body, call.Heard)
	id, err := f.cfg.Dispatch.Comment(ctx, args.Issue, body)
	if err != nil {
		return f.writeFailed(call, map[string]any{"kind": "comment", "issue": args.Issue}, err)
	}
	f.mu.Lock()
	f.nComments++
	a := &act{ID: "c" + strconv.Itoa(f.nComments), Kind: "comment", Target: strings.ToUpper(args.Issue), Text: body, CommentID: id, At: time.Now()}
	f.acts = append(f.acts, a)
	f.mu.Unlock()
	f.cfg.Audit.Write(call.ID, "written", map[string]any{"act": a.ID, "kind": "comment", "issue": a.Target, "comment": id, "text": body})
	return jsonOut(tools.StatusOK, map[string]any{"posted": true, "act": a.ID, "issue": a.Target})
}

func (f *Functions) askAgent(ctx context.Context, call *tools.Call) tools.Result {
	return f.message(ctx, call, "btw")
}

func (f *Functions) tellAgent(ctx context.Context, call *tools.Call) tools.Result {
	return f.message(ctx, call, "steer")
}

func (f *Functions) message(ctx context.Context, call *tools.Call, delivery string) tools.Result {
	var args struct {
		Target string `json:"target"`
		Text   string `json:"text"`
	}
	if err := decode(call, &args); err != nil || strings.TrimSpace(args.Target) == "" || strings.TrimSpace(args.Text) == "" {
		return refused("target and text are required")
	}
	session := strings.TrimSpace(args.Target)
	if !safeID(session) || len(session) < 20 {
		return refused("target is a session id, from read_ask's asked_by_session")
	}
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	body := withMark(args.Text, call.Heard)
	sent, err := f.cfg.Dispatch.SendToAgent(ctx, session, body, delivery, "")
	if err != nil {
		return f.writeFailed(call, map[string]any{"kind": call.Name, "session": session}, err)
	}
	f.mu.Lock()
	f.nMessages++
	a := &act{ID: "m" + strconv.Itoa(f.nMessages), Kind: "message", Target: session, Text: body, MessageID: sent.ID, Session: session, At: time.Now()}
	f.acts = append(f.acts, a)
	f.mu.Unlock()
	f.cfg.Audit.Write(call.ID, "message_sent", map[string]any{"act": a.ID, "kind": call.Name, "session": session, "message": sent.ID, "delivery": delivery,
		"delivery_state": sent.State, "delivery_error": sent.Error, "text": body})
	// What the relay settled within a second is all that is known of the
	// delivery: say no more than it.
	switch sent.State {
	case "failed":
		return jsonOut(tools.StatusError, map[string]any{"sent": false, "act": a.ID,
			"error": "Dispatch keeps the message, but it could not reach the session: " + cut(Plain(sent.Error), 200)})
	case "queued":
		go f.watchReplies(sent.ID, session)
		return jsonOut(tools.StatusOK, map[string]any{"sent": true, "act": a.ID, "delivery": "the session is not running now: it gets the message when it runs again", "reply": "comes later as a note"})
	case "sent", "accepted":
		go f.watchReplies(sent.ID, session)
		return jsonOut(tools.StatusOK, map[string]any{"sent": true, "act": a.ID, "delivery": "delivered to the session", "reply": "comes later as a note"})
	}
	go f.watchReplies(sent.ID, session)
	return jsonOut(tools.StatusOK, map[string]any{"sent": true, "act": a.ID, "delivery": "Dispatch took it; its delivery is not settled yet", "reply": "comes later as a note"})
}

// watchReplies notes each reply the session writes in message id's
// conversation, for ReplyWatch.
func (f *Functions) watchReplies(id, session string) {
	ticker := time.NewTicker(f.cfg.ReplyPoll)
	defer ticker.Stop()
	end := time.After(f.cfg.ReplyWatch)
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
			continue
		}
		for _, r := range replies {
			f.mu.Lock()
			seen := f.seen[r.ID]
			f.seen[r.ID] = true
			f.mu.Unlock()
			if seen {
				continue
			}
			title := session
			if r.Author != nil && r.Author.Origin != nil && r.Author.Origin.SessionTitle != "" {
				title = r.Author.Origin.SessionTitle
			}
			f.cfg.Audit.Write("", "agent_reply", map[string]any{"message": id, "reply": r.ID, "session": session, "text": r.Body})
			f.note(&Note{Kind: "agent_reply", Title: Plain(title), Text: cut(Plain(r.Body), 1500), Session: session})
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

// undo takes back the write Authorize resolved from Sami's words for this
// call. A call no words were authorized for (Functions.Run) takes back the
// newest write, and the act it gives only when that is the newest: the
// act a call gives is never taken back on its own word.
func (f *Functions) undo(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Act string `json:"act"`
	}
	_ = decode(call, &args)
	f.mu.Lock()
	target, bound := f.undoTo[call]
	delete(f.undoTo, call)
	f.mu.Unlock()
	if !bound {
		var why string
		if target, _, why = f.resolveUndo(args.Act, Turn{}); why != "" {
			return refused("Nothing was taken back: " + why + ".")
		}
	}
	if f.queue.Holds(target) {
		p, err := f.queue.Undo(target)
		if err != nil {
			return refused(err.Error())
		}
		f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title})
		return jsonOut(tools.StatusOK, map[string]any{"undone": true, "act": p.Act, "ask": p.Title, "sent": false, "what": p.Summary})
	}
	// The act is claimed under the lock before its undo goes out, so two
	// undos of it send one.
	f.mu.Lock()
	var a *act
	for _, x := range f.acts {
		if x.ID == target {
			a = x
		}
	}
	undone, busy := a != nil && a.Undone, a != nil && a.undoing
	if a != nil && !undone && !busy {
		a.undoing = true
	}
	f.mu.Unlock()
	switch {
	case a == nil:
		return refused("No write has act " + target + ".")
	case undone:
		return refused(target + " was already taken back.")
	case busy:
		return refused(target + " is being taken back now.")
	}
	var err error
	switch a.Kind {
	case "comment":
		err = f.cfg.Dispatch.DeleteComment(ctx, a.CommentID)
	case "message":
		// Dispatch deletes only issue messages; a direct message is taken
		// back with a reply in its conversation.
		var sent MessageSent
		sent, err = f.cfg.Dispatch.SendToAgent(ctx, a.Session, "Please ignore my last message: I took it back. "+mark(call.Heard), "aside", a.MessageID)
		if err == nil && sent.State == "failed" {
			err = fmt.Errorf("%w: the withdrawal could not reach the session: %s", errNotSent, cut(Plain(sent.Error), 200))
		}
	}
	f.mu.Lock()
	a.undoing = false
	if err == nil {
		a.Undone = true
	}
	f.mu.Unlock()
	if err != nil {
		return f.writeFailed(call, map[string]any{"kind": "undo", "act": a.ID}, err)
	}
	f.cfg.Audit.Write(call.ID, "undone", map[string]any{"act": a.ID, "kind": a.Kind, "target": a.Target})
	return jsonOut(tools.StatusOK, map[string]any{"undone": true, "act": a.ID})
}

func (f *Functions) githubPull(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Repo   string  `json:"repo"`
		Number flexInt `json:"number"`
	}
	if err := decode(call, &args); err != nil {
		return refused("repo and number are required")
	}
	s, err := f.cfg.GitHub.Pull(ctx, strings.TrimSpace(args.Repo), int(args.Number))
	if err != nil {
		return failed(err)
	}
	return jsonOut(tools.StatusOK, s)
}

func (f *Functions) githubFile(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Repo, Path, Ref string
	}
	if err := decode(call, &args); err != nil {
		return refused("repo and path are required")
	}
	text, err := f.cfg.GitHub.File(ctx, strings.TrimSpace(args.Repo), args.Path, args.Ref, 6000)
	if err != nil {
		return failed(err)
	}
	return jsonOut(tools.StatusOK, map[string]string{"text": text})
}

func (f *Functions) githubJobLog(ctx context.Context, call *tools.Call) tools.Result {
	var args struct {
		Repo string  `json:"repo"`
		Job  flexInt `json:"job"`
	}
	if err := decode(call, &args); err != nil {
		return refused("repo and job are required")
	}
	text, err := f.cfg.GitHub.JobLog(ctx, strings.TrimSpace(args.Repo), int64(args.Job), 4000)
	if err != nil {
		return failed(err)
	}
	return jsonOut(tools.StatusOK, map[string]string{"log_end": text})
}

// lineDiff lists the lines added (+) and removed (-) from before to after,
// by their longest common subsequence; a pair too large to compare gives
// the new version's headings.
func lineDiff(before, after string) string {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	if len(a)*len(b) > 4_000_000 {
		var heads []string
		for _, l := range b {
			if strings.HasPrefix(strings.TrimSpace(l), "#") {
				heads = append(heads, l)
			}
		}
		return fmt.Sprintf("Too many changes to list: %d lines then, %d now. The new version's headings:\n%s", len(a), len(b), strings.Join(heads, "\n"))
	}
	n, m := len(a), len(b)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			if strings.TrimSpace(a[i]) != "" {
				out = append(out, "- "+a[i])
			}
			i++
		default:
			if strings.TrimSpace(b[j]) != "" {
				out = append(out, "+ "+b[j])
			}
			j++
		}
	}
	for ; i < n; i++ {
		if strings.TrimSpace(a[i]) != "" {
			out = append(out, "- "+a[i])
		}
	}
	for ; j < m; j++ {
		if strings.TrimSpace(b[j]) != "" {
			out = append(out, "+ "+b[j])
		}
	}
	return strings.Join(out, "\n")
}
