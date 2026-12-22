import { render, screen } from '@testing-library/svelte'
import { describe, expect, it } from 'vitest'
import LivePanel from '../LivePanel.svelte'

describe('LivePanel', () => {
  it('shows listening state when empty', () => {
    render(LivePanel, {
      segments: [],
      connected: true,
      activeSessionStartedAt: 0,
      interimText: '',
      interimSpeaker: -1,
    })
    expect(screen.getByText('Listening...')).toBeTruthy()
  })

  it('renders transcript segments', () => {
    render(LivePanel, {
      segments: [
        {
          type: 'live_transcript',
          version: 1,
          timestamp: new Date().toISOString(),
          session_id: 's1',
          speaker: 2,
          text: 'Ship it',
          start_time: 0,
          end_time: 1,
        },
      ],
      connected: true,
      activeSessionStartedAt: Date.now(),
      interimText: '',
      interimSpeaker: -1,
    })

    expect(screen.getByText('Speaker 2')).toBeTruthy()
    expect(screen.getByText('Ship it')).toBeTruthy()
  })

  // A segment that carries its speaker's name shows the name, marked when it is
  // only a proposal; one with neither a name nor a number shows Unknown
  // speaker. It fails if the panel shows the number instead of the name, a
  // proposed name as if confirmed, or "Speaker -1".
  it('names each segment by its speaker name first', () => {
    const segment = {
      type: 'live_transcript' as const,
      version: 1,
      timestamp: new Date().toISOString(),
      session_id: 's1',
      start_time: 0,
      end_time: 1,
    }
    render(LivePanel, {
      segments: [
        { ...segment, speaker: 3, speaker_name: 'Sami', text: 'Confirmed words' },
        {
          ...segment,
          speaker: -1,
          speaker_name: 'Aditya',
          speaker_name_proposed: true,
          text: 'Proposed words',
        },
        { ...segment, speaker: -1, text: 'Unnamed words' },
      ],
      connected: true,
      activeSessionStartedAt: Date.now(),
      interimText: '',
      interimSpeaker: -1,
    })

    expect(screen.getByText('Sami')).toBeTruthy()
    expect(screen.getByText('Aditya (proposed)')).toBeTruthy()
    expect(screen.getByText('Unknown speaker')).toBeTruthy()
    expect(screen.queryByText('Speaker 3')).toBeNull()
    expect(screen.queryByText('Speaker -1')).toBeNull()
  })

  it('shows interim text when provided', () => {
    render(LivePanel, {
      segments: [],
      connected: true,
      activeSessionStartedAt: Date.now(),
      interimText: 'being transcribed now',
      interimSpeaker: 0,
    })
    expect(screen.getByText('being transcribed now')).toBeTruthy()
    expect(screen.getByText('Speaker 0')).toBeTruthy()
  })

  it('shows ellipsis for unknown speaker in interim', () => {
    render(LivePanel, {
      segments: [],
      connected: true,
      activeSessionStartedAt: Date.now(),
      interimText: 'some speech',
      interimSpeaker: -1,
    })
    expect(screen.getByText('...')).toBeTruthy()
  })
})
