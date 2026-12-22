package voice

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestARequestedCommentIsPostedAtOnce fails if a comment the room asks for
// waits on anything before it is written: a read-back sentence, a cancel
// window or a hold on the voice's audio. The comment must reach Dispatch
// while the voice's call runs, inside the exchange (the loop's clock does
// not move), and the voice's answer to the call must carry its key, for the
// voice to say in its own audio. On origin/main the call is answered "held
// for 10 s" and nothing reaches Dispatch.
func TestARequestedCommentIsPostedAtOnce(t *testing.T) {
	runParallel(t)
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	writer := &countingWriter{}
	set := tools.New(&tools.Config{Store: db, Writer: writer})
	r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) { cfg.Tools = set })
	talk := r.wake("comment on INFRA-1 that the fixture is local")
	args := json.RawMessage(`{"issue":"INFRA-1","body":"A local fixture."}`)
	if !talk.send(TalkEvent{Kind: Call, Call: tools.Call{ID: "write", Name: "comment", Args: args}}) {
		t.Fatal("the write did not reach the loop")
	}
	var answer fakeAnswer
	eventually(t, "the voice's answer to the write", func() bool {
		i := slices.IndexFunc(talk.deliveredAnswersNow(), func(a fakeAnswer) bool { return a.callID == "write" })
		if i >= 0 {
			answer = talk.deliveredAnswersNow()[i]
		}
		return i >= 0
	})
	if answer.result.Status != tools.StatusOK || !strings.Contains(answer.result.Output, "INFRA-1") || writer.count() != 1 {
		t.Fatalf("the voice was answered %s %s and Dispatch took %d comments: want ok with the key INFRA-1, and the comment written before the answer", answer.result.Status, answer.result.Output, writer.count())
	}
	rows, err := db.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(rows, func(row storage.VoiceItem) bool { return row.Kind == "write" })
	if i < 0 || rows[i].Status != string(tools.StatusOK) {
		t.Fatalf("the voice record's rows are %+v: want the comment's write row ok", rows)
	}
	if !r.exchangeOpen() || talk.isHeld() {
		t.Fatalf("the exchange is open %v and the voice's audio held %v after the write: want the exchange open and the audio playing", r.exchangeOpen(), talk.isHeld())
	}
}
