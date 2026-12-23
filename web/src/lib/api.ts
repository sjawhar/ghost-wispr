import type {
  JoinedAgent,
  Meeting,
  MeetingDetail,
  PresetMap,
  SearchResult,
  SessionDetailResponse,
  SessionSummary,
  StatusResponse,
  VoiceExchange,
  VoiceTask,
} from './types'

export class RequestError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message)
    this.name = 'RequestError'
  }
}

async function request<T>(input: RequestInfo | URL, init?: RequestInit): Promise<T> {
  const response = await fetch(input, init)
  if (!response.ok) {
    const text = await response.text()
    throw new RequestError(response.status, text || `request failed: ${response.status}`)
  }

  if (response.status === 204) {
    return undefined as T
  }

  return (await response.json()) as T
}

// The reason a failed request gives: the "error" of the JSON error body the
// API answers with, or the error's text.
export function requestErrorMessage(error: unknown): string {
  const text = error instanceof Error ? error.message : String(error)
  try {
    const body: unknown = JSON.parse(text)
    if (body && typeof body === 'object' && 'error' in body && typeof body.error === 'string') {
      return body.error
    }
  } catch {
    // not a JSON error body
  }
  return text
}

export function fetchDates(): Promise<string[]> {
  return request<string[]>('/api/dates')
}

export function fetchSessions(date: string): Promise<SessionSummary[]> {
  return request<SessionSummary[]>(`/api/sessions?date=${encodeURIComponent(date)}`)
}

export function fetchSession(id: string): Promise<SessionDetailResponse> {
  return request<SessionDetailResponse>(`/api/sessions/${encodeURIComponent(id)}`)
}

// The meetings that started on date (UTC, as GET /api/sessions reads a date).
export function fetchMeetings(date: string): Promise<Meeting[]> {
  return request<Meeting[]>(`/api/meetings?date=${encodeURIComponent(date)}`)
}

export function fetchMeeting(id: string): Promise<MeetingDetail> {
  return request<MeetingDetail>(`/api/meetings/${encodeURIComponent(id)}`)
}

// The questions the voice sent agents in the session and in those merged
// into it, oldest first, with each agent's written answer.
export function fetchVoiceTasks(id: string): Promise<VoiceTask[]> {
  return request<VoiceTask[]>(`/api/sessions/${encodeURIComponent(id)}/voice-tasks`)
}

// The meeting voice's record of the session and of those merged into it,
// one entry for each exchange, as they happened.
export function fetchVoiceRecord(id: string): Promise<VoiceExchange[]> {
  return request<VoiceExchange[]>(`/api/sessions/${encodeURIComponent(id)}/voice-record`)
}

// The agents that joined the meeting of a recording session, in the order
// they joined; none once the session ended.
export function fetchJoinedAgents(id: string): Promise<JoinedAgent[]> {
  return request<JoinedAgent[]>(`/api/sessions/${encodeURIComponent(id)}/joined-agents`)
}

export function fetchStatus(): Promise<StatusResponse> {
  return request<StatusResponse>('/api/status')
}

export function fetchPresets(): Promise<PresetMap> {
  return request<PresetMap>('/api/presets')
}

export function fetchSearch(query: string): Promise<SearchResult[]> {
  return request<SearchResult[]>(`/api/search?q=${encodeURIComponent(query)}`)
}

export function pauseRecording(): Promise<void> {
  return request<void>('/api/pause', { method: 'POST' })
}

export function resumeRecording(): Promise<void> {
  return request<void>('/api/resume', { method: 'POST' })
}

// closeMicrophone moves the unit to closed from every state, as the Jabra's
// mute button does: the paused listener stops too.
export function closeMicrophone(): Promise<void> {
  return request<void>('/api/close', { method: 'POST' })
}

export async function resummarize(sessionId: string, preset?: string): Promise<void> {
  const response = await fetch(`/api/sessions/${encodeURIComponent(sessionId)}/resummarize`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(preset ? { preset } : {}),
  })
  if (!response.ok) {
    throw new Error(`resummarize failed: ${response.status}`)
  }
}

export function endSession(): Promise<void> {
  return request<void>('/api/session/end', { method: 'POST' })
}

export function updateSessionTitle(sessionId: string, title: string): Promise<SessionSummary> {
  return request<SessionSummary>(`/api/sessions/${encodeURIComponent(sessionId)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title }),
  })
}

export function deleteSession(id: string): Promise<void> {
  return request<void>(`/api/sessions/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

// The two segment deletion actions carry the timed transcript revision that
// produced the selected segment, so the server can reject a stale selection.
export type SegmentDeleteMode = 'text' | 'text_and_audio'

export function deleteSessionSegment(
  sessionID: string,
  segmentID: number,
  mode: SegmentDeleteMode,
  revision: number,
): Promise<void> {
  return request<void>(
    `/api/sessions/${encodeURIComponent(sessionID)}/segments/${encodeURIComponent(segmentID)}?mode=${mode}&revision=${encodeURIComponent(revision)}`,
    { method: 'DELETE' },
  )
}

export function mergeSessions(sessionIds: string[]): Promise<SessionSummary> {
  return request<SessionSummary>('/api/sessions/merge', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ session_ids: sessionIds }),
  })
}

export function startSession(titleHint?: string): Promise<{ session_id: string }> {
  return request<{ session_id: string }>('/api/sessions/start', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(titleHint ? { title_hint: titleHint } : {}),
  })
}

export function stopCurrentSession(): Promise<{ status: string }> {
  return request<{ status: string }>('/api/sessions/current/stop', { method: 'POST' })
}

export function stopSession(sessionId: string): Promise<{ status: string }> {
  return request<{ status: string }>(`/api/sessions/${encodeURIComponent(sessionId)}/stop`, {
    method: 'POST',
  })
}

export function retrySummary(sessionId: string): Promise<void> {
  return request<void>(`/api/sessions/${encodeURIComponent(sessionId)}/retry-summary`, {
    method: 'POST',
  })
}

export function retrySync(sessionId: string): Promise<void> {
  return request<void>(`/api/sessions/${encodeURIComponent(sessionId)}/retry-sync`, {
    method: 'POST',
  })
}

export function retryRefinement(sessionId: string): Promise<void> {
  return request<void>(`/api/sessions/${encodeURIComponent(sessionId)}/retry-refinement`, {
    method: 'POST',
  })
}

export interface LogEntry {
  timestamp: string
  level: string
  module?: string
  message: string
  raw: string
}

export function fetchLogs(level?: string, limit?: number, since?: string): Promise<LogEntry[]> {
  const params = new URLSearchParams()
  if (level && level !== 'ALL') params.set('level', level)
  if (limit) params.set('limit', limit.toString())
  if (since) params.set('since', since)
  const qs = params.toString()
  return request<LogEntry[]>(`/api/logs${qs ? '?' + qs : ''}`)
}

export interface HealthResponse {
  deepgram: string
  db: string
  mic: string
  llm: string
}

export function fetchHealth(): Promise<HealthResponse> {
  return request<HealthResponse>('/healthz/ready')
}
