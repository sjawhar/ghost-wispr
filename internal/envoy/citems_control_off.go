//go:build !citemscontrol

package envoy

// dropEmptiedMeetingAnnouncements is false outside the citemscontrol build
// (citems_control.go): every meeting notes version is announced.
const dropEmptiedMeetingAnnouncements = false
