package contracts

import "github.com/sjawhar/envoy/internal/id"

type Message struct {
	Source        string
	SourceSession string
	Text          string
	Payload       *string
	InReplyTo     string
	Supersedes    string
	Urgency       string
	ExpectsReply  ExpectsReply
	ExpiresAt     *int64
}

func MessageEnvelope(m Message, topic, dedupeKey string) Envelope {
	summary := OneLineSummary(m.Text)
	payload := ""
	if m.Payload != nil {
		payload = *m.Payload
	} else if m.Text != summary {
		payload = m.Text
	}
	source := m.Source
	if source == "" {
		source = "agent"
	}
	return Envelope{
		EventID:        id.New(),
		Source:         source,
		SourceSession:  m.SourceSession,
		SourceEventID:  id.New(),
		Topic:          topic,
		DedupeKey:      dedupeKey,
		IssuedAt:       NowMillis(),
		ExpiresAt:      m.ExpiresAt,
		PayloadSummary: summary,
		Payload:        payload,
		TraceID:        id.New(),
		InReplyTo:      m.InReplyTo,
		Supersedes:     m.Supersedes,
		Urgency:        m.Urgency,
		ExpectsReply:   m.ExpectsReply,
	}
}

func AgentSendEnvelope(targetSession, idempotencyKey string, m Message) Envelope {
	if idempotencyKey == "" {
		idempotencyKey = id.New()
	}
	return MessageEnvelope(m, LegacyAgentSubject(targetSession), AgentSendDedupeKey(targetSession, idempotencyKey))
}
