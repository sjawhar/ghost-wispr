import { cleanup, render, screen, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it } from 'vitest'
import JoinedAgents from '../JoinedAgents.svelte'
import { appState, resetState } from '../../lib/state.svelte'
import { LeaveReason, type JoinedAgent } from '../../lib/types'

const listening: JoinedAgent = {
  agent: 'agent-1',
  title: 'Agents join a meeting',
  joined_at: '2026-12-26T10:05:00Z',
  left_at: null,
  leave_reason: '',
}

const left: JoinedAgent = {
  agent: 'agent-2',
  title: 'Laptop helper',
  joined_at: '2026-12-26T10:07:00Z',
  left_at: '2026-12-26T10:42:00Z',
  leave_reason: LeaveReason.MeetingEnded,
}

const section = () => screen.queryByRole('region', { name: 'Agents in the meeting' })

function show(sessionId: string, agents: JoinedAgent[], error = '') {
  appState.joinedAgents = new Map([[sessionId, { agents, error }]])
}

describe('JoinedAgents', () => {
  afterEach(resetState)

  // The recorder session's page lists every agent that listened to it, the
  // one still listening and the one that left, with the times and the reason
  // the unit gives.
  it('lists each agent with its title, its join time and its leave', () => {
    show('s1', [listening, left])
    render(JoinedAgents, { sessionId: 's1' })

    const [first, second] = within(section()!).getAllByRole('listitem')
    expect(within(first).getByText('Agents join a meeting')).toBeTruthy()
    expect(first.querySelector('time[datetime="2026-12-26T10:05:00Z"]')?.textContent).toMatch(
      /\d{1,2}:\d{2}/,
    )
    expect(first.textContent).not.toContain('left')
    expect(within(second).getByText('Laptop helper')).toBeTruthy()
    expect(second.querySelector('time[datetime="2026-12-26T10:42:00Z"]')?.textContent).toMatch(
      /\d{1,2}:\d{2}/,
    )
    expect(second.textContent).toContain('meeting ended')
  })

  // The title is empty until the unit's lookup reads one, and a row that
  // names nobody tells the reader nothing.
  it('names an agent with no title by its Envoy session', () => {
    show('s1', [{ ...listening, title: '' }])
    render(JoinedAgents, { sessionId: 's1' })

    expect(within(section()!).getByText('agent-1')).toBeTruthy()
  })

  it('says nothing for a meeting no agent joined, or one not read yet', () => {
    show('s1', [])
    render(JoinedAgents, { sessionId: 's1' })
    expect(section()).toBeNull()
    render(JoinedAgents, { sessionId: 's2' })
    expect(section()).toBeNull()
  })

  // The tab holds the agents of every meeting it read, so a card must list
  // the agents of its own meeting and of no other. Each meeting's card is
  // checked, so a card that reads one fixed entry of the tab fails one check.
  it('lists only the agents of its own meeting', () => {
    appState.joinedAgents = new Map([
      ['s1', { agents: [listening], error: '' }],
      ['s2', { agents: [left], error: '' }],
    ])
    const cards: [sessionId: string, title: string][] = [
      ['s1', 'Agents join a meeting'],
      ['s2', 'Laptop helper'],
    ]
    for (const [sessionId, title] of cards) {
      render(JoinedAgents, { sessionId })
      const rows = within(section()!).getAllByRole('listitem')
      expect(rows, `the card of ${sessionId}`).toHaveLength(1)
      expect(within(rows[0]).getByText(title)).toBeTruthy()
      cleanup()
    }
  })

  it('says why the agents could not be read', () => {
    show('s1', [], 'get session: not found')
    render(JoinedAgents, { sessionId: 's1' })

    expect(within(section()!).getByRole('alert').textContent).toContain('get session: not found')
  })

  // An agent that leaves and joins the same meeting again has two rows with
  // one Envoy session id, which a list keyed by that id alone refuses.
  it('lists both joins of an agent that joined the same meeting twice', () => {
    show('s1', [
      { ...listening, left_at: '2026-12-26T10:20:00Z', leave_reason: LeaveReason.Message },
      { ...listening, joined_at: '2026-12-26T10:30:00Z' },
    ])
    render(JoinedAgents, { sessionId: 's1' })

    expect(within(section()!).getAllByRole('listitem')).toHaveLength(2)
  })
})
