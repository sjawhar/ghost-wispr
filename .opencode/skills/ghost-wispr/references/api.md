# Other routes of the recorder

List sessions, follow events, control the recordings or speak through the speaker. The first rule in SKILL.md says which of these routes need a person's request.

## Browse sessions

```bash
# Available dates
curl -s "$GHOST_WISPR_HOST/api/dates" | jq

# Sessions for a date
curl -s "$GHOST_WISPR_HOST/api/sessions?date=2025-05-16" | jq

# Full session with transcript segments
curl -s "$GHOST_WISPR_HOST/api/sessions/{id}" | jq
```

## Cross-session queries

```bash
# How many standups this month?
curl -s "$GHOST_WISPR_HOST/api/sessions/aggregate?preset=standup&date_from=2025-05-01T00:00:00Z&group_by=date" | jq

# All sessions grouped by type
curl -s "$GHOST_WISPR_HOST/api/sessions/aggregate?group_by=preset" | jq
```

## What happened since I last checked?

```bash
# Poll for new events
curl -s "$GHOST_WISPR_HOST/api/events" | jq

# Continue from last cursor
curl -s "$GHOST_WISPR_HOST/api/events?cursor=42&types=session_ended,summary_ready" | jq
```

## Manage recordings

```bash
# Returns 409 while capture is paused.
curl -s -X POST "$GHOST_WISPR_HOST/api/sessions/start"
# Pause stops the microphone and ends the active session until resume.
# GET /api/status shows "paused" and "capturing".
curl -s -X POST "$GHOST_WISPR_HOST/api/pause"
curl -s -X POST "$GHOST_WISPR_HOST/api/resume"
curl -s -X POST "$GHOST_WISPR_HOST/api/sessions/current/stop"
```

## Speak text through TTS

```bash
# Speak text through the speaker
curl -s -X POST "$GHOST_WISPR_HOST/api/tts/speak" -H 'Content-Type: application/json' -d '{"text": "Hello, this is the agent"}'

# Check status
curl -s "$GHOST_WISPR_HOST/api/tts/status/{id}" | jq
```

## Quick Reference

| Action | Endpoint |
|--------|----------|
| Keyword search | `GET /api/search?q=TERM` |
| Semantic search | `GET /api/search/semantic?q=TERM` |
| Context window | `GET /api/sessions/{id}/context?q=TERM` |
| Speaker filter | `?speaker=NAME` on search or segments |
| Aggregate | `GET /api/sessions/aggregate?group_by=date\|preset` |
| Event polling | `GET /api/events?cursor=N` |
| Session list | `GET /api/sessions?date=YYYY-MM-DD` |
| Live transcript | `GET /api/sessions/current/transcript` |
| Meeting under way | `GET /api/status` (`active_session_id`) |
| New lines of a meeting | `GET /api/sessions/{id}/segments?since=MS&until=MS` |
| Session detail | `GET /api/sessions/{id}` |
| Start/stop | `POST /api/sessions/start`, `POST /api/sessions/current/stop` |
| TTS speak | `POST /api/tts/speak` |
| TTS status | `GET /api/tts/status/{id}` |
| Resummarize | `POST /api/sessions/{id}/resummarize` |
| Config | `GET /api/config`, `PATCH /api/config` |
| OpenAPI spec | `GET /api/openapi.json` |

## Notes

- Dates use RFC3339 format: `2025-05-16T00:00:00Z`
- Speaker filter accepts names (`Odile`, case-insensitive) or indices (`0`, `1`)
- Semantic search returns HTTP 501 if no embedding provider configured — fall back to keyword search
- Event polling uses cursor-based pagination: pass `next_cursor` from previous response
- Ghost Wispr publishes `session_started`, `session_ended` and `summary_ready` events to the Envoy hub when `envoy_hub_url` is configured. Envoy stores them under `notifications.ghostwispr.<session>.{session.started,session.ended,summary.ready}`. No event carries a title, summary or transcript text: read the current text from the session itself (`GET /api/sessions/{id}`, the payload's `session_url`), since a segment deletion can change it after the event was sent.
