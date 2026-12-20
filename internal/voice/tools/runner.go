package tools

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// ErrNoAudibleEnd means the speaker could not time the sentence's last frame.
var ErrNoAudibleEnd = errors.New("no audible end")

type runningAct struct {
	id        string
	act       Act // the act, as undo reads what is running
	ended     time.Time
	pending   []time.Time
	cancelled bool
	executing bool
	wake      chan struct{}
}

func containsCancel(text string) bool {
	for _, word := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if strings.EqualFold(word, "cancel") {
			return true
		}
	}
	return false
}

// runActs is the only consumer of the held-write queue. It keeps ownership
// until the outcome sentence has finished, before taking the next write. It
// takes an act from the queue and makes it active in one hold of s.mu, so the
// act is always one or the other to a reader such as undo.
func (s *Set) runActs() {
	for {
		s.mu.Lock()
		a, ok := s.dequeueActLocked()
		if !ok {
			s.actRunning = false
			s.mu.Unlock()
			return
		}
		hooks := s.actHooks[a.CallID]
		run := &runningAct{id: a.CallID, act: a, wake: make(chan struct{}, 1), cancelled: s.actCancelled[a.CallID]}
		delete(s.actCancelled, a.CallID)
		s.activeAct = run
		s.mu.Unlock()
		s.runAct(&a, run, hooks)
		s.mu.Lock()
		delete(s.actHooks, a.CallID)
		delete(s.actCancelled, a.CallID)
		s.activeAct = nil
		s.mu.Unlock()
	}
}

func (s *Set) setActRow(a *Act, status, link, note string) {
	if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Status: status, Link: link, Reason: note}); err != nil {
		s.logError("voice: recording act status", "", err)
	}
}

// logError logs the act runner's failure msg, of act when it names one, with
// err: through Config.Logf when it is set, else at error on slog's default
// logger.
func (s *Set) logError(msg, act string, err error) {
	switch {
	case s.actConfig.Logf != nil && act != "":
		s.actConfig.Logf("%s (act %s): %v", msg, act, err)
	case s.actConfig.Logf != nil:
		s.actConfig.Logf("%s: %v", msg, err)
	case act != "":
		slog.Error(msg, "act", act, "error", err)
	default:
		slog.Error(msg, "error", err)
	}
}

func (s *Set) sayAct(ctx context.Context, h ActHooks, text string, holdWindow bool) (monoclock.Stamp, error) {
	if err := ctx.Err(); err != nil {
		return monoclock.Stamp{}, err
	}
	if h.HoldVoiceAudio != nil {
		h.HoldVoiceAudio(true)
		defer h.HoldVoiceAudio(false)
	}
	if h.OwnSpeech != nil {
		h.OwnSpeech(text)
	}
	ended, err := s.actConfig.Speak.Say(ctx, text)
	if err != nil {
		return monoclock.Stamp{}, err
	}
	if holdWindow && h.HoldCancelWindow != nil {
		h.HoldCancelWindow(true)
	}
	return ended, nil
}

func (s *Set) tellAct(ctx context.Context, h ActHooks, text string) {
	if h.Tell != nil {
		if err := h.Tell(ctx, text); err != nil && ctx.Err() == nil {
			s.logError("voice: telling act outcome", "", err)
		}
	}
}

func (s *Set) sentence(ctx context.Context, h ActHooks, text string) (monoclock.Stamp, error) {
	ended, err := s.sayAct(ctx, h, text, false)
	if err == nil {
		s.tellAct(ctx, h, "Wispr said to the room: "+text)
	}
	return ended, err
}

func (s *Set) runAct(a *Act, run *runningAct, h ActHooks) {
	ctx := h.Context
	if ctx == nil || ctx.Err() != nil {
		s.setActRow(a, string(StatusCancelled), "", "paused")
		return
	}
	s.mu.Lock()
	cancelled := run.cancelled
	s.mu.Unlock()
	if cancelled {
		s.setActRow(a, string(StatusCancelled), "", "")
		_, _ = s.sentence(ctx, h, "Cancelled")
		return
	}
	ended, err := s.sayAct(ctx, h, ReadBack(a), true)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			s.setActRow(a, string(StatusCancelled), "", "paused")
		case errors.Is(err, ErrNoAudibleEnd):
			s.setActRow(a, string(StatusError), "", "no_audible_end")
			if h.ErrorSound != nil {
				h.ErrorSound(a.SessionID, a.ID)
			}
			s.tellAct(ctx, h, "Could not write: no_audible_end")
		default:
			// The read-back could not be said, so nothing is written; the room
			// still hears that its request failed.
			s.logError("voice: act read-back", a.ID, err)
			s.setActRow(a, string(StatusError), "", "readback_failed")
			if h.ErrorSound != nil {
				h.ErrorSound(a.SessionID, a.ID)
			}
			s.tellAct(ctx, h, "Could not write: readback_failed")
		}
		return
	}
	windowHeld := h.HoldCancelWindow != nil
	defer func() {
		if windowHeld {
			h.HoldCancelWindow(false)
		}
	}()
	if h.Timing != nil {
		h.Timing("readback_end", a.SessionID, a.ID, ended)
	}
	s.mu.Lock()
	run.ended = ended.Wall
	for _, at := range run.pending {
		if !at.Before(ended.Wall) && !at.After(ended.Wall.Add(10*time.Second)) {
			run.cancelled = true
			select {
			case run.wake <- struct{}{}:
			default:
			}
			break
		}
	}
	run.pending = nil
	s.mu.Unlock()
	// Arm the timer before telling the voice: the window starts at the last
	// frame, not when a potentially slow Context call returns.
	wait := max(time.Until(ended.Wall.Add(10*time.Second)), 0)
	timer := s.actAfter(wait)
	go s.tellAct(ctx, h, "Wispr said to the room: "+ReadBack(a))
	select {
	case <-ctx.Done():
	case <-run.wake:
	case <-timer:
	}
	if windowHeld {
		h.HoldCancelWindow(false)
		windowHeld = false
	}
	s.mu.Lock()
	paused := ctx.Err() != nil
	cancelled = run.cancelled
	if !paused && !cancelled {
		run.executing = true
	}
	s.mu.Unlock()
	if paused {
		s.setActRow(a, string(StatusCancelled), "", "paused")
		return
	}
	if cancelled {
		s.setActRow(a, string(StatusCancelled), "", "")
		_, _ = s.sentence(ctx, h, "Cancelled")
		return
	}
	if h.Timing != nil {
		h.Timing("write_start", a.SessionID, a.ID, monoclock.Now())
	}
	created, err := s.executeAct(ctx, a)
	if err != nil {
		if ctx.Err() != nil && created.Link == "" {
			s.setActRow(a, string(StatusCancelled), "", "paused")
			return
		}
		// The voice is told the error and Dispatch's code as they came; the
		// record keeps only actReason, as another service's text can echo
		// what it was sent.
		code := err.Error()
		var refusal *dispatch.Refusal
		if errors.As(err, &refusal) && refusal.Code != "" {
			code = refusal.Code
		}
		s.setActRow(a, string(StatusError), created.Link, actReason(err))
		if h.ErrorSound != nil && ctx.Err() == nil {
			h.ErrorSound(a.SessionID, a.ID)
		}
		text := "I could not write that"
		if created.Link != "" {
			text = "I could not confirm that write"
		}
		end, sentenceErr := s.sayAct(ctx, h, text, false)
		if sentenceErr == nil {
			if !end.Wall.IsZero() && end.Mono > 0 && h.Timing != nil {
				h.Timing("failure_sentence_end", a.SessionID, a.ID, end)
			}
			s.tellAct(ctx, h, "Wispr said to the room: "+text)
		}
		if created.Link != "" {
			s.tellAct(ctx, h, "Dispatch created "+created.Link+" but the write was not confirmed: "+code)
		} else {
			s.tellAct(ctx, h, "Dispatch refused the write: "+code)
		}
		return
	}
	s.setActRow(a, string(StatusOK), created.Link, "")
	key := created.Key
	if key == "" {
		key = a.Target
	}
	_, _ = s.sentence(ctx, h, "Done: "+key+".")
}
