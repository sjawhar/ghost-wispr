import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  appState,
  applyEvent,
  applySegmentDeletion,
  applySummaryUpdate,
  beginSessionDetailRequest,
  loadJoinedAgents,
  loadVoiceRecord,
  removeSession,
  resetState,
  setConnected,
  setDates,
  setSessionDetail,
  setSessionDetailIfCurrent,
  setSessionsForDate,
} from '../state.svelte'
import {
  ComponentStatus,
  LeaveReason,
  RefinementStatus,
  SummaryStatus,
  type JoinedAgent,
  type SessionDetailResponse,
  type SessionSummary,
  type VoiceExchange,
} from '../types'

function makeSession(id: string): SessionSummary {
  return {
    id,
    title: 'Deleted words title',
    started_at: '2026-11-11T10:00:00Z',
    ended_at: '2026-11-11T10:10:00Z',
    status: 'ended',
    summary: 'Deleted words summary',
    summary_status: SummaryStatus.Completed,
    summary_preset: 'default',
    audio_path: 'recording.mp3',
    summary_error: 'previous failure',
    refinement_status: RefinementStatus.Completed,
    refined_transcript: 'Deleted words refined transcript',
    canonical_transcript: 'Deleted words canonical transcript',
    transcript_source: 'refined',
  }
}

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  resetState()
})

// The two calls that mark a connection to the unit: the socket's open and the
// server's connection frame.
const connections: [string, () => void][] = [
  ['the socket opens', () => setConnected(true)],
  [
    "the server's connection frame arrives",
    () =>
      applyEvent({
        type: 'connection',
        version: 1,
        timestamp: '2026-11-20T05:08:00Z',
        connected: true,
      }),
  ],
]

describe('applySegmentDeletion', () => {
  it('scrubs deleted text from the list and detail while retaining other segments and sessions', () => {
    const deleted = makeSession('s1')
    const untouched = makeSession('s2')
    setSessionsForDate('2026-11-11', [deleted, untouched])
    const detail: SessionDetailResponse = {
      session: deleted,
      segments: [
        {
          id: 42,
          speaker: 0,
          text: 'Delete these words',
          start_time: 0,
          end_time: 2,
          timestamp: '2026-11-11T10:00:00Z',
        },
        {
          id: 43,
          speaker: 1,
          text: 'Keep these words',
          start_time: 2,
          end_time: 4,
          timestamp: '2026-11-11T10:00:02Z',
        },
      ],
    }
    setSessionDetail(detail)

    applySegmentDeletion('s1', 42)

    const listSession = appState.sessionsByDate.get('2026-11-11')?.[0]
    expect(listSession).toMatchObject({
      title: '',
      summary: '',
      summary_status: SummaryStatus.Pending,
      summary_error: '',
      refinement_status: RefinementStatus.Completed,
      refined_transcript: '',
      canonical_transcript: '',
      transcript_source: 'refined',
    })
    expect(appState.sessionsByDate.get('2026-11-11')?.[1]).toEqual(untouched)
    expect(appState.sessionDetails.get('s1')).toEqual({
      session: listSession,
      segments: [detail.segments[1]],
    })
  })
})

describe('deletion state fences', () => {
  it('does not accept a detail response requested before the segment was deleted', () => {
    const session = makeSession('s1')
    const staleDetail: SessionDetailResponse = {
      session,
      segments: [
        {
          id: 42,
          speaker: 0,
          text: 'Deleted words',
          start_time: 0,
          end_time: 2,
          timestamp: '2026-11-11T10:00:00Z',
        },
      ],
    }
    setSessionsForDate('2026-11-11', [session])
    setSessionDetail(staleDetail)
    const request = beginSessionDetailRequest('s1')

    applySegmentDeletion('s1', 42)

    expect(setSessionDetailIfCurrent(staleDetail, request)).toBe(false)
    expect(appState.sessionDetails.get('s1')?.segments).toEqual([])
    expect(appState.sessionDetails.get('s1')?.session.summary).toBe('')
  })

  it('ignores a summary event from before deletion and accepts a regenerated summary', () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-11-11T10:00:00Z'))
    const session = makeSession('s1')
    setDates(['2026-11-11'])
    setSessionsForDate('2026-11-11', [session])

    applySegmentDeletion('s1', 42)
    applySummaryUpdate({
      type: 'summary_ready',
      version: 1,
      timestamp: '2026-11-11T09:59:59Z',
      session_id: 's1',
      title: 'Stale title',
      summary: 'Deleted words summary',
      status: SummaryStatus.Completed,
    })

    expect(appState.sessionsByDate.get('2026-11-11')?.[0]).toMatchObject({
      title: '',
      summary: '',
      summary_status: SummaryStatus.Pending,
    })

    applySummaryUpdate({
      type: 'summary_ready',
      version: 1,
      timestamp: '2026-11-11T10:00:01Z',
      session_id: 's1',
      title: 'Regenerated title',
      summary: 'Regenerated summary',
      status: SummaryStatus.Completed,
    })

    expect(appState.sessionsByDate.get('2026-11-11')?.[0]).toMatchObject({
      title: 'Regenerated title',
      summary: 'Regenerated summary',
      summary_status: SummaryStatus.Completed,
    })
  })

  it('keeps the reason a summary failed, and drops it once a new summary runs', () => {
    const session = makeSession('s1')
    setDates(['2026-11-11'])
    setSessionsForDate('2026-11-11', [session])
    setSessionDetail({ session, segments: [] })

    applySummaryUpdate({
      type: 'summary_ready',
      version: 1,
      timestamp: '2026-11-11T10:00:01Z',
      session_id: 's1',
      title: 'Kept title',
      summary: 'Kept summary',
      status: SummaryStatus.Failed,
      summary_error: 'summarization failed: the model answered with no summary text',
    })
    for (const shown of [
      appState.sessionsByDate.get('2026-11-11')?.[0],
      appState.sessionDetails.get('s1')?.session,
    ]) {
      expect(shown).toMatchObject({
        summary_status: SummaryStatus.Failed,
        summary_error: 'summarization failed: the model answered with no summary text',
      })
    }

    applySummaryUpdate({
      type: 'summary_ready',
      version: 1,
      timestamp: '2026-11-11T10:00:02Z',
      session_id: 's1',
      title: '',
      summary: '',
      status: SummaryStatus.Running,
    })
    for (const shown of [
      appState.sessionsByDate.get('2026-11-11')?.[0],
      appState.sessionDetails.get('s1')?.session,
    ]) {
      expect(shown).toMatchObject({ summary_status: SummaryStatus.Running, summary_error: '' })
    }
  })

  it('clears live segments only for the session whose segment was deleted', () => {
    applyEvent({
      type: 'session_started',
      version: 1,
      timestamp: '2026-11-11T10:00:00Z',
      session_id: 's1',
    })
    applyEvent({
      type: 'live_transcript',
      version: 1,
      timestamp: '2026-11-11T10:00:01Z',
      session_id: 's1',
      speaker: 0,
      text: 'Live words',
      start_time: 0,
      end_time: 2,
    })
    applyEvent({
      type: 'session_ended',
      version: 1,
      timestamp: '2026-11-11T10:00:02Z',
      session_id: 's1',
      duration: 2,
    })

    applySegmentDeletion('s2', 42)

    expect(appState.liveSegments).toHaveLength(1)
    expect(appState.liveSegmentsSessionId).toBe('s1')

    applySegmentDeletion('s1', 42)

    expect(appState.liveSegments).toEqual([])
    expect(appState.liveSegmentsSessionId).toBe('')
  })

  it('restores the live pane from a session-identified event after bootstrap misses its start', () => {
    applyEvent({
      type: 'live_transcript',
      version: 1,
      timestamp: '2026-11-11T10:00:01Z',
      session_id: 's1',
      speaker: 0,
      text: 'Recovered live words',
      start_time: 0,
      end_time: 2,
    })

    expect(appState.liveSegmentsSessionId).toBe('s1')
    expect(appState.liveSegments).toHaveLength(1)
  })

  it('drops a live event from another session while recording', () => {
    applyEvent({
      type: 'session_started',
      version: 1,
      timestamp: '2026-11-11T10:00:00Z',
      session_id: 's1',
    })

    applyEvent({
      type: 'live_transcript',
      version: 1,
      timestamp: '2026-11-11T10:00:01Z',
      session_id: 's2',
      speaker: 0,
      text: 'Other session words',
      start_time: 0,
      end_time: 2,
    })

    expect(appState.liveSegmentsSessionId).toBe('s1')
    expect(appState.liveSegments).toEqual([])
  })
})

describe('removeSession', () => {
  it('drops the component statuses about the removed session, and keeps the others', () => {
    for (const [component, sessionId, message] of [
      ['refinement', 's1', 'Batch refinement failed for session s1'],
      ['sync', 's2', 'Google Drive sync failed for session s2'],
      ['mic', undefined, 'Microphone reconnected'],
    ] as const) {
      applyEvent({
        type: 'component_status',
        version: 1,
        timestamp: '2026-11-11T10:00:00Z',
        component,
        status: ComponentStatus.Error,
        message,
        ...(sessionId ? { session_id: sessionId } : {}),
      })
    }
    expect(Object.keys(appState.componentStatuses).sort()).toEqual(['mic', 'refinement', 'sync'])

    removeSession('s1')

    expect(Object.keys(appState.componentStatuses).sort()).toEqual(['mic', 'sync'])
  })
})

describe('a deleted session', () => {
  const status = (component: 'refinement' | 'sync' | 'summary', sessionId: string) =>
    applyEvent({
      type: 'component_status',
      version: 1,
      timestamp: '2026-11-11T10:00:00Z',
      component,
      status: ComponentStatus.Error,
      message: `${component} failed for session ${sessionId}`,
      session_id: sessionId,
    })

  it('never shows a status of a removed session again', () => {
    removeSession('s1')
    status('refinement', 's1')
    status('sync', 's2')

    expect(Object.keys(appState.componentStatuses).sort()).toEqual(['sync'])
  })

  it('is dropped from every tab, with the sessions merged into it, when the server says so', () => {
    const merged = makeSession('m')
    const kept = makeSession('k')
    setSessionsForDate('2026-11-11', [merged, kept])
    setSessionDetail({ session: merged, segments: [] })
    status('refinement', 'm')
    status('sync', 'a')
    status('summary', 'k')

    applyEvent({
      type: 'session_deleted',
      version: 1,
      timestamp: '2026-11-11T10:01:00Z',
      session_id: 'm',
      source_session_ids: ['a', 'b'],
    } as never)

    expect(appState.sessionsByDate.get('2026-11-11')?.map((s) => s.id)).toEqual(['k'])
    expect(appState.sessionDetails.has('m')).toBe(false)
    expect(Object.keys(appState.componentStatuses).sort()).toEqual(['summary'])

    status('sync', 'b')
    status('refinement', 'm')
    expect(Object.keys(appState.componentStatuses).sort()).toEqual(['summary'])
  })
})

describe("Deepgram's numbered status", () => {
  const deepgram = (status: ComponentStatus, seq: number) =>
    applyEvent({
      type: 'component_status',
      version: 1,
      timestamp: '2026-11-20T05:07:08Z',
      component: 'deepgram',
      status,
      message: `Deepgram ${status}`,
      seq,
    })

  it('keeps the newest status when an older one comes after it', () => {
    deepgram(ComponentStatus.Connected, 7)
    deepgram(ComponentStatus.Draining, 6)

    expect(appState.componentStatuses['deepgram']?.status).toBe(ComponentStatus.Connected)
  })

  it('takes the statuses of a new connection, whose unit may have restarted', () => {
    deepgram(ComponentStatus.Connected, 40)
    applyEvent({
      type: 'connection',
      version: 1,
      timestamp: '2026-11-20T05:08:00Z',
      connected: true,
    })
    deepgram(ComponentStatus.Paused, 3)

    expect(appState.componentStatuses['deepgram']?.status).toBe(ComponentStatus.Paused)
  })
})

describe('voice record', () => {
  const exchange = (text: string): VoiceExchange => ({
    session_id: 's1',
    exchange: 1,
    at: '2026-12-02T09:00:05Z',
    heard: [{ id: 1, at: '2026-12-02T09:00:05Z', text, held: false }],
    said: [],
    held: [],
    calls: [],
    writes: [],
    messages: [],
    replies: [],
  })
  const before = exchange('Wispr, what is happening?')
  const after = exchange('Wispr, what is happening with INFRA-1027?')
  const url = '/api/sessions/s1/voice-record'

  // The unit's answer to each request in turn: a list of exchanges, or a
  // Response; a request whose answer is a promise waits for it.
  function stubFetch(...answers: (VoiceExchange[] | Response | Promise<Response>)[]) {
    const fetchMock = vi.fn<(input: RequestInfo | URL) => Promise<Response>>(() => {
      const answer = answers.shift()
      if (answer === undefined) {
        return Promise.reject(new Error('unexpected request'))
      }
      return Array.isArray(answer)
        ? Promise.resolve(Response.json(answer))
        : Promise.resolve(answer)
    })
    vi.stubGlobal('fetch', fetchMock)
    return fetchMock
  }

  const voiceEvent = (type: string, sessionId: string) =>
    applyEvent({
      type,
      version: 1,
      timestamp: '2026-12-02T09:01:00Z',
      session_id: sessionId,
    } as never)

  it("reads a session's voice record", async () => {
    const fetchMock = stubFetch([before])

    await loadVoiceRecord('s1')

    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url])
    expect(appState.voiceRecord.get('s1')).toEqual({ exchanges: [before], error: '' })
  })

  // An exchange that started, a speech that ended, an answer that landed or
  // a changed record adds to the record: a read session's page reads it
  // again for its own session, and a wake alone, which writes nothing, does
  // not.
  it.each(['voice_exchange_started', 'voice_spoken', 'voice_answer_ready', 'voice_record_updated'])(
    "reads a read session's record again on %s for it, and on nothing else",
    async (type) => {
      const fetchMock = stubFetch([before], [after])
      await loadVoiceRecord('s1')

      voiceEvent(type, 'other')
      voiceEvent('voice_wake', 's1')
      voiceEvent(type, 's1')

      await vi.waitFor(() => expect(appState.voiceRecord.get('s1')?.exchanges).toEqual([after]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
    },
  )

  // A read that answers after a later one must not show its older state.
  it('keeps the newest read when an older one answers last', async () => {
    // The app's TypeScript library, ES2022, has no Promise.withResolvers.
    let release: (exchanges: VoiceExchange[]) => void = () => {}
    const first = new Promise<Response>((resolve) => {
      release = (exchanges) => resolve(Response.json(exchanges))
    })
    stubFetch(first, [after])

    const older = loadVoiceRecord('s1')
    await loadVoiceRecord('s1')
    release([before])
    await older

    expect(appState.voiceRecord.get('s1')?.exchanges).toEqual([after])
  })

  it('does not read on a connection the record of a session the tab never read', () => {
    const fetchMock = stubFetch()
    setSessionDetail({ session: makeSession('s1'), segments: [] })

    setConnected(true)

    expect(fetchMock).not.toHaveBeenCalled()
    expect(appState.voiceRecord.has('s1')).toBe(false)
  })

  // A deleted session's record leaves the tab, also one a read in flight at
  // the delete brings back afterwards.
  it("drops a deleted session's record, and a read in flight at the delete", async () => {
    // The app's TypeScript library, ES2022, has no Promise.withResolvers.
    let release: (exchanges: VoiceExchange[]) => void = () => {}
    const inFlight = new Promise<Response>((resolve) => {
      release = (exchanges) => resolve(Response.json(exchanges))
    })
    const fetchMock = stubFetch([before], inFlight)
    await loadVoiceRecord('s1')
    const read = loadVoiceRecord('s1')

    applyEvent({
      type: 'session_deleted',
      version: 1,
      timestamp: '2026-12-02T09:02:00Z',
      session_id: 's1',
      source_session_ids: [],
    } as never)
    expect(appState.voiceRecord.has('s1')).toBe(false)

    release([after])
    await read
    voiceEvent('voice_spoken', 's1')
    await loadVoiceRecord('s1')
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(appState.voiceRecord.has('s1')).toBe(false)
  })

  // A failed read says why and keeps what an earlier read showed, so a
  // failure never reads as a session with no exchange.
  it('records why a read failed, and keeps the exchanges read before', async () => {
    stubFetch(
      [before],
      Response.json({ error: 'list the voice record: database is locked' }, { status: 500 }),
    )
    await loadVoiceRecord('s1')

    await loadVoiceRecord('s1')

    expect(appState.voiceRecord.get('s1')).toEqual({
      exchanges: [before],
      error: 'list the voice record: database is locked',
    })
  })

  // An exchange while the page was not connected never reached it.
  it.each(connections)(
    "reads a read session's record again when %s after a disconnect",
    async (_, connect) => {
      const fetchMock = stubFetch([before], [after])
      await loadVoiceRecord('s1')
      setConnected(false)

      connect()

      await vi.waitFor(() => expect(appState.voiceRecord.get('s1')?.exchanges).toEqual([after]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
    },
  )

  it.each(connections)(
    'forgets disconnected text before %s reloads a missing record',
    async (_, connect) => {
      // The app targets ES2022, which has no Promise.withResolvers.
      let release: (response: Response) => void = () => {}
      const reconnectRead = new Promise<Response>((resolve) => {
        release = resolve
      })
      stubFetch([before], reconnectRead)
      await loadVoiceRecord('s1')
      setConnected(false)
      connect()
      expect(appState.voiceRecord.has('s1')).toBe(false)
      release(Response.json({ error: 'session not found' }, { status: 404 }))
      await vi.waitFor(() =>
        expect(appState.voiceRecord.get('s1')).toEqual({
          exchanges: [],
          error: 'session not found',
        }),
      )
    },
  )

  // A segment deletion erases the words heard in it from the unit's record:
  // the tab drops the record it shows at once, a read started before the
  // deletion that answers after it shows nothing of it, and a re-read that
  // fails afterwards says why without bringing back the words read before.
  // The control is the same failing re-read with no deletion, which keeps
  // them.
  it.each([
    ['a segment of the session is deleted', true, [] as VoiceExchange[]],
    ['control: no segment is deleted', false, [before]],
  ])(
    'a failed re-read after %s shows only what the unit still holds',
    async (_, deleted, shown) => {
      // The app's TypeScript library, ES2022, has no Promise.withResolvers.
      let release: (exchanges: VoiceExchange[]) => void = () => {}
      const inFlight = new Promise<Response>((resolve) => {
        release = (exchanges) => resolve(Response.json(exchanges))
      })
      const failed = Response.json(
        { error: 'list the voice record: database is locked' },
        { status: 500 },
      )
      stubFetch([before], inFlight, failed)
      await loadVoiceRecord('s1')
      const older = loadVoiceRecord('s1')

      if (deleted) {
        applySegmentDeletion('s1', 42)
        expect(appState.voiceRecord.has('s1')).toBe(false)
      }
      release([before])
      await older
      if (deleted) {
        expect(appState.voiceRecord.has('s1')).toBe(false)
      }
      await loadVoiceRecord('s1')

      expect(appState.voiceRecord.get('s1')).toEqual({
        exchanges: shown,
        error: 'list the voice record: database is locked',
      })
    },
  )

  it('forgets erased words from another page, including an older read and a failed refresh', async () => {
    // ES2022 has no Promise.withResolvers; retain the resolver for this older read.
    let release: (exchanges: VoiceExchange[]) => void = () => {}
    const inFlight = new Promise<Response>((resolve) => {
      release = (exchanges) => resolve(Response.json(exchanges))
    })
    stubFetch([before], inFlight, Response.json({ error: 'offline' }, { status: 500 }))
    await loadVoiceRecord('s1')
    const older = loadVoiceRecord('s1')
    voiceEvent('voice_record_erased', 'other')
    expect(appState.voiceRecord.get('s1')?.exchanges).toEqual([before])
    voiceEvent('voice_record_erased', 's1')
    expect(appState.voiceRecord.has('s1')).toBe(false)
    release([before])
    await older
    await vi.waitFor(() =>
      expect(appState.voiceRecord.get('s1')).toEqual({
        exchanges: [],
        error: 'offline',
      }),
    )
  })

  // A deletion in a session whose record the tab never read starts no read.
  it('reads nothing for a deletion in a session whose record was never read', () => {
    const fetchMock = stubFetch()

    applySegmentDeletion('s1', 42)
    voiceEvent('voice_spoken', 's1')

    expect(fetchMock).not.toHaveBeenCalled()
    expect(appState.voiceRecord.has('s1')).toBe(false)
  })
})

describe('joined agents', () => {
  const listening: JoinedAgent = {
    agent: 'agent-1',
    title: 'Agents join a meeting',
    joined_at: '2026-12-26T10:05:00Z',
    left_at: null,
    leave_reason: '',
  }
  const left: JoinedAgent = {
    ...listening,
    left_at: '2026-12-26T10:42:00Z',
    leave_reason: LeaveReason.MeetingEnded,
  }
  const url = '/api/sessions/s1/joined-agents'

  // The unit's answer to each request in turn: a list of agents, or a
  // Response; a request whose answer is a promise waits for it.
  function stubFetch(...answers: (JoinedAgent[] | Response | Promise<Response>)[]) {
    const fetchMock = vi.fn<(input: RequestInfo | URL) => Promise<Response>>(() => {
      const answer = answers.shift()
      if (answer === undefined) {
        return Promise.reject(new Error('unexpected request'))
      }
      return Array.isArray(answer)
        ? Promise.resolve(Response.json(answer))
        : Promise.resolve(answer)
    })
    vi.stubGlobal('fetch', fetchMock)
    return fetchMock
  }

  it("reads a session's joined agents", async () => {
    const fetchMock = stubFetch([listening])

    await loadJoinedAgents('s1')

    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url])
    expect(appState.joinedAgents.get('s1')).toEqual({ agents: [listening], error: '' })
  })

  // A failed read says why and keeps what an earlier read showed, so a
  // failure never reads as a meeting nobody listened to.
  it('records why a read failed, and keeps the agents read before', async () => {
    stubFetch(
      [listening],
      Response.json({ error: 'list the joined agents: locked' }, { status: 500 }),
    )
    await loadJoinedAgents('s1')

    await loadJoinedAgents('s1')

    expect(appState.joinedAgents.get('s1')).toEqual({
      agents: [listening],
      error: 'list the joined agents: locked',
    })
  })

  // The end of a short meeting sends a read, and the unit can discard the
  // session before the read comes: a session with no page lists nobody and
  // shows no error.
  it('lists no agents and no error for a session the unit has no page for', async () => {
    stubFetch(
      [listening],
      Response.json({ error: 'session s1 was discarded, so it has no page' }, { status: 404 }),
    )
    await loadJoinedAgents('s1')

    await loadJoinedAgents('s1')

    expect(appState.joinedAgents.get('s1')).toEqual({ agents: [], error: '' })
  })

  // A read that answers after a later one must not bring back the agent that
  // has since left.
  it('keeps the newest read when an older one answers last', async () => {
    // The app's TypeScript library, ES2022, has no Promise.withResolvers.
    let release: (agents: JoinedAgent[]) => void = () => {}
    const first = new Promise<Response>((resolve) => {
      release = (agents) => resolve(Response.json(agents))
    })
    stubFetch(first, [left])

    const older = loadJoinedAgents('s1')
    await loadJoinedAgents('s1')
    release([listening])
    await older

    expect(appState.joinedAgents.get('s1')?.agents).toEqual([left])
  })

  it("drops a deleted session's agents, and a read in flight at the delete", async () => {
    // The app's TypeScript library, ES2022, has no Promise.withResolvers.
    let release: (agents: JoinedAgent[]) => void = () => {}
    const inFlight = new Promise<Response>((resolve) => {
      release = (agents) => resolve(Response.json(agents))
    })
    const fetchMock = stubFetch([listening], inFlight)
    await loadJoinedAgents('s1')
    const read = loadJoinedAgents('s1')

    removeSession('s1')
    expect(appState.joinedAgents.has('s1')).toBe(false)

    release([left])
    await read
    await loadJoinedAgents('s1')
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(appState.joinedAgents.has('s1')).toBe(false)
  })

  // A page that was away heard none of the unit's events for a join or a
  // leave, so it learns of them when it connects again.
  it.each(connections)(
    "reads a read session's agents again when %s after a disconnect",
    async (_, connect) => {
      const fetchMock = stubFetch([listening], [left])
      await loadJoinedAgents('s1')
      setConnected(false)

      connect()

      await vi.waitFor(() => expect(appState.joinedAgents.get('s1')?.agents).toEqual([left]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
    },
  )

  it('does not read on a connection the agents of a session the tab never read', () => {
    const fetchMock = stubFetch()
    setSessionDetail({ session: makeSession('s1'), segments: [] })

    setConnected(true)

    expect(fetchMock).not.toHaveBeenCalled()
    expect(appState.joinedAgents.has('s1')).toBe(false)
  })
})

describe('a capture pause', () => {
  const interim = (text: string) =>
    applyEvent({
      type: 'live_transcript_interim',
      version: 1,
      timestamp: '2026-11-19T09:00:00Z',
      session_id: '',
      speaker: 0,
      text,
      start_time: 0,
    })
  const paused = (value: boolean) =>
    applyEvent({
      type: 'status_changed',
      version: 1,
      timestamp: '2026-11-19T09:00:01Z',
      paused: value,
    })

  // Words from before a pause must not show after it: an interim that no
  // session took (the pause came before Deepgram finalized it) would stay on
  // the page through the pause and the resume, as words of the meeting after.
  it('clears the interim text from before the pause, and shows none after the resume', () => {
    interim('Orange tractors climb')
    paused(true)
    expect(appState.interimText).toBe('')
    expect(appState.interimSpeaker).toBe(-1)

    paused(false)
    expect(appState.interimText).toBe('')
  })

  it('still shows the interim text that comes after the resume', () => {
    paused(true)
    paused(false)
    interim('Seven quiet violins')
    expect(appState.interimText).toBe('Seven quiet violins')
  })
})
