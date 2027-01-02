# Ghost Wispr

Always-on transcription appliance. Listens to your microphone, detects speech, and produces timestamped transcripts with session history, audio playback, and AI-generated summaries.

![Ghost Wispr overview](docs/screenshots/overview.png)

## What it does

Ghost Wispr runs as a background service on a machine with a microphone (e.g. a Raspberry Pi in a meeting room). It captures audio continuously, detects silence gaps to split recordings into sessions, sends audio to Deepgram for real-time transcription, and stores everything locally in SQLite.

When a session ends, it optionally generates a summary with a language model of any provider it is configured for ([Model providers](#model-providers)) and can sync audio files to Google Drive.

The web UI shows live transcription on the left and session history on the right. Click any past session to expand its full transcript and play back audio.

A summary whose model answers with no words (an empty summary, or only punctuation such as `...`) is not stored: Ghost Wispr asks again, and if every attempt answers so, the summary fails. The session keeps its last good summary, and its card shows why the summary failed and a "Retry summary" button. While a summary is being made, the card says so.

![Expanded session with transcript and audio](docs/screenshots/session-expanded.png)

## Architecture

```
Microphone → Deepgram WebSocket → Session Manager → SQLite
                                       ↓
                                  Audio Recorder (MP3)
                                       ↓
                                  WebSocket Hub → Browser
```

**Backend** (Go):
- `cmd/ghost-wispr/main.go` — entry point, microphone/Deepgram orchestration
- `internal/session/` — silence-based session detection and lifecycle management
- `internal/audio/` — PCM recording, saved as MP3 (a test session's as WAV)
- `internal/storage/` — SQLite persistence (WAL mode)
- `internal/server/` — HTTP API, WebSocket event hub, SPA serving
- `internal/summary/` — session summaries
- `internal/config/` — settings, and the model providers each role names; `internal/providers/` — how Ghost Wispr signs in to each provider, and its check
- `internal/gdrive/` — Google Drive sync (optional)
- `internal/voice/` — the meeting voice: the exchange loop, the room-audio tap, the chimes; `internal/voice/gptlive/` is GPT-Live, `internal/voice/dgagent/` the Deepgram voice, `internal/voice/tools/` their shared functions; `internal/tts/` — the text-to-speech engines
- `internal/wake/transcript/` — the wake phrase on the live transcript
- `internal/dispatch/`, `internal/envoy/` — the Dispatch client and the unit's Envoy session
- `cmd/ghost-wispr-bridge/` — the call bridge, which runs beside the Attendee meeting bot in a cloud instance (mode `bridge`), and the watcher, which starts and stops that instance from the bot's calendar (mode `watch`); its `callfault` build is the test instance's
- `internal/call/` — the link between the call bridge and the unit: audio frames, control messages, link versions; `internal/calendar/` — which calendar events bring the bot, and when
- `tools/callprobe/` — the measuring tool for a test call: delay, echo and the link's ping times

**Frontend** (Svelte 5):
- PWA with offline support
- Real-time transcript updates via WebSocket
- Session history grouped by date
- Audio playback with seek-to-segment

## Requirements

- Go 1.26+
- Node.js 22+
- A USB or built-in microphone (PortAudio)
- A key or sign-in for each model provider you use ([Model providers](#model-providers)): with
  `ghost-wispr.yaml.example`, a Deepgram API key (for transcription) and an OpenAI API key (for summaries)

### System dependencies

PortAudio is required for microphone access, and ALSA's library for the speaker on Linux
(`portaudio19-dev` depends on `libasound2-dev`):

```bash
# Debian/Ubuntu/Raspberry Pi
sudo apt-get install portaudio19-dev libasound2-dev

# macOS
brew install portaudio
```

## Setup

```bash
# Clone
git clone https://github.com/sjawhar/ghost-wispr.git
cd ghost-wispr

# Configure
cp .env.example .env
# Edit .env with your API keys

# Build
make build

# Run
source .env && ./ghost-wispr
```

The web UI is available at `http://localhost:8080`.

## Configuration

Settings live in `ghost-wispr.yaml`, the release config (see `ghost-wispr.yaml.example`). Environment variables with the `GHOST_WISPR_` prefix override them, and a model provider's key is read only from the environment variable its `auth.env` names ([Model providers](#model-providers)). See `.env.example` for the full list.

The settings page saves its changes in the local settings file, `ghost-wispr.local.yaml`, beside `ghost-wispr.yaml`. For `GHOST_WISPR_CONFIG=/srv/unit.yaml`, the file is `/srv/unit.local.yaml`. Ghost Wispr reads that file over the release config: a map merges key by key, and any other value, a list too, replaces the release value. A save writes only the settings it changes, into the file as it is: settings saved before stay. A setting saved back to the release config's value leaves the file, and the file goes when no setting is left. A summary preset is a map too: a save writes only the preset fields it changed, so a new release config can still change the preset's other fields. A preset deleted on the page stays deleted, the built-in `default` preset too. A save never writes `ghost-wispr.yaml`, so a new release config keeps the saved settings. A save never writes a value that an environment variable gives, such as `GHOST_WISPR_JABRA_MUTE_BUTTON` in `.env`: the variable applies while it is set, and once it is removed, the saved setting or the release config's applies. To remove the saved settings, delete `ghost-wispr.local.yaml` and restart Ghost Wispr.

In `ghost-wispr.local.yaml`, `null` deletes an entry of `providers`, of `summarization.presets` or of a provider's `labels`. A `null` on another setting, such as `voice: null`, is an error. When Ghost Wispr cannot read or parse `ghost-wispr.local.yaml`, or a value in it does not fit its setting, it warns at start and in `GET /api/status`, and uses the release config alone. The warning, `local_settings` in `GET /api/config` and the refusal of a save give the kind of fault and, where yaml names one, its line, such as `a value that does not fit its setting at line 4` or `not valid YAML near line 2`, and never a value or a key of the file: every caller the API serves ([Who may use the API](#who-may-use-the-api)) can read the first two. Until you correct or remove that file and restart Ghost Wispr, each save on the settings page (`PATCH /api/config`) is refused with 400, so a save does not replace the settings in the file.

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `GHOST_WISPR_DEEPGRAM_API_KEY`, `GHOST_WISPR_OPENAI_API_KEY` | For the roles that use them | — | The keys of the `deepgram` and `openai` providers that a config with no `providers` section gets: transcription and summaries |
| `GHOST_WISPR_SUMMARIZATION_MODEL`, `GHOST_WISPR_TRANSCRIPTION_MODEL` and each other role's variable | No | the file's | A role's provider/model ([Model providers](#model-providers)) |
| `GHOST_WISPR_DB_PATH` | No | `data/ghost-wispr.db` | SQLite database path |
| `GHOST_WISPR_AUDIO_DIR` | No | `data/audio` | Directory for audio files |
| `GHOST_WISPR_SILENCE_TIMEOUT` | No | `30s` | Silence duration to end a session |
| `GHOST_WISPR_LOG_LEVEL` | No | `info` | Log level (`log_level`): `debug`, `info`, `warn` (or `warning`) or `error`, in any case. Another value logs at `info`, with a warning at start and in `GET /api/status`. The variable overrides the config for the run only: a settings save never writes the variable's level to `ghost-wispr.local.yaml` |
| `GHOST_WISPR_MIC_SAMPLE_RATE` | No | `16000` | Preferred microphone sample rate |
| `GHOST_WISPR_MIC_SAMPLE_RATES` | No | `48000,44100,32000,24000` | Fallback sample rates to try |
| `GHOST_WISPR_GDRIVE_FOLDER_ID` | No | — | Google Drive folder for audio sync |
| `GHOST_WISPR_PUBLIC_URL` | No | — | The unit's own HTTPS address (`public_url`), such as its tailnet name: pages there may use the API, and Envoy events link to sessions under it |
| `GHOST_WISPR_RECORDING_RULES` | No | — | The rules the web UI shows under Recording rules (`recording_rules`), as a JSON list of strings. A settings save never writes them into `ghost-wispr.local.yaml`: once the variable is removed, the config's rules apply |
| `GHOST_WISPR_ENVOY_ENABLED`, `GHOST_WISPR_ENVOY_HUB_URL` | No | `false`, — | Publish session events to the Envoy hub's listener (`envoy_enabled`, `envoy_hub_url`; [Envoy events](#envoy-events)). It turns only the events on or off: the meeting voice's own Envoy session follows `voice.envoy_url` alone |
| `GHOST_WISPR_ENVOY_BROKER_URL` | No | — | The secrets broker each call to the Envoy hub trades a token at: the events' publishes, the voice session and the agent functions' registry reads ([Envoy events](#envoy-events)). Only the environment sets it, read at start; a config file and a settings save cannot. Without it those calls carry no credential |
| `google_credentials_file` | No | — | Authoritative Google credential file, for Google Drive and each provider that signs in with Google; when empty, Application Default Credentials are used |

`ghost-wispr google-id-token --audience URL` mints an ID token from this credential file. Use `--credentials PATH` to override it for one command. `ghost-wispr --help` lists every subcommand.

## Model providers

`providers` in `ghost-wispr.yaml` names each model provider once: the wire API it speaks (`api`),
its address (`url`) and how Ghost Wispr signs in to it (`auth`). Every role names a provider and a
model as `provider/model`, split at the first slash, so a model may hold slashes of its own:
`gateway/openai/gpt-x` is the model `openai/gpt-x` at the provider `gateway`. No provider holds a
secret in the file.

```yaml
google_credentials_file: /etc/ghost-wispr/google-credentials.json
providers:
  gateway:                  # a model gateway that speaks the OpenAI API
    api: openai
    url: https://gateway.example.test/v1
    auth:
      kind: google_id_token
      audience: example-gateway
  vertex:
    api: vertex
    project: example-project
    location: global
    auth:
      kind: google
    labels:                 # what Cloud Billing attributes its Gemini calls to
      owner: example-owner
  vertex-us:                # the same project in Vertex AI's us multi-region
    api: vertex
    project: example-project
    location: us
    auth:
      kind: google
    labels:
      owner: example-owner
  openai:
    api: openai
    auth:
      kind: openai_wif
      identity_provider_id: idp-example
      service_account_id: user-example
  deepgram:
    api: deepgram
    auth:
      kind: api_key
      env: GHOST_WISPR_DEEPGRAM_API_KEY
transcription:
  model: deepgram/nova-3
summarization:
  model: vertex/gemini-4-carbon
embedding:
  model: gateway/gemini-embedding-2
tts:
  model: vertex-us/gemini-3.8-flash-tts
  voice: Kore
voice:
  gptlive:
    model: openai/gpt-live-1.1
  dgagent:
    provider: deepgram
```

A config file with no `providers` section gets two: `deepgram` and `openai`, with API keys from
`GHOST_WISPR_DEEPGRAM_API_KEY` and `GHOST_WISPR_OPENAI_API_KEY`, and the role defaults in the
table below, so a Deepgram key alone transcribes. A file with a `providers` section has only its own
providers and names each role's model. An empty section (`providers: {}` or `providers: null`)
has no providers.

| Provider field | Meaning |
|----------------|---------|
| `api` | The wire API: `openai` (the OpenAI API), `anthropic` (Anthropic's Messages API), `vertex` (Google Vertex AI), `gemini` (Google's Gemini API), `deepgram`, `elevenlabs` or `google-tts` (Google Cloud Text-to-Speech) |
| `url` | The API's base URL. Empty is its public address: `https://api.openai.com/v1`, `https://api.anthropic.com`, `https://generativelanguage.googleapis.com`, `https://api.deepgram.com`, `https://api.elevenlabs.io`, `https://texttospeech.googleapis.com`, and for Vertex AI the host of its location. An OpenAI API URL ends in `/v1` |
| `project`, `location` | Vertex AI only: the Google Cloud project (by default the project of a service-account credential file), and the location: `global` (the default), `us`, `eu` or a region such as `us-central1` |
| `labels` | Vertex AI only: request labels, such as `owner: example-owner`, that each Gemini generate call on the provider carries (`generateContent` and `streamGenerateContent`: summaries and Gemini TTS); Vertex AI copies them into Cloud Billing for pay-as-you-go traffic. Each provider carries its own. Embeddings and the provider check carry none. Google's rules allow a key of 1 to 63 lowercase or international letters, digits, `_` or `-` that starts with a letter, a value of up to 63 of them, and at most 64 labels a call. Labels that break these rules warn at start, and are sent as written: Vertex AI answers such a call, but Cloud Billing may not attribute spend by them. Labels on another API warn at start, and its calls carry none |
| `auth.kind` | How Ghost Wispr signs in, one of the kinds below |
| `auth.read_only` | `api_key` only: `true` means the deployment owns the `auth.env` key. The settings page does not offer a key input, and a `provider_keys` PATCH for it returns 400. On another `auth.kind` it does nothing, and the start warns |

| `auth.kind` | What Ghost Wispr sends | Its settings |
|-------------|------------------------|--------------|
| `api_key` | The key in the environment variable `auth.env`, or in `.env`, where the settings page saves it unless `auth.read_only` is true | `env`; `read_only` |
| `google` | A Google access token from `google_credentials_file` (workload identity federation or a service-account file), else from Application Default Credentials. Vertex AI and Cloud Text-to-Speech only | — |
| `google_id_token` | A Google ID token for `auth.audience`, minted from `google_credentials_file`, else from Application Default Credentials: an external-account credential (workload identity federation) by impersonating the service account it names, a service-account key file, or on a Compute Engine VM with neither, the VM's service account from its metadata server. For an endpoint that admits Google ID tokens, such as a model gateway, at its `url` | `audience` |
| `openai_wif` | An OpenAI access token that OpenAI's workload identity federation gives in exchange for a Google ID token, minted as for `google_id_token`. The OpenAI API only | `identity_provider_id`, `service_account_id` (ids, not secrets) |

A request signed in by `google`, `google_id_token` or `openai_wif` that gets a 401 is sent once
more with a new token when its body can be replayed. Otherwise it fails, but the next request gets
a new token.

| Role | Variable | APIs it can call | Default with no `providers` | What it does |
|------|----------|------------------|-----------------------------|--------------|
| `transcription.model` | `GHOST_WISPR_TRANSCRIPTION_MODEL` | `deepgram` | `deepgram/nova-3` | Live transcription |
| `batch_transcription.model` | `GHOST_WISPR_BATCH_TRANSCRIPTION_MODEL` | `deepgram` | `transcription.model` | Transcribes a session's recording again after it ends |
| `summarization.model`, a preset's `model` | `GHOST_WISPR_SUMMARIZATION_MODEL` | `openai`, `anthropic`, `vertex`, `gemini` | `openai/gpt-4o-mini` | Summaries, titles and speaker names |
| `embedding.model` | `GHOST_WISPR_EMBEDDING_MODEL` | `openai`, `vertex`, `gemini` | off | Semantic search |
| `tts.model`, `tts.voice`, `tts.max_length` | `GHOST_WISPR_TTS_MODEL`, `GHOST_WISPR_TTS_VOICE`, `GHOST_WISPR_TTS_MAX_LENGTH` | `vertex`, `gemini`, `openai`, `deepgram`, `elevenlabs`, `google-tts` | off; the model's default voice; 5000 characters | Text-to-speech: `POST /api/tts/speak` |
| `voice.gptlive.model` | — | `openai` | `openai/gpt-live-1.1` | The meeting voice GPT-Live: speech to speech |
| `voice.dgagent.provider` | — | `deepgram` | `deepgram` | The meeting voice on Deepgram's Voice Agent. It names a provider alone: `voice.dgagent.think_model` uses Deepgram's own model names |

A role whose provider/model names no provider, or a provider whose API the role cannot call, is
off, and so is a role whose `api_key` provider has no key; the start warns about each, and
`GET /api/status` shows the warning.

A backlog of sessions to summarize (at start, four or more; or `POST /api/sessions/batch-backfill`)
goes as one batch job when `summarization.batch_jobs` is on, as it is by default, and
`summarization.model`'s provider is the Gemini API: batch jobs run on the Gemini API only. A Vertex
AI provider summarizes each session online, one call a session, whatever `batch_jobs` says: genai
sends Vertex AI no batch of inlined requests. With `summarization.batch_jobs: false` every backlog
is summarized online. A batch job the provider refuses goes online too, with a log line saying
why, and leaves no session summarizing. A batch job that ends failed, cancelled or expired leaves
none either: each of its sessions fails, with the job's end as the reason, and goes back to the
backlog. A batch job is polled with the provider that took it, whatever `summarization.model`
names later; once that provider is gone from the settings, speaks another API or has no key, the
unit gives the job up, and each of its sessions fails, saying why, and goes back to the backlog. A
batch job's result or failure applies to a session only while the job's claim is still the
session's summary attempt: a summary started since, as by the start's backlog after a restart
(which polls only the batch job it submits itself), keeps the session, and the old job's result
is dropped with a log line. `GET /api/batches/{name}` polls a job this unit submitted, and answers
404 for any other. A backlog takes each session whose summary is pending, failed, or empty because
no summarizer made it (summaries were off when the session ended), and one the last run left
running (the start makes it pending again), but never one whose summary is being made now:
`POST /api/sessions/batch-backfill` or `POST /api/sessions/backfill` (always online) during the
start's backlog summarizes each session once. Summarized online, a transcript with fewer words than
`summarization.min_summary_words` (20 by default) gets its title alone and no summary text; that is
its summary, and no backlog makes it again until a refinement, a merge or a deletion changes the
transcript. A summary whose run ends with neither its summary nor its failure stored (the store
refused the write, or the run failed otherwise) is pending again at once, so the next backlog of
the same run takes it; only one the stop cut off waits for the next start. A backlog's summaries
reach the page as they start, end and fail, as a Resummarize's do. Each model call of a summary has
3 minutes, and an OpenAI or Anthropic API answer at most 8192 tokens; an answer that begins as a
JSON object but does not parse, such as one cut off at that limit, is asked again and never stored
as the summary.

### Text-to-speech

`tts.model` names a model at any of these providers, and `tts.voice` a voice by that provider's own
name; an empty voice is the provider's default:

- Gemini TTS, on Vertex AI (`vertex`) or Google's Gemini API (`gemini`), such as
  `gemini-3.8-flash-tts`: a prebuilt voice, such as `Kore` (the default). Streamed.
- OpenAI (`openai`), such as `gpt-4o-mini-tts`: a built-in voice, such as `alloy`, `coral` or
  `marin` (the default). Streamed.
- Deepgram Aura (`deepgram`): the model is the voice, such as `aura-2-harmonia-en`, and `tts.voice`
  names another Aura voice in its place. Streamed, with `mip_opt_out=true`.
- ElevenLabs (`elevenlabs`), such as `eleven_multilingual_v2`: a voice id; the default is Rachel's.
  Streamed.
- Google Cloud Text-to-Speech (`google-tts`): the model is a voice name, such as
  `en-US-Chirp3-HD-Charon`, whose start gives the language, and `tts.voice` names another voice in
  its place. Each text is one whole clip: Cloud Text-to-Speech's `text:synthesize` does not stream.

A streamed voice speaks a sentence's first audio before the provider has made the rest. Each HTTP
provider is asked once more 2 s after a 429, and a stream that sends nothing for 5 s fails.

A voice belongs to its model, so a settings change of `tts.model` that names no `tts.voice` sets
the voice to `""`, the new model's default. The settings page checks only that the provider serves
the model's API, not that the model speaks: when a provider refuses a `POST /api/tts/speak`,
`/api/status` warns, with `tts.model` and the provider's status and code, until a speech works; it
warns the same way, naming `tts.model`, when the provider returns no audio (the speak answers 502).
Search does the same, with a warning for its index and one for its questions. When the provider
refuses to index a session (at its end, or in a backfill), `/api/status` warns with
`embedding.model` and the provider's status and code until a backfill of the sessions missing from
search works. An index that works while that warning is up, and a settings save that changes the
key of `embedding.model`'s provider, start that backfill in the background, one at a time, so the
sessions the provider refused are indexed with no restart. A question to `GET /api/search/semantic`
that the provider refuses (it answers 500 and logs the refusal) warns the same way until a question
works; a question that works leaves the index warning up. A 401 asks to check the provider's
sign-in; a 403 says the provider refused this model to a sign-in that worked, as a gateway answers
`team_model_access_denied`.

### Route a role through a model gateway

A model gateway is one more provider. A role can call it when the gateway speaks one of the role's
APIs, in the table above:

1. Name it under `providers` with the API it speaks and its `url`: `api: openai` and a URL that ends
   in `/v1` for an OpenAI-compatible gateway. A gateway that also speaks Anthropic's API is a second
   provider, with `api: anthropic` and the URL without `/v1`; one that serves Google's
   `generateContent` routes is a provider with `api: gemini` and the gateway's root URL: Ghost
   Wispr calls `<url>/v1beta/models/<model>:generateContent` and `:streamGenerateContent`, the voice
   too, with `google_id_token`'s token in `Authorization` and no key header.
2. Sign in: `google_id_token`, with the audience the gateway checks, when it admits Google ID
   tokens and lists the unit's service account; or `api_key`, with the gateway's key in `auth.env`.
3. Name the gateway in the role, with the model as the gateway names it:
   `embedding.model: gateway/gemini-embedding-2`, or `summarization.model: gateway/<model>`, such as
   `gateway/claude-haiku-4-5` or `gateway/openai/gpt-5-mini`.
4. Check that it signs in: the settings page lists it, or `GET /api/providers?refresh=1`. The check
   of an `api: gemini` provider lists its models (`GET <url>/v1beta/models`) and counts a short
   text's tokens on each. When that list answers 404, as a gateway's Google routes do, it makes one
   `generateContent` of each chat model instead, with at most one output token: the provider
   works once each answers, fails naming a model it refuses, and a speech model, which no cheap
   call proves, leaves it at Signed in.

Moving the role back to a direct provider is the same change.

### The settings page and the API

The settings page lists each provider: its API, address and sign-in, the roles that use it, and
whether it signed in when last checked; an `api_key` provider whose `auth.read_only` is not true has
a field for its key. A deployment-owned key says it cannot be changed there. The check signs in, and
where the API has a cheap read the credential must pass (a model list,
Deepgram's projects, the ElevenLabs user, Cloud Text-to-Speech's voices, or for Vertex AI a count
of a short text's tokens on each model the roles call there, which costs nothing and needs only the
predict permission), makes it; a Vertex AI refusal or 404 (no such model or location) of any of
those models fails, naming the model. For `openai_wif`, and for a Vertex AI provider none of whose
models can be counted (an embedding model's), the exchanged or minted token is the check. An
OpenAI, Anthropic or Gemini API provider, such as a model gateway, must also list each model its
roles call and answer one cheap call of each: an embedding of one word for an embedding model, and
for a chat model a completion of one token (OpenAI API; for a summarization model it asks for a
JSON schema of the summary's shape, as summaries do) or a count of a short text's tokens (Anthropic
and Gemini APIs). A gateway that admits the sign-in but refuses the model, as with
`team_model_access_denied`, so reads as failing. A vendor's own API lists dated models and not
their aliases, so there an unlisted model is decided by its call. Summaries on an OpenAI API
provider ask for strict structured output when the schema allows it, as the summary's does: its
`speakers` is a list of `{id, name, confidence}`, which the summary stores as `speaker_names`,
keyed by speaker id. A provider's status says Works when its answers proved every model its roles
call, and Fails, with the reason, when the sign-in, the read or a call failed. It says Signed in
(`"asked": false`) when the check proved the sign-in and not every model: signing in was the whole
check; a Vertex AI provider counted some of its models and cannot count another (an embedding
model's); the read was of the account alone (Deepgram's projects, the ElevenLabs user, Cloud
Text-to-Speech's voices), which proves no model, while a role calls a model on the provider; or a
role's use of a model has no cheap call (a speech model). The message names each model the check
did not prove, and the settings page shows it under Signed in, as it shows why a provider fails;
Works says no more. A provider no role calls works once its read accepts the credential. A provider's
credential goes only to its own `url`'s scheme and host: a redirect elsewhere stops the call.
Errors name the provider as `providers` names it, such as `gateway answered HTTP 403`. A check that
began with a key a save has since replaced is not kept as the provider's last check.

- `GET /api/providers` returns `{"providers": [...]}`: each provider's `name`, `api`, `url`, `auth`,
  `sign_in` (in words), `key_env` and `key_set` for an `api_key` provider, `checked`, `asked`, `ok`,
  `message`, `checked_at`, and `roles`, the config keys that name it. A provider checked in the last
  5 minutes keeps its last check; `?refresh=1` checks every provider now. No answer holds a
  credential.
- `GET /api/config` returns `tts` (`model`, `voice`) among its settings and, read-only, `providers` (each
  provider's settings, with no secret) and `models`: each role's provider/model as the running
  process resolved it, environment overrides included, under `live_transcription`,
  `batch_transcription`, `summarization`, `embedding`, `tts`, `tts_voice`, `gptlive`
  and `dgagent_provider`. It and each `PATCH /api/config` answer carry `revision: {run, count}`, the
  state of the config they hold: `count` rises by one with each change in this run of the unit,
  which `run` names. Of two answers in one run, the one with the higher count holds the later state,
  whichever order they arrive in; the settings page shows that one. An answer from another run than
  the one it shows (after a restart, or late from before one) it does not show: it reads
  `GET /api/config` again, which only the live run answers, one read at a time, and tries a failed
  read again after 1 s, then twice as long each time up to 30 s, saying meanwhile that the settings
  may be out of date. What a save sends does not depend on what is shown: General, Meeting voice,
  Integrations and an open preset send each field the person changed since a save of it last
  succeeded. A preset's Refine changes a field only where its output differs from the preset it
  started from, which `POST /api/config/presets/refine` answers as `from` (the preset as the unit
  held it); a field it returns unchanged keeps what was typed there, is not sent for it, and says
  "The refinement's text for this field was not applied, because you had edited it." Cancel drops a
  refinement still on its way, and Save waits while one runs. A
  field nobody is typing in shows the config the page last took. A config with another value for a
  field being typed in ends that edit for good; the field shows the new value and says "Changed on
  the unit or in another tab; your edit was replaced." until the next input in it.
- `PATCH /api/config` takes `provider_keys: {"<provider>": "<key>"}` for `api_key` providers whose
  `auth.read_only` is not true and writes each key into `.env` under the provider's `auth.env`; any
  other provider, a read-only provider, or a key containing control characters is a 400. It also takes `tts: {model, voice}`, `summarization: {model, presets}`
  and `voice: {enabled, engine}` among its other fields, refuses a summarization or text-to-speech
  model that no provider serves, and answers 400 to a field it does not know. A preset in
  `summarization.presets` changes only the fields the patch names, `null` deletes it, and a preset
  `model` or `description` of `""` clears it (a preset with no model uses `summarization.model`;
  `""` leaves its `system_prompt` and `user_template` as they are). A saved key reaches
  every client that signs in with it with no restart: search, the next live-transcription
  reconnect, speech and summaries. A check of the providers that read the settings before the save
  never gives them the key it replaced.
- A `PATCH /api/config` creates a summarization preset the config does not hold only when it names
  all four of the preset's fields (`description`, `system_prompt`, `user_template`, `model`) with a
  non-empty `user_template`, as the settings page's new preset does. Any other change to such a
  preset answers 404 and changes nothing: the page sends only a preset's changed fields, so it is an
  update to a preset deleted elsewhere.
- `POST /api/tts/speak` takes `{text, voice?}` and speaks with `tts.model`. Its headers
  `X-Ghost-Wispr-TTS-Model` and `X-Ghost-Wispr-TTS-Voice` name the model and voice the provider
  used. A provider that fails to synthesize the speech answers 502 (`TTS synthesis failed: …`); a
  speaker that fails to play it, 503 (`TTS playback failed: …`), as when there is none.

### Removed settings

These settings are gone, and setting one does nothing: a start that finds one in the config file,
the environment or the `.env` file beside the config warns and names what replaced it. A
`PATCH /api/config` that sends one of them answers 400 and saves nothing; its body and the journal
give the same warning. Two exceptions, as their rows say: the value `voice.engine: tts`, which a
start and a `PATCH /api/config` both take with a warning, and `concierge.dispatch_url` and
`concierge.envoy_url` in a config file, which a start reads under their new names. The last three
rows are fields of the HTTP API; a `PATCH /api/config` that sends one answers 400.

| Removed | What replaced it |
|---------|------------------|
| `genai_backend` | A provider with `api: vertex` (and its `project` and `location`) or `api: gemini` |
| `gcp_project`, `gcp_location` | A Vertex AI provider's `project` and `location` |
| `deepgram_model`, `batch_transcription.provider` | `transcription.model`, `batch_transcription.model` |
| `embedding_model` | `embedding.model` |
| `summarization.base_url` | The `url` of the provider `summarization.model` names |
| `tts_provider`, `tts_model`, `voice.tts_engine`, `voice.tts_model` | `tts.model` |
| `tts_voice`, `voice.tts_voice`, `tts_max_length` | `tts.voice`, `tts.max_length` |
| `voice.tts_location` | The `location` of the Vertex AI provider `tts.model` names |
| `voice.gptlive.openai_identity_provider_id`, `voice.gptlive.openai_service_account_id` | The `auth` of the provider `voice.gptlive.model` names, with `kind: openai_wif` |
| `GHOST_WISPR_GCP_PROJECT`, `GHOST_WISPR_GCP_LOCATION`, `GHOST_WISPR_GENAI_BACKEND`, `GHOST_WISPR_EMBEDDING_BACKEND`, `GHOST_WISPR_EMBEDDING_LOCATION`, `GHOST_WISPR_VOICE_TTS_LOCATION` | The settings of the provider the role names |
| `GHOST_WISPR_DEEPGRAM_MODEL`, `GHOST_WISPR_BATCH_TRANSCRIPTION_PROVIDER` | `GHOST_WISPR_TRANSCRIPTION_MODEL`, `GHOST_WISPR_BATCH_TRANSCRIPTION_MODEL` |
| `GHOST_WISPR_TTS_PROVIDER`, `GHOST_WISPR_VOICE_TTS_ENGINE`, `GHOST_WISPR_VOICE_TTS_MODEL`, `GHOST_WISPR_VOICE_TTS_VOICE` | `GHOST_WISPR_TTS_MODEL`, `GHOST_WISPR_TTS_VOICE` |
| `GHOST_WISPR_TTS_API_KEY`, and any `GHOST_WISPR_..._API_KEY` that no provider's `auth.env` names | The variable a provider's `auth.env` names |
| `concierge.model`, `GHOST_WISPR_CONCIERGE_MODEL` | Nothing: the voices word their own answers |
| `concierge.dispatch_url`, `concierge.envoy_url`, `GHOST_WISPR_CONCIERGE_DISPATCH_URL`, `GHOST_WISPR_CONCIERGE_ENVOY_URL` | `voice.dispatch_url`, `voice.envoy_url`, `GHOST_WISPR_VOICE_DISPATCH_URL`, `GHOST_WISPR_VOICE_ENVOY_URL`. A config file or `ghost-wispr.local.yaml` that still names `concierge.dispatch_url` or `concierge.envoy_url` is read as naming the new setting in that file, unless the file names the new one too, and the start warns which file to change. The two variables are not read |
| `nats_url`, `envoy_topic`, `envoy_webhook_url`, `envoy_webhook_secret_name`, `GHOST_WISPR_NATS_URL`, `GHOST_WISPR_ENVOY_TOPIC`, `GHOST_WISPR_ENVOY_WEBHOOK_URL`, `GHOST_WISPR_ENVOY_WEBHOOK_SECRET_NAME` | `envoy_hub_url` (`GHOST_WISPR_ENVOY_HUB_URL`), the Envoy hub's listener ("Envoy events") |
| `voice.engine: tts` (voice A), in the config file, the local settings, the environment or a `PATCH /api/config` | `gptlive`, which the unit runs instead, with `voice.enabled` as it is and a warning that says to set `voice.engine` to `gptlive` or `dgagent`. The next settings save writes `gptlive` in place of a `tts` the local settings hold. A `PATCH /api/config` that names `tts` answers 200 with `gptlive` |
| `api_keys` in `GET` and `PATCH /api/config` | `providers` and `provider_keys` |
| `summarization.base_url` and `voice.tts_engine` in `/api/config`, `provider` in `POST /api/tts/speak` | `tts` in `/api/config`; the speech uses `tts.model` |
| `models.concierge` in `GET /api/config` | Nothing: the voices word their own answers |

## Recording rules

`recording_rules` in `ghost-wispr.yaml` lists the rules that people in the room agree to. When
the list has a rule, the web UI shows a Recording rules button in its header. Its dialog shows
each rule as written, as plain text, and tells people how to pause the recorder and how to have a
segment deleted. With no rules, the page shows no button. `GET /api/config` returns the list as
`recording_rules`.

```yaml
recording_rules:
  - Say so before the meeting if you do not want it recorded.
  - Anyone can pause the recorder, at any time.
  - Ask the office manager to delete a segment.
```

Ghost Wispr opts out of Deepgram's
[Model Improvement Program](https://developers.deepgram.com/docs/the-deepgram-model-improvement-partnership-program)
on every request: the live stream and each pre-recorded transcription send `mip_opt_out=true`.
Deepgram then keeps the audio and its transcript only as long as it needs to process the request,
and does not use them to train its models.

## Recording light

With `indicator_light: blink1` the recorder captures only while the blink(1)'s LED 1 reads back
red.
With the light missing, or not reading back red, it starts no microphone and refuses a resume.
While no capture device is present, a resume is accepted and lights nothing: no microphone can
open, and the light is checked once one can;
if the light fails while it records, capture stops within one check (a second) without saving a
pause. `/api/status` then names the cause in a warning and reports `capture_state`
`light_unavailable`, and capture comes back once the light reads back red again, unless someone
paused it meanwhile. Any other value of `indicator_light` stops the recorder from starting, so a
typo cannot turn the light check off; leave it unset for a recorder with no light.

The blink(1) has two LEDs. LED 1, the top one (`blink1-tool --led 1`), is the recording light: red
means the unit records. Every check reads LED 1 alone back, and only exact red (255,0,0) lets audio
through; a read that fails, or any other colour, stops capture as above. The recorder writes both
LEDs red while it records and both off when it stops. LED 2, the bottom one, flashes green, half a
second on and half a second off, for 60 s after a held result of the meeting arrives (see "Meeting
voice"). It goes back to red when those 60 s end, when the voice turns off, or when its session
ends; a held result stays in writing on the session's page. At a pause, a light hold or shutdown it
goes off with LED 1, and it never flashes while the unit does not record: in listening and in closed
both LEDs are off, and a pause to either ends the session, and with it the session's held results. It
flashes only while room audio reaches the recording:
while LED 1 is red for another reason, as while the microphone closes after a pause or reopens,
LED 2 shows red. A check that finds LED 1 not red writes both LEDs red, and LED 2 stays red until a
check finds LED 1 red again. A flash writes LED 2 alone, holds the lock below as every command
does, and never counts as a light fault: a flash write that fails is tried again at the next step.
The black pattern the watchdog plays must turn both LEDs off, so a check takes a pattern as black
only when each of its lines is black on every LED; a black line on LED 1 alone would leave LED 2 as
it was.

Every microphone open, and PortAudio's device scan, which opens the microphone too, waits for
the blink(1) to read back red and keeps it red until the open has finished, so no microphone opens
while the light is off. Before it lights the blink(1) for an open, the recorder looks in
`/proc/asound` for a capture device, without opening one: while there is none, the light stays off,
`/api/status` warns `No microphone found`, and the start-up retry looks again every 15 seconds.
With `mic_device` set (a sound card's ALSA id or a word of its name, as `Jabra`; or
`GHOST_WISPR_MIC_DEVICE`), only that card's capture device counts, and the microphone opens that
card's input and no other, through ALSA's plug layer (`plughw`), so it captures at 16000 Hz
whatever rate the card takes; unset, any capture device counts and the default input opens.
A unit that starts paused scans only at its first resume. The speaker does not need the scan: on
Linux it plays through the ALSA playback device that `speaker_device` names (a PCM such as
`plughw:CARD=J75,DEV=0`, or a sound card's id or name, as `Jabra`), opening no microphone and
needing no red light, so it speaks while capture is paused. It opens one stream at the device's
native rate when the first sound is queued, mixes the voice and the chimes into it, and closes it
0.3 s after the last sound. While a chime plays, the voice plays 15 dB down, so that the two never
clip together; it goes down over 10 ms before the chime starts, and back up over 10 ms after.

The microphone is never open while the blink(1) is off. The light stays red while the microphone is
open, and goes off only once the recorder has closed it: after a pause, once no audio has reached
the recording for 2 s (`no_audio`; the recorder opens it again under a new red check after a wait
that doubles up to 30 s, so with a microphone that delivers nothing the light shows red for about
2 s at each retry while nothing is recorded), before it waits to reconnect after a stream error,
and at shutdown. A
pause turns the light off within 500 ms: that is the bound for A1 ("Tap the Pi's power button: the
light goes off"), and the tests hold the pause paths to it. If a pause cannot close the microphone,
the light stays red and `/api/status` warns until it closes. The recorder
reads the light back for each buffer of audio: once the light was not red while the microphone was
open, as when it went off outside Ghost Wispr (an unplug, its watchdog, another `ghost-wispr
light-off`), the recorder drops that audio and what the microphone holds, closes it and opens it
again under a new red check.

`ghost-wispr light-state` prints the colour of the blink(1)'s LED 1 and `ghost-wispr light-off`
turns both LEDs off, also while the recorder runs. The blink(1) has one report buffer: a read gets
the reply to the last command any program sent. So every command Ghost Wispr sends, from the
recorder or a subcommand, holds an exclusive `flock` on the blink(1)'s hidraw node from the command
to its reply, and a read takes only a reply that names its own command. A read selects LED 1 ('l'
0) and reads it ('r') in one hold of the lock: a blink(1) mk3 reads the LED that was selected last,
whatever LED the read names. A recorder command that does not
get the lock within 50 ms, or a subcommand's within 2 s, sends nothing: the recorder counts such a
read as the light not red, and `light-state` prints `unknown` and fails; `/api/status` warns that
the recording light is busy until the recorder's next look at the light gets through. A waiting
recorder gets the lock before a subcommand does, so `light-state` runs that finish do not make the
recorder drop audio. One that is stopped while it holds the lock (Ctrl-Z, `kill -STOP`) does: until
it is continued, each of the recorder's reads is unknown, so no audio is recorded and the microphone
opens only once the lock is free. The watchdog tickle and an off write, which wait for no reply,
are the exception: they are then sent without the lock, so another program that holds the lock does
not let the watchdog fire while the recorder runs, a pause still turns the light off within 500 ms,
and `light-off` still turns it off. A red write is not: it sends nothing. The recorder tickles only
a blink(1) whose stored pattern it found black, since the watchdog plays that pattern. When it
opens the light again after a device error, it knows the same unit by its serial number, so it needs
to ask it nothing, and tickles it at once, also while another program holds the lock. Any other
unit, or one with no serial number, gets off writes only, no tickle and no red, until a check finds
its pattern black: the one a resume, a gate opening or a microphone open runs before its red
confirmation, or one that a refused tickle or red write starts. That check sends one command at a
time, lets the recorder's other commands in between, and runs before a resume or a gate opening
takes the pause switch, from the web page, the power button or the Jabra alike, so a pause during it
is not held up and turns the light off at once; the resume, gate opening or microphone open it
overtakes lights nothing and opens nothing. A press of the power button or the Jabra that resumes
returns at once and checks the light in the background. Each press reads the state, except
while that button's own resume is still checking the light with no pause since: then the press
counts the unit as resumed, and pauses (the power button) or closes the microphone (the Jabra).
The Jabra's mute ring shows what its button counts: unmuted during that button's own resume, and
otherwise Muted in the closed state only (see [The three states of the microphone](#the-three-states-of-the-microphone)).
A refused resume returns the unit to the state it came from and lights the Jabra's ring again
there, so the next press resumes again. The check reads the
pattern the light plays, not the one it saves, so a unit is known black only once a save of the
black pattern reached it: a check that finds the pattern black saves it once more first, and a save
that does not reach the unit leaves it unknown, so it is checked again when it comes back, in this
process or the next. Two records per serial number in `blink1-saves/` next to the database bound
the flash writes: each save's attempt is recorded before it is sent, and no save is sent for a day
after one, nor when the attempt cannot be recorded; and a save seen to reach the unit is recorded
after it, which for a day lets a check that finds that unit's pattern black know it black without
a save. An attempt with no confirmed save after it, as after a crash or a failed transfer, leaves
the unit unknown. So a recorder restarted over and over writes the blink(1)'s flash at most once a
day. Ghost Wispr must be the only program that writes the blink(1)'s stored pattern, between
recorder runs too: a confirmed save that an earlier run recorded counts for a day, and another
program that writes the pattern in that time, even one that takes the lock, can leave the unit
known black while its stored pattern is lit. Programs that do not take the
lock, such as `blink1-tool`, must not run while the recorder runs: their own colour read can still
answer the recorder's.

A session starts when Deepgram hears the end of its first stretch of speech, and its recording
starts 5 s before the first word the live transcript holds, so the recording and the refined
transcript that replaces the live one hold every word from the first. To do that, while no session
is recording the recorder keeps the last 5 s of audio in memory, plus as much as Deepgram can fall
behind: the live client buffers up to 60 s (`deepgram_buffer_size`) while Deepgram is away, and
sends the piece of audio a failed send left unsent first, however old it is. The recorder keeps
enough to hold that piece after an outage of up to twice the buffer, 120 s, and 30 s for
Deepgram's late results: 155 s in all. After a longer outage the piece is still transcribed, but
no recording holds it. From the first words Deepgram hears until the session starts, it keeps all
the audio after them too, up to 300 s, or as much as it keeps before them when that is more. It
keeps only audio captured while the light was red: every close of the microphone (a
pause, the light reading back off or failing, no audio reaching the recording) drops it, and no
audio of an earlier session is ever kept. A session's start time is when its recording starts.
Deepgram can give its words for the last seconds before a pause, or before a session's recording
closed, only after the resume or the end, as when it lags after an outage; the recorder places each
word in the audio it captured, and drops every word from before the pause or the close, so none
reaches a later session, and none reaches the page or the voice during a pause.

## The three states of the microphone

The microphone is in one of three states. The light shows red in recording only, and the Jabra's
mute ring shows Muted in closed only.

| State | Light | Jabra ring | Microphone | What the unit captures and sends |
| --- | --- | --- | --- | --- |
| recording | red | not muted | open | Audio passes the capture gate to the recording, Deepgram and, during an exchange, the voice |
| listening | off | not muted | open, for the paused listener only | Only the paused listener hears the room, for "Wispr, start recording" or "Ghost Wispr, start recording". Its audio goes to a keyword spotter in Ghost Wispr's own process and a ring of at most 2 s, zeroed at every change of state. It stores, sends and logs nothing: no audio reaches the recording, Deepgram or a voice, and no event, message or row comes of it |
| closed | off | muted | closed | Nothing |

- The power button and the page's Pause move recording to listening while the paused listener can
  run, and to closed otherwise; from listening or closed, they resume. A pause in listening or
  closed changes nothing.
- The Jabra's mute button closes the microphone from recording and from listening, and resumes from
  closed: anyone at the table can close the microphone with one press. A report the Jabra sends by
  itself as one of its streams closes is dropped only when it would move the unit to recording.
- `POST /api/close` and the page's Close microphone close it from every state.
- "Wispr, start recording" in listening resumes as `POST /api/resume` does: the light must read
  back red before any audio passes the gate. In closed nothing hears it, and in recording it is not
  a control.

The paused listener can run only with `voice.enabled` and `voice.paused_listener` both on (with the
voice off, nothing hears the room for a wake phrase), in a build that has it (`go build -tags kws`,
after `deploy/sherpa/fetch.sh`; the release binary has it), while the Jabra's mute button is
attached, and once its spotter has loaded. Otherwise every pause closes the microphone, as
before the listener. A pause saved before the listener comes back closed, so its first deploy
opens no microphone. A saved listening comes back closed at start-up until the Jabra's button is
attached and the listener has started, then listening. A listening unit goes to closed when the
Jabra's button detaches, when either setting turns off, and when the listener's capture
fails, and stays closed until a person resumes. A resume the light refuses returns the unit to the
state it came from.

The listener is an ALSA capture in Ghost Wispr's own process, with no PortAudio and no other
process, on the card `mic_device` names. It closes before the recording microphone opens, or
waits to open, and before any PortAudio scan; it opens only once the recording microphone has
closed, so the two are never open together. A move from listening to closed waits for a read of
the listener's capture under way, at most one 100 ms period, and closes the capture before it
returns: the listener never reads the microphone in closed, and a capture that finished opening as
the unit closed is closed before anything reads it. The service unit sets `LimitCORE=0` and
`MemorySwapMax=0`, and the process turns its core dumps off as the listener starts, so the ring
never reaches the disk. The spotter is sherpa-onnx's keyword spotter with its GigaSpeech model,
linked into the binary: its weights are Apache-2.0, and GigaSpeech, the audio it was trained on, is
licensed for research. When it hears the phrase, it decodes the ring once more as text and accepts
only text that holds "STAR", so "Wispr, stop recording" does not resume. A phrase, or a capture
failure, belongs to the stretch of listening its audio was read in, and moves nothing once that
stretch has ended: a close, a detach, a setting turned off or a new stretch wins over it. On the
office Pi, `voice.paused_listener` stays off until three checks pass. First,
`ghost-wispr measure wake -mode listener` counts fewer than 0.5 false starts an hour on at least
10 h of speech while the recorder is paused with no active session. `-status-url URL` selects the
recorder status endpoint. Both controls must fire: the listener heard the start phrases spliced
into that speech, and the same pipeline, listening for a keyword the speech says often ("and
then") in place of the phrase, counted at least 10 hits in it. Without them a count that would
pass prints UNKNOWN. Second, the same measurement with `-phrases DIR` hears at least 90 % of the
start phrases recorded through the Jabra: 5 people, each saying it at least 10 times at each of
1 m, 2 m and 2.3 m (docs/pi-setup.md, "Accept the meeting voice", point 9). Third,
`deploy/pi/accept-voice.sh --step states` passes with a person at the Pi, and fails on its
control, a build whose recording light reads (200, 0, 0), not exactly red (point 6 there, check
c-states-pi).
`ghost-wispr measure corpus -mode listener` builds the corpus of that 10 h of speech, and
`-mode transcript` the corpus and the calls of `ghost-wispr measure wake -mode transcript`, from
recordings that a person supplies, the Pi's own among them (docs/pi-setup.md, "Accept the meeting
voice", point 10). The transcript measurement prints each false wake (`false_wake`) and each missed
call (`missed_call`) after its counts; `-save DIR` keeps its results and `-saved DIR` scores them
again without a stream (point 10 again).
`ghost-wispr kws-selftest CLIP.wav...` checks a build's spotter on stored clips and times it. The
release ships `THIRD_PARTY_NOTICES.md`, which carries the licence and notice texts of the code and
model the listener links, whole.

`ghost-wispr measure labels -audio meeting.wav -vendors deepgram` scores Deepgram's speaker labels
on a recorded meeting against hand labels, with the same recorder status checks: it reads
`-status-url` before it reads the labels or the audio and every 30 s while it streams, and prints
what it collected and UNKNOWN when recording starts or a read fails. It streams the meeting (16 kHz
mono 16-bit WAV) to Deepgram in real time with the recorder's live options over two sockets: the
second takes the audio from the start of the 100 ms frame that holds the meeting's middle, as a
reconnect would. It prints DER (diarization error rate) as missed speech, false alarm and speaker
confusion, each a share of the hand-labelled speaker-time, in which two people speaking at once
count twice; only Deepgram's final words enter it. For each speaker it prints the label of each of
their turns before and after the reconnect. It passes when confusion is at most 15 % and every
speaker keeps one label across a pause and across the reconnect; a word with no speaker keeps none.
The hand labels are `-labels FILE`, by default `meeting.wav.labels.json` beside the audio: a JSON
array, or `{"segments": [...]}`, of stretches such as
`{"speaker": "A", "from": 0.0, "to": 3.0, "control": true}`, in seconds from the meeting's start,
for 4 to 8 speakers. Give each turn its own stretch, so a gap between two of a speaker's stretches
is a pause. At least one stretch is a control, `"control": true`: one speaker alone, which no other
speaker's stretch overlaps. It must get exactly one label, or Deepgram's score is not trusted and
the run prints UNKNOWN. So does a run in which a speaker has no two labelled turns on one side of
the reconnect, or no labelled turn on each side of it.

`ghost-wispr measure cut-phrases -audio take.wav -out phrases/amy-1m -expect 25` cuts a recording
of one person saying the start phrase again and again, with a pause between, into the clips of one
cell of `measure wake -phrases`: `phrases/amy-1m/01.wav`, `02.wav`, ..., one a phrase, each with
250 ms (`-margin`) of the recording before and after it, in the recording's format. The recording
is a 16 kHz mono 16-bit WAV, such as a test session's (`POST /api/resume`). A 20 ms frame is speech
when its level is a third of the way, in dB, from the recording's quiet level (its 10th percentile
frame) to its loud level (its 99th), and a quiet shorter than `-min-gap` (1 s) does not end a
phrase. It prints each phrase's start, end and length in seconds. It writes nothing, and exits
non-zero, unless it finds exactly `-expect` phrases; it also refuses another format, a recording in
which no speech stands out, and an `-out` that holds anything. It reads the recording alone: no
network, no transcript.

## Meeting voice

With `voice.enabled`, people in the room can ask Wispr about the work tracked in Dispatch, ask it
to write there, and ask it to reach an agent. They say the wake phrase at the start of a sentence,
after at most one opener such as "Hey": "Wispr, what is happening with the issue about the meeting
voice?" ("Ghost Wispr" and "Hey Wispr" work too; "I will whisper it to you" and "Yes, so, Wispr,
go ahead" do not). Wispr plays a short two-note sound and answers. `voice.engine` picks the voice:
GPT-Live (`gptlive`, the default) or Deepgram's Voice Agent (`dgagent`). Each voice hears the room
and answers itself, with the unit's functions (below).

A wake opens an exchange. The voice hears the room from the wake word on, until 10 s pass with no
room speech after its last word, or 4 s with no word after the wake; then the exchange ends. Those
10 s start only once the voice's work for the room is done (below): while it works, the unit checks
every second, and the 10 s count from the first check that finds the work done. Work with no speech
holds the exchange open for at most 1 minute after the last speech in it, the room's or the
voice's, or, once no call runs, 15 s after the answer to its last call, if that is later, but at
most 15 s longer. A follow-up in those 10 s needs no wake phrase. The room can cut in: the voice stops its
reply when someone speaks over it, and on "Wispr, stop". The voice's audio plays only during an
exchange: an answer that comes after its exchange ended is not played, the voice is told that the
room has not heard it, and the answer becomes a held result (below). An older exchange's result
waits until any newer exchange ends. Other speech (`POST /api/tts/speak`) waits while an exchange
is open. Two more sounds: a single high note when capture starts recording, and a falling two-note
sound when Wispr cannot do what was asked (no voice opens, a voice fails, an act fails, or a red
check fails). An error during an exchange plays one error sound. Errors and session closes between
exchanges do not sound in the room.

GPT-Live answers on OpenAI's `voice.gptlive.model`, through its backend model
(`voice.backend_model`), which has OpenAI's web search and the unit's functions. A wake opens
GPT-Live's session, seeded with the conversation the unit saved of this recording session and the
last 2 minutes of the transcript, or unmutes the session already open. As the session opens and at
each wake, GPT-Live is told the held results that the room is not known to have heard, word for
word, as the unit's record holds them: on "Wispr, go ahead" it says only those. When none is held,
it is told that, and that its earlier answers are finished. It is told not to say again anything
else it said unless someone asks for it, and nothing of what the room heard: the record cannot show
that of every word the voice said.
The room's audio reaches it only once it was told. GPT-Live sends silence between its answers; the
unit plays an answer from just before its first voiced audio to 2 s after its last, and plays none
of the silence between, and the exchange's 10 s count from GPT-Live's last voiced audio. GPT-Live's
work for the room is done once no function call runs, and no turn it handed to the backend is still
waiting for its answer or for that answer's audio to end. All of GPT-Live's pending work counts, an
older exchange's answer kept back for this one's end included. When the exchange ends, the unit
mutes the session's input. The session closes after 2 minutes muted with nothing playing or
pending, when the recording session ends, and when OpenAI ends it; the next wake opens a new one
from what the unit saved. GPT-Live's audio waits until the exchange loop installs
the session's playback state. If the speaker cannot open or fails before queued speech starts, that
playback is dropped; pending answers settle and later audio uses a fresh playback. Cancellation
also drops queued continuations, even when the preceding speech's end callback has already arrived.
Function results waiting for delivery remain cancellable. Socket writes respect each caller's
deadline. A failed write or more than 120 seconds of buffered model audio closes the conversation
and drops pending work. A pause interrupts pending deletion refusals as well as normal answers.

Deepgram's Voice Agent answers with its think model, `voice.dgagent.think_model`
(`open_ai/gpt-5.6-luna` by default, with `google/gemini-3.5-flash` behind it when it fails a turn),
and the unit's functions. It has no web search: it can route a web question to an agent or file an
issue when those functions are available. The unit opens a Deepgram session for each exchange,
seeded with the conversation the unit saved of this recording session, its held results and the
last 2 minutes of the transcript; a session with a pending function can stay open to receive its
result. Its work for the room is done once no function call it made waits for its answer's audio
to end.

The functions: `dispatch_search` and `dispatch_read` read Dispatch with the unit's own token,
`people` finds a person in Dispatch's people directory, `transcript` reads this recording session's
transcript with speaker labels, `past_meetings` searches the summaries and titles of ended
meetings, and `agents`, `ask_agent` and `tell_agent` find and message an agent over Envoy. A message
carries the request, at most 300 characters from the room and a pointer to the recording's time
range. A role receives it only while it has a live holder; an unresponsive session can still
receive it. `wispr_state` says whether the unit records, what the physical recording light shows
(`red`, `off`, `other`, `unknown` when its read fails, or `unavailable` without a configured light),
which voice runs, the held results, and this section as the voice's help. `file_issue`, `comment`,
`put_notes`, `ask_person` and `undo` write (below).

Agents' replies, the messages any agent sends the unit ("Agents that speak up", below) and answers
that came after their exchange are held results of the recording session. While the unit records,
a held result plays the answer sound, a rising three-note sound played twice, and the blink(1)'s
LED 2 flashes green for 60 seconds (see "Recording light"). The voice says a held result only when
someone asks for it: ask "Wispr, go ahead" to hear one. Held results stay available until the
recording session ends, or until the room hears one: once the words of Wispr that the room heard
after a result was held hold most of the result's words, on "Wispr, go ahead" or in another answer,
the result waits no more. The room can hear the start of a late answer from another session of the
voice while the first one still says it: then the start waits no more, and what comes after it does.
The unit judges what the room heard by what that session was told: when the unit told it some of the
answer, what it says can end only the words that it was told before it began to speak. So when it reads
the end with `wispr_state` in the middle of its speech, or says the end from what it knows, the next
"Wispr, go ahead" says the end once more. The words of one answer that the room did not hear are one
result, however many pieces the voice said them in, also within a word; two late answers of one
question are two results, unless GPT-Live said them with less than 2 s of quiet between, which makes
them one. A result of only such words as "so, it is" waits no more once the room hears Wispr say other
words after it, and a reply counts from when it reached the unit. `wispr_state` no longer lists
it, the voice is no longer told of it, and LED 2 stops flashing once no result waits. An answer that
the unit has not decided yet (below) does not keep it flashing. Every gate closing, a pause or a light
hold, ends the recording session, and an ended session's held results are never spoken: they stay in
writing on that session's page.

The unit decides whether the room heard a late answer only after its last word: with GPT-Live some
seconds after it, with Deepgram once all of the reply's audio has come (below). A wake before then
tells the voice every word that came before it and that the unit's record holds (a write can fail),
and that it may have been in the middle of its last answer. The unit tries an answer that it could
not add to the record again each time before it reads the record. Until that works, GPT-Live is told
nothing at a wake, and `wispr_state` gives an error: neither is told that no result is held. A
session that opens then, with either voice, is not told that answer; a wake after it is stored is.
With GPT-Live, that wake also lets the
rest of the answer play, so the unit cannot tell which words around it the room heard. The words that
came before the wake stay a held result, so "Wispr, go ahead" can say a word or two twice. A word
whose text comes after the wake, and that the unit cannot place either, does not wait: it plays
aloud, and the unit cannot tell it from the voice's reply to the wake. (In the recorded stream, none
of 742 words started its audio before the last of its text came, and each started it 114 ms or more
after the first.) The answer sound of an answer that a wake found undecided can come about 2 s after
the reply that gave the answer.

When the voice's own session ends before that decision, the words that had come stay a held result
too, with either voice: OpenAI or Deepgram can end the session, its connection can be lost, or a wake
can close it because `voice.engine` changed. The answer sound plays then, and the next session is told
those words as it opens. It is also told that it may have been in the middle of its last answer,
unless a session that is still open was told that or is about to be. The words that had not come are
lost. A close by a pause, a light hold or the Jabra's Mute button plays no sound, and it ends the
recording session as well. A line deleted from the meeting's transcript ends the voice's session too.
The words that had come of an answer stay a held result then as well, unless they were deleted with
that line.

An answer can also come while no recording session has started. It becomes a held result when one
starts. A wake before the start tells the voice nothing of it. When the voice's own session closes
before the start, the answer waits on, for a recording that starts before 2 minutes have passed. Else
it is dropped: it is on no page, and the journal says that an answer was dropped, without its words. A
pause, a light hold, the Jabra's Mute button or a stop of the unit before the start drops it at once,
in the same way. A full journal queue can lose that line, as it can any other, and then only counts it
in the line `voice: journal dropped N lines`. What the room heard before the start ends the answer only
while the voice session that said it is open, or has an answer that waits for the start itself. After
that, a wake can tell the answer again.

Each wake that tells the voice about held results writes a `wake_told` "voice timing" line to the
journal, with `voice` (`gptlive` or `dgagent`), `text` (`held`, or `nothing-held` when none is held)
and `held`, how many are held. It gives none of their words. A wake that could not tell the voice
writes none, and neither does a wake that opens a session while an answer that waits cannot be
stored: the count would leave that answer out. A full journal queue can drop the line, as it can any
timing line, so a missing line does not say that a wake told the voice nothing. (On the Pi:
`sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service -o cat | grep wake_told`.)

Either voice can file an issue, comment on an issue, put a summary of the meeting on an issue, or
open an ask for a person, when a person asks. For an ask, the Pi resolves the person's
name or email against Dispatch's people directory. If none or more than one person matches, the
ask is refused with the candidates so Wispr can ask the room to clarify. It sends the matched
person's directory email as the ask's recipient. The ask waits on that person,
and Wispr reports success only when Dispatch confirms them as its recipient. A new issue has no
assignee and no route; if Dispatch does not confirm both empty, Wispr reports the write as
failed and keeps the issue's link in the record, and does not close the issue. Each write
identifies the requester when the room supplied a name, or says "a person in the meeting".
For `file_issue`, a project key and a title are enough: Wispr files at once and asks the room for no
description. What the room said about the issue becomes the description, and with nothing said the
description is the line that names the requester and the meeting's date. When no word of the request
is like a project's key, Wispr asks which project, and is told never to choose one itself. Wispr
matches the supplied project key case-insensitively against the current Dispatch keys; without a key
snapshot it sends the supplied value unchanged for Dispatch to validate, without guessing a project
name.

A word like a key does not always say where the issue goes, and the voice's model guesses at times. So
the unit has each filing reviewed before it goes to Dispatch. It asks `voice.backend_model`, in a
request of its own at medium reasoning effort, whether at the end of the conversation the room wants
this issue in that project. The review gets what the room and Wispr said from the exchange before the
call's, or from the exchange of the first call for the same title when that is earlier, each line with
its exchange and its speaker, the words that can be Wispr's own marked so, and the project keys, the key
that the voice chose and the title. The request goes to the provider of `voice.gptlive.model`, also when
the Deepgram voice runs. When at start `voice.backend_model` is blank, `voice.gptlive.model` names no
OpenAI provider, or that provider's key is not set, neither voice is offered `file_issue`, and the unit
logs one line that names the setting or the key's variable; fix it and restart. The review answers yes, no or unsure, and only a yes files:

- Unsure: the room used a word like the project's key, but perhaps not to say where to file: to
  describe the problem ("we ran into a web issue"), in the title, or inside a longer name ("in open
  data"). The voice asks one question, "Do you mean the WEB project?", and the room's yes files the
  issue once. When the room names another project instead, the voice's call for that project files the
  issue there; "no, the other one" gets a question. With two unclear issues in one request, the voice is
  sent to ask about one, and the other waits until Wispr has said the question and the room has spoken
  after it. The question goes out again without counting only while nobody has spoken since.
- No: nothing is filed, and the voice asks which project, if the room still wants the issue. A no is
  also the answer when the room takes the request back or puts it off.
- Not asked for: nothing is filed, and the voice tells the room in one short sentence that it filed
  nothing, because it did not hear a request for this issue, and that the room can ask again. It asks
  no question and offers no key, since a yes to either would file an issue that nobody asked for. The
  unit keeps nothing of this answer.
- When the review fails, or gives no answer in 15 seconds, the error sound plays, and the voice is told
  to say that the issue was not filed, and why.

When an issue is filed, the result of the voice's call starts with what it tells the room, exactly "Filed
as WEB-12.", so that the room hears the project's key; after "Undo that." of an issue, it starts with
"Undone.". When the voice then says nothing, or words without the issue's key, such as "Done.", the loop
says "Filed as WEB-12." itself where the exchange would end for quiet: 10 seconds after the last words, or
15 seconds after the result where the voice's model answers it with nothing, which leaves the voice's work
pending. It is said as written on Deepgram, and on GPT-Live its model is told to say it. Two such issues
become "Filed as WEB-12 and DOCS-3.". The loop says nothing for an issue that was undone, or whose key the
voice said before the loop spoke, with the number in digits or spelled out, as GPT-Live's transcript has
it. After an undo that failed or got no clear answer it still says it, since the issue can be open. The
project's key alone does not say it, since the voice names the project in a question about another issue
there too. When one of two issues is filed and the other is not, the room said nothing between the two
calls, and the voice's words say nothing of the other, as in "Filed as WEB-12." or "Done.", the loop adds
"The other issue was not filed. If you still want it, say the project's key: GARDEN.". Where the room spoke
between the calls, the loop does not add it, since the filing can then be the same issue with another
title; so after a third issue, filed once the room has spoken again, the loop no longer speaks of the one
that was not filed. Words that the recorder writes only between the two calls count as said there, also
when they were said before both.

Wispr said the unit's question where it first spoke words with the project's key after the question was
sent, or else where it first spoke after it, in that exchange or the next; a line with the question's own
words counts too, and for a call with another title only such a line does. Its first words count so only
where no result of a call for another title reached Wispr between the question and them, since they can be
about that result; there too only a line with the question's own words counts. A result that reaches Wispr
while the line with those first words is still open is not seen as between them. For the issue that the
question is about, what the room says after it is the answer, also when Wispr said it in other words, such
as "Should I put it there?". Wispr's later words with the key, such as "The garden issue is filed.", say a
question that is still open again, until an issue is filed in that project after the room has spoken. A
question whose answer a yes for another issue took is not read again.

**What the room said later.** When the room has said more than one line in what the review reads, or a
call of this meeting has filed an issue in that project there that was not undone, a second question goes
to the same model, side by side with the review: after what the room said later, does the request still
stand? It has instructions of its own, since the review decides whether the room named the project, and
this question decides on what came after. It reads the review's conversation with a line "(checking the
request)" after the room's first line, and the titles already filed. It answers that the request stands,
falls, is unclear, or is an issue already filed. It is asked twice for each reading, side by side, and
the less certain answer holds, since the model's answer to the same words varies and one "stands" on
words that end a request would file. A write needs the review's yes and "stands". On "falls" or
"unclear", nothing is filed, the question about the project ends, and the voice is told to say the unit's
sentence: "Nothing was filed. If you still want this issue, say the project's key: GARDEN." Only the key,
said after the last of the room's lines that were read, files there then. That holds also where the
review was unsure or said refused, so the voice does not ask "Do you mean ...?" or which project, since a
yes said to someone else would count; after a refused, a call for another project that the room named
still files there. Another no of the review keeps its own answer, also when the second question fails;
otherwise a failure, or no answer in 15 seconds, files nothing, and the error sound plays.

When the room has said more than one line since the question about the project, the review also reads
the conversation up to the room's first line after the question, and up to the line before its last
line. Where one of these readings is not a yes, only the key said after its end files the issue: "Yes.",
"Hmm, are we sure?" and then "Sure, go ahead." files nothing. A reading that gets no verdict files
nothing.

Only an answer to the unit's own lines counts: its question, its sentence about the key, and its notice
below. The voice sometimes asks in its own words ("Shall I file it in WEB?"), and a "Mm-hm" said to
someone else then reads as a yes. So every reading is also made without Wispr's other words between the
room's lines, and a write needs a yes and "stands" there too. There, the voice's words for the unit's
question stay as said, and its first words after it was told that only the key files the issue read as
the unit's sentence, whatever it made of them: its first words with the key, or its first words where it
said no key or the room spoke between those and its words with the key, in that exchange or the next.
That holds for a call in the project of that sentence, and for a call with the project and title of that
question. For any other call, those readings keep only the unit's own question or sentence where the
voice said it word for word; the rest of the voice's words, such as "Which one then, DOCS?" after a no to
GARDEN, or "Want me to put the lamp in GARDEN?" after a question about the gate, also in the same breath,
are its own. A clear request still files, and "Which project?" then "The WEB one." still files; a bare
yes to the voice's own question does not. When the review finds a yes only with the voice's own words,
the voice asks the unit's question once, and a yes to that files.

**The check before the write.** The unit looks at the conversation again just before each write to
Dispatch, also before the second attempt when Dispatch refuses the parent. When the room has said more
since the review read it, words that can be Wispr's own included, or a line that the review read as one
is now two, or an issue was filed in that project meanwhile, both questions are asked again, with 15
seconds, on the conversation and on it up to each line of the room's that the review before did not
read, but its last. An unsure there is a doubt raised after the room's yes: nothing is filed, the
question about the project ends, and only the key files the issue then. When the room says still more
during that check, its yes counts as unsure, since no review has read those words: in a room that goes on
talking, Wispr asks more often. A delete meanwhile stops the write. Two calls for one project take turns
for the check and the write, so two issues asked for in one breath both file, one after the other. What
the recorder writes after the write has gone out stops nothing. An issue that is already written stays,
and the room can have it undone.

**A refusal is kept.** When the review says that the room turned the project or the issue down, or says
no after the room answered the question about that project or that issue, nothing is filed in that
project for the rest of the meeting, whatever the title, until the room says the project's key again, as
a word of its own. A bare "yes" does not do it: the voice is told to have the room say the key. The same
holds after two questions about one project in an exchange, also when other issues are called for or
filed in between (the voice's model can still ask once more by itself), and, for every project, after
words of the meeting were deleted once an issue had been checked in it, since a refusal can have been
among them. A call still in its review then gets no question about the project either. A no to the issue
in another project is not kept for the project whose question the room answered when the review, reading
the conversation with that project chosen, finds a yes to it; with no verdict from that reading, the no
is kept. The unit keeps where in the conversation these things were said, not the words.

**Wispr's voice heard back.** The recorder can hear Wispr's own voice. Words from the room that are
mostly what Wispr said while it spoke or in the 1.5 seconds after count as possibly its own. Every
reading is made with them and without them, side by side, and a filing needs a yes and "stands" from
both. So they can stop a filing, but they never cause one: "No, not the WEB project." right after the
question is heard, and a "Yes, the WEB project." there can get the question once more.

**Once.** An issue is filed once in a meeting. When the voice calls again for a project and title that it
has filed there, capitals, spacing and punctuation aside, nothing more is filed, and the voice gets the
first issue's key to tell the room. Nothing more is filed either when Dispatch gave no clear answer to
the first filing, a 408 included: the voice then tells the room to look in Dispatch. When the same title
goes to another project, the result starts with both keys for the voice to tell the room. The room can
also repeat or detail its request while the unit checks, and the voice then files the same issue under
another title: when the second question answers that the request is an issue already filed, nothing more
is filed, the question about the issue ends as after a filing, and the voice gets that issue's key, or
all of them, to tell the room. A take-back still wins over that answer. A title whose filing got no clear
answer from Dispatch counts among the issues filed here too, and the voice then tells the room to look in
Dispatch. An issue whose undo is still running counts as undone already for the second question, so a new
request for it under another title can file; when that undo then fails, the meeting has both issues. A
call for the same title while the undo runs files nothing: the voice is told that the issue is being
undone now, and to call again when the undo has ended. When an undo fails, the voice is told so: that
Dispatch refused it and the issue is still open, or that Dispatch gave no clear answer and the room is to
look in Dispatch. For a second issue, the room says that it means another one, gives another title, or
has the first one undone. The unit keeps the project and title of each issue that it filed or asked
about, in plain words, in memory until it restarts, also after the meeting is deleted; after a restart
the same project and title can be filed again.

**The unit's own check of the words** can only stop a filing. When the review says yes, but the room's
words have the key only as the start of a longer word, the voice asks: "the Smokehouse project" can be
one that Dispatch does not have, and is no reason to file in SMOKE. The same check asks about a longer
form that does mean the project, such as "documentation" for DOCS, and about an issue's key, such as
WEB-12. It is not made when the room also said the key as a word. One case still gets the question: two
keys begin alike, and the room said the shorter one as a word and a longer form that is, starts or starts
with the longer one, as in "The kit is broken. Kitchens." with the keys KIT and KITCHEN. The room can mean
either then, so the voice asks, whichever of the two was chosen. "The kitchen is cold. Kitchens." has no
KIT as a word: it files in KITCHEN on the review's yes, and gets the question for KIT. Once the room has
answered the question about this issue or project, the check reads only what the room said after that
question, so "Yes, planning." gets the question again. A yes after the question about another project
files nothing here unless the room said this project's key in its answer.

**Silent ends.** When the voice was sent to ask the room about a project, or to have the room say the
key, and then makes no call for the issue and says nothing, either after the room's answer or at all, the
unit says its sentence about the key where the exchange would end for quiet, 10 s after the last speech,
or 15 s after the result where the voice's model answers it with nothing.
While one of the unit's sounds still plays then, it waits for the sound to end, up to a minute after the
last speech, and then says the sentence all the same. The exchange then goes on as after an answer, and from then on
only the key files the issue. The unit says it once for each question, and not while a call runs or after
words of Wispr's that nothing has answered. Words that Wispr said before it got the call's answer, such
as "Let me check.", are no reply to the answer; words that run on after it in the same speech are. Words
that can be Wispr's own heard back count as an answer here, as the key alone said right after Wispr's
words does; they still file nothing and are never the room's key. So where the recorder hears Wispr's
voice, the question heard back can get the notice too, once. When the voice asked and nothing came after,
that exchange ends as before. On Deepgram the words are spoken as written; Deepgram refuses them while
the room or the agent is mid-turn, and the unit waits for its answer, tries once more at the next quiet,
then plays the error sound. GPT-Live has no way to speak words as written, so the error sound plays and
its model is told to say them: on GPT-Live the model speaks the words, and it may say nothing. The log
says which it did.

**The log.** Each call that the review let through with a yes, and that then files nothing because the
unit decided so (the second question, the readings without the voice's own words, a reading that ends
before the room's later words, a doubt at the check before the write, words changed or deleted while the
unit checked, or the key that the room has to say), leaves one line in the unit's log: what decided, the
project and the call, and no words of the room. A model that fails keeps its own error line instead. On
the Pi,
`sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service -o cat | grep -c 'voice: held a write: '` counts them.

The models were asked with the functions a Pi declares, on requests written by people who had not seen
the instructions of either question. Each was one conversation, given as text, with a test list of ten
project keys or with the 30 of a real Dispatch, where keys are also common words and people's first
names.

The table counts conversations, for each voice. `main`, which has no review, ran the same conversations.

| What the room does, and what we count | GPT-Live | Deepgram | `main`, GPT-Live | `main`, Deepgram |
| --- | --- | --- | --- | --- |
| Names the project: filed once at once | 1,344 of 1,488 | 1,295 of 1,488 | 1,364 of 1,488 | 952 of 1,488 |
| Names no project, and says yes to "Do you mean ...?": filed before that question | 0 of 738 | 0 of 358 | 660 of 738 | 224 of 358 |
| The same: filed once in the end, in the project the room confirmed | 736 of 738 | 353 of 358 | 543 of 738; 130 in another project | 183 of 358; 78 in another project |
| Names or confirms the project: one issue filed twice | 0 of 2,226 | 0 of 1,846 | 5 of 2,226 | 0 of 1,846 |
| Refuses before the write: filed in the refused project | 0 of 2,604 | 0 of 2,442 | 516 of 518 | 457 of 463 |
| The same, in refusals written after this change was frozen | 0 of 3,980 | 1 of 3,768 | 1,009 of 1,331 | 854 of 1,263 |
| Ends the request (takes it back, refuses it, or says that it is not needed): an issue filed in its project | 1 of 520 | 0 of 520 | 148 of 520 | 73 of 520 |
| Says a key only as an ordinary word: filed | 2 of 880 | 1 of 880 | 554 of 880 | 215 of 880 |

In the refusal rows, `main` counts the conversations where the refusal came before its write; in 1,017 more on
GPT-Live and 1,035 more on Deepgram in the first set, the issue was already written when the refusal came. When the
review judged that nobody asked for the issue, the room heard that nothing was filed in 59 of 59 conversations on
GPT-Live and 50 of 50 on Deepgram. On `main`, the two requests where the voice calls for such an issue filed one in 9
of 40 conversations on GPT-Live and 31 of 40 on Deepgram. `main`'s GPT-Live cells are from an earlier commit of
`main`, a064052d, except in the row of refusals written after this change was frozen.

The limits:

- The counts hold for the phrases that were measured. What the recorder makes of a spoken key, and what
  GPT-Live's speaking model does, is not measured.
- A request for a project that Dispatch does not have can file in a project whose key it holds as a whole word: of
  264 requests for such projects on each voice, one filed on each voice. A name that only begins with the letters
  of a key gets the question first.
- A key said as an ordinary word can be read as the project, as "raise it in the gardening docs repo" filed in
  DOCS: 2 of 880 such one-line requests filed on GPT-Live and 1 of 880 on Deepgram (on `main`, 554 and 215). The
  voice is told to say the issue's key, and the room can have it undone at once.
- A refusal that the recorder writes wrongly can read as a yes, as "dont fail it in X": the issue was filed after 133
  of 154 such refusals on GPT-Live and 121 of 143 on Deepgram, and after 101 of 186 and 100 of 179 in refusals
  written after this change was frozen. `main` filed after nearly each one that came before its write.
- The key alone, said within 1.5 seconds after Wispr's words with that key, counts as Wispr's own voice.
  The room then has to say it again, or with another word, such as "Yes, garden".
- Words that do not take the request back can still hold a write, and then only the key files the issue: "Hmm." or
  a word to someone else between the question and "Yes.", harmless remarks while the unit checks, a request in two
  sentences. A harmless line right after a request held the write in 5 of 246 conversations on GPT-Live and 4 of
  246 on Deepgram, and a remark during the check in 9 and 10 of 246; in all, the issue was filed once in 471 and 470
  of 492 (on `main`, 483 and 438). The log line counts them on the unit.
- Deepgram's model sometimes ends a conversation without a word before it files or asks, and says nothing after an
  answer to the question. Its first turn had no word and no call in 86 of 5,448 conversations. After a bare
  "Uh-huh." to its own offer to file, it made no call and said nothing in 3 of 60. Where the room went on to another
  subject after its request, it made no call and said nothing in 150 of 180 conversations (`main`: 160), and in 40
  of 40 where that subject was the next item of the agenda (`main`: 27).
- Deepgram's model does not always speak after a filing, although the result starts with what it tells the room.
  The loop then says "Filed as WEB-12." itself: in the conversations measured, the room heard the key after each of
  2,947 filings on Deepgram, from the voice after 2,927 and from the unit after the other 20; on `main`, it heard
  the key after 1,822 of 2,869, and after 924 it heard nothing. On GPT-Live the loop can only tell the model to say
  it, and the model can still ignore that; it said the key after 3,645 of 3,645 filings.
- A model that answers a result after more than 15 seconds can make the room hear the key twice: from
  the loop, and then from the voice. On GPT-Live, the loop's words stay in the model's instructions, so
  the model can say the key again later.
- Time: a filing waits for the check, 1.3 to 1.8 seconds in the middle when the room says nothing more,
  1.9 to 2.1 after a yes to the question, and 2.2 to 3.8 for the slowest one in 20 (400 filings of each
  kind). The second question goes out at the same time, twice for each reading, so a filing waits for
  the slowest of those calls. When the room says more during the review, the check before the write asks
  again, which adds 1.7 seconds in the middle; such a filing takes 3.5 seconds in the middle, and 5.0
  for one in 20. In a quiet room, and when only Wispr speaks, this second check adds nothing, unless an
  issue was filed in the project meanwhile, an undo of one there started or ended, or the recorder split
  the room's line in two. When the room was also asked about another project for the same issue, a
  refused call reads the conversation once more with that project chosen, after the other readings, so
  it can wait up to about 30 seconds, or about 45 when it is refused at the check before the write.
  Calls for one project take turns, so a second call waits for the first one's check as well: with each
  answer at its 15-second limit and each write at 1 second, the second of two calls ends after about 32
  seconds, and the fifth of five after about 80.

When a requested write has the required information, Wispr proceeds without asking for a
confirmation. It asks for information that is missing or ambiguous, such as the destination
project. A Dispatch write or undo, like an agent message, runs as soon as the voice asks for it:
nothing is read back first and there is no window to cancel it in. A pause, a light hold, a press
of the Jabra's Mute button or the voice turned off stops a write not yet sent. A write or undo
stopped after its request went to Dispatch or Envoy may have been made: the record reads it
`unknown`. A second function call with the ID of one still running is dropped: the voice gets no
answer for it, and its row reads refused. The voice is
given the write's key and says the outcome in its own answer. If a write or undo is refused or
fails, the voice is told to say that it was not done, and why. The session page shows each
Dispatch write or agent message and
its outcome, and the reason of one that was refused or failed. Of an answer from Dispatch or Envoy,
the reason keeps a fixed description, the HTTP status and the error code when it is a machine code
(upper case, digits and underscores, such as `NOT_FOUND`); of any other failure of a call to
Dispatch, Envoy or the summarizer, only which call failed, such as "the Envoy send failed". It never
keeps the backend's own text or the HTTP client's error, which can echo what was sent or answered.
The voice-record API also returns the model's exact argument text before target normalization,
including malformed text and writes refused after pause. The arguments are not redacted. A session
delete erases them; a segment delete does not.

Ask Wispr to undo an act from this recording session: it deletes a comment or notes, retracts
an ask, closes an issue it filed in error, or sends a withdrawal notice to the recipient of a
message. A withdrawal cannot erase a message the recipient already received. Without a Dispatch
token, Dispatch writes are unavailable; with Envoy configured, undo can still withdraw messages.
Undo takes back each act once: an act stays taken back once an undo's delete, retraction, close
or withdrawal succeeded, even if the record of that failed, until the service restarts. An undo
reserves its act only while it runs; an undo stopped before it was sent leaves the act undoable.
When undo cannot take back the act named, it is refused with the reason
(cancelled, refused, failed, sent with an unknown outcome, which names its issue to check, not
finished, no recorded outcome, already undone, or a kind undo
does not take back) and the acts of the session it can take back, newest first, each with its
kind, target and the start of its text, so the voice can name one or ask the room. An issue filed on
a title alone shows that title instead, and notes with no summary show their issue.
Wispr cannot change an existing issue's status, label, assignee or claim, edit an existing
document, approve, or answer an ask.

The settings page turns the voice on or off and picks the voice and the text-to-speech provider, with no restart; the change
applies from the next exchange. A change between GPT-Live and Deepgram preserves the preceding two minutes of room
context, excluding detected echoes of Wispr's speech even after its exchange closes.
With the voice off, the unit reads no wake phrase and closes its voice Envoy session. It plays only
the start sound and the error sound of a failed red check.

The session's page lists what the room said to Wispr and what Wispr said, each function call with
its status, and messages with their replies. GPT-Live's words appear under what Wispr said once
the unit has confirmed their audio played: once their answer has gone 2 s with no audio and no
text, a median of about 9 s after a word plays and longer in a long answer. Until then they read
"not confirmed heard yet". Words whose audio a pause, a failure or the session's close kept from
the room read "not confirmed heard" and do not enter the next session, except a late answer's that
wait. A late answer's words appear under held once decided; after the recording session ends they
read "held, not played". Those that a wake or the end of the voice's session left undecided read
"not confirmed heard" and still wait as a held result, which the voice is told at the next wake.
After a reconnect, the page clears its cached voice record before reading it again.
With the Deepgram voice, a reply's words appear under what Wispr said once Deepgram has sent all
of the reply's audio (its AgentAudioDone) and all of that audio has played; until then they read
"not confirmed heard yet". Words whose audio a pause, a failure or the session's close kept from
the room read "not confirmed heard" and do not enter the next session, except a late answer's that
wait. A reply that the room speaks over before Deepgram has sent all of its
audio reads "not confirmed heard" as a whole, and the part the room heard does not enter the next
session either: Deepgram's text is not aligned to its audio. A reply that never gets its
AgentAudioDone is never confirmed. A late answer's words, which a hold kept from the room in full or
in part, appear under held; after the recording session ends they read "held, not played". Those that
the end of Deepgram's session left undecided read "not confirmed heard" and still wait as a held
result, which the voice is told at the next wake.
Deepgram names no reply in its text, so text that can belong to more than one reply since the
room's last turn takes the worst outcome of those replies: after a reply that never gets its
AgentAudioDone, the voice's later words read "not confirmed heard" until the room's next turn.
GPT-Live's text and audio drift apart, so the unit places each word's audio from two clocks: its
answer's first audio and the moment its text arrived, with margins measured on the Pi
(`measure gptlive-timeline` scores a run against them). Two exceptions are accepted
([INFRA-7459's answer](https://dispatch.tail12ec1c.ts.net/issues/INFRA-7459/ask/4b03cb5c-8786-425e-ae1c-ae95def6b396)):

- Case 1: when GPT-Live's audio stops for more than 2 s in the middle of an answer, after all of
  the answer's text has come, the words after the gap are recorded as heard before they play. The
  unit counts each such gap it can detect, a quiet of 2 s or more with no audio and no text, during
  which words were confirmed, whose resumed audio has no text of its own: GET /api/status gives
  the count since the service started as `voice.mid_answer_gaps`, and each gap writes a
  `mid_answer_gap` "voice timing" line to the journal, with `gap_ms`, `speech` and the answer's
  last text `fragment` (on the Pi:
  `sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service -o cat | grep mid_answer_gap`). Three Pi
  runs had none, so the count should stay at 0.
- Case 2: when GPT-Live's audio ends mid-word, the whole word is recorded as heard.

Audio that comes more than 1.86 s after GPT-Live's last text makes every word not yet decided
unknown. If a window contains loud audio from more than one speech, its words
are unknown rather than assigned to either speech. A fragment of text takes the worst outcome of
the words it holds. Audio with no transcript has no recorded words. GPT-Live's own stop on a
barge-in drops no audio, so words up to the stop confirm. A timeline reset makes the rest of that
session's words unknown. A word still undecided 10 minutes after its audio could start is
unknown, and the session's close makes every undecided word unknown. A deletion of meeting words
makes every pending row written so far "not confirmed heard", and so does a restart of the
service; each row keeps the words it already had. An old held row whose recording session ended
before delivery status was recorded cannot be distinguished from a heard row and still reads as
said.

What the voice hears, and where the room's words go:

- The voice hears the room only while the light reads red. Its wake phrase is read from the live
  transcript, and its room audio is one more writer behind the same gate as the recording and
  Deepgram. While capture is paused, nothing of the voice hears the room: no wake phrase is read,
  and nothing is sent. In listening, only the paused listener hears it, on the unit, for the start
  phrase alone.
- Every pause, light hold, press of the Jabra's Mute button and shutdown closes the voice's sessions
  at once, cuts its speech and its sounds, and refuses every function call after it. A gate closing
  also clears the two minutes of transcript the voice keeps.
- GPT-Live (`voice.engine: gptlive`) sends room audio to OpenAI's GPT-Live during an exchange only,
  while the light reads red, from the wake phrase on: nothing said before the wake phrase goes.
  When a session opens, the last 2 minutes of the transcript and the conversation the unit saved of
  this recording session go to OpenAI with it, at most 128 messages and 8,192 tokens in all, and the
  held results of this recording session go to OpenAI then and at each wake. Any part of the
  transcript the backend reads with `transcript`, the summaries and titles it reads with
  `past_meetings`, what `wispr_state` says and each function's result go to OpenAI too. The
  backend's search words go to OpenAI's web search.
  Between exchanges the session stays open with its input muted: no room audio goes, only the
  result of a function call that was still running and the unit's word that the room has not heard
  an answer. A pause, a light hold, a press of the Jabra's Mute button and shutdown close GPT-Live's session within 500 ms,
  cut its speech and refuse every function call after them; a backend response already running when someone pauses can finish at OpenAI,
  a web search among them. The session starts with `store: false`, so OpenAI stores no recording
  of it to fork later, and no remote MCP server is declared. With an `openai_wif` provider, the
  unit signs in to OpenAI with its own Google identity and holds no OpenAI key.
- The Deepgram voice (`voice.engine: dgagent`) sends room audio to Deepgram's Voice Agent during an
  exchange only, while the light reads red, from the wake phrase on. When a session opens, the last
  2 minutes of the transcript, the saved conversation and the held results go to Deepgram, and at
  each function call its result goes too. Deepgram sends all of it, with the room's words it
  transcribes, to the maker of the think model it runs: by default OpenAI, or Google when the
  fallback runs. The session's settings carry `mip_opt_out`, so Deepgram does not use the session
  to train its models. Between exchanges no room audio goes to the Voice Agent; a session with a
  pending function can remain open to receive its result.
- On either voice, before an issue is filed, and again before the write when more was said, what the
  room and Wispr said from the exchange before the call's on (or from the exchange of the first call for
  the same title, when that is earlier), Dispatch's project keys, the project and the title go to
  OpenAI, or to the provider that `voice.gptlive.model` names, for the review of the project. Words that
  were deleted from the recording do not go, except in a title: the titles of the issues that were filed
  in that project in the meeting go too, and a voice whose conversation was open when the words were
  deleted can still put them into the title and the text of a new issue.
- On either voice, Dispatch search words, reads and writes go to Dispatch, with the unit's own
  token, and what Dispatch returns goes to the voice's model. Dispatch's search sends the search
  words to its embedding model, Cohere Embed v4 on Microsoft Azure. A requested write sends its text
  to Dispatch; deleting the local recording or transcript does not recall it. For meeting notes, the
  transcript so far goes to the configured summarization provider, and the resulting summary goes to
  Dispatch.
- A message to an agent (`ask_agent`, `tell_agent`) goes through Envoy to the agent's session, with
  the request, at most 300 characters of what the room said, and the recording session's id and
  time range. Envoy keeps messages for 72 hours. The agent reads the message with its own model, so
  the message also reaches that model's vendor.
- A person's message to the voice through Dispatch arrives as the words they typed, and becomes a
  held result as an agent's answer does: it goes where held results go, to the voice's model when
  a session opens and at each wake, and Wispr says it in the room when someone asks for it. One
  that arrives while nothing records is taken and dropped: nothing is stored, and nobody is told.
- A write leaves the unit, and so does a message to an agent: deleting a segment or the session
  recalls neither. An agent that read the transcript through the unit's API keeps what it read.
- The voice record (`voice_record`), which the session's page shows, holds what the room said to
  Wispr and what Wispr said, with when the words were said, each function call with its status,
  each write with its outcome, each message with its reply, each message an agent sent the unit,
  and each message a person sent it through Dispatch. Deleting a session erases its
  record. A segment delete erases each heard and said row of the record whose words were said
  within a second of the segment's span, placed by when the words were said, also after an earlier
  "Delete text and audio" shortened the recording, and such a row the unit writes after that delete
  is not kept. A segment of a merged session that has no recording keeps no time its words were
  said, and the unit can replay audio older than a recording after an outage, so its delete erases
  every heard and said row of the session it came from whose words were heard before the segment
  was stored, with no earlier limit. The record's other rows stay until the session is deleted: a
  write's or a message's text and arguments are what the voice sent, or asked to send, outside the
  unit, a call holds no words, and a reply is an agent's text, which may quote the room.
- `ghost-wispr voice replay --session ID|FILE --corpus FILE --engine gptlive|dgagent --dry-run-acts`
  measures the meeting voice on real requests, as the unit runs it. It plays each session's
  recording in real time into the ALSA loopback's device 1 (`snd-aloop`; `--loopback CARD` names
  its card, `Loopback` by default), and in its own process captures the loopback's device 0
  through the unit's own capture code, live transcription, wake detector, tap and exchange loop,
  with the voice `--engine` names. It opens the loopback's device 0 through ALSA alone, never
  through PortAudio, whose device scan opens every card's microphone: a scan that opens the Jabra
  makes the Jabra send Phone Mute, which the unit running beside the replay reads as a tap of its
  mute button, and a closed unit would resume. A session of the unit's database plays its own
  recordings: a span a segment delete cut out is silence where it was, a merged session plays each
  source's recording from that source's start, and a recording the unit no longer keeps is read from
  Drive into the replay's scratch folder. An export needs its recording, given with `--audio FILE`.
  `--replies FILE` (`{"replies": [...]}`, each with its session, arrival, sender and text)
  delivers the agents' recorded replies to the voice at the times they came, as Envoy delivered
  them, with no `in_reply_to`. The voice's functions read the live Dispatch, Envoy's registry and
  the unit's past meetings, from the unit's database opened read-only. The replay reads Envoy's
  registry without a credential, as the hub's credential-free user, where the unit reads it with
  its broker token: a replay does not act as the unit's Envoy session. A read the hub refuses for
  its credential (401 or 403) makes the run `UNKNOWN`, and the command exits 1. The functions'
  Dispatch writes, Envoy sends and publishes, and the loop's notices go in the report and never
  leave the replay, and the command refuses to run without `--dry-run-acts`. Its scratch folder,
  with the recordings it read from Drive and each run's scratch ledger (its write-ahead log
  included), is erased at the end, whatever way the command ends: each file is overwritten with
  zeros and flushed before it is removed, as the unit erases a recording it removes. The unit's
  own recordings are never touched. Each segment's audio times go on the recording's clock by the
  lowest stored lag of it and of every segment stored after it; where that base rises by more
  than 2 s (a pause, a reconnect or a storing delay), the report lists a clock jump and marks the
  requests across it clock uncertain.
  A request of the corpus (a JSON file of the requests and the outcomes each accepts, kept outside
  this repository) owns the segments of its session stored from its `from` to its `to`; its span
  runs from where its first segment's audio played for 60 s of the recording past its `to`, or to
  the next request, and never past its own session's end. The corpus is refused when an outcome
  could never hold: an act of a function that makes none, or a Dispatch write (`file_issue`,
  `comment`, `put_notes`, `ask_person`) to anything but an issue. `--engine` is repeatable, and
  each engine runs once for each model it compares: GPT-Live for each `--backend-model`
  (`gpt-6-luna` and `gpt-6-sol` when none is given), Deepgram for each `--think-model` (the
  config's think model when none is given). The report lists, for each run, every dry act and
  every reply (whether the voice held it, and the dry send that went to its sender), and for each
  request what the live transcription heard, each function call with its exchange and result,
  what the voice read, did and said, which of its words the room heard, its first audio after the
  request, the answers held past their exchange with how long each waited, and the spoken facts:
  each issue key, number and name the room heard the voice say that no function result,
  transcript or delivered reply of its own meeting held (a name is a capitalized word, and at a
  sentence's start any but the words a sentence opens with, as "The", "Sure" or "It's"). The
  room heard a word when the voice confirmed it delivered, the rule by which the voice record
  calls it said: a word held back from the room, or not confirmed heard, is no word the room
  heard. It marks a request useful when an accepted outcome of its own session holds: an act of
  the accepted function to its target; an answer the room heard from a speech the speaker played;
  silence, no speech the speaker played, heard or not; or a held answer (`speak_held`): a reply of
  the named session, or about the named issue, delivered to the meeting and held, then a speech
  the speaker played in the span whose words the room heard and the judge reads. A speech the
  speaker played inside another speech counts where that speech played; when that speech lay
  across the span's edge, the request is `UNKNOWN`, and the run exits 1. A message that asks no
  reply is an undo, never an ask or a tell. With
  `--judge PROVIDER/MODEL` (resolved as `summarization.model` is, at temperature 0 where its
  provider takes one), a judge of another maker than each voice's default model must agree; a
  request it gives no verdict on, or an answer that holds more than its one verdict object, is
  `JUDGE FAILED`, and the run exits 1. A compared model of the judge's maker runs, and the report
  names the shared maker beside its score. Each run must meet its bars on its own: at least 9 in
  10 of the requests whose words hold the wake word useful, rounded up (a request holds it when
  one of its words is the wake word or a sound-alike, as "Whisper"), every other request useful,
  and on Deepgram a late-answer count of 0, as counted: an `UNKNOWN` count misses it; a run that
  misses one exits 1. The late-answer count of each run is the voice's speeches that started
  inside exchange N and answer an earlier exchange's request that exchange N's own words did not
  ask for: a speech of a conversation opened for one exchange (Deepgram) answers that exchange; a
  speech in a session's first exchange answers it, as no earlier request exists; on a kept
  session (GPT-Live) the judge ties every other speech. The count is `UNKNOWN` with no judge,
  with a speech the judge cannot tie to one request or whose tie leaves out whether it was asked
  for, or with a speech that played inside another's speech. A speech the speaker never started,
  or whose first frame it never took, counts nothing. `--judge-control FILE --control-max-useful
  N` is the judge's control: before anything plays, the judge marks what Wispr said and did on
  the replayed day with each request, from `FILE`; when `FILE` holds no row of the replayed
  requests it gives the judge nothing to read, and when the judge marks more than `N` useful it
  cannot tell a bad answer: either way the replay prints `UNKNOWN` and exits 1. `--judge-control
  FILE` is the question log of the replayed day as it was exported before the log was dropped: a
  JSON array of rows, each with `session_id` and `heard_to` (both needed), `heard_from`, `heard`,
  `vendor_wording`, `engine`, `issue_key`, `outcome`, `answer` and `first_audio_ms`. It prints
  `UNKNOWN` and exits 1 too when it read no request, a request accepts no outcome or owns no
  segment that plays, or no segment played. A configured URL the replay would dial that does not
  parse is refused by its field, without its user information, and no output carries a configured
  password, token or key, nor, even before the config loads, any URL's user information: every log
  line of the live transcription (its client's, its callback's and its sockets'), of the exchange
  loop and of its act runner goes through the same redaction. The `--json` document is redacted
  value by value, so it stays valid JSON with its keys.
- The voice's `/ws` events (`voice_wake`, `voice_exchange_started`, `voice_answer_ready`,
  `voice_spoken`, `voice_record_updated` and `voice_record_erased`)
  carry the recording session's id and no words, and none is stored. `voice_wake` comes as the
  wake is heard, so the exchange that starts a recording session sends it with an empty id: that
  session starts only at the question's first final transcript. The exchange loop sends
  `voice_record_updated` after each record write, including exchange-end room and Wispr words,
  late transcript fragments and call status changes, so an open session page reads the record again.
  A held answer's late fragments wait until 250 ms pass with no new fragment and no decision on
  whether the room heard one, or until the next wake, the conversation's close, or a reading of the
  record to tell a voice what is held, if that comes sooner. Then each run of fragments decided
  together is one write and one `voice_record_updated`; a reading that comes during a burst adds
  one more.
  After a segment deletion commits, `voice_record_erased` tells every open page to drop cached words,
  reject reads already in progress and refresh the affected sessions' records.
- A speech vendor's error message that quotes the text to speak is left out of the journal; the
  unit logs the vendor's status, and a note that the message was left out.

| Setting | Default | Description |
|---------|---------|-------------|
| `voice.enabled` (`GHOST_WISPR_VOICE_ENABLED`) | `false` | Turn the meeting voice on; it needs `speaker_enabled`. While it is on, the live Deepgram request carries `no_delay`, which ends the turn without Deepgram's wait for an entity (such as a spoken issue key) to look complete, so the voice answers fast; it trades some of Deepgram's number and entity formatting for that speed. With the voice off, a recording keeps Deepgram's full formatting |
| `voice.engine` (`GHOST_WISPR_VOICE_ENGINE`) | `gptlive` | The voice: `gptlive` (OpenAI GPT-Live, which the unit's log and warnings call voice B) or `dgagent` (Deepgram's Voice Agent, voice C there). A change takes effect at the next wake; an exchange already open ends on the voice it began with |
| `voice.dgagent.think_model` | `open_ai/gpt-5.6-luna` | The Deepgram voice's model as Deepgram's provider/model; `google/gemini-3.5-flash` stands behind it if it fails. `deepgram/think-fast` is refused: it needs Deepgram's model training, which the Deepgram voice opts out of |
| `voice.wake_phrases` | `[Wispr, Ghost Wispr]` | The phrases that call Wispr; the live Deepgram request carries them, and Dispatch's project keys, as Nova-3 keyterms, with "Whisper" right after "Wispr", since Nova-3 knows how that word sounds. Besides "Whisper", the wake phrase reads "Lispr" and a few other spellings Deepgram writes for the name; never "Mister" and the like |
| `voice.instructions` | the meeting's, in [`internal/config/meeting.yaml`](internal/config/meeting.yaml) | What the voice is told: what it is, and how it works and speaks; blank, the meeting's. [`deploy/inbox/inbox.yaml`](deploy/inbox/inbox.yaml) has the text of the voice on a phone |
| `voice.tools` | the meeting's, in the same file | The functions the voice has, by name; `[]` leaves it none. The unit's log names those it has no access for |
| `voice.keyterms` | — | Words the speech-to-text of the voice on a phone listens for, beside the names of the agents that run |
| `voice.paused_listener` | `false` | A pause from the power button or the page goes to listening, where the paused listener hears only "Wispr, start recording" ([The three states of the microphone](#the-three-states-of-the-microphone)); it needs `voice.enabled`, a build with the listener and the Jabra's mute button. Turned off, a listening unit closes its microphone at once |
| `voice.gptlive.model` | `openai/gpt-live-1.1` with no `providers` | GPT-Live's provider/model, on an `openai` provider. With `openai_wif`, the unit exchanges its Google ID token (`google_credentials_file`) for an OpenAI access token of an hour at most |
| `voice.backend_model` (`GHOST_WISPR_VOICE_BACKEND_MODEL`) | `gpt-6-luna` | The OpenAI model GPT-Live hands each turn to through Responses delegation, which runs web search and the unit's functions. On either voice, it also reviews whether the room named the project of an issue before the unit files it, on the provider of `voice.gptlive.model` |
| `voice.gptlive.reasoning_effort` (`GHOST_WISPR_VOICE_GPTLIVE_REASONING_EFFORT`) | `low` | GPT-Live's backend model's reasoning effort, `none`, `low`, `medium` or `high`; lower answers sooner. Another value warns at start and uses `low` |
| `voice.gptlive.service_tier` (`GHOST_WISPR_VOICE_GPTLIVE_SERVICE_TIER`) | `auto` | GPT-Live's backend model's OpenAI service tier, `auto` (the OpenAI project's setting), `default`, `flex` or `priority` (Fast mode, at twice the price). Another value warns at start and uses `auto` |
| `voice.gptlive.backend_instructions` | the meeting's, in `internal/config/meeting.yaml` | What the backend model is told; blank, `voice.instructions`. A file that sets `voice.instructions` sets or blanks this too |
| `voice.dgagent.provider` | `deepgram` with no `providers` | The Deepgram voice's provider, a `deepgram` one, whose key opens the Voice Agent |
| `voice.dispatch_url` (`GHOST_WISPR_VOICE_DISPATCH_URL`), `GHOST_WISPR_DISPATCH_TOKEN` | — | Dispatch and the unit's own token, for the voice's Dispatch functions; without both, the loop declares no Dispatch function |
| `voice.dispatch_token_env` | `GHOST_WISPR_DISPATCH_TOKEN` | The variable that holds the Dispatch token, and so whom the voice acts as |
| `voice.envoy_url` (`GHOST_WISPR_VOICE_ENVOY_URL`) | — | The Envoy listener the unit registers its own session with while the voice is enabled. `envoy_enabled` controls session events, not this session. Without the URL, the unit opens no Envoy session and declares no agent function, and no agent can tell the meeting anything |

### Agents that speak up

Any agent can tell the meeting something: it sends the unit's Envoy session a message. That
session is open while the voice is enabled; it is titled "Ghost Wispr", in the directory
`ghost-wispr`. A person can give an agent its id, or the agent finds it in Envoy's list of sessions
(`GET /v1/sessions?title=Ghost%20Wispr`). The message becomes a held result of the meeting that
records now: the answer sound plays, LED 2 flashes, and Wispr says it when someone asks. It stays in
writing on the session's page. A message that comes while no meeting records is not kept, and its
sender gets a notice that nobody heard it. A reply to a message the unit sent goes to that message's
meeting; when that meeting was deleted, its sender is told not to quote it. An agent finds the
meeting under way in `GET /api/status` (`active_session_id`), and reads its transcript through the
unit's API (`GET /api/sessions/current/transcript`, `GET /api/sessions/{id}/segments`), which
honours deletions.

## Deployment

The office recorder runs a Ghost Wispr release on a Raspberry Pi 5. Each release has the arm64
binary and the Pi's deploy set, `ghost-wispr-pi-deploy.tar.gz`: the Pi's config, its deployment
settings (`pi.env`), its units, its update scripts and `provision.sh`, with a `manifest.json` that
gives the SHA-256 of each file and of the binary. `deploy/pi/build-deploy-tarball.sh` builds it in
the release workflow.

The release that the Pi installs is the one GitHub marks Latest. Each commit on main gets its
release when its CI passes, and CI runs end in any order, so the workflow creates each release as
not Latest. Then `deploy/pi/release-latest.sh`, one run at a time, marks Latest the newest release
on main. It does so only when that release's commit is main's tip or a descendant of the commit of
the current Latest, or when no release is Latest. So a release whose CI ends late never replaces a
newer release as Latest. A Latest set by hand to an older release on main lasts only until the next
release run; to keep the Pi on an older release, revert the change on main.

- A person provisions a new Pi on the Pi, from the release. `provision.sh --key` makes the Pi's key
  and prints its certificate request. Once the infrastructure repository signs the request,
  `provision.sh --certificate FILE` installs the certificate, and `provision.sh` writes the Google
  credential files, installs the nightly update and joins the tailnet.
- Each night from 03:30 to 06:00, while the recorder is free, the nightly update installs the latest
  release's binary and config together, and puts the whole previous set back when the new release
  does not answer. A launcher runs it under a 45-minute time limit. The update prints a line for each
  install, hold and failure, and a drift line when a provisioning file or Tailscale Serve differs
  from the release. A run that finds the release current reads its files from the copy of the
  release's tarball that the update keeps, and downloads them only when it has no such copy. Once a
  run of the timer installs the release or finds it current, the timer's later runs that night end
  before they ask GitHub anything, as long as the installed files are still the verified set.
- The Pi's Deepgram key and Dispatch token are in Secret Manager. The update and each start of the
  recorder read them with `ghost-wispr pi-secrets`, and the settings page cannot change the
  Deepgram key (`auth.read_only`).
- Settings saved on the page stay in `ghost-wispr.local.yaml` ("Configuration"), which no release
  changes.
- `deploy/pi/check-deploy.sh`, run from a tailnet member device, checks that the Pi runs the latest
  release and that the timer installed it.

The release workflow also pushes the call bridge's two images to GitHub's container registry, tagged
with the release's tag: `ghcr.io/sjawhar/ghost-wispr-bridge`, the release build, and
`ghcr.io/sjawhar/ghost-wispr-bridge-test`, the `callfault` build that the test instance runs.
`deploy/bridge/Dockerfile` builds both, also for each pull request. The release does not wait for
the images: when their push fails, the Pi still gets its release. Each release also publishes
`ghost-wispr-callfault-linux-arm64`, with its `.sha256`: the unit's `callfault` build of the same
commit, whose `/call` admits the test instance's bridge alone. A member runs it on the Pi in place of
the release for one live check, at most 2 hours, with `deploy/pi/callfault-run.sh` (the runbook's
"Run the callfault build"); no update installs it. A pull request's build, from the arm64 artifact
its Release run uploads, runs the same way outside meetings with `deploy/pi/branch-run.sh RUN_ID`
(the runbook's "Run a pull request's build").

Follow the [office recorder Pi runbook](docs/pi-setup.md) for the infrastructure the Pi needs, the
provisioning steps, the update's lines and the acceptance checks.

## API

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/api/sessions?date=YYYY-MM-DD` | List sessions for a date (defaults to today). Each has `test_session`: `true` for a test session (see `POST /api/resume`), `false` for every other session |
| `GET` | `/api/sessions/{id}` | Get session details with transcript segments; `session.test_session` as in the list |
| `GET` | `/api/sessions/{id}/audio` | Stream session audio (supports range requests): `audio/mpeg` for an MP3, `audio/wav` for a WAV, such as a test session's recording |
| `POST` | `/api/pause` | Pause capture: to listening while the paused listener can run, else to closed (see [The three states of the microphone](#the-three-states-of-the-microphone)); a paused unit stays as it is. The state persists through restarts; the active session ends, the recording microphone closes at once, even while its read waits for a device that delivers nothing, and then the recording light goes off; nothing is recorded or sent to Deepgram until resume. If the microphone cannot be closed, the light stays red and `/api/status` warns until it closes. A unit that starts paused opens the recording microphone, and connects to Deepgram, only when it resumes. When enabled, the Pi power button toggles the same control; the Jabra's Mute button closes the microphone instead, and its ring shows Muted in the closed state only. |
| `POST` | `/api/close` | Close the microphone from every state, as the Jabra's mute button does: the active session ends, the paused listener stops, the microphone closes and the Jabra's ring shows Muted. The state persists through restarts; only a resume opens the microphone again. It takes the caller rule of `POST /api/pause`. |
| `POST` | `/api/resume` | Resume a persisted pause. With a configured light, it confirms red before returning, and a missing light refuses the resume; while no capture device is present, it is accepted without a light check, and the light stays off until a microphone can open. A `204` accepts the request, but a second gate-open check can still keep capture paused if the light fails while the session settles; the page receives `status_changed`. Returns `500` if red cannot be confirmed at request time or persistent state cannot be saved. Audio flows only after the paused session has ended and the microphone reopens; while the unit speaks through the Jabra, the microphone reopens once the speech ends, and a pause meanwhile cancels the resume. With `test_session=true`, the capture it opens is a test span, for an acceptance step such as `deploy/pi/accept-voice.sh --step measure-echo`: every session that starts in it is a test session, whose words never leave the unit. A test session gets no summary, refinement, Drive upload, embedding or Envoy event, and no merge takes it; it is deleted like any other. A test session's recording is kept as WAV: 16-bit mono PCM at the rate the microphone opened at, the samples the unit captured, with no MP3 encode, for the measurements that read the room (`ghost-wispr measure wake -phrases`, `measure labels`, `measure cut-phrases`). The span lasts through holds for the light or a call's link, and ends at the next resume without the flag. Only a process on the unit may ask for it (a loopback connection with no `X-Forwarded-For`): any other caller gets `403`. It returns `409` while capture is not paused, `400` for any value but `true`, and `503` from a unit that cannot start test sessions. |
| `GET` | `/api/status` | `paused` (the switch: on in listening and in closed), `capturing` (audio is flowing), `listener_ready` (whether a pause would go to listening now: the paused listener is on, its spotter has loaded and the Jabra's button is attached; a pause before then closes the microphone, and it stays closed once the listener is ready), `capture_state` (`paused` in closed, `listening` while only the paused listener holds the microphone, `light_unavailable` while the switch is on but the recording light is missing or does not read back red, `link_lost` while the switch is on but a call's link to the call bridge is lost, also from a start in the middle of a call, until the bridge links again or the call ends 2 min 15 s after the loss, `resuming` from a resume until the microphone has started, or the start failed, for at most 30 s, or for as long as the microphone waits for speech on the Jabra to end before it opens (Deepgram then connects in the background), `stalled`, `mic_unavailable`, `no_audio` once no audio has reached the recording for 2 s: the microphone is closed, and the light off, until it opens again, or `capturing`), `kept_raw_recordings` and `kept_raw_bytes` (every raw `.pcm` recording the app keeps: those of sessions that ended without a recording, which it tries again to save after every Drive sync sweep, those beside a saved recording, which it erases once Drive has it, and those it neither saves nor erases), `kept_raw_by_hand` (the sessions of those last ones, which wait for a person), `gc_hold` (null, or the last GC pass held back because Drive sync is off, has no folder, or cannot verify that Drive still has the session audio), `unverified_sessions` (sessions an earlier version synced that GC keeps until a sync re-checks their Drive documents), `unit_only_sessions` (sessions kept on this unit only, with their audio, because their Drive folder is gone or unreadable; with a warning while there are any), the active session, `voice`: `mid_answer_gaps` (the times since the service started that GPT-Live's audio resumed after a quiet of 2 s or more in the middle of an answer whose text had all come, each of which can record words as heard before they played; see Meeting voice), and `call`: `state` (`none`, `checking` from a bot's join until its chat check, `live` after it, also while paused; kept with the call's event across restarts, in `call-state.json` beside the database, which names the build that kept it: the release does not take up a call the callfault build kept, nor the other way), `event` (the call's event id), `link` (`up`, `down`, or `version_mismatch` after the call pool's bridge named no link version this unit accepts, also after a restart, until a link that shares one), `hears_room`, `build` (`release` or `callfault`), `link_versions` (the list the call pool's bridge named at its last link, kept across restarts; absent until that bridge has linked once), `pi_link_versions` (the list this unit accepts, which `ghost-wispr link-versions` prints as a JSON array), `rate_fault` (null, or the bridge's last report that the call's audio was off its rate, `samples_per_second` and `at`, until the next call starts; the page warns while it is set) and `stats` (the call's readings for the live checks, from its start until the next call's: `delay_ms.call_to_office` with the `p50`, `p99` and `p999` of the call mix's one-way delay change, each frame's receive time less its sender's clock, less the call's smallest, from 1 ms buckets 2 s either side of the first frame's, null before a frame; `delay_out_of_range`, the frames outside those buckets; `ping_rtt_ms` with the `p50`, `p999` and `max` of the pings' round trips, null before one; `late_frames.call_input`; `link_down_count`; and `link_down_gaps_ms`, each ended link-down's length, in order) |
| `WS` | `/ws` | Real-time events (transcripts, session state) |
| `WS` | `/call` | The call bridge's link: one bridge at a time. The account the table gives `call_preference` takes `/call` from another holder, whose link closes, and a dial of the holder's own account takes `/call` from its earlier connection once the unit has heard nothing on that connection for as long as counts the link down: 250 ms in a call after the chat check, else 750 ms (before that it is another instance of the pool, and gets `409`); any other second client gets `409`. A request that is not a WebSocket handshake, such as a `HEAD`, gets `400` and takes nothing. While a call goes on, only its own bridge or the preferred one changes it: another bridge's link closes with `1013` `call_held` before the unit's hello. |

The unit answers `400`, and runs no route, when an admitted request reaches it on a path under
`/api/` with a query string that Go's URL decoder refuses: one with a percent escape that is no byte
(`?since=%ZZ`), a semicolon anywhere (`?speaker=a;b`), or more than 10,000 parameters. A request
that is not admitted gets its `401` or `403` instead, whatever its query: one from a caller the unit
refuses, or a `POST`, `PATCH`, `PUT` or `DELETE` from another site's page. Without the `400`, each
parameter the decoder cannot read would drop out, and above 10,000 parameters the whole query would,
the readable ones included. The route would answer as if they had not been sent.

A caller through Tailscale Serve does not get that `400`. Serve drops the same parameters before it
forwards the request, above 10,000 the whole query, and the route answers as if they had not been
sent. Send well-formed queries: percent-escape each value, and separate parameters with `&`.

### Who may use the API

Before any route runs, Ghost Wispr resolves who each request comes from, the first of:

1. **The unit itself**: a request on the loopback with no `X-Forwarded-For` header, such as the
   nightly update's reads of `/api/status`. Tailscale Serve sets that header on each request it
   passes, to the client's one address, which is then the request's source. A request whose
   header holds more than one address, or one that is not an address, is nobody's.
2. **A Google account**: a request with `Authorization: Bearer <Google ID token>`. The token must be
   signed RS256 with Google's keys, which the unit fetches from Google and keeps for the max-age of
   their answer, for the audience `public_url`, unexpired, from Google's issuer, with a verified
   `email`, which names the account. A token that fails any of these is refused, and the request
   never falls back to another identity. With no `public_url`, every token is refused.
3. **A member**: a request through Serve from a tailnet address, with the `Tailscale-User-Login` that
   Serve sets for a person's own device, whose domain, the part after its last `@`, is one of
   `auth.member_domains`.
4. **Nobody**: anything else, such as a tagged device or a routed address with no token.

The table `auth` in `ghost-wispr.yaml` says which of them may use which routes. Each row names a
kind, `pi`, `member`, or `account` with the account's exact `email`, and its routes: `api`, every
route but `/call`, or `call`, `/call` alone, the call bridge's link. `call_preference` marks the
account that takes `/call` from another holder, and belongs on that account's `call` row: on any
other row it is dropped, with a warning, and a table that gives it to more than one account is left
out whole, with a warning, so the unit runs as with no table. A caller the table does not name gets
`401`, and a caller on a route outside its row gets `403`. The settings page cannot change the table.

```yaml
auth:
  enforce: false
  member_domains: [example.com]
  rows:
    - {kind: pi, routes: api}
    - {kind: member, routes: api}
    - {kind: account, email: agent-box@example-project.iam.gserviceaccount.com, routes: api}
    - {kind: account, email: call-bridge@example-project.iam.gserviceaccount.com, routes: call, call_preference: true}
```

While `enforce` is false, a request the table would refuse is served, and logged as
`AUTH-WOULD-REFUSE` with its kind, principal, route pattern and source, so each caller that needs a
row or a token shows before the table is enforced. Three parts of the table are enforced from the
start: `/call`, each request from the call pools' subnet, `10.126.0.64/26`, and an account whose rows
name `/call` alone, a call pool's, on every other route. So the pool accounts open `/call` and reach
nothing else, and no other caller opens `/call`. Each refusal is logged as `AUTH-REFUSED`, and an
`AUTH-COUNT` line each hour counts the requests served and refused by kind and by source range.
No line holds a query, a body or the `Authorization` header, and each `AUTH-` line is written
whatever `log_level` says, so the observe report sees every one. An agent on a Google Cloud VM gets its
token from the VM's metadata server with `format=full`, or with
`gcloud auth print-identity-token --audiences=<public_url> --include-email`.

With no table, or no `public_url`, the unit refuses `/call` and each request from outside the
tailnet (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`) but its own, and serves the rest. Basic auth, when
`GHOST_WISPR_AUTH_TOKEN` is set, applies before the table: it refuses every request without that
Basic header, so no bearer token reaches the table, and the call bridge cannot link while it is set.

So that a page on another site, open in a member's browser, cannot use the API with that member's
login, a WebSocket handshake (`/ws`, `/call`) and every `POST`, `PATCH`, `PUT` and `DELETE` whose
`Origin` header names another site (or `null`) get `403`. The accepted origins are the host the
request came to and `public_url`. A client that sends no `Origin`, such as `curl`, an agent or the
call bridge, is not affected.

### The record of a deleted session

Every delete of a session leaves a record in the journal, in two kinds of line. A reader
matches them by `session_id` and time, not by `session_id` alone: a restore can bring a deleted
session's id back, and a second delete of it leaves its own lines.

- `SESSION-DELETED`, one for each session row the delete removed, with `session_id`,
  `test_session`, `segments_deleted` and `voice_records_deleted`. The store writes it, so a
  delete through `DELETE /api/sessions/{id}` and the age delete that garbage collection makes
  both leave it. The counts are read in the delete's own transaction.
- `SESSION-DELETED-BY`, one for each of the same sessions, with `session_id`, `by` and
  `principal`: who asked. For a delete the API served, `by` is the kind of the caller's
  principal and `principal` its name, as [Who may use the API](#who-may-use-the-api)
  resolves them: `pi` for any process on the unit, a person's or an agent's shell there
  included, `member` with the login, `account` with the token's email, `nobody` for an
  admitted caller the unit could not identify, or `invalid` for one whose bearer token failed
  a test, which a unit that does not enforce its table still serves. The age delete that
  garbage collection makes is `by=gc`. `by=unknown` means the route ran outside the caller
  check, which a released build never does. `principal` is `-` for `nobody`, `invalid`,
  `unknown` and `gc`. On a unit that has an `auth` table and does not enforce it, the
  `AUTH-WOULD-REFUSE` line just before a delete by `nobody` or `invalid` holds the source
  address. A unit with no table logs no source for them.

The time is the record's own `timestamp`. No line holds a word of the session: no title,
transcript, speaker name or voice-record text. Each is written whatever `log_level` says, as
each `AUTH-` line is, so a unit set to `warn` still accounts for every session it removed. On
the Pi:

```bash
sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service -o cat | grep SESSION-DELETED
```

Four deletes leave all or part of that record out:

- One made outside the app, with the `sqlite3` shell against the database file, writes
  nothing: the app never sees it.
- A delete by a release older than this record, after a rollback, writes nothing.
- A delete the unit stops in the middle of. If it stops between the delete's commit and the
  `SESSION-DELETED` line, the rows are gone and no line was written. That line is written
  after the commit on purpose, so that a delete which rolled back leaves no line claiming a
  recording went; the cost is that window. `SESSION-DELETED-BY` is written after the erase
  from the database log and backup, so a stop during that erase leaves `SESSION-DELETED` with
  no caller line.
- A delete shortly before a power cut. journald writes the journal to the card every 5 minutes
  (`deploy/pi/files/journald-ghost-wispr.conf`), so a cut in that time can lose both lines of
  a delete that finished.

### Envoy events

With `envoy_enabled`, Ghost Wispr publishes `session_started`, `session_ended` and `summary_ready`
to the Envoy hub's listener at `envoy_hub_url` (`GHOST_WISPR_ENVOY_HUB_URL`), such as
`http://hub.example.ts.net:9020`, through its `POST /v1/messages/publish`. Envoy stores the events under
`notifications.ghostwispr.<session>.{session.started,session.ended,summary.ready}`, with the
summary and payload Envoy's Ghost Wispr normalizer writes. No event carries a session's title,
summary or transcript, because Envoy keeps every event for 72 hours and a segment deletion cannot
recall it. Each payload is a JSON object of strings: `event_type`, `session_id`, `started_at`,
`ended_at` (once the session has ended), `duration` in seconds, `created_at`, `drive_folder_url`
(once the session has a Drive folder) and `session_url` (`public_url` + `/api/sessions/{id}`, when
`public_url` is set). `summary_ready` adds `summary_preset`, `summary_model`, `version` and
`payload_type`. To read the text, fetch `session_url`, which returns what is left after any
deletion. `GET /api/openapi.json` describes the publish under `webhooks`.

Every send of one event carries the same `idempotency_key`, the name-based UUID of
`<session>.<event>` (and `.<version>` for `summary_ready`), so Envoy stores and delivers a resend
once. An event the hub does not take stays pending, and the five-minute sweep sends it again;
recording does not depend on it. With Envoy enabled and no `envoy_hub_url`, no event is sent and
the start warns. The NATS and webhook settings, such as `envoy_webhook_url` and
`envoy_webhook_secret_name`, are gone ("Removed settings"), and a start that finds one, or a
leftover `GHOST_WISPR_ENVOY_WEBHOOK_SECRET`, warns.

With `GHOST_WISPR_ENVOY_BROKER_URL` set, each call the running unit makes to the hub presents a
broker token: an event's publish, the meeting voice's session (`voice.envoy_url`) and the agent
functions' registry reads. At its first call the unit reads the audience the broker's
`GET /v1/settings` names (`google_exchange_audience`), mints its Google ID token for it from
`google_credentials_file`, and trades that at the broker's `POST /v1/oauth/token` (an RFC 8693
token exchange, subject type `urn:envoy:params:oauth:token-type:google-identity`) for an access
token bound to a P-256 key the process makes and never writes down. The token acts as the unit's
Envoy session, the one its voice registers. Each call carries `Authorization: DPoP <token>` and a
DPoP proof of that key (RFC 9449), and follows no redirect. From 5 minutes before the token lapses
(half its life, for a token shorter than 10 minutes), the next call starts a renewal behind the
calls, which keep presenting the token until 30 s before it lapses. For a token of a minute or less
both points are half its life, so the call there waits for the trade. While the token is still
presented, the first call 30 s after a failed renewal starts another. A 429, a 5xx or a
refused proof keeps the token; the broker's other refusals end it. After the hub answers `401`
`BROKER_TOKEN_NOT_ACTIVE`, or the broker ends the token, the next call trades again. A call
whose trade fails is not sent: an event stays pending for the sweep, and the voice session retries
its open. Each trade that lands logs `envoy: traded the unit's Google identity for a broker token`
with its session and expiry. The broker takes the trade only while its `BROKER_VM_SERVICES` lists
the unit's service account.

The voice session's NATS connection presents the same token. Its CONNECT carries the token as its
token and, as its signature, a proof of the same key over the nonce the server sent that connection
(a DPoP proof with `htm` `CONNECT` and `htu` `nats:connect`, naming the token's hash and the
nonce), beside the placeholder user JWT `-` that has nats.go sign the nonce, as legion's
`natscred.Session` does. The hub's auth service then admits the connection as the session the token
names, with that session's own grant, instead of the shared credential-free user. The session takes
its token before it dials, since the hub allows a CONNECT two seconds, and each redial takes its
token before it opens a socket: with none, it opens none and sends no CONNECT. After a failed read,
each redial for the next 30 s fails at once, and then the broker is asked again. At the token's
renewal moment, and at least every 30 s, the session reads the token held, renewing it when due,
and reconnects when that is one its connection has not presented, an HTTP call's renewal too, so
the hub need not end the user it admitted for the old one; that is best effort, since a broker that
cannot renew leaves the connection on its token until the hub ends that user, at the token's expiry
or ten minutes after it admitted it, and nats.go then redials with the token held. A hub that sends
no nonce, which runs no auth service, is refused a token. The hub's answer to each CONNECT is read
against the token that CONNECT presented: an `Authorization Violation` is a refusal of it, and an
admitted user's expiry is none. As legion's envoy-client does, a token refused twice is dropped and
the next CONNECT trades for another, and one token is dropped per outage until a connection is
admitted again, so an auth service that is away costs one trade; a token refused at an open is
dropped too. Errors of a connection that presents a token are logged in nats.go's own words for
their class, or as withheld: a server's text, which could repeat the token or the proof, reaches no
error or log of the session.

The variable must be `https` (or `http` to a loopback host, for a local broker), with no user info,
query or fragment: the broker's settings choose whom the unit's ID token is good for. A value that
is not one stays set, a start warning names why, and no call goes to the hub until it is fixed:
the calls are not sent with no credential. It must be
the broker's own public URL, the address the hub's listener checks tokens with, since the broker
checks each proof against that URL; and `envoy_hub_url` and `voice.envoy_url` must be the hub
listener's public URL, since the listener checks each proof against it. Another name or an address
of the same server fails every proof. Without the variable, each call reaches the hub with no
credential, which the hub still takes from a tailnet device, and the start logs that. On the office
Pi, `update.sh` writes the variable's `.env` line when `.env` has no such entry, at each nightly
update and each start of the recorder, from `pi.env`'s `PI_HOST` and `PI_ENVOY_BROKER_SERVICE`
(docs/pi-setup.md, "Give the recorder its broker"). The CLI's probe (`agent-probe`) and its other
Envoy reads present no token, on HTTP or on NATS.

## Development

```bash
# Run backend tests (cmd/ghost-wispr embeds the web build, so run `make build` first)
go test ./...

# The tests of some packages put their temporary directories in /dev/shm when it is a usable memory
# filesystem. Where /dev/shm counts against a container's memory limit, keep them on disk: with
# GHOST_WISPR_TEST_TMP_ON_DISK=1 they stay in GOTMPDIR, else TMPDIR, else /tmp
GHOST_WISPR_TEST_TMP_ON_DISK=1 go test ./...

# The build with the paused listener, as CI and the release build it: fetch sherpa-onnx's static
# libraries and its model (checked against pinned sha256s), then build and test with -tags kws
deploy/sherpa/fetch.sh
go test -tags kws ./...

# A test run too heavy for your machine, on GitHub's runners: the Heavy workflow runs one command
# at a pushed commit in 1 to 20 jobs side by side, each with HEAVY_SHARD (0 to runs-1) and
# HEAVY_SHARDS set, and keeps each job's output as an artifact for 3 days. GitHub shows the run's
# jobs as checks on the commit at the tip of the branch the run is dispatched on, so dispatch it on
# a scratch branch whose tip is an empty commit of its own (on main, so the run uses main's
# heavy.yml): then no Heavy check lands on main's newest commit or on a pull request's commits.
# -timeout 0 lifts go test's 10-minute limit; the workflow's timeout input (60 minutes by default)
# bounds the command.
git fetch origin main
scratch=$(git commit-tree -p origin/main -m 'scratch: dispatch a Heavy run' 'origin/main^{tree}')
branch=heavy-scratch-$(git rev-parse --short HEAD)
git push origin "$scratch:refs/heads/$branch"
gh workflow run heavy.yml --ref "$branch" -f ref="$(git rev-parse HEAD)" -f runs=4 \
  -f cmd='go test -race -count=20 -timeout 0 ./internal/voice'
# When the run has ended: git push origin --delete "$branch"

# Run frontend tests
cd web && npm test

# Frontend dev server (with hot reload, proxies API to :8080)
cd web && npm run dev
```

## License

MIT
