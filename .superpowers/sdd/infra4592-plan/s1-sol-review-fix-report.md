# S1 Sol review repairs

## Target and review disposition

- Pull request: [235, S1 GPT-Live](https://github.com/sjawhar/ghost-wispr/pull/235).
- Issue: [INFRA-7459, the office voice](https://dispatch.tail12ec1c.ts.net/issues/INFRA-7459).
- Branch: `INFRA-7459-s1-gptlive`.
- Starting head: `f84e0818fc0f21e6d8f93717ce0e0a4f0f5d2907`; the assigned worktree was clean and had no later local driver commit when this repair started.
- Read the review with `gh api repos/sjawhar/ghost-wispr/pulls/235/comments` before editing. Eight comments describe seven distinct findings: the two calibration comments describe the same defect. All seven findings are valid against the starting code.
- Scope stays within S1. No S1-7 engine-setting change, push, pull-request creation, GitHub reply, credential change or subagent was used.

## Findings, failing controls and repairs

### 1. Cancelled owners survive release

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788773781).

`HoldAudio(true)` retained a started ordinary carrier only as `heldSpeech`, while `HoldAudio(false)` cleared that field. Its delayed end callback then matched no accepted owner. The bounded-carrier branch already retained its owner separately.

The new `TestCancelledSpeechEndSurvivesHoldRelease` failed first on the ordinary/release-before-callback case:

```text
cancelled owner 2 delivered 0 end events, want 1
```

The controls cover both carrier types and both callback/release orders. Extending the test to repeat a consumed callback exposed a second problem in the first repair: callback-before-release left a stale entry and emitted two ends. The repair now registers every started cancelled carrier in `endingSpeeches`, and consumes that entry regardless of which ownership branch accepted the callback. The final test requires exactly one end.

### 2. Replacement configuration takes the next wake

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788773790).

`voiceSource.apply` already rebuilds a GPT-Live `*Voice` when its voice model, Responses backend model or provider configuration changes. The loop compared only the engine name, so it could reuse the old conversation indefinitely.

`TestReplacementVoiceTakesTheNextWake` failed first with:

```text
replacement configuration never opened at the next wake
```

A talk now retains the exact `Voice` that opened it. Reuse requires that same instance and recorder session. The test checks replacement at the next wake, preservation of the open exchange, closure of the superseded conversation, and reuse of an unchanged voice. Existing factory tests also passed on the devbox.

### 3. First late words keep the speech's original exchange

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788773801).

`saidFor` found an original exchange only after a transcript fragment had created its speech aggregate. A first fragment arriving after another wake fell back to the new exchange.

`TestFirstLateSpeechWordsKeepTheStartingExchange` failed first with exchange 2 and its capture span instead of exchange 1. Its no-next-wake control passed. `SpeechStarted` now reserves the aggregate in the original exchange before any words arrive. The stored late words retain exchange 1 and its original request span. An empty reservation is not written as a transcript row.

### 4. Separate wake and start calibration windows

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788773812) and [duplicate priority-1 comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788847178).

The wake calibration's cutoff was the start command itself. A valid conservative lower bound for the start sound can precede that command, so the strict cutoff made adjacent calibrations ambiguous. The review supplies the failing `cancel-slow-read` result at this exact head: two failed assertions, `UNKNOWN`, 7 ms cancellation tails and no underruns. [Failing CI evidence](https://github.com/sjawhar/ghost-wispr/actions/runs/47150383931/job/144409890929). This reported failure was not rerun merely to confirm it.

The driver now leaves one second of quiet between calibrations and ends the wake window halfway through that quiet. The start sound's lower capture bound can then remain conservative without entering the wake window. The ambiguity checks, leak checks, cancellation limits and control assertions were not weakened or removed.

### 5. Local holds do not wait for network writes

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788847137).

The loop queued `HoldAudio` behind `Context` and `Answer`, although holding playback is a local operation. A stalled queue could leave playback unheld after the exchange ended.

`TestLocalHoldDoesNotWaitForNetworkQueue` gates the actual talk-operation queue, ends the exchange and checks the conversation's local hold. Before the repair:

```text
local audio remains unheld behind a stalled network operation
```

The loop now applies a hold directly when a conversation exists. If it is still opening, the latest hold is applied when the conversation is installed, before queued network operations start.

### 6. Completed delegations can share playback

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788847153).

The carrier-owner guard prevented a second completed no-call answer from joining an existing carrier when new audio arrived on it. Ending the carrier cleared only the first delegation.

The changed regression first failed with:

```text
Pending after both completed answers' shared playback was dropped = 1, want 0
```

Incoming audible audio now associates completed answer phases with their shared carrier; both clear at its end. The guard remains on dropped/held tail frames, so an old held tail cannot complete another delegation. The existing test that required an audio gap encoded the reported defect and was replaced with natural-end and held-end cases. The incomplete-delegation and held-tail controls remain and passed. The old-owner history lookup now runs only for dropped audio, not on every audible frame.

### 7. Erasure invalidates all open pages

[Review comment](https://github.com/sjawhar/ghost-wispr/pull/235#discussion_r4788847164).

Segment transactions erased voice rows but emitted no record-erasure event. The deleting page invalidated itself; another page could retain those words indefinitely.

Test-first checks established that erasure had no notification, that the hub rejected `voice_record_erased`, and that the frontend retained its old record after that event. A separate private fault copy then removed only the two after-commit notification calls. The real deletion tests failed with:

```text
committed erasure notified [], want [s]
untimed source erasure notified map[], want merged and source pages
```

The store now notifies affected session owners immediately after a successful timed or untimed deletion commit, before later file-erasure or summary work can fail. Startup connects that callback to the hub. `voice_record_erased` carries only the affected session identifier and no words, and is not persisted. Each receiving page immediately discards its cached words, supersedes older reads, then reloads an already-read record. A failed reload cannot restore erased text. Tests cover text deletion, text-and-audio deletion, an untimed merged source, a refused deletion, unrelated-session events and an older in-flight read.

## Changed files

| File | Change |
| --- | --- |
| `internal/voice/gptlive/session.go` | Retain cancelled started owners until end delivery; retire consumed owners; allow completed answers to share audible playback while retaining held-tail guards. |
| `internal/voice/gptlive/session_sol_review_test.go` | Deterministic cancellation callback order, bounded-carrier and duplicate-callback controls. |
| `internal/voice/gptlive/session_repair_test.go` | Replace the required-audio-gap expectation with shared-carrier natural-end and held-end regressions. |
| `internal/voice/loop.go` | Compare exact voice configuration identity; reserve speech ownership at start; apply local holds outside the network-operation queue. |
| `internal/voice/loop_sol_review_test.go` | Configuration replacement/reuse, original request-span ownership and stalled-queue hold regressions. |
| `internal/storage/sqlite.go` | Synchronize the erasure callback's registration and lookup. |
| `internal/storage/voice_record.go` | Register and deliver record-erasure notifications without holding the registration lock during callbacks. |
| `internal/storage/refined_delete.go` | Notify affected owners after both timed and untimed transaction commits. |
| `internal/storage/voice_erasure_event_test.go` | Assert committed erasure is visible inside callbacks, refusals emit nothing, and merged/source pages are notified. |
| `cmd/ghost-wispr/main.go` | Connect store erasures to the live event hub. |
| `internal/server/hub.go` | Admit the record-erasure event. |
| `internal/server/events.go` | Document the event's session-only payload. |
| `internal/server/voice_events_test.go` | Require the erasure event to reach subscribers without words or persistence. |
| `web/src/lib/state.svelte.ts` | Invalidate cached words and older reads before reloading an erased record. |
| `web/src/lib/types.ts` | Add and document the erasure event type. |
| `web/src/lib/__tests__/state.test.ts` | Check cross-page erasure, unrelated-session control, stale read rejection and failed-refresh behavior. |
| `deploy/pi/accept-voice.sh` | Separate calibration playback and comparison boundaries. |
| `docs/pi-setup.md` | Describe the separated calibration windows. |
| `README.md` | Describe record-erasure notification and cache/read invalidation. |

## Verification environment and commands

Go and acceptance-driver checks ran on `sami-devbox`, not the laptop. Private runtime repositories were cloned from a bundle of the starting commit, then received the working changes with `rsync`; `.git` was retained. This prevents driver checks that read git-tracked inputs from inspecting an empty/non-repository copy.

Runtime roots were under `/mnt/nvme/sami/tmp/s1-sol-fixes.UiZw8E22/`: `repo` for package suites and the driver, `control` for the deliberate missing-notification fault, and `final` for the final focused race checks and vet. Every remote Go/driver invocation unset `SSH_CLIENT` and `SSH_CONNECTION`.

### Go negative controls before implementation

```sh
go test -tags kws ./internal/voice ./internal/voice/gptlive \
  -run 'Test(CancelledSpeechEndSurvivesHoldRelease|ReplacementVoiceTakesTheNextWake|FirstLateSpeechWordsKeepTheStartingExchange|LocalHoldDoesNotWaitForNetworkQueue|CompletedDelegationsShareContiguousPlayback)$' -count=1
```

Observed all five intended regression failures, described above. The unchanged-voice, no-next-wake and unaffected cancellation-order controls did not fail.

The erasure tests and hub test were run separately before their implementations. Frontend erasure failed with `expected true to be false` at the immediate-cache-removal assertion. The later missing-notification fault ran against the actual deletion implementations and failed all three applicable deletion cases.

### Package race suites

```sh
go test -race -tags kws ./internal/voice ./internal/voice/gptlive ./internal/storage ./internal/server
```

```text
ok github.com/sjawhar/ghost-wispr/internal/voice         372.211s
ok github.com/sjawhar/ghost-wispr/internal/voice/gptlive  59.831s
ok github.com/sjawhar/ghost-wispr/internal/storage       186.481s
ok github.com/sjawhar/ghost-wispr/internal/server        24.967s
```

These package suites ran before the final callback-retirement assertion and the added natural-end/untimed-source cases. The final focused run below includes those changes.

### Final focused race checks and vet

```sh
go test -race -tags kws ./internal/voice ./internal/voice/gptlive ./internal/storage ./internal/server ./cmd/ghost-wispr \
  -run 'Test(CancelledSpeechEndSurvivesHoldRelease|ReplacementVoiceTakesTheNextWake|FirstLateSpeechWordsKeepTheStartingExchange|LocalHoldDoesNotWaitForNetworkQueue|CompletedDelegationsShareContiguousPlayback|HeldTailDeltasCannotReleaseTheNextDelegation|OneDelegationsSpeechDoesNotReleaseAnother|SegmentErasureNotifiesAfterCommit|UntimedErasureNotifiesMergedAndSourcePages|VoiceEventsGoToWebSocketsOnlyAndHoldNoWords|EachSettingBuildsItsVoice|ThePiConfigCanPickVoiceB|DeleteRefinedTextUsesStoredWordOccurrence|DeleteRefinedAudioSplicesWithFFmpegAndShiftsWords)$' -count=1
go vet -tags kws ./internal/voice ./internal/voice/gptlive ./internal/storage ./internal/server ./cmd/ghost-wispr
```

```text
ok github.com/sjawhar/ghost-wispr/internal/voice         1.947s
ok github.com/sjawhar/ghost-wispr/internal/voice/gptlive  7.170s
ok github.com/sjawhar/ghost-wispr/internal/storage       2.715s
ok github.com/sjawhar/ghost-wispr/internal/server        1.539s
ok github.com/sjawhar/ghost-wispr/cmd/ghost-wispr         3.225s
```

Vet exited 0 with no output.

The first command-package attempt found missing embedded keyword models and static web assets in the fresh runtime copy. This was resolved by building the real frontend, copying its output into `cmd/ghost-wispr/static`, and running the repository's checksum-pinned `bash deploy/sherpa/fetch.sh amd64`. It reported sherpa-onnx v2.0.1 and the pinned GigaSpeech model; the command-package checks then passed. No placeholder embed files or fake model files were used.

### Frontend

```sh
npm test -- src/lib/__tests__/state.test.ts
npm run check
npm test
npm run build
npx eslint src/lib/state.svelte.ts src/lib/types.ts src/lib/__tests__/state.test.ts
npx prettier --check src/lib/state.svelte.ts src/lib/types.ts src/lib/__tests__/state.test.ts
```

Observed results:

- State tests: 1 file, 48 tests passed.
- Svelte/TypeScript: 277 files, 0 errors, 0 warnings.
- Complete frontend suite: 32 files, 545 tests passed.
- Production build: 327 modules transformed; generated the frontend and service-worker assets.
- ESLint: exit 0, no output.
- Prettier: `All matched files use Prettier code style!` The first formatting check identified the new test assertion; formatting was applied before this passing check.

## Review and limits

An inline correctness, reuse and efficiency review was used because the assignment prohibits subagents. It caught and removed stale cancelled-owner retention and an unnecessary history scan on audible frames. No additional feature, fallback or compatibility layer was introduced.

The checks use real loop, session, storage, hub and frontend implementations with controlled transport/audio boundaries. They do not establish physical Pi speaker/microphone behavior or live-vendor behavior; neither was requested for this bounded review repair.

## Acceptance driver and completion boundary

The complete acceptance-driver/control harness was started on the devbox:

```sh
ssh sami-devbox 'env -C /mnt/nvme/sami/tmp/s1-sol-fixes.UiZw8E22/repo -u SSH_CLIENT -u SSH_CONNECTION GW_TEST_JOBS=8 bash deploy/pi/accept_voice_test.sh'
```

At the controller's instruction to commit immediately and not wait for more background work, this command was still running as `bg_3517`, with a 1,800-second deadline. No final driver verdict has been observed, so this report does not claim that the slow-reader, true-ambiguity and leak-control harness passed. The runtime root is retained until that process finishes; the other checks above have completed.

No unresolved code finding is known among the seven reviewed findings. The open verification item is the acceptance harness's final result. No physical Pi or live-provider acceptance result is claimed. GitHub replies and any push remain with the controller.
