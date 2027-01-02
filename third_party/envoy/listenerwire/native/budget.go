package native

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

func checkSourceLimit(sourceLimit int64) error {
	if sourceLimit < 1 || sourceLimit > JSONSequenceMax {
		return fmt.Errorf("native: source limit %d is not a positive byte count", sourceLimit)
	}
	return nil
}

func checkBudget(budget int64, input string, value int64) (int64, error) {
	if budget > JSONSequenceMax {
		return 0, fmt.Errorf("native: %s %d gives a budget past %d bytes", input, value, int64(JSONSequenceMax))
	}
	return budget, nil
}

func MailboxMaxMsgSize(sourceLimit int64, contextCap int) (int64, error) {
	if err := checkSourceLimit(sourceLimit); err != nil {
		return 0, err
	}
	header, err := CopyHeaderMaxBytes(contextCap)
	if err != nil {
		return 0, err
	}
	return checkBudget(int64(header)+sourceLimit, "source limit", sourceLimit)
}

func RepublishedFrameMaxBytes(sourceLimit int64, contextCap int) (int64, error) {
	size, err := MailboxMaxMsgSize(sourceLimit, contextCap)
	if err != nil {
		return 0, err
	}
	return checkBudget(size+RepublishHeaderGrowthBytes, "source limit", sourceLimit)
}

func ServiceFrameHeaderMaxBytes(contextCap int) (int, error) {
	if err := checkContextCap(contextCap); err != nil {
		return 0, err
	}
	return SessionServiceFrameHeaderBaseBytes + sessionContextsLineBytes(contextCap), nil
}

func ServiceFrameMaxBytes(sourceLimit int64, contextCap int) (int64, error) {
	if err := checkSourceLimit(sourceLimit); err != nil {
		return 0, err
	}
	header, err := ServiceFrameHeaderMaxBytes(contextCap)
	if err != nil {
		return 0, err
	}
	return checkBudget(int64(header)+sourceLimit, "source limit", sourceLimit)
}

type StoredReadItem struct {
	Seq      uint64
	Subject  string
	StoredAt time.Time
	Envelope []byte
}

type StoredReadPage struct {
	StreamID   string
	Messages   []StoredReadItem
	NextSeq    uint64
	Gap        *CatchupGap
	BoundEnded bool
}

func appendJSONSequence(out []byte, seq uint64) ([]byte, error) {
	if seq > JSONSequenceMax {
		return nil, fmt.Errorf("native: %d is above the largest sequence a JSON body carries", seq)
	}
	return strconv.AppendUint(out, seq, 10), nil
}

func appendStoredReadItem(out []byte, item StoredReadItem) ([]byte, error) {
	if !utf8.ValidString(item.Subject) {
		return nil, errors.New("native: a stored-read item's subject is not valid UTF-8")
	}
	stamp, err := FormatNatsTimeStamp(item.StoredAt)
	if err != nil {
		return nil, err
	}
	out = append(out, `{"seq":`...)
	if out, err = appendJSONSequence(out, item.Seq); err != nil {
		return nil, err
	}
	out = append(out, `,"subject":`...)
	out = appendJSONString(out, item.Subject)
	out = append(out, `,"stored_at":"`...)
	out = append(out, stamp...)
	out = append(out, `","envelope":"`...)
	out = base64.StdEncoding.AppendEncode(out, item.Envelope)
	return append(out, `"}`...), nil
}

func EncodeStoredReadPage(page StoredReadPage) ([]byte, error) {
	if !ValidStreamID(page.StreamID) {
		return nil, errors.New("native: the page's stream id is no stream id")
	}
	if len(page.Messages) > StoredReadPageMaxItems {
		return nil, fmt.Errorf("native: a page holds at most %d messages", StoredReadPageMaxItems)
	}
	out := appendJSONString([]byte(`{"stream_id":`), page.StreamID)
	out = append(out, `,"messages":[`...)
	var err error
	for i, item := range page.Messages {
		if i > 0 {
			out = append(out, ',')
		}
		if out, err = appendStoredReadItem(out, item); err != nil {
			return nil, err
		}
	}
	out = append(out, `],"next_seq":`...)
	if out, err = appendJSONSequence(out, page.NextSeq); err != nil {
		return nil, err
	}
	out = append(out, `,"gap":`...)
	if page.Gap == nil {
		out = append(out, "null"...)
	} else {
		if !slices.Contains(catchupGapKinds, page.Gap.Kind) {
			return nil, fmt.Errorf("native: %q is no catch-up gap kind", page.Gap.Kind)
		}
		out = append(out, `{"kind":`...)
		out = appendJSONString(out, page.Gap.Kind)
		out = append(out, `,"first_seq":`...)
		if out, err = appendJSONSequence(out, page.Gap.FirstSeq); err != nil {
			return nil, err
		}
		out = append(out, '}')
	}
	out = append(out, `,"bound_ended":`...)
	out = strconv.AppendBool(out, page.BoundEnded)
	out = append(out, `,"max_wait_ms":`...)
	out = strconv.AppendInt(out, StoredReadMaxWaitMs, 10)
	return append(out, '}'), nil
}

func StoredReadItemBytes(item StoredReadItem) (int64, error) {
	envelope := base64.StdEncoding.EncodedLen(len(item.Envelope))
	item.Envelope = nil
	encoded, err := appendStoredReadItem(nil, item)
	if err != nil {
		return 0, err
	}
	return int64(len(encoded) + envelope), nil
}

func StoredReadItemMaxBytes(envelopeBytes int64) (int64, error) {
	if envelopeBytes < 0 || envelopeBytes > JSONSequenceMax {
		return 0, fmt.Errorf("native: %d is not a byte count", envelopeBytes)
	}
	return checkBudget(StoredReadItemFixedMaxBytes+4*((envelopeBytes+2)/3), "envelope size", envelopeBytes)
}

func StoredReadPageBudgetBytes(sourceLimit int64) (int64, error) {
	if err := checkSourceLimit(sourceLimit); err != nil {
		return 0, err
	}
	item, err := StoredReadItemMaxBytes(sourceLimit)
	if err != nil {
		return 0, err
	}
	return checkBudget(StoredReadPageMetadataMaxBytes+item, "source limit", sourceLimit)
}

func StoredReadPageTake(itemBytes []int64, budgetBytes int64, maxItems int) (int, error) {
	if maxItems < 1 || maxItems > StoredReadPageMaxItems {
		return 0, fmt.Errorf("native: max %d is not from 1 to %d", maxItems, StoredReadPageMaxItems)
	}
	return pageTake(itemBytes, StoredReadPageMetadataMaxBytes, budgetBytes, maxItems), nil
}

func pageTake[N int | int64](itemBytes []N, overhead, budget N, maxItems int) int {
	used, taken := overhead, 0
	for _, size := range itemBytes {
		if taken == maxItems {
			break
		}
		next := used + size
		if taken > 0 {
			next++
		}
		if next > budget {
			break
		}
		used, taken = next, taken+1
	}
	return taken
}
