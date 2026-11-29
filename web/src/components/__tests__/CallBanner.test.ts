import { cleanup, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, it } from 'vitest'
import CallBanner from '../CallBanner.svelte'
import type { CallStatus } from '../../lib/types'

// GET /api/status's call with no call, the link down, the release build.
const idle: CallStatus = {
  state: 'none',
  event: '',
  link: 'down',
  hears_room: false,
  build: 'release',
  pi_link_versions: [1],
}

describe('CallBanner', () => {
  afterEach(() => {
    cleanup()
  })

  // The office sees that the speaker plays a call: it failed while the page
  // read no call from /api/status.
  it('shows In a call while the call is live', () => {
    render(CallBanner, { call: { ...idle, state: 'live', event: 'event-1', link: 'up' } })

    expect(screen.getByText('In a call')).toBeTruthy()
  })

  // Nothing shows before a bot's chat check, with no call, or from a unit
  // with no call link (an older one).
  it('shows nothing with no live call', () => {
    for (const call of [
      idle,
      { ...idle, state: 'checking' as const, event: 'event-1' },
      undefined,
    ]) {
      const { unmount } = render(CallBanner, { call })
      expect(screen.queryByTestId('call-banner')).toBeNull()
      unmount()
    }
  })

  // A bridge that shares no link version with the Pi makes no bot: the page
  // names both lists, so a person sees which side needs the update.
  it('names both lists when the bridge shares no link version', () => {
    render(CallBanner, {
      call: { ...idle, link: 'version_mismatch', link_versions: [2, 3], pi_link_versions: [1] },
    })

    expect(
      screen.getByText(
        'The call bridge accepts link versions 2, 3, and this Pi accepts 1. Calls wait for an update.',
      ),
    ).toBeTruthy()
  })

  // TestAFaultBuildSaysCallsWaitForTheRelease: while the Pi runs the
  // callfault build, the call pool's bridge makes no bot, and the page says
  // why calls wait; the release build says nothing of it.
  it('TestAFaultBuildSaysCallsWaitForTheRelease', () => {
    const line = 'A test build runs. Calls wait for the release.'
    const { unmount } = render(CallBanner, { call: { ...idle, build: 'callfault' } })
    expect(screen.getByText(line)).toBeTruthy()
    unmount()

    render(CallBanner, { call: { ...idle, build: 'release' } })
    expect(screen.queryByText(line)).toBeNull()
  })

  // TestARateFaultShowsInTheStatusAndOnThePage, the page's half (the
  // status's is the Go test of the same name in cmd/ghost-wispr): while
  // call.rate_fault is set the page warns, with the rate the bridge counted;
  // with it null, as from the next call's start, or absent, it does not.
  it('TestARateFaultShowsInTheStatusAndOnThePage', () => {
    const warning = "The call's audio rate is off: 22,050 samples a second"
    const fault = { samples_per_second: 22050, at: '2026-11-28T15:00:00.2Z' }
    const { unmount } = render(CallBanner, {
      call: { ...idle, state: 'live', event: 'event-1', link: 'up', rate_fault: fault },
    })
    expect(screen.getByText(warning)).toBeTruthy()
    unmount()

    for (const call of [
      { ...idle, state: 'checking' as const, event: 'event-2', rate_fault: null },
      idle,
    ]) {
      const { unmount: drop } = render(CallBanner, { call })
      expect(screen.queryByText(/audio rate is off/)).toBeNull()
      drop()
    }
  })
})
