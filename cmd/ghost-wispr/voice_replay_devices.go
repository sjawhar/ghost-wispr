package main

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The replay's audio: the speaker device's rate, the text voice's rate, and
// how fast the text voice speaks.
const (
	replaySpeakerRate   = 48000
	replayTextVoiceRate = 24000
	replayWordsASecond  = 2.5
)

// silentEngine is the replay's text voice: a text-to-speech engine that keeps
// each text it is given, with its time, the mode the voice was given it in
// (replayLog.given) and its length, and gives audio for as long as the text
// takes to say at replayWordsASecond. Each sample of a text's audio is its
// tag (textTag), so the speaker can tell which text a frame carries
// (taggingSpeaker), which plays it as silence.
type silentEngine struct{ log *replayLog }

func (*silentEngine) Name() string { return "the replay's silent text voice" }

func (*silentEngine) Format() audio.AudioFormat {
	return audio.AudioFormat{SampleRate: replayTextVoiceRate, Channels: 1, Encoding: audio.EncodingPCM16}
}

func (e *silentEngine) Stream(ctx context.Context, text string, emit func(pcm []byte) error) error {
	samples := int(float64(len(strings.Fields(text))) / replayWordsASecond * replayTextVoiceRate)
	i := e.log.spokenBegin(text, time.Now(), samplesDuration(samples, replayTextVoiceRate))
	chunk := make([]byte, replayTextVoiceRate/50*2) // 20 ms
	for j := 0; j < len(chunk); j += 2 {
		binary.LittleEndian.PutUint16(chunk[j:], uint16(textTag(i)))
	}
	for left := samples * 2; left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(left, len(chunk))
		if err := emit(chunk[:n]); err != nil {
			return err
		}
		left -= n
	}
	return nil
}

// samplesDuration is how long n samples at rate play.
func samplesDuration(n, rate int) time.Duration {
	return time.Duration(n) * time.Second / time.Duration(rate)
}

// replayVoice is voice A as the replay builds it: the real voice over the
// silent engine, whose sessions tell the engine's log the mode of each text
// they are given. Voice A's engine never sees the mode (its Say drops it), so
// the session is where text and mode meet.
type replayVoice struct {
	voice.Voice
	log *replayLog
}

// Engine names the voice as voice A does (voice.NamedEngine).
func (v replayVoice) Engine() string {
	if named, ok := v.Voice.(voice.NamedEngine); ok {
		return named.Engine()
	}
	return ""
}

// textVoiceSession is voice A's session as the Supervisor uses it: it says
// when each text begins to play, and waits for its speech to play.
type textVoiceSession interface {
	voice.Session
	voice.TextAudioReporter
	voice.SpeechWaiter
}

// Open opens voice A's session and wraps it. A session that no longer is
// exactly a textVoiceSession is refused: the wrap would hide from the
// Supervisor what it now reports, and the replay drift from the unit.
func (v replayVoice) Open(ctx context.Context, x *voice.Exchange) (voice.Session, error) {
	opened, err := v.Voice.Open(ctx, x)
	if err != nil {
		return nil, err
	}
	session, ok := opened.(textVoiceSession)
	if _, counts := opened.(voice.EventCounter); !ok || counts {
		_ = opened.Close()
		return nil, errors.New("voice replay: voice A's session changed what it reports; the replay's text voice must change with it")
	}
	return modedSession{textVoiceSession: session, log: v.log}, nil
}

// modedSession is voice A's session, telling the engine's log the mode of
// each text before voice A takes it.
type modedSession struct {
	textVoiceSession
	log *replayLog
}

func (s modedSession) Say(ctx context.Context, text string, mode voice.SayMode) error {
	s.log.given(text, mode)
	return s.textVoiceSession.Say(ctx, text, mode)
}

// taggingSpeaker is the replay's speaker: the real speaker output, whose
// voice input's playbacks it wraps to learn which text each frame voice A
// writes carries (its tag), or which speech of voice B or C (taggedOutput
// tags those), and how much of each the device has taken
// (audio.Playback.Played). poll turns that into when each text's first frame
// played and whether its last did (replayLog.spoken); the device plays each
// frame as silence. Every other method is the output's own.
type taggingSpeaker struct {
	voice.Speaker
	output *audio.Output
	log    *replayLog

	mu        sync.Mutex
	playbacks []*taggedPlayback
}

func newTaggingSpeaker(output *audio.Output, log *replayLog) *taggingSpeaker {
	return &taggingSpeaker{Speaker: voice.SpeakerOf(output), output: output, log: log}
}

// OnAudible is the output's: the Supervisor times the voice's first audio by
// it, as on the unit.
func (s *taggingSpeaker) OnAudible(fn func(audio.AudibleEvent)) (remove func()) {
	return s.output.OnAudible(fn)
}

// playedCounter is a playback that reports how much of its audio the device
// took; *audio.Playback is one.
type playedCounter interface {
	Played() time.Duration
}

func (s *taggingSpeaker) Begin(input string, owner any) voice.Playback {
	pb := s.Speaker.Begin(input, owner)
	counter, ok := pb.(playedCounter)
	if input != audio.InputVoice || !ok {
		return pb
	}
	tagged := &taggedPlayback{Playback: pb, played: counter, log: s.log}
	s.mu.Lock()
	s.playbacks = append(s.playbacks, tagged)
	s.mu.Unlock()
	return tagged
}

// poll notes, as of now, what of each text the device has taken.
func (s *taggingSpeaker) poll(now time.Time) {
	s.mu.Lock()
	playbacks := slices.Clone(s.playbacks)
	s.mu.Unlock()
	for _, pb := range playbacks {
		pb.poll(now)
	}
}

// watch polls every 10 ms until ctx ends, and once more then.
func (s *taggingSpeaker) watch(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.poll(time.Now())
			return
		case now := <-ticker.C:
			s.poll(now)
		}
	}
}

// taggedPlayback is a playback of the voice input: it reads each frame's text
// from its tag, writes silence in its place, and keeps where in its audio
// each text lies.
type taggedPlayback struct {
	voice.Playback
	played playedCounter
	log    *replayLog

	mu      sync.Mutex
	samples int // written, at rate
	rate    int
	texts   []*placedText
	silence []byte
}

// placedText is where a text lies in a playback's audio, in samples, and
// what of it the device has taken.
type placedText struct {
	text           int
	from, to       int
	first, through bool
}

func (p *taggedPlayback) Write(ctx context.Context, frame []byte, format audio.AudioFormat) error {
	text := -1
	if len(frame) >= 2 {
		text = p.log.textOfTag(int16(binary.LittleEndian.Uint16(frame)))
	}
	p.mu.Lock()
	if len(p.silence) < len(frame) {
		p.silence = make([]byte, len(frame))
	}
	silence := p.silence[:len(frame)]
	p.mu.Unlock()
	err := p.Playback.Write(ctx, silence, format)
	if err != nil || text < 0 || format.Channels <= 0 {
		return err
	}
	n := len(frame) / (2 * format.Channels)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rate = format.SampleRate
	if k := len(p.texts); k == 0 || p.texts[k-1].text != text {
		p.texts = append(p.texts, &placedText{text: text, from: p.samples})
	}
	p.samples += n
	// The text's end moved: whether the device played it through is asked
	// again, so a poll that came while the writer paused mid-text does not
	// leave a text played to its end marked cut.
	last := p.texts[len(p.texts)-1]
	last.to, last.through = p.samples, false
	return nil
}

// Played is how much of the playback the device took, as the output's own
// playback reports it: the Supervisor reads it for the first fact's first
// frame, as on the unit.
func (p *taggedPlayback) Played() time.Duration { return p.played.Played() }

// poll notes, as of now, which texts' first frames the device has taken, and
// which it has taken through.
func (p *taggedPlayback) poll(now time.Time) {
	played := p.played.Played()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rate == 0 {
		return
	}
	for _, t := range p.texts {
		if !t.first && played > samplesDuration(t.from, p.rate) {
			t.first = true
			p.log.playedFrom(t.text, now)
		}
		if t.first && !t.through && played+time.Millisecond >= samplesDuration(t.to, p.rate) {
			t.through = true
			p.log.playedWhole(t.text, samplesDuration(t.to-t.from, p.rate))
		}
	}
}

// pacedSilence is the replay's speaker device: it plays nothing, and takes
// each frame in the time a device takes to play it, so the speaker output
// reports real speech starts and ends to the Supervisor.
type pacedSilence struct{ rate int }

func (p pacedSilence) Write(frame []int16) error {
	time.Sleep(time.Duration(len(frame)) * time.Second / time.Duration(p.rate))
	return nil
}

func (pacedSilence) Drop() (int, error) { return 0, nil }
func (pacedSilence) Close() error       { return nil }

// dryAgents is the Concierge's Envoy in a replay: Envoy's real registry,
// session list and roles, for whom a message can reach, and sends and role
// publishes that never leave the replay. Every call is kept for the report. A
// dry send answers with an event id of its own and the recipient's state as
// the registry gave it.
type dryAgents struct {
	id       string
	registry *envoy.Listener
	log      *replayLog
}

func newDryAgents(envoyURL string, log *replayLog) (*dryAgents, error) {
	registry, err := envoy.NewListener(envoyURL, nil)
	if err != nil {
		return nil, err
	}
	return &dryAgents{id: "ghost-wispr-replay-" + uuid.NewString()[:8], registry: registry, log: log}, nil
}

// ID is a session id of the replay's own, so no session's event is taken for
// the unit's.
func (a *dryAgents) ID() string { return a.id }

func (a *dryAgents) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	return a.lookup(ctx, id, a.log.recordingNow())
}

// lookup reads id from the registry, and keeps the read under recording, the
// recorder session of the operation that asked for it.
func (a *dryAgents) lookup(ctx context.Context, id, recording string) (envoy.SessionInfo, error) {
	at := time.Now()
	info, err := a.registry.Lookup(ctx, id)
	a.log.lookedUp(&envoyLookup{At: at, Recording: recording, Session: id, State: info.State, Title: info.Title, Err: errText(err)})
	return info, err
}

// Send keeps the message and sends nothing. The recipient's state and title
// are the registry's, as the newest lookup that answered read them, in any
// meeting, else as a lookup reads them now; the send keeps that title as its
// evidence for a title target. The send, and its lookup, are kept at the time
// and under the recorder session of the send's beginning, however long the
// lookup takes.
func (a *dryAgents) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	op := a.log.begin()
	if err := envoy.ValidSessionID(request.Target); err != nil {
		return envoy.SendResult{}, err
	}
	state, title, read := a.log.readOf(request.Target)
	if !read {
		if info, err := a.lookup(ctx, request.Target, op.recording); err == nil {
			state, title, read = info.State, info.Title, true
		}
	}
	event := "dry-" + uuid.NewString()
	a.log.sent(&envoySend{At: op.at, Recording: op.recording, Target: request.Target, Title: title, TitleRead: read, Text: request.Message, Reply: request.Reply, InReplyTo: request.InReplyTo, EventID: event, State: state})
	return envoy.SendResult{EventID: event, RecipientState: state}, nil
}

// Sessions reads Envoy's real session list, and keeps each session listed as
// a lookup, with its title, for the report and the code check's title
// targets, under the recorder session the list began in.
func (a *dryAgents) Sessions(ctx context.Context, title, dir string) ([]envoy.ListedSession, error) {
	op := a.log.begin()
	sessions, err := a.registry.Sessions(ctx, title, dir)
	for i := range sessions {
		a.log.lookedUp(&envoyLookup{At: op.at, Recording: op.recording, Session: sessions[i].SessionID, State: sessions[i].State, Title: sessions[i].Title})
	}
	if err != nil {
		a.log.lookedUp(&envoyLookup{At: op.at, Recording: op.recording, Session: "(session list)", Err: errText(err)})
	}
	return sessions, err
}

// Role reads a role's holder from Envoy's real registry, and keeps it as a
// lookup of the holder.
func (a *dryAgents) Role(ctx context.Context, role string) (envoy.RoleHolder, error) {
	return a.role(ctx, role, a.log.begin())
}

// role reads role's holder, and keeps the read at op's time and under its
// recorder session.
func (a *dryAgents) role(ctx context.Context, role string, op operation) (envoy.RoleHolder, error) {
	holder, err := a.registry.Role(ctx, role)
	a.log.lookedUp(&envoyLookup{At: op.at, Recording: op.recording, Session: cmp.Or(holder.Holder, "(role "+role+")"), State: holder.HolderState, Title: holder.Title, Err: errText(err)})
	return holder, err
}

// Publish keeps the role message and sends nothing. As Envoy does with keep
// false, it refuses a role no live session holds, read from the registry now.
// The send keeps the holder's title from that read, which answered, as its
// evidence for a title target; it and its read are kept at the time and under
// the recorder session of the publish's beginning.
func (a *dryAgents) Publish(ctx context.Context, request *envoy.PublishRequest) (envoy.PublishResult, error) {
	op := a.log.begin()
	holder, err := a.role(ctx, request.Role, op)
	if err != nil {
		return envoy.PublishResult{}, err
	}
	if !holder.Live() {
		return envoy.PublishResult{}, &envoy.ListenerError{Path: "/v1/messages/publish", Status: http.StatusNotFound, Message: "no live holder of role " + request.Role, Reason: holder.Reason}
	}
	event := "dry-" + uuid.NewString()
	a.log.sent(&envoySend{At: op.at, Recording: op.recording, Target: holder.Holder, Role: request.Role, Title: holder.Title, TitleRead: true, Text: request.Message, Reply: request.Reply, EventID: event, State: holder.HolderState})
	return envoy.PublishResult{EventID: event, Holder: holder.Holder, HolderState: holder.HolderState}, nil
}

// recordedRecords is the Concierge's Dispatch in a replay: the real client,
// with every call kept for the report: its method, argument, time and error.
type recordedRecords struct {
	next concierge.Records
	log  *replayLog
}

func (r recordedRecords) keep(method, argument string, op operation, err error) {
	r.log.called(&dispatchCall{At: op.at, Recording: op.recording, Took: time.Since(op.at), Method: method, Argument: argument, Err: errText(err)})
}

func (r recordedRecords) Search(ctx context.Context, query string, limit int) ([]dispatch.SearchHit, error) {
	op := r.log.begin()
	hits, err := r.next.Search(ctx, query, limit)
	r.keep("search", fmt.Sprintf("%q (limit %d)", query, limit), op, err)
	return hits, err
}

func (r recordedRecords) SearchKeywords(ctx context.Context, query string, limit int) ([]dispatch.SearchHit, error) {
	op := r.log.begin()
	hits, err := r.next.SearchKeywords(ctx, query, limit)
	r.keep("search_keywords", fmt.Sprintf("%q (limit %d)", query, limit), op, err)
	return hits, err
}

func (r recordedRecords) Issue(ctx context.Context, key string) (*dispatch.Issue, error) {
	op := r.log.begin()
	issue, err := r.next.Issue(ctx, key)
	r.keep("issue", key, op, err)
	return issue, err
}

func (r recordedRecords) Events(ctx context.Context, key string, before int64, limit int) ([]dispatch.Event, error) {
	op := r.log.begin()
	events, err := r.next.Events(ctx, key, before, limit)
	r.keep("events", fmt.Sprintf("%s (before %d, limit %d)", key, before, limit), op, err)
	return events, err
}

func (r recordedRecords) RoleHolders(ctx context.Context, key string) ([]dispatch.RoleHolder, error) {
	op := r.log.begin()
	holders, err := r.next.RoleHolders(ctx, key)
	r.keep("role_holders", key, op, err)
	return holders, err
}

func (r recordedRecords) DocumentText(ctx context.Context, key, slug string) (string, error) {
	op := r.log.begin()
	text, err := r.next.DocumentText(ctx, key, slug)
	r.keep("document", key+"/"+slug, op, err)
	return text, err
}

func (r recordedRecords) Projects(ctx context.Context) ([]string, error) {
	op := r.log.begin()
	keys, err := r.next.Projects(ctx)
	r.keep("projects", "", op, err)
	return keys, err
}

// errText is err's text, "" for none.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// timingCapture is the replay's log: it keeps the voice's timing lines
// (voiceTiming) and each held answer the Concierge's model spoke
// (concierge.SpokeHeldMessage), and passes the warnings on to next.
type timingCapture struct {
	next slog.Handler
	log  *replayLog
}

func (h timingCapture) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

//nolint:gocritic // slog.Handler's Handle takes the record by value.
func (h timingCapture) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "voice timing" {
		event := timingEvent{}
		record.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "event":
				event.Event = a.Value.String()
			case "session_id":
				event.Session = a.Value.String()
			case "at_unix_ns":
				event.At = time.Unix(0, a.Value.Int64())
			}
			return true
		})
		h.log.timed(&event)
	}
	if record.Message == concierge.SpokeHeldMessage {
		speak := heldSpeak{At: record.Time}
		record.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "task":
				speak.Task = a.Value.String()
			case "text":
				speak.Text = a.Value.String()
			}
			return true
		})
		h.log.spokeHeld(&speak)
	}
	if record.Level >= slog.LevelWarn && h.next.Enabled(ctx, record.Level) {
		return h.next.Handle(ctx, record)
	}
	return nil
}

func (h timingCapture) WithAttrs(attrs []slog.Attr) slog.Handler {
	return timingCapture{next: h.next.WithAttrs(attrs), log: h.log}
}

func (h timingCapture) WithGroup(name string) slog.Handler {
	return timingCapture{next: h.next.WithGroup(name), log: h.log}
}
