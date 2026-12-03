//go:build callfault

package main

import (
	"context"
	"crypto/x509"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// bridgeBuild is the build this bridge names in its hello: the test pool's,
// which joins the run spec's Meet link and runs the run spec's faults.
const bridgeBuild = call.BuildCallfault

// publicDNS is where probe_network sends its 100 UDP packets (plan C8), so
// the call subnet's flow log shows whether it records UDP.
const publicDNS = "8.8.8.8:53"

// faultEnv is where the faults reach outside the bridge's process: the
// public DNS address of probe_network, the roots that check the Pi's
// certificate (nil: the system's), the process's exit, and Google and the
// instance's Redis for the run's own Meet space. With probe, a run spec that
// is taken starts the delegation's probe (applyFaults sets it).
type faultEnv struct {
	publicDNS string
	rootCAs   *x509.CertPool
	exit      func(code int)
	google    *googleReach
	probe     bool
}

// applyFaults runs before runBridge. It reads the run spec once and
// refuses a bad or expired one (stop true: no bot, no link, and no call
// outside the instance); else it probes the bridge's delegation
// (DELEGATION-SCOPE, beside the run), makes or finds the run's own Meet
// space for own_space, sets the bridge's calendar to the run spec's one
// event, its link to a fake Pi for fake_pi, its faults and sign-in, arms the
// webhook receiver and writes the pool line of alert_lines_once, and starts
// probe_network, exit_bridge and measure_bot. Its sign-in reads the
// instance's account from s.MetadataURL, as the bridge's other metadata
// reads do.
//
//nolint:gocritic // hugeParam: the contract passes settings by value
func applyFaults(ctx context.Context, s settings, deps *bridgeDeps) (stop bool, err error) {
	g := &googleReach{md: metadataAt(s.MetadataURL), meetBase: meetAPIBase, redis: instanceRedis}
	return applyRunSpec(ctx, &s, deps, faultEnv{publicDNS: publicDNS, exit: os.Exit, google: g, probe: true})
}

// delegationScope reads BRIDGE_DELEGATION_SCOPE, the scope of the test
// bridge's delegated token (the sign-in contract, section 1), which the
// callfault build requires: str refuses it unset or empty.
func delegationScope(str func(key string) string) string { return str("BRIDGE_DELEGATION_SCOPE") }

// applyRunSpec is applyFaults with its outside world in env. A refused run
// spec logs RUN-SPEC-REFUSED and changes nothing; it is no error, so main
// keeps the bridge up, idle, and Cloud Run does not restart it in a loop. A
// run's own space that cannot be made or read stops the run the same way,
// with OWN-SPACE-FAILED, after the probe has started: its line tells why.
func applyRunSpec(ctx context.Context, s *settings, deps *bridgeDeps, env faultEnv) (bool, error) {
	now := deps.Clock.Now()
	spec, refusal := readRunSpec(s.RunSpecFile, now)
	if refusal != nil {
		deps.Log.Error("RUN-SPEC-REFUSED reason=" + refusal.reason)
		return true, nil
	}
	if env.probe {
		go probeDelegation(ctx, *env.google, s.DelegationScope, s.CalendarUser, deps.Log)
	}
	if spec.OwnSpace {
		space, ok := openOwnSpace(ctx, s, &spec, *env.google, deps.Log)
		if !ok {
			return true, nil
		}
		spec.MeetURL = space.uri
		go space.endAt(ctx, deps.Clock, spec.EndTime)
	}
	var measure *measureBot
	if spec.has(faultMeasureBot) {
		m, err := newMeasureBot(s, &spec, deps)
		if err != nil {
			return false, err
		}
		measure = m
	}

	deps.Calendar = newRunSpecCalendar(&spec, now)
	deps.Faults = faultSet{
		ChatCheckAlwaysPasses: spec.has(faultChatCheckAlwaysPasses),
		NoticeJoinOnly:        spec.has(faultNoticeJoinOnly),
		LongLines:             spec.has(faultLongLines),
		LeaveAt:               spec.EndTime,
		UseLogin:              spec.useLogin(),
	}
	if spec.has(faultFakePi) {
		deps.Link = newFakePi(ctx, deps.Clock, deps.Log)
	}
	deps.Log.Info("RUN-SPEC faults=" + strings.Join(spec.Fault, ",") + " end_time=" + spec.EndTime.Format(time.RFC3339))

	if spec.has(faultAlertLinesOnce) {
		// c-alerts (4): one line for each of the "Webhook refused" and the
		// "Pool change refused" alerts, in the test pool's run. "Once" is
		// once for each bridge process: a restart of the container in the
		// same run arms the refusal and writes the pool line again, so that
		// run posts each alert twice. Attendee takes the refusal's 401 as a
		// failed attempt and retries it (bots/tasks/deliver_webhook_task.py
		// at v1.100.6: a non-2xx status raises, and Celery retries up to 3
		// attempts), so the run loses no webhook.
		deps.Receiver.refuseFirst()
		deps.Log.Error("POOL-PATCH-FAILED count=0 status=403 permission=fault")
	}

	if spec.has(faultProbeNetwork) {
		targets := probeTargetsFor(s, env)
		go probeNetwork(ctx, &targets, deps.Log)
	}
	if spec.has(faultExitBridge) {
		after := spec.FaultAfterS
		fire := deps.Clock.Until(now.Add(time.Duration(after) * time.Second)) // the start, as readRunSpec judged it
		go func() {
			select {
			case <-fire:
				deps.Log.Error("FAULT exit_bridge after_s=" + strconv.Itoa(after))
				env.exit(1)
			case <-ctx.Done():
			}
		}()
	}
	if measure != nil {
		deps.CheckPassed = measure.checkPassed
		go measure.run(ctx)
	}
	return false, nil
}

// refuseFirst makes the receiver refuse the next webhook as if its signature
// were wrong (alert_lines_once): one WEBHOOK-REFUSED reason=signature line
// and a 401, after which Attendee's retry of that delivery is taken. It is
// armed once for each bridge process, at the run spec's start.
func (r *webhookReceiver) refuseFirst() { r.refuseNext.Store(true) }
