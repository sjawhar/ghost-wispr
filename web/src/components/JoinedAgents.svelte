<script lang="ts">
  import { appState } from '../lib/state.svelte'

  // The recorder session whose agents this lists: those that listen to it and
  // those that listened and have left.
  let { sessionId }: { sessionId: string } = $props()

  const joined = $derived(appState.joinedAgents.get(sessionId))

  function clock(at: string): string {
    return new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  }

  // The reason the unit gives for a leave, after the time it left; a leave the
  // unit gives no reason for says only when it was.
  function why(reason: string): string {
    return reason ? `, ${reason}` : ''
  }
</script>

{#if joined && (joined.agents.length > 0 || joined.error)}
  <section class="joined-agents" aria-label="Agents in the meeting">
    <div class="section-header">
      <span class="section-label">Agents in the meeting</span>
    </div>
    {#if joined.error}
      <p class="joined-agents-error" role="alert">The agents could not be read: {joined.error}</p>
    {/if}
    <ul class="joined-agent-list">
      <!-- An agent that leaves and joins the same meeting again has two rows
      with one Envoy session id, so the join time is part of the key. -->
      {#each joined.agents as agent (`${agent.agent}/${agent.joined_at}`)}
        <li class="joined-agent">
          <!-- The title is empty until the unit has read one, and a row that
          names nobody tells the reader nothing. -->
          <span class="joined-agent-title">{agent.title || agent.agent}</span>
          <span class="joined-agent-time">
            joined <time datetime={agent.joined_at}>{clock(agent.joined_at)}</time>
          </span>
          {#if agent.left_at}
            <span class="joined-agent-time">
              left <time datetime={agent.left_at}>{clock(agent.left_at)}</time>{why(
                agent.leave_reason,
              )}
            </span>
          {/if}
        </li>
      {/each}
    </ul>
  </section>
{/if}

<style>
  .joined-agents {
    margin-top: 0.55rem;
  }

  .joined-agents-error {
    margin: 0.25rem 0;
    font-size: 0.8rem;
    color: var(--danger);
  }

  .joined-agent-list {
    list-style: none;
    margin: 0.25rem 0 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
  }

  .joined-agent {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.5rem;
    font-size: 0.85rem;
  }

  .joined-agent-title {
    overflow-wrap: anywhere;
  }

  .joined-agent-time {
    font-size: 0.75rem;
    color: var(--muted);
  }
</style>
