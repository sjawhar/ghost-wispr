package phone

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The timing of a yes (round 10 of sjawhar/ghost-wispr #361, INFRA-10431;
// Sol's ninth review, finding 4, with the rule the coordinator decided):
// the page stamps its microphone audio and its play reports on one clock,
// but a delay before a microphone frame reaches the worklet, or after a
// rendered frame leaves it, is in no stamp. The page reports some of it
// (the track's input latency, the context's base and output latencies),
// and the prompt clip's own echo in the microphone audio measures the
// whole loop from render to stamp (findEcho). A plain yes commits only
// when it began the threshold T after the prompt's audible end E
// (thresholdOf): 300 ms, the allowance A for the delay the stamps do not
// show, and W for an output the page reports slow. A yes that began
// before E can still pass only when the unseen delay is more than A: the
// coordinator accepted that residual for Sami.

// outputWide is the output latency past which the page's output is slow:
// W, the threshold's widening, is then that latency.
const outputWide = 300 * time.Millisecond

// echoHop is the echo measurement's hop: one microphone frame.
const echoHop = micFrameTime

// echoSlack is what the allowance adds to the delay that the echo measured
// and the stamps do not show: one hop of the measurement.
const echoSlack = echoHop

// echoMaxLag bounds the loop delay findEcho looks for.
const echoMaxLag = time.Second

// echoPeakMin is the least correlation a lag needs to be the echo's, and
// echoMarginMin the least by which it must pass every lag outside its own
// lobe (echoLobe hops either side): below either, the echo is too weak or
// too ambiguous to place, and findEcho reports none, never a guess.
const (
	echoPeakMin   = 0.6
	echoMarginMin = 0.15
	echoLobe      = 2
)

// routeLatencySlack is how far a latency may move between two of the
// page's reports of one route and the route stay the same (pageRoute.same):
// the browser reads a device's latency again each time, and the reading
// moves by a few ms.
const routeLatencySlack = 10 * time.Millisecond

// bluetoothLabel matches the label of a Bluetooth output device.
var bluetoothLabel = regexp.MustCompile(`(?i)bluetooth|airpods|hands-?free|\bbuds\b`)

// routeReport is the page's report of its audio route (its route message):
// the microphone's device and the output's, the microphone's processing,
// whether its track is live, the context's and the track's sample rates,
// and the latencies, in seconds (nil for one the browser does not give).
type routeReport struct {
	InputID     string   `json:"input_id"`
	InputGroup  string   `json:"input_group"`
	InputLabel  string   `json:"input_label"`
	OutputID    string   `json:"output_id"`
	OutputLabel string   `json:"output_label"`
	Echo        *bool    `json:"echo_cancellation"`
	Noise       *bool    `json:"noise_suppression"`
	Gain        *bool    `json:"auto_gain_control"`
	Live        bool     `json:"live"`
	Rate        *float64 `json:"sample_rate"`
	TrackRate   *float64 `json:"track_rate"`
	Input       *float64 `json:"input"`
	Base        *float64 `json:"base"`
	Output      *float64 `json:"output"`
}

// pageRoute is the audio route the page reported (Call.Route): key names
// its devices and their processing, the latencies apart; input, base and
// output are the latencies it reported, each 0 unless ok; bluetooth is set
// when the output's label names a Bluetooth device, and live when the
// microphone's track is live (no route is, otherwise).
type pageRoute struct {
	key                       string
	input, base, output       time.Duration
	inputOK, baseOK, outputOK bool
	bluetooth, live           bool
}

// routeOf is the route r reports.
func routeOf(r *routeReport) pageRoute {
	flag := func(b *bool) string {
		if b == nil {
			return "?"
		}
		return strconv.FormatBool(*b)
	}
	num := func(v *float64) string {
		if v == nil {
			return "?"
		}
		return strconv.FormatFloat(*v, 'g', -1, 64)
	}
	p := pageRoute{bluetooth: bluetoothLabel.MatchString(r.OutputLabel), live: r.Live,
		key: strings.Join([]string{r.InputID, r.InputGroup, r.InputLabel, r.OutputID, r.OutputLabel, flag(r.Echo), flag(r.Noise), flag(r.Gain),
			strconv.FormatBool(r.Live), num(r.Rate), num(r.TrackRate)}, "\x00")}
	p.input, p.inputOK = latencyOf(r.Input)
	p.base, p.baseOK = latencyOf(r.Base)
	p.output, p.outputOK = latencyOf(r.Output)
	return p
}

// same reports whether r and o are one route: the same key, each latency
// reported in both or in neither, within routeLatencySlack, and T with no
// echo (thresholdOf) within routeLatencySlack too. A reading that moves a
// latency less than the slack but moves T more (W's 300 ms crossed, the
// Bluetooth label) is a change of the route: a yes to a proposal is timed
// by the T of the route its clip came up on, and T is never lowered for it
// (Sol's tenth review, finding 14: 305 ms then 296 ms of output gave T =
// 905 ms, then 600 ms). A reading within the slack that raises T a little
// raises the pending proposal's T with it (Functions.setRoute).
func (r *pageRoute) same(o *pageRoute) bool {
	near := func(a, b time.Duration, aok, bok bool) bool {
		return aok == bok && (!aok || (a-b).Abs() <= routeLatencySlack)
	}
	return r.key == o.key && r.bluetooth == o.bluetooth && near(r.input, o.input, r.inputOK, o.inputOK) &&
		near(r.base, o.base, r.baseOK, o.baseOK) && near(r.output, o.output, r.outputOK, o.outputOK) &&
		(thresholdOf(*r, echoFound{}).t-thresholdOf(*o, echoFound{}).t).Abs() <= routeLatencySlack
}

// wordAlign is what T takes more for a yes whose first word no speech run
// of the microphone holds (judgeYes): its start is then the
// speech-to-text's alone, which put the start of a yes from 160 ms early to
// 53 ms late of its voicing on 20 yeses of the live set of dd3bf86 against
// a ground-truth harness. A run's onset never came late on the recorded
// runs (micRule), so a yes that a run holds needs none.
const wordAlign = 60 * time.Millisecond

// yesThreshold is T, how long after the prompt's audible end E the first
// word of a plain yes must begin, with its parts: A, the capture
// allowance for the delay the page's stamps do not show; M, the part of A
// for an output latency the page did not report; W, the widening for a
// slow or Bluetooth output; the echo's unseen delay, when echo is set; and
// align, wordAlign for a yes whose start no speech run places (judgeYes).
type yesThreshold struct {
	t, a, w time.Duration
	m       time.Duration
	unseen  time.Duration
	align   time.Duration
	echo    bool
}

// thresholdOf is T for route r, as the page reported it, and e, the echo
// of the prompt clip the yes answers (the one function of the rule the
// coordinator decided for Sol's ninth review, finding 4, with M for Sol's
// tenth review, finding 3):
//
//	T = audioWindow + A + W
//	A = max(allowanceFloor, the reported input latency + M, unseen + echoSlack)
//	M = receiptMore when the page reported no output latency, else 0
//	W = the reported output latency, for a Bluetooth output or one over
//	    outputWide; else 0
//
// where unseen, the echo's loop delay less the reported base and output
// latencies, counts only for an echo found unambiguously (findEcho). A is
// the capture allowance every check of a prompt clip takes (promptCheck:
// the span Sami's speech may not start in, the span the microphone must
// cover), as the judge of his yes does: one function for all of them. M
// covers the output delay no stamp holds when the page reports none: the
// receipt waits that much more (Speaker.heardThrough), but E stays the
// page's stamp, so a yes stamped late by the reported input latency must
// also clear it (Sol's tenth review, finding 3: 240 ms of unreported
// output and 200 ms of input made a physical 198 ms gap observed as 610
// ms). Each part only widens T: a latency the page did not report adds
// nothing but M. A yes whose first word no speech run holds has wordAlign
// more (judgeYes).
func thresholdOf(r pageRoute, e echoFound) yesThreshold {
	th := yesThreshold{a: allowanceFloor}
	if !r.outputOK {
		th.m = receiptMore
	}
	if r.inputOK {
		th.a = max(th.a, r.input+th.m)
	}
	if e.ok {
		th.unseen, th.echo = e.lag-r.base-r.output, true
		th.a = max(th.a, th.unseen+echoSlack)
	}
	if r.outputOK && (r.bluetooth || r.output > outputWide) {
		th.w = r.output
	}
	th.t = audioWindow + th.a + th.w
	return th
}

// put writes th's parts into an audit record's fields.
func (th *yesThreshold) put(fields map[string]any) {
	fields["t_ms"], fields["a_ms"], fields["w_ms"] = th.t.Milliseconds(), th.a.Milliseconds(), th.w.Milliseconds()
	fields["m_ms"], fields["align_ms"] = th.m.Milliseconds(), th.align.Milliseconds()
	fields["unseen_ms"] = "none"
	if th.echo {
		fields["unseen_ms"] = th.unseen.Milliseconds()
	}
}

// putRoute writes route r's latencies and its Bluetooth label into an
// audit record's fields.
func putRoute(fields map[string]any, r *pageRoute) {
	ms := func(d time.Duration, ok bool) any {
		if !ok {
			return "none"
		}
		return d.Milliseconds()
	}
	fields["input_ms"], fields["base_ms"], fields["output_ms"] = ms(r.input, r.inputOK), ms(r.base, r.baseOK), ms(r.output, r.outputOK)
	fields["bluetooth"] = r.bluetooth
}

// echoRef is a known signal the page played, as findEcho takes it: the
// level of each echoHop of it (its RMS, in full scale), its first hop
// rendered at at on the page clock (the page's render stamps:
// Speaker.renderedAt), never at the time it was audible.
type echoRef struct {
	at  pageTime
	env []float64
}

// end is when ref's last hop ends, on the page clock.
func (ref *echoRef) end() pageTime { return ref.at.add(time.Duration(len(ref.env)) * echoHop) }

// echoFound is what findEcho found: when ok, the loop delay lag from the
// render of the signal to the stamps of its echo in the microphone audio,
// the correlation at that lag (peak), by how much it passes the best lag
// outside its lobe (margin), and the echo's level relative to the
// signal's, in dB; else why none was found.
type echoFound struct {
	ok           bool
	lag          time.Duration
	peak, margin float64
	levelDB      float64
	why          string
}

// findEcho finds signal ref's echo in mic, the microphone's stamped levels
// around it: the lag, from 0 to echoMaxLag in steps of echoHop, at which
// the microphone's level best follows the signal's (their correlation),
// when that lag stands clear of every other (echoPeakMin, echoMarginMin).
// The microphone's level over a hop is that of the frame that holds the
// hop's middle; a hop no frame holds is left out, and so is one whose
// frame a speech run holds (micLevelAt.speech): Sami's yes soon after the
// prompt's end lies in the window of its echo, and his speech, far louder
// than the echo, would hide it (correlate takes a lag with nine hops in
// ten). It takes any known signal the page played: a prompt clip, or a
// probe.
func findEcho(ref echoRef, mic []micLevelAt) echoFound {
	n := len(ref.env)
	lags := int(echoMaxLag / echoHop)
	if n < 2*echoLobe+3 {
		return echoFound{why: "the signal is too short to measure"}
	}
	mic = slices.SortedStableFunc(slices.Values(mic), func(a, b micLevelAt) int { return cmp.Compare(a.at, b.at) })
	level := make([]float64, n+lags)
	have := make([]bool, n+lags)
	for i := range level {
		t := ref.at.add(time.Duration(i)*echoHop + echoHop/2)
		k, found := slices.BinarySearchFunc(mic, t, func(l micLevelAt, t pageTime) int { return cmp.Compare(l.at, t) })
		switch {
		case found:
			level[i], have[i] = mic[k].amp, !mic[k].speech
		case k > 0 && mic[k-1].at.add(micFrameTime) > t:
			level[i], have[i] = mic[k-1].amp, !mic[k-1].speech
		}
	}
	corr := make([]float64, lags+1)
	gain := make([]float64, lags+1)
	best := 0
	for l := range corr {
		corr[l], gain[l] = correlate(ref.env, level[l:l+n], have[l:l+n])
		if corr[l] > corr[best] {
			best = l
		}
	}
	second := -1.0
	for l, r := range corr {
		if (l < best-echoLobe || l > best+echoLobe) && r > second {
			second = r
		}
	}
	f := echoFound{lag: time.Duration(best) * echoHop, peak: corr[best], margin: corr[best] - second}
	switch {
	case f.peak < echoPeakMin:
		f.why = fmt.Sprintf("no echo: the best correlation, %.2f, is under %.2f", f.peak, echoPeakMin)
	case f.margin < echoMarginMin:
		f.why = fmt.Sprintf("no clear echo: the best lag passes another by %.2f, under %.2f", f.margin, echoMarginMin)
	case gain[best] <= 0:
		f.why = "no echo: the microphone's level does not rise with the signal's"
	default:
		f.ok, f.levelDB = true, 20*math.Log10(gain[best])
	}
	return f
}

// correlate is the correlation of a and b over the hops where have is set,
// and the gain that best scales a's deviation from its mean to b's: 0 and
// 0 when fewer than nine in ten hops have both, or either does not vary.
func correlate(a, b []float64, have []bool) (r, gain float64) {
	var n, sa, sb float64
	for i := range a {
		if have[i] {
			n++
			sa += a[i]
			sb += b[i]
		}
	}
	if n < 0.9*float64(len(a)) || n < 3 {
		return 0, 0
	}
	ma, mb := sa/n, sb/n
	var ab, aa, bb float64
	for i := range a {
		if have[i] {
			da, db := a[i]-ma, b[i]-mb
			ab += da * db
			aa += da * da
			bb += db * db
		}
	}
	if aa == 0 || bb == 0 {
		return 0, 0
	}
	return ab / math.Sqrt(aa*bb), ab / aa
}

// clipEnvelope is the level of pcm (PCM16 at SpeakerRate) over each whole
// echoHop from its first sample: the RMS of each hop, in full scale.
func clipEnvelope(pcm []byte) []float64 {
	hop := int(echoHop * SpeakerRate / time.Second)
	n := len(pcm) / 2
	var out []float64
	for from := 0; from+hop <= n; from += hop {
		var sum float64
		for i := from; i < from+hop; i++ {
			v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
			sum += v * v
		}
		out = append(out, math.Sqrt(sum/float64(hop))/32768)
	}
	return out
}

// medianDB is the median level of levels in dBFS, or micFloorDB for none.
func medianDB(levels []micLevelAt) float64 {
	if len(levels) == 0 {
		return micFloorDB
	}
	amps := make([]float64, len(levels))
	for i, l := range levels {
		amps[i] = l.amp
	}
	slices.Sort(amps)
	m := amps[len(amps)/2]
	if m <= 0 {
		return micFloorDB
	}
	return max(micFloorDB, 20*math.Log10(m))
}
