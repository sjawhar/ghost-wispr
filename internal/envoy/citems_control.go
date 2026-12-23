//go:build citemscontrol

package envoy

// dropEmptiedMeetingAnnouncements makes this build the negative control of
// the acceptance check c-items: it does not send the announcement of a
// meeting notes version whose notes are empty, records it sent, and logs
// "citemscontrol: meeting notes announcement not sent" with its meeting_id
// and version. A c-items run against this build must count one notification
// fewer than the versions the meeting lists. Build it only for that run.
const dropEmptiedMeetingAnnouncements = true
