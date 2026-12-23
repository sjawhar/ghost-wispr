import { fireEvent, render, screen, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import MeetingCard from '../MeetingCard.svelte'
import { resetState } from '../../lib/state.svelte'
import { SummaryStatus, type MeetingDetail } from '../../lib/types'
import { detailOf, meeting, noNotesMarkdown } from './meetingFixture'

// The unit answers GET /api/meetings/{id} with answer.
function stubMeeting(answer: MeetingDetail | Response) {
  const fetchMock = vi.fn<(input: RequestInfo | URL) => Promise<Response>>(() =>
    Promise.resolve(answer instanceof Response ? answer : Response.json(answer)),
  )
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

const openCard = () => fireEvent.click(screen.getByRole('button', { name: meeting.title }))

// The text of each item of the list under the section heading named name.
function itemsUnder(name: string): string[] {
  const list = screen.getByRole('heading', { level: 2, name }).nextElementSibling
  return [...(list?.querySelectorAll('li') ?? [])].map((li) => li.textContent?.trim() ?? '')
}

afterEach(() => {
  vi.unstubAllGlobals()
  resetState()
})

describe('MeetingCard', () => {
  it('names the meeting, its time span and the issues it is about', () => {
    const { container } = render(MeetingCard, { meeting })

    const card = screen.getByRole('region', { name: 'Meeting: Pilot rollout check-in' })
    expect(within(card).getByRole('button', { name: 'Pilot rollout check-in' })).toBeTruthy()
    expect(container.querySelector('time[datetime="2026-12-21T15:00:00Z"]')).not.toBeNull()
    expect(container.querySelector('time[datetime="2026-12-21T15:40:00Z"]')).not.toBeNull()
    expect(within(card).queryByText(/still going on/)).toBeNull()
    expect(within(card).getByText('PILOT-7')).toBeTruthy()
    expect(within(card).getByText('PILOT-9')).toBeTruthy()
  })

  it('names a meeting with no title by its date, and says it is still going on', () => {
    const { container } = render(MeetingCard, {
      meeting: {
        ...meeting,
        title: '',
        end_at: undefined,
        notes_version: 0,
        notes_status: SummaryStatus.Pending,
        issues: [],
      },
    })

    const card = screen.getByRole('region', { name: 'Meeting of 2026-12-21' })
    expect(within(card).getByRole('button', { name: 'Meeting of 2026-12-21' })).toBeTruthy()
    expect(container.querySelector('time[datetime="2026-12-21T15:00:00Z"]')).not.toBeNull()
    expect(within(card).getByText(/still going on/)).toBeTruthy()
  })

  // R8: the page shows the notes as the one renderer wrote them for Drive and
  // Dispatch, each section in its order.
  it('shows the notes the unit answers, in their sections, once the card opens', async () => {
    const fetchMock = stubMeeting(detailOf(meeting))
    render(MeetingCard, { meeting })
    expect(fetchMock).not.toHaveBeenCalled()
    expect(screen.queryByRole('heading', { level: 2 })).toBeNull()

    await openCard()

    expect(await screen.findByRole('heading', { level: 2, name: 'Attendees' })).toBeTruthy()
    expect(fetchMock.mock.calls.map(([input]) => String(input))).toEqual([
      '/api/meetings/meeting-20261221-1500',
    ])
    // The card names the meeting; the notes' own title would name it twice.
    expect(screen.queryByRole('heading', { level: 1 })).toBeNull()
    expect(screen.getAllByText('Pilot rollout check-in')).toHaveLength(1)
    expect(screen.getByText(/2026-12-21 15:00 to 15:40 UTC/)).toBeTruthy()
    expect(screen.getAllByRole('heading', { level: 2 }).map((h) => h.textContent)).toEqual([
      'Attendees',
      'Bottom line',
      'Decisions',
      'Action items',
      'Open questions',
      'Pilot feedback',
    ])
    expect(itemsUnder('Attendees')).toEqual([
      'Priya Raman (named in the meeting)',
      'Jonas Field (name inferred)',
    ])
    expect(itemsUnder('Bottom line')).toEqual([
      'The pilot group gets the beta on Monday.',
      'Support hours stay as they are for the pilot.',
      'The rollout note is the one open piece of work.',
    ])
    expect(itemsUnder('Decisions')).toEqual([
      'Decided (0:04:10): The pilot group gets the beta on Monday.',
      'Proposed (0:18:45): Move the weekly check-in to Thursdays.',
    ])
    const decisions = screen.getByRole('heading', { level: 2, name: 'Decisions' })
      .nextElementSibling as HTMLElement
    expect(within(decisions).getByText('Decided').tagName).toBe('STRONG')
    expect(itemsUnder('Action items')).toEqual([
      'Jonas Field: Draft the rollout note, by 2026-12-23 (0:12:30). Owner said yes.',
      'No owner yet: Book the training room (0:21:05)',
    ])
    expect(itemsUnder('Open questions')).toEqual([
      'Does the pilot need its own support channel? (0:25:40). Priya Raman finds out.',
    ])
    expect(
      screen.getByRole('heading', { level: 2, name: 'Pilot feedback' }).nextElementSibling
        ?.textContent,
    ).toBe('The first testers asked for a shorter sign-up form.')
  })

  // No event tells the page of a new version, so each opening reads the
  // notes again.
  it('reads the notes again each time the card opens', async () => {
    const fetchMock = stubMeeting(detailOf(meeting))
    render(MeetingCard, { meeting })

    await openCard()
    await screen.findByRole('heading', { level: 2, name: 'Attendees' })
    await openCard()
    expect(screen.queryByRole('heading', { level: 2, name: 'Attendees' })).toBeNull()
    await openCard()

    expect(await screen.findByRole('heading', { level: 2, name: 'Attendees' })).toBeTruthy()
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  const emptied = 'A deletion emptied these notes; the next version replaces them once it is made.'
  const notMade = 'The notes are not made yet.'
  const failed = 'Making the notes failed; the unit tries again later.'

  it.each([
    ['not made yet', { notes_status: SummaryStatus.Pending, notes_version: 0 }, [notMade]],
    ['being made', { notes_status: SummaryStatus.Running, notes_version: 0 }, [notMade]],
    [
      'of a meeting still going on',
      { notes_status: SummaryStatus.Pending, notes_version: 0, end_at: undefined },
      ['The meeting is still going on; its notes are made once it ends.'],
    ],
    ['failed', { notes_status: SummaryStatus.Failed, notes_version: 0 }, [failed]],
    ['emptied by a deletion', { notes_status: SummaryStatus.Pending, notes_version: 2 }, [emptied]],
    [
      'emptied by a deletion, and failed since',
      { notes_status: SummaryStatus.Failed, notes_version: 2 },
      [emptied, failed],
    ],
    [
      'done with no words to make them of',
      { notes_status: SummaryStatus.Completed, notes_version: 0 },
      ['The meeting has no words to make notes of.'],
    ],
  ])('says where notes %s stand, and shows none', async (_, state, said) => {
    const shown = { ...meeting, ...state }
    stubMeeting(detailOf(shown, { notes: null, notes_markdown: noNotesMarkdown }))
    render(MeetingCard, { meeting: shown })

    await openCard()

    const card = screen.getByRole('region', { name: 'Meeting: Pilot rollout check-in' })
    await within(card).findAllByRole('status')
    expect(
      within(card)
        .getAllByRole('status')
        .map((line) => line.textContent?.trim()),
    ).toEqual(said)
    expect(within(card).queryByRole('heading', { level: 2 })).toBeNull()
  })

  it('says why the notes could not be read', async () => {
    stubMeeting(Response.json({ error: 'get meeting: database is locked' }, { status: 500 }))
    render(MeetingCard, { meeting })

    await openCard()

    expect((await screen.findByRole('alert')).textContent?.trim()).toBe(
      'The notes could not be read: get meeting: database is locked',
    )
  })
})
