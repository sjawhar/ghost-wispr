package storage

import "testing"

// TestTheAskTheVoiceOpenedIsFoundByItsID fails if the voice record does not
// find the write row that opened a Dispatch ask by the ask's id, or finds a
// row for an id that opened no ask. A person's answer comes in reply to the
// ask's id, and the record keeps that id only in the link of the ask_person
// write that opened it, dispatch://<key>/ask/<id> (internal/voice/tools,
// acts.go): the id is matched whole, after "/ask/", and only on such a row.
func TestTheAskTheVoiceOpenedIsFoundByItsID(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-0")
	const askID = "5d2c8b1e-3f4a-4c6b-9e7d-1a2b3c4d5e6f"
	const longerID = "0b9c8d7e-6f5a-4b3c-8d2e-1f0a9b8c7d6e"
	const commentID = "3e4f5a6b-7c8d-4e9f-8a0b-1c2d3e4f5a6b"
	const otherWriteID = "6a5b4c3d-2e1f-4a0b-9c8d-7e6f5a4b3c2d"
	const messageEvent = "8f7e6d5c-4b3a-4c2d-8e1f-0a9b8c7d6e5f"
	ask := addVoiceItem(t, store, VoiceItem{SessionID: "sess-0", Kind: "write", Name: "ask_person", Act: "a1", Status: "done",
		Link: "dispatch://ABC-1/ask/" + askID, Text: "ada@example.test: Which day suits the review?", At: recordStarted})
	for _, item := range []VoiceItem{
		// An ask whose id holds another id at its end.
		{Kind: "write", Name: "ask_person", Act: "a2", Status: "done", Link: "dispatch://ABC-1/ask/x" + longerID},
		{Kind: "write", Name: "comment", Act: "a3", Status: "done", Link: "dispatch://ABC-1/comment/" + commentID},
		// A write of another kind whose link reads as an ask's.
		{Kind: "write", Name: "comment", Act: "a4", Status: "done", Link: "dispatch://ABC-1/ask/" + otherWriteID},
		{Kind: "message", Act: "a5", Status: "sent", Target: "agent-1", EventID: messageEvent},
	} {
		item.SessionID, item.At = "sess-0", recordStarted
		addVoiceItem(t, store, item)
	}
	got, found, err := store.VoiceAskByID(askID)
	if err != nil || !found || got.ID != ask || got.SessionID != "sess-0" || got.Link != "dispatch://ABC-1/ask/"+askID {
		t.Fatalf("the ask's row: %+v, found %t, %v; want row %d", got, found, err, ask)
	}
	for _, id := range []string{"", longerID, askID[:8], commentID, otherWriteID, messageEvent, "%", "_", "%" + askID[1:]} {
		if got, found, err := store.VoiceAskByID(id); err != nil || found {
			t.Errorf("the ask %q: %+v, found %t, %v; want none", id, got, found, err)
		}
	}
}
