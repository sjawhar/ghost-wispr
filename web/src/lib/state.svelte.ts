import { RequestError, fetchJoinedAgents, fetchVoiceRecord, requestErrorMessage } from './api'
import { ComponentStatus as ComponentStatusValue, SummaryStatus } from './types'
import type {
  CallStatus,
  ComponentStatusEvent,
  JoinedAgent,
  LiveTranscriptEvent,
  PresetMap,
  SessionDetailResponse,
  SessionSummary,
  SummaryReadyEvent,
  VoiceExchange,
  WebSocketEvent,
} from './types'

export type ComponentStatus = {
  status: ComponentStatusValue
  message: string
  timestamp: string
  // The session the status is about, from the event's session_id.
  sessionId?: string
  // The number of the change, for a component whose changes are numbered
  // (Deepgram's): a status with a lower one is older and is not applied.
  seq?: number
}

// A session's voice record as last read, and why the last read failed ('' when
// it did not), so a failed read never shows as a session with no exchange.
export type SessionVoiceRecord = {
  exchanges: VoiceExchange[]
  error: string
}

// A session's joined agents as last read, and why the last read failed ('' when
// it did not), so a failed read never shows as a meeting nobody listened to.
export type SessionJoinedAgents = {
  agents: JoinedAgent[]
  error: string
}

type AppState = {
  connected: boolean
  paused: boolean
  // Whether the microphone is capturing, from GET /api/status and mic
  // component_status events. After a resume it stays false until the
  // microphone is back.
  capturing: boolean
  // GET /api/status's capture_state: "listening" while paused with only the
  // paused listener holding the microphone, "paused" while it is closed.
  captureState: string
  liveSegments: LiveTranscriptEvent[]
  liveSegmentsSessionId: string
  sessionsByDate: Map<string, SessionSummary[]>
  sessionDetails: Map<string, SessionDetailResponse>
  // By session, the meeting voice's record, once the tab has read it.
  voiceRecord: Map<string, SessionVoiceRecord>
  // By session, the agents that listen or listened to it, once the tab read them.
  joinedAgents: Map<string, SessionJoinedAgents>
  dates: string[]
  warnings: string[]
  notices: string[]
  // GET /api/status's call; undefined from a unit with no call link.
  call: CallStatus | undefined
  presets: PresetMap
  activeSessionId: string
  activeSessionStartedAt: number
  activeAudioSessionId: string
  interimText: string
  interimSpeaker: number
  componentStatuses: Record<string, ComponentStatus>
}

export const appState = $state<AppState>({
  connected: false,
  paused: false,
  capturing: false,
  captureState: '',
  liveSegments: [],
  liveSegmentsSessionId: '',
  sessionsByDate: new Map(),
  sessionDetails: new Map(),
  voiceRecord: new Map(),
  joinedAgents: new Map(),
  dates: [],
  warnings: [],
  notices: [],
  call: undefined,
  presets: {},
  activeSessionId: '',
  activeSessionStartedAt: 0,
  activeAudioSessionId: '',
  interimText: '',
  interimSpeaker: -1,
  componentStatuses: {},
})

const detailRequestVersions = new Map<string, number>()
const summaryDeletionTimes = new Map<string, number>()
// By session, the number of the latest read of its voice record: only that
// read's answer is shown.
const voiceRecordReads = new Map<string, number>()
// By session, the number of the latest read of its joined agents: only that
// read's answer is shown.
const joinedAgentReads = new Map<string, number>()

export function getTodaysSessions(): SessionSummary[] {
  const today = new Date().toISOString().slice(0, 10)
  return appState.sessionsByDate.get(today) ?? []
}

export function setConnected(connected: boolean): void {
  appState.connected = connected
  if (connected) {
    // A new connection can be to a restarted unit, which numbers its changes
    // from 1 again: the statuses it sends replace the ones this page holds.
    appState.componentStatuses = Object.fromEntries(
      Object.entries(appState.componentStatuses).map(([component, held]) => [
        component,
        { ...held, seq: undefined },
      ]),
    )
    // An answer or an exchange while this page was not connected never
    // reached it: every session whose voice record this tab read reads it
    // again. The socket's open and the server's connection frame, which it
    // sends once it hears the unit's events, both come here, and only the
    // later read is shown.
    for (const sessionID of voiceRecordReads.keys()) {
      // Erasure events may have been missed while disconnected.
      invalidateVoiceRecord(sessionID)
      void loadVoiceRecord(sessionID)
    }
    // A page hears of each join, leave and meeting end by the event
    // joined_agents_updated; while it was disconnected it heard none, so each
    // list it read is read again.
    for (const sessionID of joinedAgentReads.keys()) {
      void loadJoinedAgents(sessionID)
    }
  }
}

export function setPaused(paused: boolean): void {
  appState.paused = paused
}

export function setCapturing(capturing: boolean): void {
  appState.capturing = capturing
}

export function setCaptureState(captureState: string): void {
  appState.captureState = captureState
}

export function setDates(dates: string[]): void {
  appState.dates = dates
}

export function setWarnings(warnings: string[]): void {
  appState.warnings = warnings
}

export function setNotices(notices: string[]): void {
  appState.notices = notices
}

export function setCall(call: CallStatus | undefined): void {
  appState.call = call
}

export function setPresets(presets: PresetMap): void {
  appState.presets = presets
}

export function setSessionsForDate(date: string, sessions: SessionSummary[]): void {
  const next = new Map(appState.sessionsByDate)
  next.set(date, sessions)
  appState.sessionsByDate = next
}

export function setSessionDetail(detail: SessionDetailResponse): void {
  const next = new Map(appState.sessionDetails)
  next.set(detail.session.id, detail)
  appState.sessionDetails = next
}

export function beginSessionDetailRequest(sessionID: string): number {
  return detailRequestVersions.get(sessionID) ?? 0
}

export function setSessionDetailIfCurrent(
  detail: SessionDetailResponse,
  requestVersion: number,
): boolean {
  if ((detailRequestVersions.get(detail.session.id) ?? 0) !== requestVersion) {
    return false
  }
  setSessionDetail(detail)
  return true
}

function invalidateSessionDetailRequest(sessionID: string): void {
  detailRequestVersions.set(sessionID, (detailRequestVersions.get(sessionID) ?? 0) + 1)
}

export function setLiveSegmentsForSession(
  sessionID: string,
  segments: LiveTranscriptEvent[],
): void {
  appState.liveSegmentsSessionId = sessionID
  appState.liveSegments = segments
}

// clearLiveSegmentsOf empties the live pane when it shows session sessionID.
function clearLiveSegmentsOf(sessionID: string): void {
  if (appState.liveSegmentsSessionId === sessionID) {
    setLiveSegmentsForSession('', [])
  }
}

// loadVoiceRecord reads the session's voice record. Only the latest read is
// shown, and none of a session this tab removed. A failed read keeps the
// exchanges shown and says why.
export async function loadVoiceRecord(sessionID: string): Promise<void> {
  if (removedSessions.has(sessionID)) {
    return
  }
  const read = (voiceRecordReads.get(sessionID) ?? 0) + 1
  voiceRecordReads.set(sessionID, read)
  let next: SessionVoiceRecord
  try {
    next = { exchanges: await fetchVoiceRecord(sessionID), error: '' }
  } catch (error) {
    next = {
      exchanges: appState.voiceRecord.get(sessionID)?.exchanges ?? [],
      error: requestErrorMessage(error),
    }
  }
  if (voiceRecordReads.get(sessionID) !== read || removedSessions.has(sessionID)) {
    return
  }
  const voiceRecord = new Map(appState.voiceRecord)
  voiceRecord.set(sessionID, next)
  appState.voiceRecord = voiceRecord
}

// loadJoinedAgents reads the agents that listen, or listened, to the session.
// Only the latest read is shown, and none of a session this tab removed. A
// failed read keeps the agents shown and says why. A session the unit has no
// page for (404: it discarded the session, which can come right after the
// meeting's end that sent the read) lists no agents and says nothing.
export async function loadJoinedAgents(sessionID: string): Promise<void> {
  if (removedSessions.has(sessionID)) {
    return
  }
  const read = (joinedAgentReads.get(sessionID) ?? 0) + 1
  joinedAgentReads.set(sessionID, read)
  let next: SessionJoinedAgents
  try {
    next = { agents: await fetchJoinedAgents(sessionID), error: '' }
  } catch (error) {
    next =
      error instanceof RequestError && error.status === 404
        ? { agents: [], error: '' }
        : {
            agents: appState.joinedAgents.get(sessionID)?.agents ?? [],
            error: requestErrorMessage(error),
          }
  }
  if (joinedAgentReads.get(sessionID) !== read || removedSessions.has(sessionID)) {
    return
  }
  const joinedAgents = new Map(appState.joinedAgents)
  joinedAgents.set(sessionID, next)
  appState.joinedAgents = joinedAgents
}

// The server has removed the selected timed occurrence and queued a fresh
// summary. Keep the completed-refinement state so the remaining timed
// segments remain the default view until the detail refresh arrives.
function withoutDeletedText(session: SessionSummary): SessionSummary {
  return {
    ...session,
    title: '',
    summary: '',
    summary_status: SummaryStatus.Pending,
    summary_error: '',
    refined_transcript: '',
    canonical_transcript: '',
    transcript_source: 'refined',
  }
}

// invalidateVoiceRecord forgets the voice record this tab shows of session
// sessionID, now: a segment of it is gone or may be gone (a 404, or a failed
// delete that may have committed), here or elsewhere, and a segment deletion
// erases the room's and the voice's words heard in it from the unit's record.
// The record goes now, not at the next read, which can fail
// and would then keep it; and a read started before is no longer the latest,
// so its answer is not shown. A session whose record this tab never read
// starts no read.
export function invalidateVoiceRecord(sessionID: string): void {
  if (voiceRecordReads.has(sessionID)) {
    voiceRecordReads.set(sessionID, (voiceRecordReads.get(sessionID) ?? 0) + 1)
  }
  if (appState.voiceRecord.has(sessionID)) {
    const nextVoiceRecord = new Map(appState.voiceRecord)
    nextVoiceRecord.delete(sessionID)
    appState.voiceRecord = nextVoiceRecord
  }
}

export function applySegmentDeletion(sessionID: string, segmentID: number): void {
  invalidateSessionDetailRequest(sessionID)
  summaryDeletionTimes.set(sessionID, Date.now())

  clearLiveSegmentsOf(sessionID)
  invalidateVoiceRecord(sessionID)

  const nextByDate = new Map(appState.sessionsByDate)
  for (const [date, sessions] of nextByDate) {
    if (sessions.some((session) => session.id === sessionID)) {
      nextByDate.set(
        date,
        sessions.map((session) =>
          session.id === sessionID ? withoutDeletedText(session) : session,
        ),
      )
    }
  }
  appState.sessionsByDate = nextByDate

  const detail = appState.sessionDetails.get(sessionID)
  if (!detail) {
    return
  }
  const next = new Map(appState.sessionDetails)
  next.set(sessionID, {
    session: withoutDeletedText(detail.session),
    segments: detail.segments.filter((segment) => segment.id !== segmentID),
  })
  appState.sessionDetails = next
}

export function setActiveAudioSession(sessionId: string): void {
  appState.activeAudioSessionId = sessionId
}

export function appendLiveSegment(event: LiveTranscriptEvent): void {
  if (appState.liveSegmentsSessionId !== event.session_id) {
    if (appState.activeSessionId && appState.activeSessionId !== event.session_id) {
      return
    }
    setLiveSegmentsForSession(event.session_id, [])
  }
  appState.liveSegments.push(event)
  if (appState.liveSegments.length > 400) {
    appState.liveSegments = appState.liveSegments.slice(-400)
  }
}

// applySummaryUpdate applies a summary event to the session's list entry and
// detail. A failed summary carries why it failed; any other status clears the
// reason, because the attempt it described is over.
export function applySummaryUpdate(event: SummaryReadyEvent): void {
  const deletedAt = summaryDeletionTimes.get(event.session_id)
  if (deletedAt !== undefined && Date.parse(event.timestamp) <= deletedAt) {
    return
  }

  const nextByDate = new Map(appState.sessionsByDate)

  for (const date of appState.dates) {
    const sessions = nextByDate.get(date)
    if (!sessions) {
      continue
    }

    nextByDate.set(
      date,
      sessions.map((session) =>
        session.id === event.session_id
          ? {
              ...session,
              title: event.title || session.title,
              summary: event.summary,
              summary_status: event.status,
              summary_preset: event.summary_preset ?? session.summary_preset,
              summary_error: event.summary_error ?? '',
            }
          : session,
      ),
    )
  }
  appState.sessionsByDate = nextByDate

  const detail = appState.sessionDetails.get(event.session_id)
  if (detail) {
    const nextDetails = new Map(appState.sessionDetails)
    nextDetails.set(event.session_id, {
      ...detail,
      session: {
        ...detail.session,
        title: event.title || detail.session.title,
        summary: event.summary,
        summary_status: event.status,
        summary_preset: event.summary_preset ?? detail.session.summary_preset,
        summary_error: event.summary_error ?? '',
      },
    })
    appState.sessionDetails = nextDetails
  }
}

export function applyEvent(event: WebSocketEvent): void {
  switch (event.type) {
    case 'connection':
      setConnected(event.connected)
      return
    case 'status_changed':
      setPaused(event.paused)
      // Interim text from before a pause, which no session took, must not
      // show after it as words of the meeting that follows.
      appState.interimText = ''
      appState.interimSpeaker = -1
      return
    case 'session_started':
      appState.activeSessionId = event.session_id
      appState.activeSessionStartedAt = Date.parse(event.timestamp)
      setLiveSegmentsForSession(event.session_id, [])
      appState.interimText = ''
      appState.interimSpeaker = -1
      return
    case 'session_ended':
      if (appState.activeSessionId === event.session_id) {
        appState.activeSessionId = ''
        appState.activeSessionStartedAt = 0
        appState.interimText = ''
        appState.interimSpeaker = -1
      }
      return
    case 'summary_ready':
      applySummaryUpdate(event)
      return
    case 'live_transcript_interim':
      appState.interimText = event.text
      appState.interimSpeaker = event.speaker
      return
    case 'live_transcript':
      appState.interimText = ''
      appState.interimSpeaker = -1
      appendLiveSegment(event)
      return
    case 'component_status':
      applyComponentStatus(event)
      return
    case 'session_deleted':
      for (const id of [event.session_id, ...(event.source_session_ids ?? [])]) {
        removeSession(id)
      }
      return
    // An answer landed or was spoken, an exchange started or the record
    // changed: a session whose record this tab read reads it again.
    case 'voice_answer_ready':
    case 'voice_spoken':
    case 'voice_exchange_started':
    case 'voice_record_updated':
      if (voiceRecordReads.has(event.session_id)) {
        void loadVoiceRecord(event.session_id)
      }
      return
    case 'voice_record_erased':
      invalidateVoiceRecord(event.session_id)
      if (voiceRecordReads.has(event.session_id)) {
        void loadVoiceRecord(event.session_id)
      }
      return
    // An agent joined or left, or the meeting ended: a session whose list of
    // agents this tab read reads it again.
    case 'joined_agents_updated':
      if (joinedAgentReads.has(event.session_id)) {
        void loadJoinedAgents(event.session_id)
      }
      return
    default:
      return
  }
}

// The sessions this tab removed: a status about one of them is never shown
// again, also one the server sent before it learnt of the delete.
const removedSessions = new Set<string>()

export function applyComponentStatus(event: ComponentStatusEvent): void {
  if (event.session_id && removedSessions.has(event.session_id)) {
    return
  }
  // A page can get a component's status twice, older after newer: from the
  // snapshot it is sent on connecting and from the events queued meanwhile.
  const held = appState.componentStatuses[event.component]
  if (event.seq && held?.seq && event.seq < held.seq) {
    return
  }
  appState.componentStatuses = {
    ...appState.componentStatuses,
    [event.component]: {
      status: event.status,
      message: event.message,
      timestamp: event.timestamp,
      sessionId: event.session_id,
      seq: event.seq,
    },
  }
  if (event.component === 'mic') {
    setCapturing(
      event.status === ComponentStatusValue.Connected || event.status === ComponentStatusValue.Open,
    )
  }
}

export function resetState(): void {
  appState.connected = false
  appState.paused = false
  appState.capturing = false
  appState.captureState = ''
  appState.liveSegments = []
  appState.liveSegmentsSessionId = ''
  detailRequestVersions.clear()
  summaryDeletionTimes.clear()
  voiceRecordReads.clear()
  joinedAgentReads.clear()
  removedSessions.clear()
  appState.sessionsByDate = new Map()
  appState.sessionDetails = new Map()
  appState.voiceRecord = new Map()
  appState.joinedAgents = new Map()
  appState.dates = []
  appState.activeSessionId = ''
  appState.activeSessionStartedAt = 0
  appState.activeAudioSessionId = ''
  appState.warnings = []
  appState.notices = []
  appState.call = undefined
  appState.presets = {}
  appState.interimText = ''
  appState.interimSpeaker = -1
  appState.componentStatuses = {}
}

// removeSession drops a deleted session from this tab: its list entry, its
// detail (title, summary, segments), its voice record, its joined agents, its
// live segments and its statuses, and keeps any later status about it out.
export function removeSession(sessionId: string): void {
  removedSessions.add(sessionId)
  invalidateSessionDetailRequest(sessionId)
  clearLiveSegmentsOf(sessionId)
  if (appState.activeAudioSessionId === sessionId) {
    appState.activeAudioSessionId = ''
  }
  const nextByDate = new Map(appState.sessionsByDate)
  for (const [date, sessions] of nextByDate) {
    const filtered = sessions.filter((s) => s.id !== sessionId)
    if (filtered.length !== sessions.length) {
      nextByDate.set(date, filtered)
    }
  }
  appState.sessionsByDate = nextByDate

  if (appState.sessionDetails.has(sessionId)) {
    const nextDetails = new Map(appState.sessionDetails)
    nextDetails.delete(sessionId)
    appState.sessionDetails = nextDetails
  }
  if (appState.voiceRecord.has(sessionId)) {
    const nextVoiceRecord = new Map(appState.voiceRecord)
    nextVoiceRecord.delete(sessionId)
    appState.voiceRecord = nextVoiceRecord
  }
  if (appState.joinedAgents.has(sessionId)) {
    const nextJoinedAgents = new Map(appState.joinedAgents)
    nextJoinedAgents.delete(sessionId)
    appState.joinedAgents = nextJoinedAgents
  }
  appState.componentStatuses = Object.fromEntries(
    Object.entries(appState.componentStatuses).filter(([, s]) => s.sessionId !== sessionId),
  )
}
