import {
  SessionStatus,
  SummaryStatus,
  type Meeting,
  type MeetingDetail,
  type MeetingNotes,
  type SessionSummary,
} from '../../lib/types'

// An invented meeting of invented people, as GET /api/meetings?date= gives
// it: the repository is public, so no fixture holds a real meeting.
export const meeting: Meeting = {
  id: 'meeting-20261221-1500',
  event_id: '',
  title: 'Pilot rollout check-in',
  description: '',
  start_at: '2026-12-21T15:00:00Z',
  end_at: '2026-12-21T15:40:00Z',
  end_reason: 'wrapup',
  generation: 1,
  notes_version: 1,
  notes_status: SummaryStatus.Completed,
  envoy_publish_status: 'published',
  gdrive_folder_id: '',
  sync_state: 'SYNCED',
  created_at: '2026-12-21T15:00:00Z',
  updated_at: '2026-12-21T15:52:00Z',
  session_ids: ['s1', 's2'],
  issues: [
    { key: 'PILOT-7', source: 'spoken' },
    { key: 'PILOT-9', source: 'written' },
  ],
}

export const notes: MeetingNotes = {
  attendees: [
    { name: 'Priya Raman', how_named: 'mentioned' },
    { name: 'Jonas Field', how_named: 'inferred' },
  ],
  bottom_line: [
    'The pilot group gets the beta on Monday.',
    'Support hours stay as they are for the pilot.',
    'The rollout note is the one open piece of work.',
  ],
  decisions: [
    { text: 'The pilot group gets the beta on Monday.', status: 'decided', time: '0:04:10' },
    { text: 'Move the weekly check-in to Thursdays.', status: 'proposed', time: '0:18:45' },
  ],
  action_items: [
    {
      item_id: 3,
      text: 'Draft the rollout note',
      owner: 'Jonas Field',
      due: '2026-12-23',
      time: '0:12:30',
      settled: true,
      filed_key: '',
    },
    {
      item_id: 4,
      text: 'Book the training room',
      owner: '',
      due: '',
      time: '0:21:05',
      settled: false,
      filed_key: '',
    },
  ],
  open_questions: [
    { text: 'Does the pilot need its own support channel?', owner: 'Priya Raman', time: '0:25:40' },
  ],
  topics: [
    { title: 'Pilot feedback', body: 'The first testers asked for a shorter sign-up form.' },
  ],
  issues: ['PILOT-7', 'PILOT-9'],
}

// notes as the unit's one renderer of them (meetingnotes.Markdown) writes
// them for the page, Drive and Dispatch.
export const notesMarkdown = `# Pilot rollout check-in

2026-12-21 15:00 to 15:40 UTC. Issues: PILOT-7, PILOT-9.

## Attendees

- Priya Raman (named in the meeting)
- Jonas Field (name inferred)

## Bottom line

- The pilot group gets the beta on Monday.
- Support hours stay as they are for the pilot.
- The rollout note is the one open piece of work.

## Decisions

- **Decided** (0:04:10): The pilot group gets the beta on Monday.
- **Proposed** (0:18:45): Move the weekly check-in to Thursdays.

## Action items

- Jonas Field: Draft the rollout note, by 2026-12-23 (0:12:30). Owner said yes.
- No owner yet: Book the training room (0:21:05)

## Open questions

- Does the pilot need its own support channel? (0:25:40). Priya Raman finds out.

## Pilot feedback

The first testers asked for a shorter sign-up form.
`

// What the renderer writes for a meeting with no notes.
export const noNotesMarkdown = `# Pilot rollout check-in

2026-12-21 15:00 to 15:40 UTC.

These notes are not made yet, or a deletion emptied them; the next version replaces this.
`

// GET /api/meetings/{id} of m, with notes, changed by changes.
export function detailOf(m: Meeting, changes: Partial<MeetingDetail> = {}): MeetingDetail {
  return {
    ...m,
    notes,
    notes_markdown: notesMarkdown,
    items: [],
    note_targets: [],
    ...changes,
  }
}

// An ended ten-minute session, which the list never hides as short.
export function sessionAt(id: string, title: string, startedAt: string): SessionSummary {
  return {
    id,
    title,
    started_at: startedAt,
    ended_at: new Date(Date.parse(startedAt) + 10 * 60_000).toISOString(),
    status: SessionStatus.Ended,
    summary: '',
    summary_status: SummaryStatus.Pending,
    summary_preset: 'default',
    audio_path: `${id}.mp3`,
  }
}
