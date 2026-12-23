//go:build citemscontrol

package envoy

import (
	"os"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// controlMeetingFileEnv names the file that holds the id of the one meeting
// this build's fault touches. The build runs on the unit's own data, so a
// fault on any other meeting would mark a real announcement sent that no
// later build could send again.
const controlMeetingFileEnv = "GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE"

// controlDropsAnnouncement makes this build the negative control of the
// acceptance check c-items: it reports whether a is an emptied version of
// the meeting whose id the file named by controlMeetingFileEnv holds. The
// file is read at each decision, since the acceptance driver writes it only
// once its meeting has an id. With the variable unset, or the file missing
// or empty, no version is dropped. The caller records a dropped version
// sent without sending it, and logs "citemscontrol: meeting notes
// announcement not sent" with its meeting_id and version, so a c-items run
// against this build counts one notification fewer than the versions its
// meeting lists. Build it only for that run.
func controlDropsAnnouncement(a *storage.MeetingAnnouncement) bool {
	if !a.Emptied {
		return false
	}
	path := os.Getenv(controlMeetingFileEnv)
	if path == "" {
		return false
	}
	id, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	meetingID := strings.TrimSpace(string(id))
	return meetingID != "" && meetingID == a.MeetingID
}
