export enum ComponentStatus {
  Connected = 'connected',
  Disconnected = 'disconnected',
  Reconnecting = 'reconnecting',
  Error = 'error',
  Unavailable = 'unavailable',
  Disabled = 'disabled',
  Open = 'open',
  Closed = 'closed',
  Synced = 'synced',
  Ok = 'ok',
  Draining = 'draining',
  Paused = 'paused',
}

export enum SessionStatus {
  Active = 'active',
  Ended = 'ended',
  Discarded = 'discarded',
}

export enum SummaryStatus {
  Pending = 'pending',
  Running = 'running',
  Completed = 'completed',
  Failed = 'failed',
}

export enum SyncState {
  Pending = 'PENDING',
  Syncing = 'SYNCING',
  Synced = 'SYNCED',
  Failed = 'FAILED',
  RetryScheduled = 'RETRY_SCHEDULED',
  // The session's Drive folder is in the trash or gone; the device keeps it.
  RemoteDeleted = 'REMOTE_DELETED',
}

export enum SyncStatus {
  Pending = 'pending',
  Syncing = 'syncing',
  Synced = 'synced',
  Failed = 'failed',
}

export enum RefinementStatus {
  Pending = 'pending',
  Running = 'running',
  Completed = 'completed',
  Failed = 'failed',
  // The session ended without a saved recording, so it can never be refined.
  NoAudio = 'no_audio',
}

export enum HealthStatus {
  Healthy = 'healthy',
  Degraded = 'degraded',
  Error = 'error',
  Loading = 'loading',
}

export interface BaseEvent {
  type: string
  version: number
  timestamp: string
}

export interface LiveTranscriptEvent extends BaseEvent {
  type: 'live_transcript'
  session_id: string
  speaker: number
  // The speaker's name, absent while it has none, and whether the name is
  // only a proposal (transcribe.Segment).
  speaker_name?: string
  speaker_name_proposed?: boolean
  text: string
  start_time: number
  end_time: number
}

export interface LiveTranscriptInterimEvent extends BaseEvent {
  type: 'live_transcript_interim'
  session_id: string
  speaker: number
  text: string
  start_time: number
}

export interface SessionStartedEvent extends BaseEvent {
  type: 'session_started'
  session_id: string
}

export interface SessionEndedEvent extends BaseEvent {
  type: 'session_ended'
  session_id: string
  duration: number
}

export interface SummaryReadyEvent extends BaseEvent {
  type: 'summary_ready'
  session_id: string
  title: string
  summary: string
  status: SummaryStatus
  summary_preset?: string
  // Why making the summary failed, on a failed status.
  summary_error?: string
}

export interface StatusChangedEvent extends BaseEvent {
  type: 'status_changed'
  paused: boolean
}

export interface ConnectionEvent extends BaseEvent {
  type: 'connection'
  connected: boolean
}

export interface ComponentStatusEvent extends BaseEvent {
  type: 'component_status'
  component: 'deepgram' | 'summary' | 'sync' | 'mic' | 'refinement'
  status: ComponentStatus
  message: string
  // The session the status is about (its refinement, summary or sync);
  // absent for a status of the whole unit.
  session_id?: string
  // Numbers the component's changes in the order they happened, for a
  // component that numbers them (Deepgram): the highest is the latest.
  seq?: number
}

// A session was deleted, with the sessions merged into it: their ids only.
export interface SessionDeletedEvent extends BaseEvent {
  type: 'session_deleted'
  session_id: string
  source_session_ids: string[]
}

// What the meeting voice did, in the recording session session_id: no words.
// voice_answer_ready, voice_spoken and voice_tasks_changed change the session's
// questions to agents and its voice record; voice_exchange_started and
// voice_record_updated reload the record; voice_record_erased first drops cached words.
export interface VoiceEvent extends BaseEvent {
  type:
    | 'voice_wake'
    | 'voice_exchange_started'
    | 'voice_answer_ready'
    | 'voice_spoken'
    | 'voice_tasks_changed'
    | 'voice_record_updated'
    | 'voice_record_erased'
    | 'agent_joined'
    | 'agent_left'
  session_id: string
}

export type WebSocketEvent =
  | LiveTranscriptEvent
  | LiveTranscriptInterimEvent
  | SessionStartedEvent
  | SessionEndedEvent
  | SummaryReadyEvent
  | StatusChangedEvent
  | ConnectionEvent
  | ComponentStatusEvent
  | SessionDeletedEvent
  | VoiceEvent

export interface Segment {
  // Set only after the recorder persists the segment. Live segments cannot be deleted.
  id?: number
  speaker: number
  // The speaker's name, absent while it has none, and whether the name is
  // only a proposal. Once a meeting's per-voice data is erased, speaker is -1
  // and the name is all that says who spoke.
  speaker_name?: string
  speaker_name_proposed?: boolean
  text: string
  start_time: number
  end_time: number
  timestamp: string
  transcript_revision?: number
  recording_path?: string
  untimed?: boolean
}

export interface SessionSummary {
  id: string
  title: string
  started_at: string
  ended_at?: string
  status: SessionStatus | string
  summary: string
  summary_status: SummaryStatus
  summary_preset: string
  audio_path: string
  // When disk pressure removed the session's audio to free space (RFC 3339);
  // empty or absent if it did not. All of it, or part of it when audio_path
  // still names what is left. The session itself is kept.
  audio_removed_at?: string
  restored_at?: string
  gdrive_folder_id?: string
  sync_status?: SyncStatus
  sync_state?: SyncState
  // Why the last summary attempt failed, when it did.
  summary_error?: string
  refinement_status?: RefinementStatus
  refined_revision?: number
  transcript_source?: string
  refined_transcript?: string
  canonical_transcript?: string
}

export interface SessionDetailResponse {
  session: SessionSummary
  segments: Segment[]
}

// GET /api/status's call: the call's state on the Pi, its link to the call
// bridge, the Pi's build, both sides' link versions, and the bridge's last
// rate fault in the call.
export interface CallStatus {
  // none; checking from a bot's join until its chat check; live after it.
  state: 'none' | 'checking' | 'live'
  event: string
  // version_mismatch after the call pool's bridge named no version the Pi
  // accepts.
  link: 'up' | 'down' | 'version_mismatch'
  hears_room: boolean
  build: 'release' | 'callfault'
  // The list the call pool's bridge named at its last link; absent until it
  // has linked once.
  link_versions?: number[]
  pi_link_versions: number[]
  // null until the bridge reports a rate fault, and again from the next
  // call's start; absent from a unit older than it.
  rate_fault?: RateFault | null
}

// A rate fault of the call bridge: the rate it counted on the call's audio,
// and when the Pi took it (RFC 3339).
export interface RateFault {
  samples_per_second: number
  at: string
}

export interface StatusResponse {
  paused: boolean
  capturing: boolean
  capture_state: string
  warnings: string[]
  // What the page shows apart from warnings, about a state the configuration
  // chose, such as Envoy turned off; absent from an older unit.
  notices?: string[]
  active_session_id: string
  active_session_started_at: string
  // Absent from a unit with no call link.
  call?: CallStatus
}

export interface SearchResult {
  session_id: string
  title: string
  snippet: string
  rank: number
}

export type PresetMap = Record<string, string>

// Where a question the voice sent an agent stands.
export enum VoiceTaskState {
  Working = 'working',
  Done = 'done',
  Cancelled = 'cancelled',
  Replaced = 'replaced',
}

// One question the voice sent the agent that holds an issue, from GET
// /api/sessions/{id}/voice-tasks. answer_written is the agent's own text.
export interface VoiceTask {
  id: string
  issue_key: string
  holder: string
  state: VoiceTaskState
  asked_at: string
  // When the voice spoke the answer; absent until it does.
  spoken_at?: string
  answer_written: string
}

// What the room or voice said. held is a result waiting for the room to ask.
export interface VoiceWords {
  id: number
  at: string
  text: string
  held: boolean
  pending?: boolean
}

// A function the voice called. A write refused after pause includes its arguments.
export interface VoiceCall {
  id: number
  at: string
  name: string
  status: string
  arguments?: string
}

// An agent's reply, as it wrote it.
export interface VoiceReply {
  id: number
  at: string
  text: string
  held: boolean
}

// A write the voice made, or tried to make, outside the unit. left_the_unit
// is the unit's sentence saying that no delete on the Pi reaches it, present
// only when the write left the unit: it has a link and its status is not
// held, cancelled, refused, unreachable or error.
export interface VoiceWrite {
  id: number
  at: string
  act: string
  name: string
  status: string
  reason?: string
  target: string
  link: string
  text: string
  left_the_unit?: string
}

// A message the voice sent, or tried to send, an agent, with the replies to
// it. left_the_unit as a write's, with the Envoy event id in the link's place;
// reason, as a write's, says why it was refused or failed.
export interface VoiceMessage {
  id: number
  at: string
  act: string
  name: string
  status: string
  reason?: string
  target: string
  text: string
  left_the_unit?: string
  replies: VoiceReply[]
}

// One exchange of the meeting voice, from GET
// /api/sessions/{id}/voice-record. replies holds those that answer no
// message of the page.
export interface VoiceExchange {
  session_id: string
  exchange: number
  at: string
  heard: VoiceWords[]
  said: VoiceWords[]
  held: VoiceWords[]
  uncertain?: VoiceWords[]
  calls: VoiceCall[]
  writes: VoiceWrite[]
  messages: VoiceMessage[]
  replies: VoiceReply[]
}

// An agent that joined the meeting of a recording session, from GET
// /api/sessions/{id}/joined-agents: its Envoy session, its issue ('' when it
// named none), the issue's title, and when it joined.
export interface JoinedAgent {
  agent: string
  issue_key: string
  title: string
  joined_at: string
}

// An issue a meeting is about, and how the meeting named it: from its
// calendar event, said in it, or written.
export interface MeetingIssue {
  key: string
  source: 'event' | 'spoken' | 'written'
}

// A meeting, from GET /api/meetings?date=: the recording sessions from its
// start to its end (session_ids, by start), and where its notes stand.
// notes_status takes a summary's four statuses. end_at is absent while the
// meeting is open. Each deletion in, merge of or delete of a member session
// moves generation and empties the notes, as a version of its own.
export interface Meeting {
  id: string
  event_id: string
  title: string
  description: string
  start_at: string
  end_at?: string
  end_reason: string
  generation: number
  notes_version: number
  notes_status: SummaryStatus
  envoy_publish_status: string
  gdrive_folder_id: string
  sync_state: string
  created_at: string
  updated_at: string
  session_ids: string[]
  issues: MeetingIssue[]
}

// A meeting's notes as an object. Each time is an offset into the meeting,
// H:MM:SS.
export interface MeetingNotes {
  attendees: { name: string; how_named: 'mentioned' | 'inferred' | 'attendee_notes' }[]
  bottom_line: string[]
  decisions: { text: string; status: string; time: string }[]
  action_items: {
    item_id: number
    text: string
    owner: string
    due: string
    time: string
    settled: boolean
    filed_key: string
  }[]
  open_questions: { text: string; owner: string; time: string }[]
  topics: { title: string; body: string }[]
  issues: string[]
}

// A decision, action item or open question of a meeting, as recorded.
// status is a decision's, '' for the other kinds.
export interface MeetingItem {
  id: number
  meeting_id: string
  generation: number
  kind: 'decision' | 'action' | 'question'
  text: string
  status: string
  owner: string
  due: string
  said_at?: string
  settled_at?: string
  filed_key: string
}

// An issue someone asked to hold a meeting's notes, as document
// artifact_slug; written_version is the last version written there.
export interface NoteTarget {
  meeting_id: string
  key: string
  artifact_slug: string
  requester: string
  requested_at: string
  written_version: number
  withdrawn_at?: string
  withdrawn_by?: string
}

// GET /api/meetings/{id}: the meeting with its notes, null before the first
// version and in a version a deletion emptied, and the same notes as the
// Markdown text the unit also writes to Drive and Dispatch.
export interface MeetingDetail extends Meeting {
  notes: MeetingNotes | null
  notes_markdown: string
  items: MeetingItem[]
  note_targets: NoteTarget[]
}
