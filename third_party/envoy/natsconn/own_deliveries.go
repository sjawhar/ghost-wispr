package natsconn

import (
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ForeignDeliveryLine is the WARN line of a reader that ignored a message (OwnDeliveries).
const ForeignDeliveryLine = "nats reader ignored a message that its own consumer did not deliver"

const foreignDeliveryLogEvery = time.Minute

// OwnDeliveries tells the messages that a reader's own consumer delivered from any other that
// reaches it. A reader ignores any other: it applies nothing and answers nothing, so the message
// stays with its right reader.
//
// It is safe for concurrent use. A reader keeps one for as long as it reads, since the WARN line for
// the messages it ignored comes at most once a minute.
type OwnDeliveries struct {
	stream, consumer string
	logger           *slog.Logger
	clock            interface{ Now() time.Time }

	mu     sync.Mutex
	told   bool
	logged time.Time
	held   int
}

// NewOwnDeliveries answers for the reader of consumer on stream: the consumer's name on the server,
// where a reader also knows it by another.
func NewOwnDeliveries(stream, consumer string, logger *slog.Logger, clock interface{ Now() time.Time }) *OwnDeliveries {
	return &OwnDeliveries{stream: stream, consumer: consumer, logger: logger, clock: clock}
}

// Reader answers the stream and the consumer of the reader that o answers for.
func (o *OwnDeliveries) Reader() (stream, consumer string) { return o.stream, o.consumer }

// Of answers the metadata of msg, and false for a message that another consumer delivered or that
// names none.
func (o *OwnDeliveries) Of(msg *nats.Msg) (*nats.MsgMetadata, bool) {
	metadata, err := msg.Metadata()
	if err != nil || metadata.Stream != o.stream || metadata.Consumer != o.consumer {
		o.ignored(msg.Reply)
		return nil, false
	}
	return metadata, true
}

// OfJetStream is Of for a message of the jetstream package.
func (o *OwnDeliveries) OfJetStream(msg jetstream.Msg) (*jetstream.MsgMetadata, bool) {
	metadata, err := msg.Metadata()
	if err != nil || metadata.Stream != o.stream || metadata.Consumer != o.consumer {
		o.ignored(msg.Reply())
		return nil, false
	}
	return metadata, true
}

func (o *OwnDeliveries) ignored(reply string) {
	now := o.clock.Now()
	o.mu.Lock()
	if o.told && now.Sub(o.logged) < foreignDeliveryLogEvery {
		o.held++
		o.mu.Unlock()
		return
	}
	held := o.held
	o.told, o.logged, o.held = true, now, 0
	o.mu.Unlock()
	o.logger.Warn(ForeignDeliveryLine,
		slog.String("stream", o.stream), slog.String("consumer", o.consumer), slog.String("reply", reply), slog.Int("held", held))
}
