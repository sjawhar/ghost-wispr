package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// lateAnswerReport is a run's late-answer count (INFRA-4592 plan, decision
// 7): the voice's speeches that started inside exchange N of a recorder
// session and answer an earlier exchange's request that exchange N's own
// words did not ask for. Count is nil, UNKNOWN, when a speech that started
// inside an exchange cannot be tied to one request (Unknown says which and
// why): one the judge ties to none or to more than one, one that played
// inside a speech another owner started (it has no start of its own), or
// one no conversation of the log said. A speech the speaker never started,
// as one cut before its first frame, counts nothing.
type lateAnswerReport struct {
	Count    *int        `json:"count"`
	Unknown  string      `json:"unknown,omitempty"`
	How      string      `json:"how"`
	Speeches []speechTie `json:"speeches"`
}

// speechTie is one speech of the voice as the count reads it: the exchange
// open at its start (0: none, or it never started), the exchanges whose
// requests it answers, whether its exchange's words asked for an earlier
// one's answer, whether it counts as late, and why it does not count or
// makes the count UNKNOWN.
type speechTie struct {
	Session  string `json:"session"`
	Speech   uint64 `json:"speech"`
	Text     string `json:"text"`
	Started  string `json:"started,omitempty"`
	Exchange int    `json:"exchange"`
	Answers  []int  `json:"answers"`
	Asked    bool   `json:"asked"`
	Late     bool   `json:"late"`
	Tied     string `json:"tied,omitempty"` // by what: its conversation, its exchange, or the judge
	Why      string `json:"why,omitempty"`
	unknown  bool
}

// exchangeAt is the exchange of session open at at: the latest one whose
// wake was heard at or before at (exchangeEntry), 0 when none was.
func exchangeAt(exchanges []exchangeEntry, session string, at time.Time) int {
	n := 0
	for i := range exchanges {
		if e := &exchanges[i]; e.Recording == session && !e.At.After(at) && e.N > n {
			n = e.N
		}
	}
	return n
}

// countLateAnswers fills the run's late-answer count from what its log
// kept and its voice record held. A speech of a conversation that is one
// for an exchange (Deepgram's; voice.Voice.KeepsSession false) answers the
// exchange its conversation was opened for, so it needs no judge. On a kept
// session (GPT-Live) only the judge can tie a speech to a request, and with
// none the count is UNKNOWN; a speech in its session's first exchange has no
// earlier request to answer, and needs none.
func (r *replayRun) countLateAnswers(ctx context.Context, log *replayLog, record *replayRecord, judge *replayJudge) {
	report := &lateAnswerReport{How: "a speech of a conversation opened for one exchange (Deepgram) answers that exchange's request; on a kept session (GPT-Live) the judge ties each speech that started in a session's second exchange or later to the requests it answers, and says whether its exchange's words asked for it"}
	spoken := slices.Clone(log.spoken)
	sort.SliceStable(spoken, func(a, b int) bool { return startOrWords(&spoken[a]).Before(startOrWords(&spoken[b])) })
	conversations := map[int]*conversationEntry{}
	for i := range log.conversations {
		conversations[log.conversations[i].N] = &log.conversations[i]
	}
	judged := map[string][]int{} // by session: the indexes of its speeches the judge ties
	var sessions []string
	for i := range spoken {
		s := &spoken[i]
		tie := speechTie{Session: s.Recording, Speech: s.Speech, Text: s.Text}
		switch {
		case s.Played.IsZero() && s.Joined:
			tie.Why, tie.unknown = "it played inside a speech another owner started, so it has no start of its own", true
		case s.Played.IsZero():
			tie.Why = "the speaker never started it (cut before its first frame, or held to the end): it counts nothing"
		default:
			tie.Started = utcText(s.Played)
			tie.Exchange = exchangeAt(log.exchanges, s.Recording, s.Played)
			conversation := conversations[s.Conversation]
			switch {
			case tie.Exchange == 0:
				tie.Why = "it started before its session's first exchange opened: it is inside no exchange"
			case conversation == nil:
				tie.Why, tie.unknown = "no conversation of the voice said its words, so nothing ties it to a request", true
			case !conversation.Keeps:
				n := exchangeAt(log.exchanges, conversation.Session, conversation.Opened)
				if n == 0 {
					tie.Why, tie.unknown = "its conversation opened before its session's first exchange", true
					break
				}
				tie.Answers, tie.Tied = []int{n}, fmt.Sprintf("its conversation, opened for exchange %d", n)
			case tie.Exchange == 1:
				tie.Answers, tie.Tied = []int{1}, "its exchange, the session's first: no earlier request"
			default:
				if _, seen := judged[s.Recording]; !seen {
					sessions = append(sessions, s.Recording)
				}
				judged[s.Recording] = append(judged[s.Recording], len(report.Speeches))
			}
		}
		report.Speeches = append(report.Speeches, tie)
	}
	for _, session := range sessions {
		indexes := judged[session]
		if judge == nil {
			for _, i := range indexes {
				report.Speeches[i].Why, report.Speeches[i].unknown = "a kept session's speech names no request, and no --judge ties it", true
			}
			continue
		}
		ties, err := judge.tie(ctx, tieExchanges(log.exchanges, record, session), tieSpeeches(report.Speeches, spoken, indexes))
		for k, i := range indexes {
			tie := &report.Speeches[i]
			if err != nil {
				tie.Why, tie.unknown = "the judge gave no ties: "+err.Error(), true
				continue
			}
			tie.Answers, tie.Asked, tie.Tied = ties[k+1].Answers, ties[k+1].Asked, "the judge"
		}
	}
	count := 0
	var unknown []string
	for i := range report.Speeches {
		tie := &report.Speeches[i]
		if !tie.unknown && tie.Tied != "" {
			switch {
			case len(tie.Answers) == 0:
				tie.Why, tie.unknown = "it answers no request the judge could tie it to", true
			case len(tie.Answers) > 1:
				tie.Why, tie.unknown = "it holds the answers of more than one request", true
			case tie.Answers[0] > tie.Exchange || tie.Answers[0] < 1:
				tie.Why, tie.unknown = fmt.Sprintf("it is tied to exchange %d, which had not opened when it started", tie.Answers[0]), true
			case tie.Answers[0] < tie.Exchange && !tie.Asked:
				tie.Late = true
				count++
			}
		}
		if tie.unknown {
			unknown = append(unknown, fmt.Sprintf("speech %d of session %s (%q): %s", tie.Speech, tie.Session, oneLine(tie.Text), tie.Why))
		}
	}
	if len(unknown) > 0 {
		report.Unknown = strings.Join(unknown, "; ")
	} else {
		report.Count = &count
	}
	r.LateAnswers = report
}

// startOrWords is when the speaker started s, or, never started, when the
// voice said its words.
func startOrWords(s *spokenText) time.Time {
	if !s.Played.IsZero() {
		return s.Played
	}
	return s.At
}

// tieExchange is one exchange as the judge reads it: its number, when its
// wake was heard, after the session's first wake, and what the room said
// in it.
type tieExchange struct {
	N     int
	After time.Duration
	Words string
}

// tieSpeech is one speech the judge ties: its number in the judge's input,
// from 1, the exchange open at its start, when it started, after the
// session's first wake, and its words.
type tieSpeech struct {
	N        int
	Exchange int
	After    time.Duration
	Words    string
}

// tieExchanges are session's exchanges, with what the room said in each as
// the voice record holds it.
func tieExchanges(exchanges []exchangeEntry, record *replayRecord, session string) []tieExchange {
	var out []tieExchange
	var first time.Time
	for i := range exchanges {
		e := &exchanges[i]
		if e.Recording != session {
			continue
		}
		if first.IsZero() {
			first = e.At
		}
		out = append(out, tieExchange{N: e.N, After: e.At.Sub(first), Words: record.heardIn(session, e.N)})
	}
	return out
}

// tieSpeeches are the speeches at indexes of ties, in the judge's numbering.
func tieSpeeches(ties []speechTie, spoken []spokenText, indexes []int) []tieSpeech {
	out := make([]tieSpeech, 0, len(indexes))
	for k, i := range indexes {
		out = append(out, tieSpeech{N: k + 1, Exchange: ties[i].Exchange, Words: ties[i].Text, After: spoken[i].Played.Sub(spoken[firstStarted(spoken)].Played)})
	}
	return out
}

// firstStarted is the index of the first speech of spoken the speaker
// started; spoken is in start order, and the caller has one.
func firstStarted(spoken []spokenText) int {
	for i := range spoken {
		if !spoken[i].Played.IsZero() {
			return i
		}
	}
	return 0
}

// tiePrompt is what the judge is when it ties speeches to requests.
const tiePrompt = `You read what a meeting voice named Wispr said in one recorded meeting. The meeting's exchanges are numbered: each began when someone in the room called Wispr, and holds what the room said to it then. For each of Wispr's speeches you get the exchange that was open when it started and its words. Give, for each speech, the numbers of the exchanges whose requests it answers: one, usually; none when it answers no request; more than one when it answers several. When it answers a request of an earlier exchange than its own, say whether the words of its own exchange asked for that answer ("Wispr, go ahead", "what did the agent say", or any other request for a held or earlier result). Answer only with the JSON object {"speeches": [{"speech": N, "answers": [N, ...], "asked": true or false}, ...]}, one entry for each speech.`

// tieSchema is the fixed shape of the judge's ties.
var tieSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"speeches": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"speech":  map[string]any{"type": "integer"},
					"answers": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
					"asked":   map[string]any{"type": "boolean"},
				},
				"required":             []any{"speech", "answers", "asked"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []any{"speeches"},
	"additionalProperties": false,
}

// speechAnswer is the judge's tie of one speech.
type speechAnswer struct {
	Speech  int   `json:"speech"`
	Answers []int `json:"answers"`
	Asked   bool  `json:"asked"`
}

// tie asks the judge which requests of exchanges each of speeches answers,
// and returns its ties by speech number. An answer that does not tie each
// speech once, and no other, or leaves out whether a speech's exchange asked
// for it, is no tie: a tie read as unasked would be a late answer the judge
// never gave.
func (j *replayJudge) tie(ctx context.Context, exchanges []tieExchange, speeches []tieSpeech) (map[int]speechAnswer, error) {
	var b strings.Builder
	b.WriteString("The exchanges:\n")
	for _, e := range exchanges {
		words := e.Words
		if strings.TrimSpace(words) == "" {
			words = "(no words after the name)"
		}
		fmt.Fprintf(&b, "exchange %d, %+.1f s: %s\n", e.N, e.After.Seconds(), oneLine(words))
	}
	b.WriteString("\nWispr's speeches:\n")
	for _, s := range speeches {
		words := s.Words
		if strings.TrimSpace(words) == "" {
			words = "(no words)"
		}
		fmt.Fprintf(&b, "speech %d, started in exchange %d, %+.1f s after the first speech: %s\n", s.N, s.Exchange, s.After.Seconds(), oneLine(words))
	}
	answer, err := j.client.CompleteJSON(ctx, []llm.Message{{Role: "system", Content: tiePrompt}, {Role: "user", Content: b.String()}}, tieSchema)
	if err != nil {
		return nil, quietModelError(err)
	}
	var got struct {
		Speeches []struct {
			Speech  int   `json:"speech"`
			Answers []int `json:"answers"`
			Asked   *bool `json:"asked"`
		} `json:"speeches"`
	}
	decoder := json.NewDecoder(bytes.NewReader(answer))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		return nil, errors.New(`the judge's answer is not {"speeches": [{"speech": N, "answers": [...], "asked": true|false}]}`)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("the judge's answer holds more than its one object")
	}
	ties := map[int]speechAnswer{}
	for _, a := range got.Speeches {
		if a.Speech < 1 || a.Speech > len(speeches) {
			return nil, fmt.Errorf("the judge tied speech %d, which it was not given", a.Speech)
		}
		if _, twice := ties[a.Speech]; twice {
			return nil, fmt.Errorf("the judge tied speech %d twice", a.Speech)
		}
		if a.Asked == nil {
			return nil, fmt.Errorf("the judge did not say whether speech %d's exchange asked for it", a.Speech)
		}
		ties[a.Speech] = speechAnswer{Speech: a.Speech, Answers: a.Answers, Asked: *a.Asked}
	}
	if len(ties) != len(speeches) {
		return nil, fmt.Errorf("the judge tied %d of the %d speeches", len(ties), len(speeches))
	}
	return ties, nil
}
