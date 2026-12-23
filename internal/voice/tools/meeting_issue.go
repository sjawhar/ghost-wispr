package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	spoken "github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// registerMeetingIssueHandler declares meeting_issue, which names an issue of
// the meeting its call's recording session is in. It changes only the unit's
// own record, so it is not a write: it has no act and no undo. A pause, a
// light hold, the Jabra's Mute button or the voice turned off stops it as it
// stops every call, by closing the conversation, which cancels the call.
func registerMeetingIssueHandler(s *Set, cfg *Config) {
	if cfg.Store == nil {
		return
	}
	s.handlers["meeting_issue"] = handler{
		function: Function{
			Name:        "meeting_issue",
			Description: `Record the Dispatch issue this meeting is about, so the meeting's notes name it. Call it when someone says what the meeting is about or for, such as "Wispr, this meeting is about LINUX-2718" or "this meeting is for INFRA-3416". Give one issue per call.`,
			Parameters:  json.RawMessage(`{"type":"object","properties":{"issue":{"type":"string","description":"The issue's key, such as LINUX-2718"}},"required":["issue"],"additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result { return meetingIssue(ctx, cfg, call) },
	}
}

func meetingIssue(ctx context.Context, cfg *Config, call *Call) Result {
	var args struct {
		Issue string `json:"issue"`
	}
	if err := decodeArgs(call, &args); err != nil || call.SessionID == "" {
		return refusedResult("A recorder session and an issue are required.")
	}
	var projects []string
	if cfg.ProjectKeys != nil {
		projects = cfg.ProjectKeys()
	}
	key, refusal := meetingIssueKey(args.Issue, projects)
	if refusal != "" {
		return refusedResult(refusal)
	}
	m, err := meetingOfSession(ctx, cfg.Store, call.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return refusedResult("This recording is in no meeting, so no meeting's notes can name " + key + ".")
	}
	if err != nil {
		return resultFromError("the meeting read", err)
	}
	if err := cfg.Store.AddMeetingIssue(ctx, m.ID, key, storage.MeetingIssueSpoken); err != nil {
		return resultFromError("the meeting issue write", err)
	}
	return jsonResult(struct {
		Key   string `json:"key"`
		Notes string `json:"notes"`
	}{key, "The meeting's notes will name " + key + "."})
}

// meetingJoinWait is how long meeting_issue waits for the meeting of a
// session that has none yet: the wake that opened the exchange opens the
// meeting on background work (cmd/ghost-wispr's openMeetingOnWake), which
// can land after the first call of the exchange.
const meetingJoinWait = 2 * time.Second

// meetingOfSession is session's meeting, read again every 100 ms for up to
// meetingJoinWait while it has none; sql.ErrNoRows after that.
func meetingOfSession(ctx context.Context, store Store, session string) (storage.Meeting, error) {
	deadline := time.Now().Add(meetingJoinWait)
	for {
		m, err := store.MeetingForSession(ctx, session)
		if !errors.Is(err, sql.ErrNoRows) || !time.Now().Before(deadline) {
			return m, err
		}
		select {
		case <-ctx.Done():
			return storage.Meeting{}, sql.ErrNoRows
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// meetingIssueKey is the one issue key issue names, read in the forms people
// say a key (spoken.IssueKeys: "LINUX-2718", "linux 2718", "infra thirty four
// sixteen"), its project resolved against projects as file_issue's is
// (projectKey). refusal says why when issue names no such key, or several.
func meetingIssueKey(issue string, projects []string) (key, refusal string) {
	keys := spoken.IssueKeys(issue)
	if len(keys) != 1 {
		return "", "Give one issue key, such as INFRA-3416. If the issue is unclear, ask the room."
	}
	project, number, _ := strings.Cut(keys[0], "-")
	project, found := projectKey(project, projects)
	if !found {
		return "", "The issue's project does not match exactly one current project key. Ask the room which issue they mean."
	}
	return project + "-" + number, ""
}

// nameWrittenIssue adds issue key, which act wrote on or created, to the
// meeting of session as written. The write was made, so the issue is added
// even when the conversation closed after it, and a failure is logged, not
// returned: it must not fail the write the room asked for. A session in no
// meeting has no notes to name it.
func (s *Set) nameWrittenIssue(ctx context.Context, session, key, act string) {
	ctx = context.WithoutCancel(ctx)
	m, err := s.actConfig.Store.MeetingForSession(ctx, session)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		err = s.actConfig.Store.AddMeetingIssue(ctx, m.ID, key, storage.MeetingIssueWritten)
	}
	if err != nil {
		s.logError("voice: naming a write's issue in its meeting", act, err)
	}
}
