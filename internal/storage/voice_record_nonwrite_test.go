package storage

import "testing"

// Storing empty write arguments as text must not change the prior storage of
// other row kinds: their nonempty argument text still survives, and an empty
// value is still NULL.
func TestNonWriteArgumentsKeepTheirPreviousStorage(t *testing.T) {
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1")
	for _, tc := range []struct {
		text, wantType string
	}{{"original arguments", "text"}, {"", "null"}} {
		id := addVoiceItem(t, store, VoiceItem{SessionID: "s1", Exchange: 1, At: recordStarted, Kind: "call", Name: "read", Arguments: tc.text})
		var typ, got string
		err := store.DB().QueryRow(`SELECT typeof(arguments), COALESCE(arguments, '') FROM voice_record WHERE id = ?`, id).Scan(&typ, &got)
		if err != nil || typ != tc.wantType || got != tc.text {
			t.Errorf("arguments %q: type=%q value=%q error=%v; want %s and original text", tc.text, typ, got, err, tc.wantType)
		}
	}
}
