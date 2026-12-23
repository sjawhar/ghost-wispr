<!--
A meeting in the history: its name, its time span, the issues it is about and
where its notes stand; once opened, its notes as the unit writes them for its
page, Drive and Dispatch; and under it its sessions that the history shows,
each as sessionCard renders it.
-->
<script lang="ts">
  import type { Snippet } from 'svelte'
  import SummaryMarkdown from './SummaryMarkdown.svelte'
  import { appState, loadMeetingNotes } from '../lib/state.svelte'
  import {
    SummaryStatus,
    type Meeting,
    type MeetingDetail,
    type SessionSummary,
  } from '../lib/types'

  let {
    meeting,
    sessions = [],
    sessionCard,
  }: {
    meeting: Meeting
    sessions?: SessionSummary[]
    sessionCard?: Snippet<[SessionSummary]>
  } = $props()

  let open = $state(false)
  const read = $derived(appState.meetingNotes.get(meeting.id))
  // The read of the notes is the newer, once there is one.
  const shown: Meeting = $derived(read?.detail ?? meeting)
  // With no title, a meeting is named as its notes name it: by its UTC date.
  const name = $derived(
    shown.title || `Meeting of ${new Date(shown.start_at).toISOString().slice(0, 10)}`,
  )

  function clock(at: string): string {
    return new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  }

  // What the card says of notes it has no text of, or failed to make. A
  // version with no notes was emptied by a deletion; completed with none,
  // the meeting had no words to make notes of.
  function notesState(detail: MeetingDetail): string[] {
    if (detail.notes === null && detail.notes_status === SummaryStatus.Completed) {
      return ['The meeting has no words to make notes of.']
    }
    const said: string[] = []
    if (detail.notes === null && detail.notes_version > 0) {
      said.push('A deletion emptied these notes; the next version replaces them once it is made.')
    } else if (detail.notes === null && detail.notes_status !== SummaryStatus.Failed) {
      said.push(
        detail.end_at
          ? 'The notes are not made yet.'
          : 'The meeting is still going on; its notes are made once it ends.',
      )
    }
    if (detail.notes_status === SummaryStatus.Failed) {
      said.push('Making the notes failed; the unit tries again later.')
    }
    return said
  }

  // The notes as the unit writes them, without their first heading: the
  // card names the meeting already.
  function notesBody(markdown: string): string {
    return markdown.replace(/^# [^\n]*\n+/, '')
  }

  // Each opening reads the notes again: no event tells the page of a new
  // version.
  function toggle(): void {
    open = !open
    if (open) {
      void loadMeetingNotes(meeting.id)
    }
  }
</script>

<section class="meeting-group" aria-label={shown.title ? `Meeting: ${shown.title}` : name}>
  <article class="session-card meeting-card">
    <div class="meeting-header">
      <div>
        <h4>
          <button type="button" class="meeting-toggle" aria-expanded={open} onclick={toggle}>
            {name}
          </button>
        </h4>
        <p class="session-duration">
          <time datetime={shown.start_at}>{clock(shown.start_at)}</time>{#if shown.end_at}
            - <time datetime={shown.end_at}>{clock(shown.end_at)}</time>{:else}, still going on{/if}
        </p>
        {#if shown.issues.length > 0}
          <p class="meeting-issues">
            Issues:
            {#each shown.issues as issue (issue.key)}
              <span class="meeting-issue">{issue.key}</span>
            {/each}
          </p>
        {/if}
      </div>
      <span class={`summary-badge ${shown.notes_status}`}>Notes: {shown.notes_status}</span>
    </div>

    {#if open}
      <div class="session-details">
        {#if read?.error}
          <p class="meeting-notes-error" role="alert">The notes could not be read: {read.error}</p>
        {/if}
        {#if read?.detail}
          {#each notesState(read.detail) as line (line)}
            <p class="summary-preview" role="status">{line}</p>
          {/each}
          {#if read.detail.notes}
            <div class="summary-markdown prose">
              <SummaryMarkdown source={notesBody(read.detail.notes_markdown)} />
            </div>
          {/if}
        {:else if !read?.error}
          <p class="summary-preview">Loading the notes...</p>
        {/if}
      </div>
    {/if}
  </article>

  {#if sessionCard && sessions.length > 0}
    <div class="card-stack meeting-sessions">
      {#each sessions as session (session.id)}
        {@render sessionCard(session)}
      {/each}
    </div>
  {/if}
</section>

<style>
  .meeting-group {
    display: grid;
    gap: 0.35rem;
    border-left: 3px solid var(--accent);
    padding-left: 0.5rem;
  }

  .meeting-header {
    position: relative;
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 0.5rem;
    padding: 0.55rem 0.65rem;
  }

  .meeting-header h4 {
    margin: 0;
    font-family: var(--font-sans);
    font-size: 0.875rem;
    font-weight: 600;
  }

  .meeting-toggle {
    background: none;
    border: none;
    padding: 0;
    font: inherit;
    color: inherit;
    text-align: left;
    cursor: pointer;
  }

  /* The whole header opens the card, as a session card's does. */
  .meeting-toggle::after {
    content: '';
    position: absolute;
    inset: 0;
  }

  .meeting-issues {
    margin: 0.15rem 0 0;
    color: var(--muted);
    font-size: 0.7rem;
  }

  .meeting-issue {
    font-weight: 600;
    color: var(--ink);
  }

  .meeting-notes-error {
    margin: 0 0 0.5rem;
    font-size: 0.8rem;
    color: var(--danger);
  }

  .meeting-sessions {
    margin-left: 0.5rem;
  }
</style>
