import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  appState,
  applyEvent,
  applySegmentDeletion,
  applySummaryUpdate,
  beginSessionDetailRequest,
  loadJoinedAgents,
  loadMeetingNotes,
  loadMeetings,
  loadVoiceRecord,
  loadVoiceTasks,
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
  RefinementStatus,
  SummaryStatus,
  VoiceTaskState,
  type SessionDetailResponse,
  type SessionSummary,
  type JoinedAgent,
  type VoiceExchange,
  type VoiceTask,
} from '../types'
import { detailOf, meeting, noNotesMarkdown } from '../../components/__tests__/meetingFixture'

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

describe('voice tasks', () => {
  const waiting: VoiceTask = {
    id: 'evt-1',
    issue_key: 'ABC-12',
    holder: 'session:agent-7',
    state: VoiceTaskState.Working,
    asked_at: '2026-11-19T09:30:00Z',
    answer_written: '',
  }
  const answered: VoiceTask = {
    ...waiting,
    state: VoiceTaskState.Done,
    answer_written: 'It merged.',
  }
  const url = '/api/sessions/s1/voice-tasks'

  // The unit's answer to each request in turn: a list of tasks, or a
  // Response; a request whose answer is a promise waits for it.
  function stubFetch(...answers: (VoiceTask[] | Response | Promise<Response>)[]) {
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

  function held(): { answer: Promise<Response>; release: (tasks: VoiceTask[]) => void } {
    let release: (tasks: VoiceTask[]) => void = () => {}
    const answer = new Promise<Response>((resolve) => {
      release = (tasks) => resolve(Response.json(tasks))
    })
    return { answer, release }
  }

  const voiceEvent = (type: string, sessionId: string) =>
    applyEvent({
      type,
      version: 1,
      timestamp: '2026-11-19T09:31:00Z',
      session_id: sessionId,
    } as never)

  it("reads a session's questions to agents", async () => {
    const fetchMock = stubFetch([answered])

    await loadVoiceTasks('s1')

    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url])
    expect(appState.voiceTasks.get('s1')).toEqual({ tasks: [answered], error: '' })
  })

  // The events that change a question's answer or spoken time read the
  // session's questions again; it failed while nothing listened for them.
  // voice_tasks_changed also covers an ended meeting's late answer.
  it.each(['voice_answer_ready', 'voice_spoken', 'voice_tasks_changed'])(
    "reads a read session's questions again on %s for it, and on nothing else",
    async (type) => {
      const fetchMock = stubFetch([waiting], [answered])
      await loadVoiceTasks('s1')

      voiceEvent(type, 'other')
      voiceEvent('voice_wake', 's1')
      voiceEvent(type, 's1')

      await vi.waitFor(() => expect(appState.voiceTasks.get('s1')?.tasks).toEqual([answered]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
    },
  )

  it('does not read the questions of a session the tab never read', () => {
    const fetchMock = stubFetch()

    voiceEvent('voice_answer_ready', 's1')

    expect(fetchMock).not.toHaveBeenCalled()
    expect(appState.voiceTasks.has('s1')).toBe(false)
  })

  // A read that answers after a later one must not show its older state.
  it('keeps the newest read when an older one answers last', async () => {
    const first = held()
    stubFetch(first.answer, [answered])

    const older = loadVoiceTasks('s1')
    await loadVoiceTasks('s1')
    first.release([waiting])
    await older

    expect(appState.voiceTasks.get('s1')?.tasks).toEqual([answered])
  })

  // A deleted session's questions and answers leave the tab, also those a
  // read in flight at the delete brings back afterwards.
  it("drops a deleted session's questions, and a read in flight at the delete", async () => {
    const inFlight = held()
    const fetchMock = stubFetch([answered], inFlight.answer)
    await loadVoiceTasks('s1')
    const read = loadVoiceTasks('s1')

    applyEvent({
      type: 'session_deleted',
      version: 1,
      timestamp: '2026-11-19T09:32:00Z',
      session_id: 's1',
      source_session_ids: [],
    } as never)
    expect(appState.voiceTasks.has('s1')).toBe(false)

    inFlight.release([answered])
    await read
    expect(appState.voiceTasks.has('s1')).toBe(false)

    voiceEvent('voice_answer_ready', 's1')
    await loadVoiceTasks('s1')
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(appState.voiceTasks.has('s1')).toBe(false)
  })

  // A failed read says why and keeps what an earlier read showed, so a
  // failure never reads as a session with no questions.
  it('records why a read failed, and keeps the questions read before', async () => {
    stubFetch(
      [answered],
      Response.json({ error: 'list voice tasks: database is locked' }, { status: 500 }),
    )
    await loadVoiceTasks('s1')

    await loadVoiceTasks('s1')

    expect(appState.voiceTasks.get('s1')).toEqual({
      tasks: [answered],
      error: 'list voice tasks: database is locked',
    })
  })

  // An answer sent while the page was not connected never reaches it, and
  // the question showed as unanswered until the next answer.
  it.each(connections)(
    "reads a read session's questions again when %s after a disconnect",
    async (_, connect) => {
      const fetchMock = stubFetch([waiting], [answered])
      await loadVoiceTasks('s1')
      setConnected(false)

      connect()

      await vi.waitFor(() => expect(appState.voiceTasks.get('s1')?.tasks).toEqual([answered]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
    },
  )

  it('does not read on a connection the questions of a session the tab never read', () => {
    const fetchMock = stubFetch()
    setSessionDetail({ session: makeSession('s1'), segments: [] })

    setConnected(true)

    expect(fetchMock).not.toHaveBeenCalled()
    expect(appState.voiceTasks.has('s1')).toBe(false)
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
  // a changed question adds to the record: a read session's page reads it
  // again for its own session, and a wake alone, which writes nothing, does
  // not.
  it.each([
    'voice_exchange_started',
    'voice_spoken',
    'voice_answer_ready',
    'voice_tasks_changed',
    'voice_record_updated',
  ])("reads a read session's record again on %s for it, and on nothing else", async (type) => {
    const fetchMock = stubFetch([before], [after])
    await loadVoiceRecord('s1')

    voiceEvent(type, 'other')
    voiceEvent('voice_wake', 's1')
    voiceEvent(type, 's1')

    await vi.waitFor(() => expect(appState.voiceRecord.get('s1')?.exchanges).toEqual([after]))
    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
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
  const agent: JoinedAgent = {
    agent: 'agent-1',
    issue_key: 'ABC-12',
    title: 'Agents join a meeting',
    joined_at: '2026-11-19T10:05:00Z',
  }
  const other: JoinedAgent = {
    agent: 'agent-2',
    issue_key: 'ABC-13',
    title: 'Agents ask for the floor',
    joined_at: '2026-11-19T10:06:00Z',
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

  function held(): { answer: Promise<Response>; release: (agents: JoinedAgent[]) => void } {
    let release: (agents: JoinedAgent[]) => void = () => {}
    const answer = new Promise<Response>((resolve) => {
      release = (agents) => resolve(Response.json(agents))
    })
    return { answer, release }
  }

  const agentEvent = (type: string, sessionId: string) =>
    applyEvent({
      type,
      version: 1,
      timestamp: '2026-11-19T10:05:00Z',
      session_id: sessionId,
    } as never)

  it("reads a session's joined agents", async () => {
    const fetchMock = stubFetch([agent])

    await loadJoinedAgents('s1')

    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url])
    expect(appState.joinedAgents.get('s1')).toEqual({ agents: [agent], error: '' })
  })

  // A join or a leave reads the session's agents again; it failed while
  // nothing listened for agent_joined and agent_left.
  it.each(['agent_joined', 'agent_left'])(
    "reads a read session's agents again on %s for it, and on nothing else",
    async (type) => {
      const fetchMock = stubFetch([], [agent])
      await loadJoinedAgents('s1')

      agentEvent(type, 'other')
      agentEvent('voice_wake', 's1')
      agentEvent(type, 's1')

      await vi.waitFor(() => expect(appState.joinedAgents.get('s1')?.agents).toEqual([agent]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url])
    },
  )

  it("drops a deleted session's agents", async () => {
    stubFetch([agent])
    await loadJoinedAgents('s1')

    removeSession('s1')

    expect(appState.joinedAgents.has('s1')).toBe(false)
  })

  it('records why a read failed, and keeps the agents read before', async () => {
    stubFetch([agent], Response.json({ error: 'no meeting voice' }, { status: 503 }))
    await loadJoinedAgents('s1')

    await loadJoinedAgents('s1')

    expect(appState.joinedAgents.get('s1')).toEqual({ agents: [agent], error: 'no meeting voice' })
  })

  // A leave sent while the page was not connected never reaches it, and the
  // agent that left stayed shown until the next join or leave.
  it.each(connections)(
    "reads a read session's agents again when %s after a disconnect, and on a later leave",
    async (_, connect) => {
      const fetchMock = stubFetch([agent, other], [other], [])
      await loadJoinedAgents('s1')
      setConnected(false)

      connect()

      await vi.waitFor(() => expect(appState.joinedAgents.get('s1')?.agents).toEqual([other]))

      agentEvent('agent_left', 's1')

      await vi.waitFor(() => expect(appState.joinedAgents.get('s1')?.agents).toEqual([]))
      expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url, url, url])
    },
  )

  it('does not read on a connection the agents of a session the tab never read or removed', async () => {
    const fetchMock = stubFetch([agent])
    setSessionDetail({ session: makeSession('s2'), segments: [] })
    await loadJoinedAgents('s1')
    removeSession('s1')

    setConnected(false)
    setConnected(true)

    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([url])
    expect(appState.joinedAgents.size).toBe(0)
  })

  // A read in flight while the page was not connected answers after the
  // connection's newer read: it must not bring back the agent that left.
  it("keeps a connection's read when an older one answers last", async () => {
    const first = held()
    stubFetch(first.answer, [])
    const older = loadJoinedAgents('s1')
    setConnected(false)

    setConnected(true)

    await vi.waitFor(() => expect(appState.joinedAgents.get('s1')?.agents).toEqual([]))
    first.release([agent])
    await older
    expect(appState.joinedAgents.get('s1')?.agents).toEqual([])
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

describe('meetings', () => {
  const day = '2026-12-21'
  const listURL = `/api/meetings?date=${day}`
  const notesURL = `/api/meetings/${meeting.id}`
  const other = {
    ...meeting,
    id: 'meeting-20261221-0900',
    title: 'Morning sync',
    start_at: '2026-12-21T09:00:00Z',
    end_at: '2026-12-21T09:20:00Z',
    session_ids: ['s0'],
  }
  const otherNotesURL = `/api/meetings/${other.id}`
  // As the unit leaves a meeting after a deletion in or a merge of a member
  // session: a new generation, its notes emptied and owed again.
  const emptied = {
    ...meeting,
    generation: 2,
    notes_version: 2,
    notes_status: SummaryStatus.Pending,
    updated_at: '2026-12-21T16:05:00Z',
  }
  const emptiedDetail = detailOf(emptied, { notes: null, notes_markdown: noNotesMarkdown })

  function stubUnit(answers: Record<string, unknown[]>): string[] {
    const requests: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        requests.push(String(input))
        const answer = answers[String(input)]?.shift()
        if (answer === undefined) {
          return Promise.reject(new Error(`unexpected request ${String(input)}`))
        }
        if (answer instanceof Promise || answer instanceof Response) {
          return Promise.resolve(answer)
        }
        return Promise.resolve(Response.json(answer))
      }),
    )
    return requests
  }

  function held(): {
    answer: Promise<Response>
    release: (body: unknown, status?: number) => void
  } {
    let release: (body: unknown, status?: number) => void = () => {}
    const answer = new Promise<Response>((resolve) => {
      release = (body, status = 200) => resolve(Response.json(body, { status }))
    })
    return { answer, release }
  }

  const refusal = (error: string) => Response.json({ error }, { status: 500 })

  it("reads a date's meetings, and keeps them shown when a read fails, saying why", async () => {
    stubUnit({ [listURL]: [[meeting], refusal('list meetings: database is locked')] })

    await loadMeetings(day)
    expect(appState.meetingsByDate.get(day)).toEqual({ meetings: [meeting], error: '' })

    await loadMeetings(day)
    expect(appState.meetingsByDate.get(day)).toEqual({
      meetings: [meeting],
      error: 'list meetings: database is locked',
    })
  })

  it("reads a meeting's notes, and keeps them shown when a read fails, saying why", async () => {
    stubUnit({ [notesURL]: [detailOf(meeting), refusal('get meeting: database is locked')] })

    await loadMeetingNotes(meeting.id)
    expect(appState.meetingNotes.get(meeting.id)).toEqual({ detail: detailOf(meeting), error: '' })

    await loadMeetingNotes(meeting.id)
    expect(appState.meetingNotes.get(meeting.id)).toEqual({
      detail: detailOf(meeting),
      error: 'get meeting: database is locked',
    })
  })

  // The unit empties a meeting's notes at once on a deletion in or of a
  // member session.
  it.each([
    ['a segment of one of its sessions is deleted', () => applySegmentDeletion('s1', 42)],
    ['one of its sessions is deleted', () => removeSession('s1')],
  ])('drops the notes of a meeting at once when %s, and reads them again', async (_, deletion) => {
    const before = held()
    const after = held()
    const requests = stubUnit({
      [listURL]: [
        [meeting, other],
        [emptied, other],
      ],
      [notesURL]: [detailOf(meeting), before.answer, after.answer],
      [otherNotesURL]: [detailOf(other)],
    })
    await loadMeetings(day)
    await loadMeetingNotes(meeting.id)
    await loadMeetingNotes(other.id)
    const readBefore = loadMeetingNotes(meeting.id)
    requests.length = 0

    deletion()

    expect(appState.meetingNotes.has(meeting.id)).toBe(false)
    expect(appState.meetingNotes.get(other.id)).toEqual({ detail: detailOf(other), error: '' })
    expect(requests.sort()).toEqual([notesURL, listURL].sort())

    before.release(detailOf(meeting))
    await readBefore
    expect(appState.meetingNotes.has(meeting.id)).toBe(false)

    after.release(emptiedDetail)
    await vi.waitFor(() =>
      expect(appState.meetingNotes.get(meeting.id)).toEqual({ detail: emptiedDetail, error: '' }),
    )
    expect(appState.meetingsByDate.get(day)).toEqual({ meetings: [emptied, other], error: '' })
  })

  it('does not bring back the notes a deletion dropped when their re-read fails', async () => {
    stubUnit({
      [listURL]: [[meeting], [emptied]],
      [notesURL]: [detailOf(meeting), refusal('get meeting: database is locked')],
    })
    await loadMeetings(day)
    await loadMeetingNotes(meeting.id)

    removeSession('s1')

    await vi.waitFor(() =>
      expect(appState.meetingNotes.get(meeting.id)).toEqual({
        detail: undefined,
        error: 'get meeting: database is locked',
      }),
    )
  })

  // A new generation is a deletion in, a merge of, a delete of or a new
  // refinement of a member session, made elsewhere: the unit emptied the notes.
  it("drops a meeting's notes at once when a read of its date shows a new generation", async () => {
    const before = held()
    const after = held()
    const requests = stubUnit({
      [listURL]: [
        [meeting, other],
        [emptied, other],
      ],
      [notesURL]: [detailOf(meeting), before.answer, after.answer],
      [otherNotesURL]: [detailOf(other)],
    })
    await loadMeetings(day)
    await loadMeetingNotes(meeting.id)
    await loadMeetingNotes(other.id)
    const readBefore = loadMeetingNotes(meeting.id)
    requests.length = 0

    await loadMeetings(day)

    expect(requests).toEqual([listURL, notesURL])
    expect(appState.meetingNotes.has(meeting.id)).toBe(false)
    expect(appState.meetingNotes.get(other.id)).toEqual({ detail: detailOf(other), error: '' })
    before.release(detailOf(meeting))
    await readBefore
    expect(appState.meetingNotes.has(meeting.id)).toBe(false)
    after.release({ error: 'get meeting: database is locked' }, 500)
    await vi.waitFor(() =>
      expect(appState.meetingNotes.get(meeting.id)).toEqual({
        detail: undefined,
        error: 'get meeting: database is locked',
      }),
    )
  })

  it("keeps a meeting's notes shown while it reads a new version at the same generation", async () => {
    const next = held()
    const newer = { ...meeting, notes_version: 2, updated_at: '2026-12-21T16:10:00Z' }
    const requests = stubUnit({
      [listURL]: [[meeting], [newer]],
      [notesURL]: [detailOf(meeting), next.answer],
    })
    await loadMeetings(day)
    await loadMeetingNotes(meeting.id)
    requests.length = 0

    await loadMeetings(day)

    expect(requests).toEqual([listURL, notesURL])
    expect(appState.meetingNotes.get(meeting.id)).toEqual({ detail: detailOf(meeting), error: '' })
    next.release(detailOf(newer))
    await vi.waitFor(() =>
      expect(appState.meetingNotes.get(meeting.id)).toEqual({ detail: detailOf(newer), error: '' }),
    )
  })

  // The read answers generation 1 after the date's read shows generation 2.
  it("drops a read of a meeting's notes in flight when a read of its date shows a new generation", async () => {
    const first = held()
    const after = held()
    const requests = stubUnit({
      [listURL]: [[meeting], [emptied]],
      [notesURL]: [first.answer, after.answer],
    })
    await loadMeetings(day)
    const firstRead = loadMeetingNotes(meeting.id)
    requests.length = 0

    await loadMeetings(day)
    const requestedWithTheDate = [...requests]
    first.release(detailOf(meeting))
    await firstRead

    expect(appState.meetingNotes.get(meeting.id)?.detail).not.toEqual(detailOf(meeting))
    expect(requestedWithTheDate).toEqual([listURL, notesURL])
    after.release(emptiedDetail)
    await vi.waitFor(() =>
      expect(appState.meetingNotes.get(meeting.id)).toEqual({ detail: emptiedDetail, error: '' }),
    )
  })

  it('refuses notes older than the generation listed for the meeting, and reads them again', async () => {
    appState.meetingsByDate = new Map([[day, { meetings: [emptied], error: '' }]])
    const requests = stubUnit({ [notesURL]: [detailOf(meeting), emptiedDetail] })

    await loadMeetingNotes(meeting.id)

    expect(appState.meetingNotes.get(meeting.id)?.detail).not.toEqual(detailOf(meeting))
    expect(requests).toEqual([notesURL, notesURL])
    await vi.waitFor(() =>
      expect(appState.meetingNotes.get(meeting.id)).toEqual({ detail: emptiedDetail, error: '' }),
    )
  })
})
