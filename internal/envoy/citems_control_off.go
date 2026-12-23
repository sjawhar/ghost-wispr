//go:build !citemscontrol

package envoy

import "github.com/sjawhar/ghost-wispr/internal/storage"

// controlDropsAnnouncement is false outside the citemscontrol build
// (citems_control.go): every meeting notes version is announced.
func controlDropsAnnouncement(*storage.MeetingAnnouncement) bool {
	return false
}
