package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type fullRecord struct {
	store, log string
	gaps       []string
}

func (b *inbox) mayRead() bool { return b.reads && !b.listDue }

func (b *inbox) needsRoom() {
	if b.mayRead() {
		b.gapHeard = true
	} else {
		b.wantsRoom = b.online && !b.ending
	}
}

func (b *inbox) takesFullRecord(p native.SessionMailPage) {
	b.full.store, b.full.log = p.MailboxID, p.LogID
	for _, g := range p.Gaps {
		if !slices.Contains(b.full.gaps, g.GapID) {
			b.full.gaps = append(b.full.gaps, g.GapID)
		}
	}
}

func (b *inbox) makesRoom(now time.Time) *native.SessionReceiptRequest {
	gaps := slices.DeleteFunc(b.owedGaps(), func(g native.SessionGapID) bool { return !slices.Contains(b.full.gaps, g.GapID) })
	if len(gaps) == 0 || !b.receipt.isDue(now) || now.Before(b.sentAway[callTo{aReceipt, b.full.store}].at) {
		return nil
	}
	b.receiptGoesTo(b.full.store, b.full.log, gaps, now)
	sent := b.sent
	return &sent
}
