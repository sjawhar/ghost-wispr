package gptlive

import "encoding/json"

const (
	evSessionStart          = "session.start"
	evSessionStarted        = "session.started"
	evSessionClosed         = "session.closed"
	evSessionClose          = "session.close"
	evInputAudioAppend      = "session.input_audio.append"
	evInputAudioMute        = "session.input_audio.mute"
	evInputAudioUnmute      = "session.input_audio.unmute"
	evThinkingAppend        = "session.thinking.append"
	evInstructionsAppend    = "session.instructions.append"
	evDelegationCreated     = "session.delegation.created"
	evResponseEvent         = "response.event"
	evResponseCreated       = "response.created"
	evResponseOutputItem    = "response.output_item.done"
	evResponseCompleted     = "response.completed"
	evResponseFailed        = "response.failed"
	evResponseIncomplete    = "response.incomplete"
	evResponseItemCreate    = "response.item.create"
	evResponseCreate        = "response.create"
	evOutputAudioDelta      = "session.output_audio.delta"
	evInputTranscriptDelta  = "session.input_transcript.delta"
	evOutputTranscriptDelta = "session.output_transcript.delta"
	evError                 = "error"
)

type sessionStart struct {
	Type    string        `json:"type"`
	Session sessionConfig `json:"session"`
}

type sessionConfig struct {
	Model        string        `json:"model"`
	Instructions string        `json:"instructions"`
	Store        bool          `json:"store"`
	Delegation   delegation    `json:"delegation"`
	Audio        sessionAudio  `json:"audio"`
	Input        []initialItem `json:"input,omitempty"`
}

type delegation struct {
	Type      string    `json:"type"`
	Responses responses `json:"responses"`
}

type responses struct {
	Model             string    `json:"model"`
	Instructions      string    `json:"instructions"`
	Tools             []tool    `json:"tools"`
	ToolChoice        string    `json:"tool_choice"`
	ParallelToolCalls bool      `json:"parallel_tool_calls"`
	Reasoning         reasoning `json:"reasoning"`
	ServiceTier       string    `json:"service_tier"`
}

type reasoning struct {
	Effort string `json:"effort"`
}

type tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type sessionAudio struct {
	Format audioFormat `json:"format"`
}

type audioFormat struct {
	Type string `json:"type"`
	Rate int    `json:"rate"`
}

type initialItem struct {
	Type    string        `json:"type"`
	Role    string        `json:"role"`
	Content []itemContent `json:"content"`
}

type itemContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type inputAudioAppend struct {
	Type  string `json:"type"`
	Audio string `json:"audio"`
}

type simpleEvent struct {
	Type string `json:"type"`
}

type thinkingAppend struct {
	Type         string  `json:"type"`
	DelegationID *string `json:"delegation_id"`
	Content      string  `json:"content"`
}

// instructionsAppend adds to the session's instructions, which the model
// follows from then on; a null delegation_id makes it the session's own.
type instructionsAppend struct {
	Type         string  `json:"type"`
	DelegationID *string `json:"delegation_id"`
	Content      string  `json:"content"`
}

type responseItemCreate struct {
	Type string       `json:"type"`
	Item responseItem `json:"item"`
}

type responseCreate struct {
	Type string `json:"type"`
}

type responseItem struct {
	Type      string          `json:"type"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Output    string          `json:"output"`
}

type serverEvent struct {
	Type       string `json:"type"`
	Delta      string `json:"delta"`
	Delegation struct {
		ID         string `json:"id"`
		Target     string `json:"target"`
		ResponseID string `json:"response_id"`
	} `json:"delegation"`
	DelegationID string          `json:"delegation_id"`
	Event        json.RawMessage `json:"event"`
	Error        apiError        `json:"error"`
	// An output transcript delta's place on the session's timeline, in
	// milliseconds, and the event's id: nil or "" when the event has none.
	StartMS *int64 `json:"start_ms"`
	EndMS   *int64 `json:"end_ms"`
	EventID string `json:"event_id"`
}

type responseEvent struct {
	Type     string       `json:"type"`
	Response responseRef  `json:"response"`
	Item     responseItem `json:"item"`
	Error    apiError     `json:"error"`
}

type responseRef struct {
	ID                string            `json:"id"`
	Error             apiError          `json:"error"`
	IncompleteDetails incompleteDetails `json:"incomplete_details"`
}

type incompleteDetails struct {
	Reason string `json:"reason"`
}

type apiError struct {
	Code string `json:"code"`
}
