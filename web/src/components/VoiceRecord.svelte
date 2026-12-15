<script lang="ts">
  import { appState } from '../lib/state.svelte'
  import type { VoiceReply } from '../lib/types'
  import SafeLink from './SafeLink.svelte'

  // The session whose meeting voice record this lists, with the sessions
  // merged into it.
  let { sessionId }: { sessionId: string } = $props()

  const record = $derived(appState.voiceRecord.get(sessionId))

  function clock(at: string): string {
    return new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  }
</script>

{#snippet reply(reply: VoiceReply)}
  <p class="voice-reply" data-testid="voice-reply">
    <span class="voice-who">Reply</span>
    <time datetime={reply.at}>{clock(reply.at)}</time>
    <span class="voice-text">{reply.text}</span>
    {#if reply.held}<span class="voice-held">held</span>{/if}
  </p>
{/snippet}

{#if record && (record.exchanges.length > 0 || record.error)}
  <section class="voice-record" aria-label="Voice record">
    <div class="section-header">
      <span class="section-label">Voice record</span>
    </div>
    {#if record.error}
      <p class="voice-record-error" role="alert">
        The voice record could not be read: {record.error}
      </p>
    {/if}
    <ol class="voice-exchanges">
      {#each record.exchanges as exchange (`${exchange.session_id}/${exchange.exchange}`)}
        <li class="voice-exchange" data-testid="voice-exchange">
          <p class="voice-exchange-time">
            <time datetime={exchange.at}>{clock(exchange.at)}</time>
          </p>
          {#each exchange.heard as words (words.id)}
            <p class="voice-line" data-testid="voice-heard">
              <span class="voice-who">Room</span>
              <span class="voice-text">{words.text}</span>
            </p>
          {/each}
          {#each exchange.said as words (words.id)}
            <p class="voice-line" data-testid="voice-said">
              <span class="voice-who">Wispr</span>
              <span class="voice-text">{words.text}</span>
            </p>
          {/each}
          {#each exchange.held as words (words.id)}
            <p class="voice-line" data-testid="voice-held">
              <span class="voice-who">Wispr</span>
              <span class="voice-text">{words.text}</span>
              <span class="voice-held">{words.held ? 'held' : 'held, not played'}</span>
            </p>
          {/each}
          {#each exchange.uncertain ?? [] as words (words.id)}
            <p class="voice-line" data-testid="voice-uncertain">
              <span class="voice-who">Wispr</span>
              <span class="voice-text">{words.text}</span>
              <span class="voice-held"
                >{words.pending ? 'not confirmed heard yet' : 'not confirmed heard'}</span
              >
            </p>
          {/each}
          {#if exchange.calls.length > 0}
            <ul class="voice-calls" aria-label="Calls">
              {#each exchange.calls as call (call.id)}
                <li class="voice-call" data-testid="voice-call">
                  <code>{call.name}</code>
                  <span class={`voice-status ${call.status}`}>{call.status}</span>
                </li>
              {/each}
            </ul>
          {/if}
          {#each exchange.writes as write (write.id)}
            <div class="voice-act" data-testid="voice-write">
              <p class="voice-act-head">
                <span class="voice-who">Write {write.act}</span>
                <code>{write.name}</code>
                {#if write.target}<span class="voice-target">{write.target}</span>{/if}
                <span class={`voice-status ${write.status}`}>{write.status}</span>
                {#if write.reason}<span class="voice-reason">{write.reason}</span>{/if}
              </p>
              {#if write.link}
                <p class="voice-act-link">
                  <SafeLink href={write.link}>{write.link}</SafeLink>
                </p>
              {/if}
              {#if write.text}<p class="voice-act-text">{write.text}</p>{/if}
              {#if write.left_the_unit}<p class="voice-left">{write.left_the_unit}</p>{/if}
            </div>
          {/each}
          {#each exchange.messages as message (message.id)}
            <div class="voice-act" data-testid="voice-message">
              <p class="voice-act-head">
                <span class="voice-who">Message {message.act}</span>
                <code>{message.name}</code>
                {#if message.target}<span class="voice-target">to {message.target}</span>{/if}
                <span class={`voice-status ${message.status}`}>{message.status}</span>
                {#if message.reason}<span class="voice-reason">{message.reason}</span>{/if}
              </p>
              {#if message.text}<p class="voice-act-text">{message.text}</p>{/if}
              {#if message.left_the_unit}<p class="voice-left">{message.left_the_unit}</p>{/if}
              {#each message.replies as answer (answer.id)}
                {@render reply(answer)}
              {/each}
            </div>
          {/each}
          {#each exchange.replies as answer (answer.id)}
            {@render reply(answer)}
          {/each}
        </li>
      {/each}
    </ol>
  </section>
{/if}

<style>
  .voice-record {
    margin-top: 0.55rem;
  }

  .voice-record-error {
    margin: 0.25rem 0;
    font-size: 0.8rem;
    color: var(--danger);
  }

  .voice-exchanges {
    list-style: none;
    margin: 0.25rem 0 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }

  .voice-exchange {
    border: 1px solid var(--line);
    border-radius: 0.4rem;
    padding: 0.5rem 0.6rem;
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
  }

  .voice-exchange-time,
  .voice-line,
  .voice-act-head,
  .voice-act-link,
  .voice-act-text,
  .voice-left,
  .voice-reply {
    margin: 0;
  }

  .voice-exchange-time {
    font-size: 0.75rem;
    color: var(--muted);
  }

  .voice-line,
  .voice-reply,
  .voice-act-text {
    font-size: 0.85rem;
  }

  /* What a person, the voice or an agent said, as said: line breaks kept. */
  .voice-text,
  .voice-act-text {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .voice-who {
    font-weight: 600;
    margin-right: 0.35rem;
  }

  .voice-calls {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem 0.75rem;
    font-size: 0.75rem;
  }

  .voice-act {
    border-left: 2px solid var(--line);
    padding-left: 0.5rem;
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }

  .voice-act-head {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.4rem;
    font-size: 0.8rem;
  }

  .voice-target,
  .voice-act-link {
    font-size: 0.8rem;
    overflow-wrap: anywhere;
  }

  /* A write's https link, coloured as the summary's links are. */
  .voice-act-link :global(a) {
    color: var(--accent);
  }

  .voice-left {
    font-size: 0.75rem;
    color: var(--muted);
  }

  .voice-reply time {
    margin-right: 0.35rem;
    font-size: 0.75rem;
    color: var(--muted);
  }

  .voice-status,
  .voice-held {
    font-size: 0.65rem;
    padding: 0.1rem 0.4rem;
    border-radius: 1rem;
    text-transform: uppercase;
    font-weight: 600;
    letter-spacing: 0.02em;
    background: var(--surface-hover);
    color: var(--muted);
  }

  .voice-held {
    margin-left: 0.35rem;
    background: var(--warning-soft);
    color: var(--warning);
  }

  .voice-status.ok,
  .voice-status.done,
  .voice-status.sent {
    background: var(--success-soft);
    color: var(--success);
  }

  .voice-status.error,
  .voice-status.refused,
  .voice-status.unreachable {
    background: var(--danger-soft);
    color: var(--danger);
  }
</style>
