package call

// The call's states on the Pi: no call; a bot of the bridge asks to join or
// is in the call before its chat check; and the call after its chat check.
// ghost-wispr#201's update.sh accepts exactly these, and counts the Pi busy
// in each but CallNone.
const (
	CallNone     = "none"
	CallChecking = "checking"
	CallLive     = "live"
)

// The link's states on the Pi: up from the bridge's hello with a version
// both sides accept until the link is lost; down; and version_mismatch after
// the call pool's bridge named no version the Pi accepts, until a link that
// shares one.
const (
	LinkUp              = "up"
	LinkDown            = "down"
	LinkVersionMismatch = "version_mismatch"
)

// Status is the Pi's view of the call: GET /api/status's call object.
type Status struct {
	State     string `json:"state"` // CallNone | CallChecking | CallLive
	Event     string `json:"event"` // the call's event id; "" with no call
	Link      string `json:"link"`  // LinkUp | LinkDown | LinkVersionMismatch
	HearsRoom bool   `json:"hears_room"`
	Build     string `json:"build"` // BuildRelease | BuildCallfault
	// LinkVersions is the list the call pool's bridge named at its last
	// link, kept across restarts; absent until that bridge has linked once.
	LinkVersions   []int `json:"link_versions,omitempty"`
	PiLinkVersions []int `json:"pi_link_versions"` // Accepted
}
