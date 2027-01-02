package voice

import (
	"slices"
	"testing"
)

// recentTexts are the texts of the recent turns in the seed of a conversation
// of sessionID's meeting.
func recentTexts(l *Loop, sessionID string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var texts []string
	for _, turn := range l.seedLocked(sessionID).Recent {
		texts = append(texts, turn.Text)
	}
	return texts
}

// TestAMeetingsEndDropsTheWordsThatOpenedIt fails if the room's words heard
// before a meeting's start settled, with no meeting current, outlive that
// meeting's end and seed the voice of the meeting after it. Such words opened
// the meeting, or came after the one before it ended, so they are its words.
// The control is a meeting that has not ended: its seed holds them.
func TestAMeetingsEndDropsTheWordsThatOpenedIt(t *testing.T) {
	const first = "Good morning, the review starts now."
	for _, ends := range []bool{false, true} {
		name := "control: the meeting has not ended"
		if ends {
			name = "the meeting ended"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.endSession()
			r.hear(first, true)
			r.startSession("opened-meeting")
			if ends {
				r.endSession()
				r.startSession("next-meeting")
				if got := recentTexts(r.l, "next-meeting"); len(got) != 0 {
					t.Errorf("the next meeting's seed holds the room's words %q, want none of the ended meeting's", got)
				}
				return
			}
			if got := recentTexts(r.l, "opened-meeting"); !slices.Equal(got, []string{first}) {
				t.Errorf("control: the meeting's seed holds %q, want the words that opened it", got)
			}
		})
	}
}
