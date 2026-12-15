import { render, screen, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it } from 'vitest'
import VoiceRecord from '../VoiceRecord.svelte'
import { appState, resetState } from '../../lib/state.svelte'
import type { VoiceExchange } from '../../lib/types'

const writeLeft = 'This write left the unit: no delete on the Pi reaches it.'
const messageLeft = 'This message left the unit: no delete on the Pi reaches it.'

// One exchange holding a row of every kind, as GET
// /api/sessions/{id}/voice-record answers it.
function exchangeOfEachKind(text = (words: string) => words): VoiceExchange {
  return {
    session_id: 's1',
    exchange: 2,
    at: '2026-12-02T09:01:04Z',
    heard: [{ id: 4, at: '2026-12-02T09:01:04Z', text: text('File the notes.'), held: false }],
    said: [{ id: 9, at: '2026-12-02T09:01:10Z', text: text('I filed INFRA-9.'), held: false }],
    held: [{ id: 13, at: '2026-12-02T09:01:12Z', text: text('A held answer.'), held: true }],
    uncertain: [{ id: 12, at: '2026-12-02T09:01:11Z', text: text('Unconfirmed.'), held: false }],
    calls: [{ id: 5, at: '2026-12-02T09:01:05Z', name: 'file_issue', status: 'done' }],
    writes: [
      {
        id: 6,
        at: '2026-12-02T09:01:06Z',
        act: 'a1',
        name: 'file_issue',
        status: 'done',
        target: 'INFRA',
        link: 'https://dispatch.example/issues/INFRA-9',
        text: text('Meeting notes'),
        left_the_unit: writeLeft,
      },
    ],
    messages: [
      {
        id: 8,
        at: '2026-12-02T09:01:08Z',
        act: 'a2',
        name: 'ask_agent',
        status: 'sent',
        target: 'session:release-agent',
        text: text('Did the release ship?'),
        left_the_unit: messageLeft,
        replies: [
          { id: 10, at: '2026-12-02T09:02:00Z', text: text('Shipped at noon.'), held: true },
        ],
      },
    ],
    replies: [{ id: 11, at: '2026-12-02T09:02:05Z', text: text('Unrelated news.'), held: false }],
  }
}

const section = () => screen.queryByRole('region', { name: 'Voice record' })

function show(sessionId: string, exchanges: VoiceExchange[], error = '') {
  appState.voiceRecord = new Map([[sessionId, { exchanges, error }]])
}

describe('VoiceRecord', () => {
  afterEach(resetState)

  it('separates held, pending and unknown voice words from confirmed words', () => {
    const exchange = exchangeOfEachKind()
    const at = exchange.at
    Object.assign(exchange, {
      held: [
        { id: 21, at, text: 'waiting result', held: true },
        { id: 22, at, text: 'past result', held: false },
      ],
      uncertain: [
        { id: 23, at, text: 'waiting for playback', held: false, pending: true },
        { id: 24, at, text: 'not heard', held: false },
      ],
    })
    show('s1', [exchange])
    render(VoiceRecord, { sessionId: 's1' })
    const [waiting, past] = screen.getAllByTestId('voice-held')
    expect(waiting.textContent).toContain('waiting result')
    expect(waiting.textContent).toContain('held')
    expect(past.textContent).toContain('past result')
    expect(past.textContent).toContain('held, not played')
    const [pending, unknown] = screen.getAllByTestId('voice-uncertain')
    expect(pending.textContent).toContain('not confirmed heard yet')
    expect(unknown.textContent).toContain('not confirmed heard')
    expect(unknown.textContent).not.toContain('yet')
    expect(screen.getAllByTestId('voice-said')).toHaveLength(1)
  })

  it('shows the reason a write failed without replacing its text', () => {
    const exchange = exchangeOfEachKind()
    exchange.writes[0] = { ...exchange.writes[0], status: 'error', reason: 'DENIED' }
    show('s1', [exchange])
    render(VoiceRecord, { sessionId: 's1' })
    const write = screen.getByTestId('voice-write')
    expect(write.textContent).toContain('DENIED')
    expect(write.textContent).toContain('Meeting notes')
  })

  it('shows the reason a message was refused without replacing its text', () => {
    const exchange = exchangeOfEachKind()
    exchange.messages[0] = {
      ...exchange.messages[0],
      status: 'refused',
      reason: 'A function call with this ID is already running.',
      left_the_unit: undefined,
    }
    show('s1', [exchange])
    render(VoiceRecord, { sessionId: 's1' })
    const message = screen.getByTestId('voice-message')
    expect(message.textContent).toContain('A function call with this ID is already running.')
    expect(message.textContent).toContain('Did the release ship?')
  })

  // Each kind of row shows in its exchange: what the room and the voice
  // said, each call with its status, each write with its link and each
  // message with its reply, and a reply that answers no message.
  it('shows each kind of row of an exchange', () => {
    show('s1', [exchangeOfEachKind()])
    render(VoiceRecord, { sessionId: 's1' })

    const [exchange] = within(section()!).getAllByTestId('voice-exchange')
    expect(
      exchange.querySelector('time[datetime="2026-12-02T09:01:04Z"]')?.textContent,
    ).toBeTruthy()
    expect(within(exchange).getByTestId('voice-heard').textContent).toContain('File the notes.')
    const said = within(exchange).getByTestId('voice-said')
    expect(said.textContent).toContain('I filed INFRA-9.')
    expect(within(exchange).getByTestId('voice-held').textContent).toContain('held')
    const uncertain = within(exchange).getByTestId('voice-uncertain')
    expect(uncertain.textContent).toContain('Unconfirmed.')
    expect(uncertain.textContent).toContain('not confirmed heard')
    expect(uncertain.textContent).not.toContain('held')
    const call = within(exchange).getByTestId('voice-call')
    expect(call.textContent).toContain('file_issue')
    expect(call.textContent).toContain('done')

    const write = within(exchange).getByTestId('voice-write')
    expect(write.textContent).toContain('INFRA')
    expect(write.textContent).toContain('Meeting notes')
    expect(
      within(write)
        .getByRole('link', { name: 'https://dispatch.example/issues/INFRA-9' })
        .getAttribute('href'),
    ).toBe('https://dispatch.example/issues/INFRA-9')
    expect(write.textContent).toContain(writeLeft)

    const message = within(exchange).getByTestId('voice-message')
    expect(message.textContent).toContain('session:release-agent')
    expect(message.textContent).toContain('Did the release ship?')
    expect(message.textContent).toContain(messageLeft)
    expect(within(message).getByTestId('voice-reply').textContent).toContain('Shipped at noon.')
    expect(within(message).getByTestId('voice-reply').textContent).toContain('held')

    const replies = within(exchange).getAllByTestId('voice-reply')
    expect(replies.map((reply) => reply.textContent)).toEqual([
      expect.stringContaining('Shipped at noon.'),
      expect.stringContaining('Unrelated news.'),
    ])
    expect(
      within(exchange)
        .getByText(/Unrelated news\./)
        .closest('[data-testid="voice-message"]'),
    ).toBeNull()
  })

  // The unit gives left_the_unit only to a write with a link or a message
  // with an Envoy event id whose status is not held, cancelled, refused,
  // unreachable or error. One without it shows no sentence that it left; the
  // one that left still does.
  it('says only of an act that left the unit that no delete reaches it', () => {
    const exchange = exchangeOfEachKind()
    exchange.writes.push({
      ...exchange.writes[0],
      id: 7,
      act: 'a3',
      status: 'cancelled',
      link: '',
      left_the_unit: undefined,
    })
    exchange.messages[0] = { ...exchange.messages[0], status: 'refused', left_the_unit: undefined }
    show('s1', [exchange])
    render(VoiceRecord, { sessionId: 's1' })

    const [left, cancelled] = screen.getAllByTestId('voice-write')
    expect(left.textContent).toContain(writeLeft)
    expect(cancelled.textContent).toContain('cancelled')
    expect(cancelled.textContent).not.toContain('no delete on the Pi')
    const refused = screen.getByTestId('voice-message')
    expect(refused.textContent).toContain('refused')
    expect(refused.textContent).not.toContain('no delete on the Pi')
    expect(refused.querySelector('.voice-left')).toBeNull()
    expect(cancelled.querySelector('.voice-left')).toBeNull()
  })

  // A link that is not http or https, such as a dispatch:// address, is
  // shown as text and never made a link.
  it('shows a dispatch:// link as text', () => {
    const exchange = exchangeOfEachKind()
    exchange.writes[0].link = 'dispatch://INFRA-9'
    show('s1', [exchange])
    render(VoiceRecord, { sessionId: 's1' })

    const write = screen.getByTestId('voice-write')
    expect(write.textContent).toContain('dispatch://INFRA-9')
    expect(within(write).queryByRole('link')).toBeNull()
  })

  // Every text on the page came from the room, the voice or an agent:
  // markup in it shows as the characters it is, never as elements.
  it('shows markup in any text as text', () => {
    const markup = (words: string) =>
      `<b>${words}</b> & <img src="x" alt="y"><script>alert(1)</script>`
    show('s1', [exchangeOfEachKind(markup)])
    const { container } = render(VoiceRecord, { sessionId: 's1' })

    for (const id of [
      'voice-heard',
      'voice-said',
      'voice-uncertain',
      'voice-write',
      'voice-message',
    ]) {
      for (const row of screen.getAllByTestId(id)) {
        expect(row.textContent).toContain('<b>')
      }
    }
    for (const reply of screen.getAllByTestId('voice-reply')) {
      expect(reply.textContent).toContain('<img src="x" alt="y">')
    }
    expect(container.querySelector('b')).toBeNull()
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('script')).toBeNull()
  })

  // A session the voice had no exchange in, or whose record is not read
  // yet, shows no section.
  it('is hidden for a session with no exchange, or one not read yet', () => {
    show('s1', [])
    render(VoiceRecord, { sessionId: 's1' })
    expect(section()).toBeNull()
    render(VoiceRecord, { sessionId: 's2' })
    expect(section()).toBeNull()
  })

  // A read that failed says so, and keeps the exchanges read before.
  it('says why the record could not be read, and keeps what was read before', () => {
    show('s1', [exchangeOfEachKind()], 'list the voice record: database is locked')
    render(VoiceRecord, { sessionId: 's1' })

    expect(within(section()!).getByRole('alert').textContent).toContain(
      'list the voice record: database is locked',
    )
    expect(within(section()!).getAllByTestId('voice-exchange')).toHaveLength(1)
  })
})
