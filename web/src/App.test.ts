import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { tick } from 'svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import App from './App.svelte'
import { resetConfigState } from './lib/config.svelte'
import { applyEvent, resetState } from './lib/state.svelte'
import type { VoiceExchange } from './lib/types'
import { detailOf, meeting, sessionAt } from './components/__tests__/meetingFixture'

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

  // The session's page shows its questions to agents with its other data,
  // reads them again when an answer lands and when it is spoken, and shows
  // none once the session is deleted: it failed while the page showed none.
  it("shows a session's questions to agents as their answers land and are spoken", async () => {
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
    const task = {
      id: 'evt-1',
      issue_key: 'ABC-12',
      holder: 'session:agent-7',
      state: 'working',
      asked_at: '2026-11-19T09:10:00Z',
      answer_written: '',
    }
    const unit: Record<string, unknown> = {
      '/api/dates': ['2026-11-19'],
      '/api/sessions?date=2026-11-19': [session],
      '/api/sessions/s1': { session, segments: [] },
      '/api/sessions/s1/voice-tasks': [task],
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
    const questions = await screen.findByRole('region', { name: 'Questions to agents' })
    expect(within(questions).getByText('ABC-12')).toBeTruthy()
    expect(within(questions).getByText('waiting')).toBeTruthy()
    expect(fetchMock.mock.calls.map(([url]) => String(url))).toContain('/api/sessions/s1')

    const answered = { ...task, state: 'done', answer_written: 'It merged.' }
    unit['/api/sessions/s1/voice-tasks'] = [answered]
    voiceEvent('voice_answer_ready')
    expect(await screen.findByText('It merged.')).toBeTruthy()
    expect(screen.getByText('answered')).toBeTruthy()
    expect(screen.getByRole('region', { name: 'Questions to agents' }).textContent).toContain(
      'not spoken',
    )

    unit['/api/sessions/s1/voice-tasks'] = [{ ...answered, spoken_at: '2026-11-19T09:13:00Z' }]
    voiceEvent('voice_spoken')
    await waitFor(() =>
      expect(
        screen
          .getByRole('region', { name: 'Questions to agents' })
          .querySelector('time[datetime="2026-11-19T09:13:00Z"]'),
      ).not.toBeNull(),
    )

    applyEvent({
      type: 'session_deleted',
      version: 1,
      timestamp: '2026-11-19T09:14:00Z',
      session_id: 's1',
      source_session_ids: [],
    } as never)
    await waitFor(() =>
      expect(screen.queryByRole('region', { name: 'Questions to agents' })).toBeNull(),
    )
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
      '/api/sessions/s1/voice-tasks': [],
      '/api/sessions/s1/joined-agents': [],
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

  // The history reads each date's meetings with its sessions, and a
  // meeting's notes when its card opens.
  it('shows each meeting beside its sessions, and its notes once its card opens', async () => {
    stubUnit(
      rules,
      {},
      {
        '/api/dates': ['2026-12-21'],
        '/api/sessions?date=2026-12-21': [
          sessionAt('s1', 'First part', '2026-12-21T15:00:00Z'),
          sessionAt('s0', 'Morning notes', '2026-12-21T09:00:00Z'),
        ],
        '/api/meetings?date=2026-12-21': [{ ...meeting, session_ids: ['s1'] }],
        '/api/meetings/meeting-20261221-1500': detailOf(meeting),
      },
    )
    render(App)

    const group = await screen.findByRole('region', { name: 'Meeting: Pilot rollout check-in' })
    expect(within(group).getByText('First part')).toBeTruthy()
    expect(within(group).queryByText('Morning notes')).toBeNull()
    expect(screen.getByText('Morning notes')).toBeTruthy()

    await fireEvent.click(within(group).getByRole('button', { name: 'Pilot rollout check-in' }))
    expect(await within(group).findByRole('heading', { level: 2, name: 'Decisions' })).toBeTruthy()
  })

  // A failed read of a date's meetings must not hold back its sessions: it
  // failed while the date's load waited on its meetings.
  it('shows the sessions of a date whose meetings could not be read', async () => {
    const meetingsURL = '/api/meetings?date=2026-12-21'
    stubUnit(
      rules,
      // Every read of the date's meetings fails.
      { [meetingsURL]: Number.POSITIVE_INFINITY },
      {
        '/api/dates': ['2026-12-21'],
        '/api/sessions?date=2026-12-21': [sessionAt('s1', 'First part', '2026-12-21T15:00:00Z')],
        [meetingsURL]: [meeting],
      },
    )
    render(App)

    expect(await screen.findByText('First part')).toBeTruthy()
    expect(
      (await screen.findByText(/^The meetings of this date could not be read/)).textContent?.trim(),
    ).toBe('The meetings of this date could not be read: restarting')
    expect(screen.queryByRole('region', { name: 'Meeting: Pilot rollout check-in' })).toBeNull()
  })

  // A merge puts the merged session in its sources' meeting: the date's
  // meetings are read again with its sessions. It failed while only the
  // sessions were.
  it('reads the meetings of a date again after a merge in it', async () => {
    const unit: Record<string, unknown> = {
      '/api/dates': ['2026-12-21'],
      '/api/sessions?date=2026-12-21': [
        sessionAt('s2', 'Second part', '2026-12-21T15:20:00Z'),
        sessionAt('s1', 'First part', '2026-12-21T15:00:00Z'),
      ],
      '/api/meetings?date=2026-12-21': [meeting],
      '/api/sessions/merge': sessionAt('s9', 'Merged parts', '2026-12-21T15:00:00Z'),
    }
    stubUnit(rules, {}, unit)
    const { container } = render(App)
    const group = await screen.findByRole('region', { name: 'Meeting: Pilot rollout check-in' })
    expect(within(group).getByText('First part')).toBeTruthy()

    for (const checkbox of container.querySelectorAll<HTMLInputElement>('.session-checkbox')) {
      await fireEvent.click(checkbox)
    }
    unit['/api/sessions?date=2026-12-21'] = [unit['/api/sessions/merge']]
    unit['/api/meetings?date=2026-12-21'] = [{ ...meeting, session_ids: ['s9'] }]
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }))

    await waitFor(() =>
      expect(
        within(screen.getByRole('region', { name: 'Meeting: Pilot rollout check-in' })).getByText(
          'Merged parts',
        ),
      ).toBeTruthy(),
    )
  })
})
