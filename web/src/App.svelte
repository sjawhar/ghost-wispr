<script lang="ts">
  import { onDestroy, onMount } from 'svelte'
  import CallBanner from './components/CallBanner.svelte'
  import ConsentRule from './components/ConsentRule.svelte'
  import Controls from './components/Controls.svelte'
  import SettingsPage from './components/SettingsPage.svelte'
  import LivePanel from './components/LivePanel.svelte'
  import SessionList from './components/SessionList.svelte'
  import StatusBanner from './components/StatusBanner.svelte'
  import SystemStatus from './components/SystemStatus.svelte'
  import LogViewer from './components/LogViewer.svelte'
  import { filterVisibleWarnings } from './lib/warnings'
  import {
    appState,
    applySegmentDeletion,
    beginSessionDetailRequest,
    loadJoinedAgents,
    loadMeetings,
    loadVoiceRecord,
    loadVoiceTasks,
    removeSession,
    setCall,
    setCapturing,
    setCaptureState,
    setDates,
    setLiveSegmentsForSession,
    setNotices,
    setPaused,
    setPresets,
    setSessionDetailIfCurrent,
    setSessionsForDate,
    setWarnings,
  } from './lib/state.svelte'
  import {
    RequestError,
    closeMicrophone,
    endSession,
    fetchDates,
    fetchPresets,
    fetchSession,
    fetchSessions,
    fetchStatus,
    pauseRecording,
    resummarize,
    resumeRecording,
    deleteSession,
    mergeSessions,
    startSession,
    stopCurrentSession,
  } from './lib/api'
  import { fetchConfig } from './lib/config-api'
  import { configState, setConfig } from './lib/config.svelte'
  import { connect, disconnect } from './lib/ws.svelte'

  let expandedSessionId = $state('')
  let loadingError = $state('')
  let currentView = $state<'main' | 'settings'>('main')

  const visibleWarnings = $derived(filterVisibleWarnings(appState.warnings))

  // A date's sessions, and beside them its meetings, whose read never holds
  // the sessions back.
  async function loadDate(date: string): Promise<void> {
    if (appState.sessionsByDate.has(date)) {
      return
    }

    void loadMeetings(date)
    const sessions = await fetchSessions(date)
    setSessionsForDate(date, sessions)
  }

  // The session's page: its detail and, beside it, its voice record, its
  // questions to agents and its joined agents, whose reads never hold the
  // detail back.
  async function fetchAndStoreSession(id: string): Promise<void> {
    const requestVersion = beginSessionDetailRequest(id)
    void loadVoiceRecord(id)
    void loadVoiceTasks(id)
    void loadJoinedAgents(id)
    const detail = await fetchSession(id)
    setSessionDetailIfCurrent(detail, requestVersion)
  }

  async function loadSession(id: string): Promise<void> {
    if (appState.sessionDetails.has(id)) {
      return
    }

    await fetchAndStoreSession(id)
  }

  async function togglePause(): Promise<void> {
    if (appState.paused) {
      await resumeRecording()
      // The microphone comes back a moment later; its mic status event, or the
      // next status poll, sets capturing.
      setPaused(false)
      setCaptureState('resuming')
      return
    }

    await pauseRecording()
    setPaused(true)
    setCapturing(false)
    await refreshCaptureState()
  }

  // closeMicrophone closes the microphone from every state (POST /api/close).
  async function closeMic(): Promise<void> {
    await closeMicrophone()
    setPaused(true)
    setCapturing(false)
    setCaptureState('paused')
  }

  // refreshCaptureState reads which pause the unit is in: listening or closed.
  async function refreshCaptureState(): Promise<void> {
    const status = await fetchStatus()
    setPaused(status.paused)
    setCaptureState(status.capture_state)
  }

  async function handleStartSession(): Promise<void> {
    await startSession()
  }

  async function handleStopSession(): Promise<void> {
    await stopCurrentSession()
  }

  async function handleResummarize(sessionId: string, preset: string): Promise<void> {
    await resummarize(sessionId, preset)
  }

  function onToggleSession(id: string): void {
    expandedSessionId = expandedSessionId === id ? '' : id
    if (expandedSessionId) {
      void loadSession(expandedSessionId)
    }
  }

  async function handleDeleteSession(id: string): Promise<void> {
    await deleteSession(id)
    removeSession(id)
  }

  // A merge moves sessions between meetings, and it or a deletion empties
  // their meeting's notes: the date's meetings are read again with them.
  async function refreshSessionList(sessionIds: readonly string[]): Promise<void> {
    for (const [date, sessions] of appState.sessionsByDate) {
      if (sessions.some((session) => sessionIds.includes(session.id))) {
        void loadMeetings(date)
        setSessionsForDate(date, await fetchSessions(date))
      }
    }
  }

  async function handleRefreshSession(id: string): Promise<void> {
    await refreshSessionList([id])
    try {
      await fetchAndStoreSession(id)
    } catch (error) {
      if (!(error instanceof RequestError && error.status === 404)) {
        throw error
      }
      removeSession(id)
    }
  }

  function handleSegmentDeleted(sessionID: string, segmentID: number): void {
    applySegmentDeletion(sessionID, segmentID)
  }

  async function handleMerge(sessionIds: string[]): Promise<void> {
    await mergeSessions(sessionIds)
    await refreshSessionList(sessionIds)
  }

  // The configuration, with the recording rules, loads apart from the page's
  // other requests, and a failed load is tried again with each status poll,
  // so one request that fails while the unit restarts does not hide the rules
  // until a reload.
  async function loadConfig(): Promise<void> {
    try {
      setConfig(await fetchConfig())
    } catch {
      // The next status poll tries again.
    }
  }

  onMount(() => {
    connect()

    let mounted = true
    void loadConfig()
    const bootstrap = async () => {
      try {
        const [status, dates, presets] = await Promise.all([
          fetchStatus(),
          fetchDates(),
          fetchPresets(),
        ])
        if (!mounted) {
          return
        }

        setPaused(status.paused)
        setCaptureState(status.capture_state)
        setCapturing(status.capturing)
        setWarnings(status.warnings)
        setNotices(status.notices ?? [])
        setCall(status.call)
        setDates(dates)
        setPresets(presets)

        // Restore active session's live transcript if one exists
        if (status.active_session_id) {
          appState.activeSessionId = status.active_session_id
          appState.activeSessionStartedAt = Date.parse(status.active_session_started_at)
          setLiveSegmentsForSession(status.active_session_id, [])

          try {
            const requestVersion = beginSessionDetailRequest(status.active_session_id)
            void loadVoiceRecord(status.active_session_id)
            void loadVoiceTasks(status.active_session_id)
            void loadJoinedAgents(status.active_session_id)
            const detail = await fetchSession(status.active_session_id)
            if (setSessionDetailIfCurrent(detail, requestVersion)) {
              setLiveSegmentsForSession(
                status.active_session_id,
                detail.segments.map((seg) => ({
                  type: 'live_transcript' as const,
                  version: 1,
                  timestamp: seg.timestamp,
                  session_id: status.active_session_id,
                  speaker: seg.speaker,
                  speaker_name: seg.speaker_name,
                  speaker_name_proposed: seg.speaker_name_proposed,
                  text: seg.text,
                  start_time: seg.start_time,
                  end_time: seg.end_time,
                })),
              )
            }
          } catch {
            // Session may have ended between status and detail fetch — that's OK
          }
        }

        for (const date of dates.slice(0, 3)) {
          await loadDate(date)
        }
      } catch (error) {
        loadingError = error instanceof Error ? error.message : 'Failed to load app data'
      }
    }

    void bootstrap()

    const refreshTimer = setInterval(() => {
      if (configState.config === null) {
        void loadConfig()
      }
      void fetchStatus()
        .then((status) => {
          setPaused(status.paused)
          setCaptureState(status.capture_state)
          setCapturing(status.capturing)
          setWarnings(status.warnings)
          setNotices(status.notices ?? [])
          setCall(status.call)
        })
        .catch((error) => {
          void error
        })
    }, 5000)

    return () => {
      mounted = false
      clearInterval(refreshTimer)
      disconnect()
    }
  })

  onDestroy(() => {
    disconnect()
  })
</script>

<main class="app-shell">
  <SystemStatus />
  <header class="hero">
    <div class="title-wrap">
      <p class="eyebrow">Realtime Transcript Appliance</p>
      <h1>Ghost Wispr</h1>
      <p class="subtitle">Live capture first, session memory second.</p>
    </div>
    <div class="header-actions">
      <ConsentRule rules={configState.config?.recording_rules ?? []} />
      <Controls
        connected={appState.connected}
        paused={appState.paused}
        capturing={appState.capturing}
        captureState={appState.captureState}
        activeSessionId={appState.activeSessionId}
        onToggle={togglePause}
        onClose={closeMic}
        onEndSession={endSession}
        onStartSession={handleStartSession}
        onStopSession={handleStopSession}
      />
      <button
        class="settings-btn"
        type="button"
        title="Settings"
        data-testid="settings-toggle"
        onclick={() => {
          currentView = currentView === 'main' ? 'settings' : 'main'
        }}
      >
        &#9881;
      </button>
    </div>
  </header>

  {#if loadingError}
    <p class="load-error">{loadingError}</p>
  {/if}

  {#if currentView === 'settings'}
    <SettingsPage
      onBack={() => {
        currentView = 'main'
      }}
    />
  {:else}
    <StatusBanner connected={appState.connected} componentStatuses={appState.componentStatuses} />

    {#if visibleWarnings.length > 0}
      <aside class="warnings-banner" data-testid="warnings-banner">
        {#each visibleWarnings as warning (warning)}
          <p class="warning-item">{warning}</p>
        {/each}
      </aside>
    {/if}

    {#if appState.notices.length > 0}
      <aside class="notices-banner" data-testid="notices-banner">
        {#each appState.notices as notice (notice)}
          <p class="notice-item">{notice}</p>
        {/each}
      </aside>
    {/if}

    <CallBanner call={appState.call} />

    <section class="layout">
      <LivePanel
        segments={appState.liveSegments}
        connected={appState.connected}
        activeSessionStartedAt={appState.activeSessionStartedAt}
        interimText={appState.interimText}
        interimSpeaker={appState.interimSpeaker}
      />

      <SessionList
        dates={appState.dates}
        sessionsByDate={appState.sessionsByDate}
        meetingsByDate={appState.meetingsByDate}
        sessionDetails={appState.sessionDetails}
        voiceTasks={appState.voiceTasks}
        presets={appState.presets}
        {expandedSessionId}
        {onToggleSession}
        onLoadDate={loadDate}
        onLoadDetail={loadSession}
        onResummarize={handleResummarize}
        onDelete={handleDeleteSession}
        onMerge={handleMerge}
        onRefreshSession={handleRefreshSession}
        onSegmentDeleted={handleSegmentDeleted}
      />
    </section>
  {/if}

  <LogViewer />
</main>

<style>
  /* Wraps on a narrow screen, so the header stays within it. */
  .header-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.6rem;
  }

  .settings-btn {
    background: none;
    border: 1px solid var(--line);
    border-radius: 0.4rem;
    padding: 0.3rem 0.5rem;
    font-size: 1.15rem;
    cursor: pointer;
    color: var(--muted);
    line-height: 1;
  }

  .settings-btn:hover {
    background: var(--accent-soft);
    color: var(--accent);
  }
</style>
