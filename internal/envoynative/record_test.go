package envoynative

import (
	"reflect"
	"slices"
	"testing"

	"github.com/sjawhar/envoy/nativeclient"
)

// TestARecordKeepsEachFieldOfTheNews fails if encode or decode loses a field
// of a stored record, or with stores one of the news' fields other than as
// the library's documentation says.
func TestARecordKeepsEachFieldOfTheNews(t *testing.T) {
	list := &nativeclient.SavedList{
		At: nativeclient.ListAt{LogID: "l1", ListSeq: 7, Write: "w", CameBy: 2}, Topics: []string{"notifications.acme.one"},
		LeavesOut: map[string][]string{"notifications.acme.one": {"ci"}}, TakenOff: map[string]string{"notifications.acme.two": "project_gone"},
		Untold: []string{"notifications.acme.one"},
	}
	news := nativeclient.SessionNews{
		List: list, Changes: []nativeclient.TopicChange{{ID: "c1", Topic: "notifications.acme.three"}},
		ListWasAsked: true, PathChangeSaved: "p1", ProjectRecord: "r1",
		Replaced: []nativeclient.ReplacedSession{{Session: otherSession, Answer: nativeclient.ReplacedHeld, By: testSession}},
		LeftOut:  &nativeclient.LeftOutSessions{Count: 3, Since: 99},
		TakenOn:  []nativeclient.TopicNotice{{Topic: "notifications.acme.one", Reason: "move"}},
	}
	r := mailRecord{}.with(news)
	text, err := r.encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := decode(text)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, r) {
		t.Fatalf("the record read back is\n%+v\nwant\n%+v", back, r)
	}
	m := back.mail
	switch {
	case !reflect.DeepEqual(m.List, list):
		t.Errorf("the list is %+v, want %+v", m.List, list)
	case !slices.Equal(m.Changes, news.Changes):
		t.Errorf("the changes are %+v, want %+v", m.Changes, news.Changes)
	case !m.ListWasAsked || m.PathChangeSaved != "p1" || m.ProjectRecord != "r1":
		t.Errorf("the marks are %+v", m)
	case !slices.Equal(m.Replaced, news.Replaced) || m.LeftOut != *news.LeftOut:
		t.Errorf("the replaced sessions are %+v, %+v", m.Replaced, m.LeftOut)
	case !slices.Equal(back.follows, []string{"notifications.acme.one"}):
		t.Errorf("the follows are %q", back.follows)
	}
}

// TestTheSaveRulesStrikeWhatTheyEnd fails if a Save keeps a change it answers,
// keeps a waiting follow that a TakenOff of another reason than
// changed_elsewhere ends, or if FollowsGone keeps a topic; and if WholeList
// does not name each followed topic as a stored change. Its controls: a
// changed_elsewhere TakenOff and an end of the same topic stay.
func TestTheSaveRulesStrikeWhatTheyEnd(t *testing.T) {
	r := mailRecord{follows: []string{"a", "b"}}
	r.mail.Changes = []nativeclient.TopicChange{
		{ID: "1", Topic: "a", WasFollowed: true}, {ID: "2", Topic: "a", Ends: true}, {ID: "3", Topic: "b", WasFollowed: true}, {ID: "4", Topic: "c"},
	}
	r.mail.List = &nativeclient.SavedList{At: nativeclient.ListAt{LogID: "l1", ListSeq: 1}, Topics: []string{"a", "b"}}
	next := r.with(nativeclient.SessionNews{
		Answered: []string{"4"},
		TakenOff: []nativeclient.TopicNotice{{Topic: "a", Reason: "project_gone"}, {Topic: "b", Reason: reasonChangedElsewhere}},
	})
	var ids []string
	for _, c := range next.mail.Changes {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids, []string{"2", "3"}) {
		t.Errorf("after the Save the changes are %q, want [2 3]", ids)
	}
	if len(next.follows) != 0 {
		t.Errorf("after the Save the follows are %q, want none", next.follows)
	}
	if len(r.mail.Changes) != 4 {
		t.Errorf("the Save changed the record it was applied to: %+v", r.mail.Changes)
	}
	gone := r.with(nativeclient.SessionNews{FollowsGone: true})
	if gone.mail.List == nil || len(gone.mail.List.Topics) != 0 || gone.mail.List.At != r.mail.List.At || gone.follows != nil {
		t.Errorf("after FollowsGone the list is %+v and the follows %q, want the list's At alone and no follows", gone.mail.List, gone.follows)
	}
	whole, changes := mailRecord{follows: []string{"x"}}.wholeList()
	if len(changes) != 1 || changes[0].Topic != "x" || !changes[0].WasFollowed || changes[0].ID == "" || !slices.Equal(whole.mail.Changes, changes) {
		t.Errorf("WholeList answers %+v and stores %+v, want one stored change that follows x", changes, whole.mail.Changes)
	}
}
