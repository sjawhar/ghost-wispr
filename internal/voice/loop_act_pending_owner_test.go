package voice_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestEarlierHeldAnswerSurvivesLateActText(t *testing.T) {
	voice.RunParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err = store.CreateSession("sess-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	writer := &liveActWriter{writes: make(chan struct{}, 2)}
	speaker := &liveActSpeaker{said: make(chan string, 4)}
	set := tools.New(&tools.Config{Store: store, Writer: writer, Speak: speaker})
	r := newLiveRig(t, func(r *liveRig) { r.actTools = set; r.rec = store })
	c := r.wake("check the bridge")
	c.DelegationCreated("d1", "r1")
	r.quiet()
	waitUntil(t, "normal late-answer hold", c.obs.held)
	c.OutputTranscript("Earlier pending answer.")
	waitUntil(t, "earlier answer delivered to loop", func() bool { return c.obs.count(voice.Said) == 1 })
	r.clock.Advance(time.Second)
	waitUntil(t, "earlier genuine answer persisted", func() bool {
		rows, e := store.VoiceItems("sess-1")
		if e != nil {
			t.Fatal(e)
		}
		for _, row := range rows {
			if row.Text == "Earlier pending answer." && row.Held && row.Status == "" {
				return true
			}
		}
		return false
	})
	c.FunctionCall("d1", "late-act", "comment", json.RawMessage(`{"issue":"LINUX-1622","body":"details"}`))
	select {
	case <-speaker.said:
	case <-time.After(liveWait):
		t.Fatal("late act did not read back")
	}
	waitUntil(t, "late act readback context", func() bool {
		for _, text := range c.contexts() {
			if strings.Contains(text, "Wispr said to the room:") && strings.Contains(text, "Say cancel") {
				return true
			}
		}
		return false
	})
	heard := c.obs.count(voice.Heard)
	c.OutputTranscript("Suppressed in the act.")
	c.InputTranscript("act suppression barrier")
	waitUntil(t, "act suppression barrier", func() bool { return c.obs.count(voice.Heard) > heard })
	set.Cancel("late-act")
	waitUntil(t, "cancelled late act finishes", func() bool { return !set.Busy() })
	if !c.obs.held() {
		t.Fatal("out-of-exchange audio should stay normally held")
	}
	said := c.obs.count(voice.Said)
	c.OutputTranscript("Late unattributable text.")
	waitUntil(t, "post-act delayed text", func() bool { return c.obs.count(voice.Said) > said })
	r.clock.Advance(time.Second)
	var rows []storage.VoiceItem
	waitUntil(t, "late text persisted", func() bool {
		rows, err = store.VoiceItems("sess-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if strings.Contains(row.Text, "Late unattributable text.") {
				return true
			}
		}
		return false
	})
	genuine, unknown := false, false
	for _, row := range rows {
		genuine = genuine || (row.Text == "Earlier pending answer." && row.Held && row.Status == "")
		unknown = unknown || (row.Text == "Late unattributable text." && !row.Held && row.Status == storage.VoiceDeliveryUnknown)
	}
	if !genuine || !unknown {
		t.Fatalf("earlier genuine held=%t, separate unknown=%t; rows=%+v; events=%+v", genuine, unknown, rows, c.obs.eventsNow())
	}
}
