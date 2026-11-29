package call

import "time"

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
	// RateFault is the bridge's last rate_fault since the call started; nil
	// (JSON null) until one, and from the next call's start.
	RateFault *RateFaultReport `json:"rate_fault"`
	Stats     Stats            `json:"stats"`
}

// RateFaultReport is a rate_fault of the bridge: the rate it counted on
// Attendee's audio socket, and when the Pi took it.
type RateFaultReport struct {
	SamplesPerSecond int       `json:"samples_per_second"`
	At               time.Time `json:"at"`
}

// Stats are the live checks' readings of a call (C5), each over the whole
// call, from its start until the next call's: the delay change of the call
// mix's frames to the office (DelayChange), how many lay outside its
// buckets, the round trips of the Pi's pings, the call input's late frames,
// and the link's downs. A down is counted when it starts, and its length is
// in LinkDownGapsMS once it ends, at the link's return or the call's end.
type Stats struct {
	DelayMS         DelayStats `json:"delay_ms"`
	DelayOutOfRange uint64     `json:"delay_out_of_range"`
	PingRTTMS       *PingRTT   `json:"ping_rtt_ms"` // nil before a pong in the call
	LateFrames      LateFrames `json:"late_frames"`
	LinkDownCount   int        `json:"link_down_count"`
	LinkDownGapsMS  []int64    `json:"link_down_gaps_ms"`
}

// DelayStats are the call's delay changes, in milliseconds.
type DelayStats struct {
	CallToOffice *DelayQuantiles `json:"call_to_office"` // nil before the call's first frame
}

// DelayQuantiles are a DelayChange's p50, p99 and p99.9, in milliseconds.
type DelayQuantiles struct {
	P50  int64 `json:"p50"`
	P99  int64 `json:"p99"`
	P999 int64 `json:"p999"`
}

// PingRTT are a RoundTrips' p50 and p99.9 and its longest, in milliseconds.
type PingRTT struct {
	P50  int64 `json:"p50"`
	P999 int64 `json:"p999"`
	Max  int64 `json:"max"`
}

// LateFrames counts the frames that came after their time had played.
type LateFrames struct {
	CallInput uint64 `json:"call_input"` // the call's inputs of the speaker, the closed ones too
}

// msBuckets is the number of 1 ms buckets of a DelayChange or a RoundTrips:
// 4 s, a DelayChange's 2 s either side of its first difference.
const msBuckets = 4000

// DelayChangeSpan is how far either side of a call's first difference a
// DelayChange's buckets reach: far past any jitter of the link, whose
// buffers hold 300 ms.
const DelayChangeSpan = msBuckets / 2 * time.Millisecond

// buckets counts values in msBuckets buckets of 1 ms, with no allocation.
type buckets struct {
	counts [msBuckets]uint32
	n      uint64
}

// add counts a value i ms above the first bucket's lower edge; one outside
// the buckets counts in the edge bucket it lies past, and add reports it.
func (b *buckets) add(i int64) (outside bool) {
	switch {
	case i < 0:
		i, outside = 0, true
	case i >= msBuckets:
		i, outside = msBuckets-1, true
	}
	b.counts[i]++
	b.n++
	return outside
}

// quantile is the bucket that holds the per-mille quantile by nearest rank:
// the ⌈perMille·n/1000⌉-th smallest value, in whole numbers, since a float
// product can round a rank up (99.9/100 × 10,000 is 9,990.000000000002, so
// rank 9,991). With no value it is 0.
func (b *buckets) quantile(perMille int) int64 {
	rank := (uint64(max(perMille, 0))*b.n + 999) / 1000
	rank = max(1, min(rank, b.n))
	var seen uint64
	for i, c := range &b.counts {
		if seen += uint64(c); seen >= rank {
			return int64(i)
		}
	}
	return 0
}

// DelayChange keeps one direction of c-link's one-way delay change over a
// whole call: each frame's raw difference, its receive time less its
// header's sender clock, in 1 ms buckets from DelayChangeSpan below to
// DelayChangeSpan above the call's first difference. The two hosts' clocks
// differ by an unknown offset, in either direction, which every difference
// carries alike; so it gives each quantile less the call's smallest
// difference, and the offset cancels without a ping's correction. A
// difference outside the buckets counts in the edge bucket and in
// OutOfRange. The zero value is empty; Add never allocates. The Pi keeps
// one for the call's frames to the office (call.stats), and the bridge one
// for the office's frames to the call (LINK-STATS).
type DelayChange struct {
	b     buckets
	first time.Duration // the first difference, while b.n > 0
	out   uint64
}

// Add counts a frame's raw difference: its receive time less its sender
// clock. The first Add after Reset sets the buckets' range.
func (h *DelayChange) Add(diff time.Duration) {
	if h.b.n == 0 {
		h.first = diff
	}
	if h.b.add(msAbove(diff - h.first + DelayChangeSpan)) {
		h.out++
	}
}

// msAbove is the 1 ms bucket d lies in, counted from 0: rounded down, so a
// d just below 0 is below the first bucket, not in it.
func msAbove(d time.Duration) int64 {
	if d < 0 {
		return -1
	}
	return int64(d / time.Millisecond)
}

// Count is how many differences it counted.
func (h *DelayChange) Count() uint64 { return h.b.n }

// OutOfRange is how many differences lay outside the buckets.
func (h *DelayChange) OutOfRange() uint64 { return h.out }

// QuantileMS is the per-mille quantile (500 the median, 990 the p99, 999 the
// p99.9) of the differences less the smallest, in whole milliseconds: their
// buckets' distance.
func (h *DelayChange) QuantileMS(perMille int) int64 {
	if h.b.n == 0 {
		return 0
	}
	return h.b.quantile(perMille) - h.b.quantile(0)
}

// Reset empties it, for the next call.
func (h *DelayChange) Reset() { *h = DelayChange{} }

// RoundTrips keeps the round trips of the Pi's pings over a whole call: in
// 1 ms buckets from 0, a round trip past them in the last, and the longest
// exactly. The zero value is empty; Add never allocates.
type RoundTrips struct {
	b       buckets
	longest time.Duration
}

// Add counts a ping's round trip.
func (r *RoundTrips) Add(rtt time.Duration) {
	r.b.add(msAbove(rtt))
	r.longest = max(r.longest, rtt)
}

// Count is how many round trips it counted.
func (r *RoundTrips) Count() uint64 { return r.b.n }

// QuantileMS is the per-mille quantile of the round trips, in whole
// milliseconds: its bucket's lower edge.
func (r *RoundTrips) QuantileMS(perMille int) int64 {
	if r.b.n == 0 {
		return 0
	}
	return r.b.quantile(perMille)
}

// MaxMS is the longest round trip, in whole milliseconds.
func (r *RoundTrips) MaxMS() int64 { return r.longest.Milliseconds() }

// Reset empties it, for the next call.
func (r *RoundTrips) Reset() { *r = RoundTrips{} }
