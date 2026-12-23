<script lang="ts">
  import MeetingCard from './MeetingCard.svelte'
  import SessionCard from './SessionCard.svelte'
  import { fetchSearch, requestErrorMessage } from '../lib/api'
  import {
    invalidateVoiceRecord,
    type DateMeetings,
    type SessionVoiceTasks,
  } from '../lib/state.svelte'
  import {
    SessionStatus,
    SummaryStatus,
    RefinementStatus,
    SyncStatus,
    type Meeting,
    type PresetMap,
    type SearchResult,
    type SessionDetailResponse,
    type SessionSummary,
  } from '../lib/types'

  let {
    dates,
    sessionsByDate,
    meetingsByDate,
    sessionDetails,
    voiceTasks,
    presets,
    expandedSessionId,
    onToggleSession,
    onLoadDate,
    onLoadDetail,
    onResummarize,
    onDelete,
    onMerge,
    onRefreshSession,
    onSegmentDeleted,
  }: {
    dates: string[]
    sessionsByDate: Map<string, SessionSummary[]>
    // By date, its meetings, once read.
    meetingsByDate: Map<string, DateMeetings>
    sessionDetails: Map<string, SessionDetailResponse>
    // By session, its questions to agents, once read.
    voiceTasks: Map<string, SessionVoiceTasks>
    presets: PresetMap
    expandedSessionId: string
    onToggleSession: (id: string) => void
    onLoadDate: (date: string) => Promise<void>
    onLoadDetail: (id: string) => Promise<void>
    onResummarize: (sessionId: string, preset: string) => Promise<void>
    onDelete: (id: string) => Promise<void>
    onMerge: (sessionIds: string[]) => Promise<void>
    onRefreshSession: (id: string) => Promise<void>
    onSegmentDeleted: (sessionID: string, segmentID: number) => void
  } = $props()

  let loadedDates = $state(3)
  let showHidden = $state<Record<string, boolean>>({})
  let selectedIds = $state<Set<string>>(new Set())
  // Why the last merge was refused (the API's reason), shown until the next
  // merge or the selection ends.
  let mergeError = $state('')
  let dateFilter = $state('all')
  let statusFilter = $state('all')

  let searchQuery = $state('')
  let searchResults = $state<SearchResult[]>([])
  let isSearching = $state(false)
  let searchError = $state('')
  let searchTimeout: ReturnType<typeof setTimeout> | null = null
  let searchRequestID = 0

  function toggleSelect(id: string) {
    const next = new Set(selectedIds)
    if (next.has(id)) {
      next.delete(id)
    } else {
      next.add(id)
    }
    selectedIds = next
  }

  function exitSelectMode() {
    selectedIds = new Set()
    mergeError = ''
  }

  async function handleMerge() {
    if (selectedIds.size < 2) return
    mergeError = ''
    try {
      await onMerge([...selectedIds])
    } catch (error) {
      mergeError = requestErrorMessage(error)
      return
    }
    exitSelectMode()
  }

  // A deleted segment's words may be in the search results: drop them, and any
  // search still in flight.
  function clearSearch(): void {
    searchRequestID++
    searchQuery = ''
    searchResults = []
    searchError = ''
    isSearching = false
  }

  function handleSegmentDeleted(sessionID: string, segmentID: number): void {
    onSegmentDeleted(sessionID, segmentID)
    clearSearch()
  }

  async function handleSegmentNotFound(sessionID: string, segmentID: number): Promise<boolean> {
    clearSearch()
    // The segment is gone or may be gone (a 404, or a failed delete that may
    // have committed). If it is gone, its deletion erased words from the
    // voice record, whatever the refresh below brings back.
    invalidateVoiceRecord(sessionID)
    try {
      await onRefreshSession(sessionID)
      return false
    } catch {
      onSegmentDeleted(sessionID, segmentID)
      return true
    }
  }

  function isShortSession(session: SessionSummary): boolean {
    if (!session.ended_at) return false
    const durationMs = Date.parse(session.ended_at) - Date.parse(session.started_at)
    const durationMins = durationMs / 60000
    if (durationMins >= 2) return false
    if (!session.summary || session.summary_status !== SummaryStatus.Completed) return true
    const content = session.summary.replace(/^#{1,6}\s+.*$/gm, '').trim()
    return content.length < 50
  }

  // By session, the meeting that holds it, from each date whose meetings were
  // read: a meeting that runs past midnight (UTC) holds sessions of two dates.
  const meetingOfSession = $derived.by(() => {
    const held = new Map<string, Meeting>()
    for (const { meetings } of meetingsByDate.values()) {
      for (const meeting of meetings) {
        for (const id of meeting.session_ids) {
          held.set(id, meeting)
        }
      }
    }
    return held
  })

  type DateEntry = { meeting: Meeting; sessions: SessionSummary[] } | { session: SessionSummary }

  // What date shows, newest first as the sessions are: each meeting of date,
  // and each meeting of another date that holds one of sessions, with its
  // sessions, by the meeting's start; and each session in no meeting.
  function dateEntries(date: string, sessions: SessionSummary[]): DateEntry[] {
    const groups = new Map<string, { meeting: Meeting; sessions: SessionSummary[] }>()
    for (const meeting of meetingsByDate.get(date)?.meetings ?? []) {
      groups.set(meeting.id, { meeting, sessions: [] })
    }
    const entries: { at: number; entry: DateEntry }[] = []
    for (const session of sessions) {
      const meeting = meetingOfSession.get(session.id)
      if (!meeting) {
        entries.push({ at: Date.parse(session.started_at), entry: { session } })
        continue
      }
      const group = groups.get(meeting.id) ?? { meeting, sessions: [] }
      group.sessions.push(session)
      groups.set(meeting.id, group)
    }
    for (const group of groups.values()) {
      entries.push({ at: Date.parse(group.meeting.start_at), entry: group })
    }
    return entries.sort((a, b) => b.at - a.at).map(({ entry }) => entry)
  }

  const visibleDates = $derived.by(() => {
    let filtered = dates
    if (dateFilter === 'today') {
      const today = new Date().toISOString().split('T')[0]
      filtered = dates.filter((d) => d === today)
    } else if (dateFilter === 'week') {
      const weekAgo = new Date()
      weekAgo.setDate(weekAgo.getDate() - 7)
      const weekAgoStr = weekAgo.toISOString().split('T')[0]
      filtered = dates.filter((d) => d >= weekAgoStr)
    }
    return filtered.slice(0, loadedDates)
  })

  const missingVisibleDates = $derived.by(() =>
    visibleDates.filter((date) => !sessionsByDate.has(date)),
  )

  $effect(() => {
    for (const date of missingVisibleDates) {
      void onLoadDate(date)
    }
  })

  $effect(() => {
    const trimmedQuery = searchQuery.trim()
    if (searchTimeout) {
      clearTimeout(searchTimeout)
      searchTimeout = null
    }

    if (!trimmedQuery) {
      searchResults = []
      searchError = ''
      isSearching = false
      return
    }

    isSearching = true
    searchError = ''
    const currentRequestID = ++searchRequestID

    searchTimeout = setTimeout(async () => {
      try {
        const results = await fetchSearch(trimmedQuery)
        if (currentRequestID === searchRequestID) {
          searchResults = results
        }
      } catch (error) {
        if (currentRequestID === searchRequestID) {
          searchResults = []
          searchError = error instanceof Error ? error.message : 'Search failed'
        }
      } finally {
        if (currentRequestID === searchRequestID) {
          isSearching = false
        }
      }
    }, 300)

    return () => {
      if (searchTimeout) {
        clearTimeout(searchTimeout)
        searchTimeout = null
      }
    }
  })

  function headingForDate(date: string): string {
    const target = new Date(`${date}T00:00:00`)
    const today = new Date()
    const todayOnly = new Date(today.getFullYear(), today.getMonth(), today.getDate())
    const delta = Math.floor((todayOnly.getTime() - target.getTime()) / 86400000)
    if (delta === 0) {
      return 'Today'
    }
    if (delta === 1) {
      return 'Yesterday'
    }
    return target.toLocaleDateString([], { month: 'short', day: 'numeric', year: 'numeric' })
  }

  function loadPreviousDates() {
    loadedDates = Math.min(dates.length, loadedDates + 3)
  }

  async function openSearchResult(sessionID: string) {
    await onLoadDetail(sessionID)
    onToggleSession(sessionID)
  }
</script>

{#snippet sessionCard(session: SessionSummary)}
  <SessionCard
    {session}
    detail={sessionDetails.get(session.id)}
    voiceTasks={voiceTasks.get(session.id)}
    expanded={expandedSessionId === session.id}
    {presets}
    selected={selectedIds.has(session.id)}
    onToggle={() => onToggleSession(session.id)}
    onToggleSelect={() => toggleSelect(session.id)}
    {onLoadDetail}
    {onResummarize}
    {onDelete}
    {onRefreshSession}
    onSegmentDeleted={handleSegmentDeleted}
    onSegmentNotFound={handleSegmentNotFound}
  />
{/snippet}

<section class="history-panel" data-testid="history-panel">
  <header class="panel-head">
    <h2>Session History</h2>
    <div class="filter-controls">
      <input
        type="text"
        class="search-input"
        placeholder="Search sessions..."
        bind:value={searchQuery}
        data-testid="search-input"
      />
      <select bind:value={dateFilter} class="filter-select" data-testid="date-filter">
        <option value="all">All Time</option>
        <option value="today">Today</option>
        <option value="week">This Week</option>
      </select>
      <select bind:value={statusFilter} class="filter-select" data-testid="status-filter">
        <option value="all">All Status</option>
        <option value={SessionStatus.Active}>Active</option>
        <option value={SummaryStatus.Completed}>Completed</option>
        <option value={SummaryStatus.Failed}>Failed</option>
      </select>
    </div>
    {#if selectedIds.size > 0}
      <div class="select-controls">
        <span class="selection-count">{selectedIds.size} selected</span>
        {#if selectedIds.size >= 2}
          <button type="button" class="merge-btn" onclick={handleMerge}>Merge</button>
        {/if}
        <button type="button" class="select-action-btn" onclick={exitSelectMode}>Cancel</button>
        {#if mergeError}
          <p class="merge-error" role="alert">Merge refused: {mergeError}</p>
        {/if}
      </div>
    {/if}
  </header>

  {#if searchQuery.trim()}
    <section class="search-results" data-testid="search-results">
      {#if isSearching}
        <p class="search-meta">Searching…</p>
      {:else if searchError}
        <p class="search-meta search-error">{searchError}</p>
      {:else if searchResults.length === 0}
        <p class="search-meta">No results for “{searchQuery.trim()}”.</p>
      {:else}
        <h3>Search Results ({searchResults.length})</h3>
        <ul class="search-list">
          {#each searchResults as result (result.session_id)}
            <li class="search-result-item" data-testid="search-result">
              <button
                type="button"
                class="search-result-link"
                onclick={() => void openSearchResult(result.session_id)}
              >
                {result.title || result.session_id}
              </button>
              <p class="search-snippet">{result.snippet}</p>
            </li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}

  {#if dates.length === 0}
    <div class="empty-state">
      <p>No sessions yet.</p>
      <p>Start speaking and Ghost Wispr will group your transcript automatically.</p>
    </div>
  {/if}

  {#each visibleDates as date (date)}
    {@const allSessions = sessionsByDate.get(date) ?? []}
    {@const statusFilteredSessions = allSessions.filter((s) => {
      if (statusFilter === 'all') return true
      if (statusFilter === SessionStatus.Active) return !s.ended_at
      if (statusFilter === SummaryStatus.Completed)
        return s.summary_status === SummaryStatus.Completed
      if (statusFilter === SummaryStatus.Failed) {
        return (
          s.summary_status === SummaryStatus.Failed ||
          s.sync_status === SyncStatus.Failed ||
          s.refinement_status === RefinementStatus.Failed
        )
      }
      return true
    })}
    {@const hiddenCount = showHidden[date]
      ? 0
      : statusFilteredSessions.filter(isShortSession).length}
    {@const visibleSessions = showHidden[date]
      ? statusFilteredSessions
      : statusFilteredSessions.filter((s) => !isShortSession(s))}
    {@const dateMeetings = meetingsByDate.get(date)}
    {@const entries = dateEntries(date, visibleSessions)}
    <section class="date-group">
      <h3>{headingForDate(date)}</h3>

      {#if dateMeetings?.error}
        <p class="meetings-error" role="alert">
          The meetings of this date could not be read: {dateMeetings.error}
        </p>
      {/if}

      {#if allSessions.length > 0}
        {#if entries.length > 0}
          <div class="card-stack">
            {#each entries as entry ('meeting' in entry ? `meeting:${entry.meeting.id}` : `session:${entry.session.id}`)}
              {#if 'meeting' in entry}
                <MeetingCard meeting={entry.meeting} sessions={entry.sessions} {sessionCard} />
              {:else}
                {@render sessionCard(entry.session)}
              {/if}
            {/each}
          </div>
        {/if}

        {#if hiddenCount > 0}
          <button
            type="button"
            class="show-hidden"
            onclick={() => (showHidden = { ...showHidden, [date]: true })}
          >
            {hiddenCount} short session{hiddenCount > 1 ? 's' : ''} hidden
          </button>
        {/if}
      {:else}
        <p class="date-loading">Loading {date}...</p>
      {/if}
    </section>
  {/each}

  {#if loadedDates < dates.length}
    <button type="button" class="load-more" onclick={loadPreviousDates}>Load previous</button>
  {/if}
</section>

<style>
  /* Wraps on a narrow screen, so the search and filters stay within it. */
  .filter-controls {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
    margin-top: 0.5rem;
    align-items: center;
  }

  .search-input {
    flex: 1;
    padding: 0.25rem 0.5rem;
    border: 1px solid var(--line);
    border-radius: 4px;
    background: var(--surface);
    color: var(--text);
    font-size: 0.875rem;
  }

  .filter-select {
    padding: 0.25rem 0.5rem;
    border: 1px solid var(--line);
    border-radius: 4px;
    background: var(--surface);
    color: var(--text);
    font-size: 0.875rem;
  }

  .search-results {
    margin: 0.75rem 0 0.25rem;
    padding: 0.65rem;
    border: 1px solid var(--line);
    border-radius: 6px;
    background: var(--surface);
  }

  .search-results h3 {
    margin: 0 0 0.35rem;
    font-size: 0.9rem;
  }

  .search-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: grid;
    gap: 0.45rem;
  }

  .search-result-item {
    border-top: 1px dashed var(--line);
    padding-top: 0.45rem;
  }

  .search-result-item:first-child {
    border-top: none;
    padding-top: 0;
  }

  .search-result-link {
    background: none;
    border: none;
    color: var(--accent);
    cursor: pointer;
    font: inherit;
    font-weight: 600;
    padding: 0;
    text-align: left;
  }

  .search-snippet {
    margin: 0.25rem 0 0;
    color: var(--muted);
    font-size: 0.85rem;
    line-height: 1.35;
  }

  .search-snippet :global(mark) {
    background: color-mix(in srgb, var(--accent) 24%, transparent);
    color: var(--text);
    border-radius: 2px;
    padding: 0 0.1rem;
  }

  .search-meta {
    margin: 0;
    color: var(--muted);
    font-size: 0.86rem;
  }

  .search-error,
  .merge-error,
  .meetings-error {
    color: var(--danger, #dc2626);
  }

  .meetings-error {
    margin: 0 0 0.4rem;
    font-size: 0.82rem;
  }
</style>
