import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { tick } from 'svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import App from './App.svelte'
import { resetConfigState } from './lib/config.svelte'
import { applyEvent, resetState } from './lib/state.svelte'
import { LeaveReason, type JoinedAgent, type VoiceExchange } from './lib/types'

vi.mock('./lib/ws.svelte', () => ({
  connect: vi.fn(),
  disconnect: vi.fn(),
}))

const rules = ['Anyone can pause the recorder.', 'Ask before you quote someone.']

// The unit's answers to the requests the page makes, with the recording_rules
// GET /api/config gives. failures names a URL and how many of its first
// requests answer 500, as they do while the unit restarts. more holds the
// answers to other URLs, read at each request, so a test can change them.
function stubUnit(
  recordingRules: string[],
  failures: Record<string, number> = {},
  more: Record<string, unknown> = {},
) {
  const answers: Record<string, unknown> = {
    '/api/status': { paused: false, capturing: true, capture_state: '', warnings: [] },
    '/api/dates': [],
    '/api/presets': {},
    '/api/config': { recording_rules: recordingRules },
  }
  const failuresLeft = { ...failures }
  const fetchMock = vi.fn((input: RequestInfo | URL) => {
    const url = String(input)
    if ((failuresLeft[url] ?? 0) > 0) {
      failuresLeft[url] -= 1
      return Promise.resolve(new Response('restarting', { status: 500 }))
    }
    if (url in more) {
      return Promise.resolve(Response.json(more[url]))
    }
    if (!(url in answers)) {
      return Promise.resolve(new Response('not found', { status: 404 }))
    }
    return Promise.resolve(Response.json(answers[url]))
  })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

async function expectRulesDialog(): Promise<void> {
  await fireEvent.click(await screen.findByRole('button', { name: 'Recording rules' }))
  const dialog = screen.getByRole('dialog', { name: 'Recording rules' })
  for (const rule of rules) {
    expect(within(dialog).getByText(rule)).toBeTruthy()
  }
}

describe('App', () => {
  afterEach(() => {
    cleanup()
    resetConfigState()
    resetState()
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  // The header shows the rules the unit's configuration holds: it failed
  // while the page showed fixed rules and did not read the configuration.
  it('shows the recording rules the unit is configured with', async () => {
    stubUnit(rules)
    render(App)

    await expectRulesDialog()
  })

  // The rules do not wait on the page's other requests: it failed while the
  // configuration loaded in one Promise.all with them, so one failed request
  // hid the rules until a reload.
  it('shows the recording rules when another load request fails', async () => {
    stubUnit(rules, { '/api/dates': 1 })
    render(App)

    await expectRulesDialog()
  })

  // A failed configuration load is tried again with the next status poll: it
  // failed while only the first load fetched the configuration.
  it('shows the recording rules once a failed configuration load is retried', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    const fetchMock = stubUnit(rules, { '/api/config': 1 })
    const configRequests = () =>
      fetchMock.mock.calls.filter(([url]) => String(url) === '/api/config')
    render(App)

    await tick()
    expect(configRequests()).toHaveLength(1)
    expect(screen.queryByRole('button', { name: 'Recording rules' })).toBeNull()

    await vi.advanceTimersByTimeAsync(5000)

    await expectRulesDialog()
    expect(configRequests()).toHaveLength(2)
  })

  // A notice from GET /api/status, such as Envoy turned off on purpose, shows
  // on the page apart from the warnings banner: it failed while the page read
  // only warnings, so the unit said nothing of Envoy being off.
  it('shows the status notices apart from the warnings', async () => {
    const notice =
      'Envoy is off (envoy_enabled: false): no session event goes to the Envoy hub, and each completed summary waits until Envoy is on again.'
    stubUnit(
      rules,
      {},
      {
        '/api/status': {
          paused: false,
          capturing: true,
          capture_state: '',
          warnings: [],
          notices: [notice],
        },
      },
    )
    render(App)

    const notices = await screen.findByTestId('notices-banner')
    expect(within(notices).getByText(notice)).toBeTruthy()
    expect(screen.queryByTestId('warnings-banner')).toBeNull()
  })

  // The page reads the call from GET /api/status, at its load and with each
  // poll: it failed while the page read no call.
  it('shows In a call from the status, and drops it once the call ends', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    const call = {
      state: 'live',
      event: 'event-1',
      link: 'up',
      hears_room: false,
      build: 'release',
      link_versions: [1],
      pi_link_versions: [1],
    }
    const more: Record<string, unknown> = {
      '/api/status': { paused: false, capturing: true, capture_state: '', warnings: [], call },
    }
    stubUnit(rules, {}, more)
    render(App)

    expect(await screen.findByText('In a call')).toBeTruthy()

    more['/api/status'] = {
      paused: false,
      capturing: true,
      capture_state: '',
      warnings: [],
      call: { ...call, state: 'none', event: '' },
    }
    await vi.advanceTimersByTimeAsync(5000)

    await waitFor(() => {
      expect(screen.queryByText('In a call')).toBeNull()
    })
  })

  // The session's page shows its voice record with its other data, reads it
  // again when an agent's answer lands and when it is spoken, and shows none
  // once the session is deleted: it failed while the page showed none.
  it("shows a session's agent replies as they land and are spoken, and none once deleted", async () => {
    const session = {
      id: 's1',
      title: 'Standup',
      started_at: '2026-11-19T09:00:00Z',
      ended_at: '2026-11-19T09:20:00Z',
      status: 'ended',
      summary: '',
      summary_status: 'pending',
      summary_preset: 'default',
      audio_path: '',
    }
    const message = {
      id: 1,
      at: '2026-11-19T09:10:00Z',
      act: 'a1',
      name: 'ask_agent',
      status: 'ok',
      target: 'session:agent-7',
      text: 'Is ABC-12 merged?',
      replies: [],
    }
    const asked: VoiceExchange = {
      session_id: 's1',
      exchange: 1,
      at: '2026-11-19T09:10:00Z',
      heard: [],
      said: [],
      held: [],
      calls: [],
      writes: [],
      messages: [message],
      replies: [],
    }
    const url = '/api/sessions/s1/voice-record'
    const unit: Record<string, unknown> = {
      '/api/dates': ['2026-11-19'],
      '/api/sessions?date=2026-11-19': [session],
      '/api/sessions/s1': { session, segments: [] },
      [url]: [asked],
    }
    const fetchMock = stubUnit(rules, {}, unit)
    const voiceEvent = (type: string) =>
      applyEvent({
        type,
        version: 1,
        timestamp: '2026-11-19T09:12:00Z',
        session_id: 's1',
      } as never)
    render(App)

    await fireEvent.click(await screen.findByText('Standup'))
    const record = await screen.findByRole('region', { name: 'Voice record' })
    expect(within(record).getByText('Is ABC-12 merged?')).toBeTruthy()
    expect(fetchMock.mock.calls.map(([input]) => String(input))).toContain('/api/sessions/s1')

    const reply = { id: 2, at: '2026-11-19T09:12:00Z', text: 'It merged.', held: false }
    const answered: VoiceExchange = { ...asked, messages: [{ ...message, replies: [reply] }] }
    unit[url] = [answered]
    voiceEvent('voice_answer_ready')
    expect(await within(record).findByText('It merged.')).toBeTruthy()

    unit[url] = [
      {
        ...answered,
        said: [{ id: 3, at: '2026-11-19T09:13:00Z', text: 'ABC-12 merged.', held: false }],
      },
    ]
    voiceEvent('voice_spoken')
    expect(await within(record).findByText('ABC-12 merged.')).toBeTruthy()

    applyEvent({
      type: 'session_deleted',
      version: 1,
      timestamp: '2026-11-19T09:14:00Z',
      session_id: 's1',
      source_session_ids: [],
    } as never)
    await waitFor(() => expect(screen.queryByRole('region', { name: 'Voice record' })).toBeNull())
    expect(screen.queryByText('It merged.')).toBeNull()
  })

  // The card stays open while the loop writes its exchange-end rows and a
  // call settles. No second wake, reconnect, poll or manual refresh follows.
  it('refreshes room words, Wispr words and call status on record updates', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    const session = {
      id: 's1',
      title: 'Standup',
      started_at: '2026-12-03T09:00:00Z',
      status: 'active',
      summary: '',
      summary_status: 'pending',
      summary_preset: 'default',
      audio_path: '',
    }
    const exchange: VoiceExchange = {
      session_id: 's1',
      exchange: 1,
      at: '2026-12-03T09:01:00Z',
      heard: [],
      said: [],
      held: [],
      calls: [{ id: 1, at: '2026-12-03T09:01:00Z', name: 'dispatch_read', status: 'running' }],
      writes: [],
      messages: [],
      replies: [],
    }
    const url = '/api/sessions/s1/voice-record'
    const unit: Record<string, unknown> = {
      '/api/dates': ['2026-12-03'],
      '/api/sessions?date=2026-12-03': [session],
      '/api/sessions/s1': { session, segments: [] },
      [url]: [exchange],
    }
    const fetchMock = stubUnit(rules, {}, unit)
    // A reload calls fetch before its first await, so a wrong one shows here
    // at once, before any render could.
    const recordReads = () =>
      fetchMock.mock.calls.filter(([input]) => String(input).endsWith('/voice-record')).length
    render(App)
    await fireEvent.click(await screen.findByText('Standup'))
    const record = await screen.findByRole('region', { name: 'Voice record' })
    expect(within(record).getByText('running')).toBeTruthy()
    expect(within(record).queryByText('Room')).toBeNull()
    expect(within(record).queryByText('Wispr')).toBeNull()

    const withWords: VoiceExchange = {
      ...exchange,
      heard: [{ id: 2, at: exchange.at, text: 'Wispr, when does it ship?', held: false }],
      said: [{ id: 3, at: exchange.at, text: 'It ships Friday.', held: false }],
    }
    unit[url] = [withWords]
    const update = (sessionID: string) =>
      applyEvent({
        type: 'voice_record_updated',
        version: 1,
        timestamp: '2026-12-03T09:01:10Z',
        session_id: sessionID,
      })
    const readsBefore = recordReads()
    update('other')
    expect(recordReads()).toBe(readsBefore)
    await tick()
    expect(within(record).queryByText('Room')).toBeNull()
    update('s1')
    expect(recordReads()).toBe(readsBefore + 1)
    expect(await within(record).findByText('Wispr, when does it ship?')).toBeTruthy()
    expect(within(record).getByText('It ships Friday.')).toBeTruthy()
    expect(within(record).getByText('running')).toBeTruthy()

    for (const status of [
      'ok',
      'error',
      'refused',
      'held',
      'unreachable',
      'cancelled',
      'dropped',
    ]) {
      unit[url] = [{ ...withWords, calls: [{ ...exchange.calls[0], status }] }]
      update('s1')
      expect(await within(record).findByText(status)).toBeTruthy()
      expect(within(record).getByText('It ships Friday.')).toBeTruthy()
    }
    expect(within(record).queryByText('running')).toBeNull()
  })

  // A session's page lists the agents that listened to it: the page reads
  // them when the session opens, beside its voice record.
  it('lists the agents that listened to a session when its page opens', async () => {
    const session = {
      id: 's1',
      title: 'Standup',
      started_at: '2026-12-26T10:00:00Z',
      ended_at: '2026-12-26T10:45:00Z',
      status: 'ended',
      summary: '',
      summary_status: 'pending',
      summary_preset: 'default',
      audio_path: '',
    }
    const agent: JoinedAgent = {
      agent: 'agent-1',
      title: 'Agents join a meeting',
      joined_at: '2026-12-26T10:05:00Z',
      left_at: '2026-12-26T10:45:00Z',
      leave_reason: LeaveReason.MeetingEnded,
    }
    stubUnit(
      rules,
      {},
      {
        '/api/dates': ['2026-12-26'],
        '/api/sessions?date=2026-12-26': [session],
        '/api/sessions/s1': { session, segments: [] },
        '/api/sessions/s1/joined-agents': [agent],
      },
    )
    render(App)

    await fireEvent.click(await screen.findByText('Standup'))
    const agents = await screen.findByRole('region', { name: 'Agents in the meeting' })
    expect(within(agents).getByText('Agents join a meeting')).toBeTruthy()
  })

  // A list the unit could not read must say so on the page: an empty section
  // would read as a meeting nobody listened to.
  it('says on the page when the agents could not be read', async () => {
    const session = {
      id: 's1',
      title: 'Standup',
      started_at: '2026-12-26T10:00:00Z',
      ended_at: '2026-12-26T10:45:00Z',
      status: 'ended',
      summary: '',
      summary_status: 'pending',
      summary_preset: 'default',
      audio_path: '',
    }
    stubUnit(
      rules,
      { '/api/sessions/s1/joined-agents': 1 },
      {
        '/api/dates': ['2026-12-26'],
        '/api/sessions?date=2026-12-26': [session],
        '/api/sessions/s1': { session, segments: [] },
        '/api/sessions/s1/joined-agents': [],
      },
    )
    render(App)

    await fireEvent.click(await screen.findByText('Standup'))
    const agents = await screen.findByRole('region', { name: 'Agents in the meeting' })
    expect(within(agents).getByRole('alert').textContent).toContain('restarting')
  })

  // The page that opens on a meeting under way reads its agents too, not only
  // a session someone clicks.
  it('reads the agents of the session under way when the page loads', async () => {
    const fetchMock = stubUnit(
      rules,
      {},
      {
        '/api/status': {
          paused: false,
          capturing: true,
          capture_state: '',
          warnings: [],
          active_session_id: 's1',
          active_session_started_at: '2026-12-26T10:00:00Z',
        },
        '/api/sessions/s1': {
          session: {
            id: 's1',
            title: '',
            started_at: '2026-12-26T10:00:00Z',
            status: 'active',
            summary: '',
            summary_status: 'pending',
            summary_preset: 'default',
            audio_path: '',
          },
          segments: [],
        },
        '/api/sessions/s1/joined-agents': [],
      },
    )
    render(App)

    await waitFor(() =>
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toContain(
        '/api/sessions/s1/joined-agents',
      ),
    )
  })

  // An open page hears of each join, leave and meeting end by the unit's
  // event joined_agents_updated, and reads its list again then: no reload,
  // reconnect, poll or refresh button comes between. openMeetingPage opens the
  // page of the meeting under way, s1, whose list the unit answers with
  // agents, and hands back the list's section, the unit's answers, which the
  // test changes, and a count of the list's reads.
  async function openMeetingPage(agents: JoinedAgent[]) {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    const session = {
      id: 's1',
      title: 'Standup',
      started_at: '2026-12-26T10:00:00Z',
      status: 'active',
      summary: '',
      summary_status: 'pending',
      summary_preset: 'default',
      audio_path: '',
    }
    const url = '/api/sessions/s1/joined-agents'
    const unit: Record<string, unknown> = {
      '/api/dates': ['2026-12-26'],
      '/api/sessions?date=2026-12-26': [session],
      '/api/sessions/s1': { session, segments: [] },
      [url]: agents,
    }
    const fetchMock = stubUnit(rules, {}, unit)
    const reads = () =>
      fetchMock.mock.calls.filter(([input]) => String(input).endsWith('/joined-agents')).length
    render(App)
    await fireEvent.click(await screen.findByText('Standup'))
    await waitFor(() => expect(reads()).toBeGreaterThan(0))
    return { unit, url, reads }
  }

  function agentsChanged(sessionID: string) {
    applyEvent({
      type: 'joined_agents_updated',
      version: 1,
      timestamp: '2026-12-26T10:20:00Z',
      session_id: sessionID,
    })
  }

  const listening: JoinedAgent = {
    agent: 'agent-1',
    title: 'Agents join a meeting',
    joined_at: '2026-12-26T10:05:00Z',
    left_at: null,
    leave_reason: '',
  }

  it('shows an agent that joins while the page is open', async () => {
    const { unit, url, reads } = await openMeetingPage([])
    await tick()
    expect(screen.queryByRole('region', { name: 'Agents in the meeting' })).toBeNull()

    unit[url] = [listening]
    const before = reads()
    agentsChanged('other')
    expect(reads()).toBe(before)
    agentsChanged('s1')
    expect(reads()).toBe(before + 1)
    const agents = await screen.findByRole('region', { name: 'Agents in the meeting' })
    expect(within(agents).getByText('Agents join a meeting')).toBeTruthy()
  })

  it("shows an agent's leave while the page is open", async () => {
    const { unit, url, reads } = await openMeetingPage([listening])
    const agents = await screen.findByRole('region', { name: 'Agents in the meeting' })
    expect(within(agents).queryByText(/left/)).toBeNull()

    unit[url] = [
      { ...listening, left_at: '2026-12-26T10:15:00Z', leave_reason: LeaveReason.Message },
    ]
    const before = reads()
    agentsChanged('s1')
    expect(reads()).toBe(before + 1)
    expect(await within(agents).findByText(/left.*leave message/)).toBeTruthy()
  })

  it('shows the end of the meeting on its open page', async () => {
    const { unit, url, reads } = await openMeetingPage([listening])
    const agents = await screen.findByRole('region', { name: 'Agents in the meeting' })
    expect(within(agents).queryByText(/left/)).toBeNull()

    // The unit ends the meeting, and with it each join that was open.
    unit[url] = [
      { ...listening, left_at: '2026-12-26T10:30:00Z', leave_reason: LeaveReason.MeetingEnded },
    ]
    const before = reads()
    applyEvent({
      type: 'session_ended',
      version: 1,
      timestamp: '2026-12-26T10:30:00Z',
      session_id: 's1',
      duration: 1800,
    })
    agentsChanged('s1')
    expect(reads()).toBe(before + 1)
    expect(await within(agents).findByText(/left.*meeting ended/)).toBeTruthy()
  })
})
