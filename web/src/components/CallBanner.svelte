<script lang="ts">
  import type { CallStatus } from '../lib/types'

  // GET /api/status's call; undefined from a unit with no call link.
  let { call }: { call: CallStatus | undefined } = $props()

  // What the page says of the call: "In a call" once the call is live (its
  // chat check passed, so the speaker plays it), why calls wait when the
  // call pool's bridge shares no link version with the Pi, while the Pi
  // runs the callfault build, and the rate the bridge counted on the call's
  // audio while it last reported it off, from then until the next call.
  const lines = $derived.by(() => {
    const out: string[] = []
    if (!call) {
      return out
    }
    if (call.state === 'live') {
      out.push('In a call')
    }
    if (call.link === 'version_mismatch') {
      out.push(
        `The call bridge accepts link versions ${(call.link_versions ?? []).join(', ')}, and this Pi accepts ${call.pi_link_versions.join(', ')}. Calls wait for an update.`,
      )
    }
    if (call.build === 'callfault') {
      out.push('A test build runs. Calls wait for the release.')
    }
    if (call.rate_fault) {
      out.push(
        `The call's audio rate is off: ${call.rate_fault.samples_per_second.toLocaleString('en-US')} samples a second`,
      )
    }
    return out
  })
</script>

{#if lines.length > 0}
  <aside class="notices-banner" data-testid="call-banner">
    {#each lines as line (line)}
      <p class="notice-item">{line}</p>
    {/each}
  </aside>
{/if}
