// What a transcript line is labelled with, as the server writes a line
// (transcribe.Segment.SpeakerLine): its speaker's name, marked "(proposed)"
// when the name is only a proposal; else "Speaker N"; else, with no speaker
// number (none was heard, or it was erased), "Unknown speaker".
export function speakerLabel(segment: {
  speaker: number
  speaker_name?: string
  speaker_name_proposed?: boolean
}): string {
  const name = segment.speaker_name?.trim() ?? ''
  if (name !== '') {
    return segment.speaker_name_proposed ? `${name} (proposed)` : name
  }
  return segment.speaker >= 0 ? `Speaker ${segment.speaker}` : 'Unknown speaker'
}

// app.css colours speakers 0 to 3; any other number shows muted.
export function speakerClass(speaker: number): string {
  return speaker >= 0 && speaker <= 3 ? `speaker-${speaker}` : 'speaker--1'
}
