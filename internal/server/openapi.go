package server

import (
	"encoding/json"
	"slices"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// providerSchema is one model provider of GET /api/config's providers: an
// endpoint, the wire API it speaks and how the unit signs in to it. It names
// no secret.
var providerSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"api": map[string]any{
			"type":        "string",
			"enum":        config.APIs,
			"description": "The wire API the provider speaks: openai (the OpenAI API), anthropic (the Anthropic API), vertex (Vertex AI), gemini (the Gemini API), deepgram, elevenlabs or google-tts (Google Cloud Text-to-Speech)",
		},
		"url":      map[string]any{"type": "string", "description": "The API's base URL, such as a model gateway's; absent is the API's public address"},
		"project":  map[string]any{"type": "string", "description": "Vertex AI: the Google Cloud project"},
		"location": map[string]any{"type": "string", "description": "Vertex AI: the location, such as global or us"},
		"labels": map[string]any{
			"type":                 "object",
			"additionalProperties": map[string]any{"type": "string"},
			"description":          "Vertex AI: the request labels each generateContent and streamGenerateContent call carries, which Vertex AI copies into Cloud Billing for pay-as-you-go traffic",
		},
		"auth": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind": map[string]any{
					"type":        "string",
					"enum":        config.AuthKinds,
					"description": "How the unit signs in: api_key (a key from the variable env names), google (a Google access token, by workload identity or Application Default Credentials), google_id_token (a Google ID token for audience) or openai_wif (an OpenAI access token in exchange for the unit's Google ID token)",
				},
				"env":                  map[string]any{"type": "string", "description": "api_key: the environment variable that holds the key; the key itself is never served"},
				"read_only":            map[string]any{"type": "boolean", "description": "api_key: the deployment owns the key, so settings cannot replace it"},
				"audience":             map[string]any{"type": "string", "description": "google_id_token: the ID token's audience"},
				"identity_provider_id": map[string]any{"type": "string", "description": "openai_wif: OpenAI's identity provider id, not a secret"},
				"service_account_id":   map[string]any{"type": "string", "description": "openai_wif: OpenAI's service account id, not a secret"},
			},
		},
	},
}

// configSchema documents the settings of GET and PATCH /api/config (a JSON
// merge patch has the same shape) that the settings page reads and changes,
// and the read-only fields GET reports; the other settings are untyped.
var configSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"gc": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"enabled": map[string]any{
					"type":        "boolean",
					"description": "Run garbage collection every hour",
				},
				"max_age_days": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"description": "Age policy: delete ended sessions with a completed summary (synced ones only while Drive sync is on) older than this many days, counted from when they started or, for a session restored from Drive, from its restore. 0 means no limit: no session is deleted for its age.",
				},
				"max_audio_size_mb": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"description": "Audio budget: past it, GC removes the oldest sessions' audio files and keeps the sessions. 0 means no limit: no audio is removed to free space.",
				},
			},
		},
		"models": map[string]any{
			"type":                 "object",
			"readOnly":             true,
			"description":          "GET only: what each role calls as the running process resolved its configuration, environment overrides included: the provider/model of live_transcription, batch_transcription, summarization, embedding, concierge and tts; tts_voice, the tts role's voice; gptlive, voice B's provider/model; and dgagent_provider, voice C's provider. An empty value is a role the configuration does not set. A PATCH cannot set it.",
			"additionalProperties": map[string]any{"type": "string"},
		},
		"providers": map[string]any{
			"type":                 "object",
			"readOnly":             true,
			"description":          "GET only: the model providers the configuration names (providers:), by name. Each role's provider/model names one. No secret: an api_key provider names the variable that holds its key. A PATCH cannot set it; GET /api/providers says whether each one signs in.",
			"additionalProperties": providerSchema,
		},
		"local_settings": map[string]any{
			"type":     []string{"object", "null"},
			"readOnly": true,
			"description": "GET only: the store's report of the local settings file, ghost-wispr.local.yaml beside the release config. " +
				"An object of the settings the running configuration took from that file, by their keys in a config file: those the start applied, as each settings save has changed them since. " +
				"A null in it is an entry of a map setting that the file deletes, such as a provider. It holds only the keys the configuration reads: a key of the file that no setting reads is left out. Each provider's auth is left out. " +
				`When the start did not apply the file (it does not parse, or a value does not fit its setting), {"applied": false, "error": "<why>"}, where why is the kind of fault and its line, never a value or a key of the file, such as "a value that does not fit its setting at line 4" or "not valid YAML near line 2": the release config applies alone, and each PATCH is refused. ` +
				"null when there is no local settings file. deploy/pi/check-deploy.sh takes the local settings from this report, not from the file. A PATCH cannot set it.",
		},
		"revision": map[string]any{
			"type":        "object",
			"readOnly":    true,
			"description": "GET and PATCH answers only: the state of the configuration the answer holds. count rises by one with each change in this run of the unit, which run names (it changes with each start, and count starts again from 0). Of two answers in one run, the one with the higher count holds the later state, whichever order they arrive in.",
			"properties": map[string]any{
				"run":   map[string]any{"type": "string"},
				"count": map[string]any{"type": "integer", "minimum": 0},
			},
		},
		"provider_keys": map[string]any{
			"type":                 "object",
			"writeOnly":            true,
			"description":          "PATCH only: the key of each named provider that signs in with one (auth.kind api_key), saved under the variable its auth.env names, in the unit's .env file. A provider that signs in another way, or whose auth.read_only is true, takes no settings key: the PATCH is refused with 400. GET never serves a key.",
			"additionalProperties": map[string]any{"type": "string"},
		},
		"summarization": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"model":   map[string]any{"type": "string", "description": "Summaries and titles: the provider/model, such as vertex/gemini-3.5-flash-lite"},
				"presets": map[string]any{"type": "object", "description": "The summary presets, by name. In a PATCH, null deletes one; a preset's fields left out keep their values, and a model or description of \"\" clears it (a preset with no model uses summarization.model)"},
			},
		},
		"tts": map[string]any{
			"type":        "object",
			"description": "Text-to-speech: what voice A and POST /api/tts/speak speak with. A change applies from the next speech, with no restart.",
			"properties": map[string]any{
				"model": map[string]any{"type": "string", "description": "The provider/model, such as vertex-us/gemini-3.8-flash-tts; empty turns text-to-speech off. A model no provider serves is refused with 400. A new model speaks in its own default voice (voice becomes empty) unless the same patch names a voice."},
				"voice": map[string]any{"type": "string", "description": "The model's voice, such as Kore; empty is the model's default"},
			},
		},
		"recording_rules": map[string]any{
			"type":        "array",
			"readOnly":    true,
			"items":       map[string]any{"type": "string"},
			"description": "GET only: the rules the web UI shows under Recording rules, each as written in recording_rules. GHOST_WISPR_RECORDING_RULES overrides it with a JSON list of strings while the variable is set. A settings save (any PATCH /api/config) never writes the override's rules into the local settings file, ghost-wispr.local.yaml beside the release config: once the variable is removed, the config's rules apply. Empty when none are set; the page then shows no Recording rules button. A PATCH cannot set it.",
		},
		"voice": map[string]any{
			"type":        "object",
			"description": "The meeting voice. A change applies from the next exchange, with no restart.",
			"properties": map[string]any{
				"enabled": map[string]any{
					"type":        "boolean",
					"description": "Turn the meeting voice on or off",
				},
				"engine": map[string]any{
					"type":        "string",
					"enum":        []string{"tts", "gptlive", "dgagent"},
					"description": "The voice that answers: tts (voice A, text-to-speech, with the tts role), gptlive (voice B, speech-to-speech: OpenAI GPT-Live) or dgagent (voice C, voice agent: Deepgram)",
				},
			},
		},
	},
}

// envoyPayloadSchema is the payload of every event sent to Envoy, the JSON
// object of strings Envoy's Ghost Wispr normalizer writes: no text of the
// session or meeting, only which it is, when it ran, and where to read it.
var envoyPayloadSchema = map[string]any{
	"type":                 "object",
	"additionalProperties": false,
	"required":             []string{"event_type", "session_id", "started_at", "duration", "created_at"},
	"properties": map[string]any{
		"event_type":       map[string]any{"type": "string", "enum": []string{"session_started", "session_ended", "summary_ready"}},
		"session_id":       map[string]any{"type": "string", "description": "For a meeting's notes, the meeting's first session, or the meeting's id when it has no session left"},
		"started_at":       map[string]any{"type": "string", "format": "date-time"},
		"ended_at":         map[string]any{"type": "string", "format": "date-time", "description": "Absent until the session ends"},
		"duration":         map[string]any{"type": "string", "description": "Whole seconds from start to end; 0 until the session ends"},
		"created_at":       map[string]any{"type": "string", "format": "date-time", "description": "When the event was sent"},
		"drive_folder_url": map[string]any{"type": "string", "format": "uri", "description": "The session's Google Drive folder; absent until the session has one"},
		"session_url":      map[string]any{"type": "string", "format": "uri", "description": "GET it for the session's current title, summary and transcript (public_url + /api/sessions/{id}); for a meeting's notes, the meeting's first session's; absent when public_url is not set, or the meeting has no session left"},
		"summary_preset":   map[string]any{"type": "string", "description": "summary_ready only: the preset that made the session's summary; meeting_notes for each version of a meeting's notes, an emptied one included, since notes are made by no session preset"},
		"summary_model":    map[string]any{"type": "string", "description": "summary_ready only: the model that made the summary, or the notes version; absent for a notes version a new generation emptied"},
		"version":          map[string]any{"type": "string", "description": "summary_ready only: the summary version this event announces, or for a meeting's notes the notes version"},
		"payload_type":     map[string]any{"type": "string", "description": "summary_ready only: summary_ready"},
		"meeting_id":       map[string]any{"type": "string", "description": "summary_ready of a meeting's notes only: the meeting. A session in a meeting announces no summary_ready of its own; one in no meeting sends none of the meeting fields"},
		"meeting_url":      map[string]any{"type": "string", "format": "uri", "description": "summary_ready of a meeting's notes only: GET it for the meeting's current notes (public_url + /api/meetings/{id}); absent when public_url is not set"},
		"event_id":         map[string]any{"type": "string", "description": "summary_ready of a meeting's notes only: the meeting's calendar event; absent for an office meeting"},
		"issues":           map[string]any{"type": "string", "description": "summary_ready of a meeting's notes only: the keys of the issues that notes version names, joined by commas; for a version a new generation emptied, the meeting's issues"},
	},
}

// apiSecurity is the security of each route but /call (README "Who may use
// the API"): an agent or a service presents a Google ID token for public_url
// (bearerAuth) of an account the table names; a unit that sets
// GHOST_WISPR_AUTH_TOKEN also takes Basic auth (basicAuth), before the table.
// The unit itself and a member's own device, through Tailscale Serve, need
// neither: the table names them by where the request comes from.
var apiSecurity = []map[string][]string{{"bearerAuth": {}}, {"basicAuth": {}}}

// voiceRowFields is the schema of one row of an exchange on GET
// /api/sessions/{id}/voice-record: its id in the record, when it came, and
// the fields more names, each always present but those optional names.
func voiceRowFields(more map[string]any, optional ...string) map[string]any {
	fields := map[string]any{
		"id": map[string]any{"type": "integer", "description": "The row's id in the record"},
		"at": map[string]any{"type": "string", "format": "date-time"},
	}
	for name, schema := range more {
		fields[name] = schema
	}
	required := make([]string, 0, len(fields))
	for name := range fields {
		if !slices.Contains(optional, name) {
			required = append(required, name)
		}
	}
	slices.Sort(required)
	return map[string]any{"type": "object", "required": required, "properties": fields}
}

// voiceReplySchema is an agent's reply on the voice record: its text, and
// whether it is held for the room to ask for.
var voiceReplySchema = voiceRowFields(map[string]any{
	"text": map[string]any{"type": "string", "description": "The agent's reply as written, in plain text"},
	"held": map[string]any{"type": "boolean", "description": "The reply waits for the room to ask for it (\"Wispr, go ahead\"); false once its recorder session ended"},
})

// voiceExchangeSchema is one exchange of GET
// /api/sessions/{id}/voice-record (voiceExchangeView).
var voiceExchangeSchema = map[string]any{
	"type":     "object",
	"required": []string{"session_id", "exchange", "at", "heard", "said", "held", "calls", "writes", "messages", "replies"},
	"properties": map[string]any{
		"session_id": map[string]any{"type": "string", "description": "The recording session the exchange happened in: this one, or one merged into it"},
		"exchange":   map[string]any{"type": "integer", "description": "The exchange's number in its recording session"},
		"at":         map[string]any{"type": "string", "format": "date-time", "description": "When its first row came"},
		"heard": map[string]any{"type": "array", "description": "What the room said, as heard", "items": voiceRowFields(map[string]any{
			"text": map[string]any{"type": "string"},
			"held": map[string]any{"type": "boolean"},
		})},
		"said": map[string]any{"type": "array", "description": "Voice words confirmed heard", "items": voiceRowFields(map[string]any{
			"text": map[string]any{"type": "string"},
			"held": map[string]any{"type": "boolean"},
		})},
		"held": map[string]any{"type": "array", "description": "Voice words held from the room", "items": voiceRowFields(map[string]any{
			"text": map[string]any{"type": "string"},
			"held": map[string]any{"type": "boolean", "description": "The result remains held in its recording session"},
		})},
		"uncertain": map[string]any{"type": "array", "description": "Voice words not confirmed heard", "items": voiceRowFields(map[string]any{
			"text":    map[string]any{"type": "string"},
			"held":    map[string]any{"type": "boolean"},
			"pending": map[string]any{"type": "boolean", "description": "Playback is still being decided"},
		}, "pending")},
		"calls": map[string]any{"type": "array", "description": "Each function the voice called; a write refused after pause includes its arguments", "items": voiceRowFields(map[string]any{
			"name":      map[string]any{"type": "string", "description": "The function, such as dispatch_read"},
			"status":    map[string]any{"type": "string", "description": "Where the call stands, such as ok, error, refused or cancelled"},
			"arguments": map[string]any{"type": "string", "description": "Exact arguments of a write refused after pause, including malformed or empty input"},
		}, "arguments")},
		"writes": map[string]any{"type": "array", "description": "Each write the voice made, or tried to make, outside the unit", "items": voiceRowFields(map[string]any{
			"act":           map[string]any{"type": "string", "description": "The write's act id in its session (a1, a2, ...)"},
			"name":          map[string]any{"type": "string", "description": "The function that wrote, such as file_issue"},
			"status":        map[string]any{"type": "string"},
			"reason":        map[string]any{"type": "string", "description": "Why a write was cancelled, refused or failed: text Ghost Wispr wrote; of a Dispatch or Envoy answer a fixed description, its HTTP status and its error code when that is a machine code (upper case, digits, underscores); of any other failure of a call to another service only which call failed, such as \"the Dispatch write failed\". Never the backend's own text"},
			"target":        map[string]any{"type": "string", "description": "Where it was written, such as an issue key"},
			"link":          map[string]any{"type": "string", "description": "What was written, as a dispatch:// or https address; empty until it is known"},
			"text":          map[string]any{"type": "string"},
			"arguments":     map[string]any{"type": "string", "description": "Exact argument text supplied by the model before target normalization, including malformed JSON; empty for older records or an empty call"},
			"left_the_unit": map[string]any{"type": "string", "description": "The sentence the page shows beside a write that left the unit: no delete on the Pi reaches it. Absent when it did not leave: no link, or status held, cancelled, refused, unreachable or error"},
		}, "left_the_unit", "reason")},
		"messages": map[string]any{"type": "array", "description": "Each message the voice sent, or tried to send, an agent", "items": voiceRowFields(map[string]any{
			"act":           map[string]any{"type": "string", "description": "The message's act id in its session (a1, a2, ...)"},
			"name":          map[string]any{"type": "string", "description": "The function that sent it, such as ask_agent"},
			"status":        map[string]any{"type": "string"},
			"reason":        map[string]any{"type": "string", "description": "Why a message was refused or failed: text Ghost Wispr wrote; of an Envoy answer a fixed description, its HTTP status and its error code when that is a machine code; of any other failure of the call only which call failed, such as \"the Envoy send failed\". Never Envoy's own text"},
			"target":        map[string]any{"type": "string", "description": "The agent it went to, as its Envoy address"},
			"text":          map[string]any{"type": "string"},
			"arguments":     map[string]any{"type": "string", "description": "Exact argument text supplied by the model before target normalization, including malformed JSON; empty for older records or an empty call"},
			"left_the_unit": map[string]any{"type": "string", "description": "The sentence the page shows beside a message that left the unit: no delete on the Pi reaches it. Absent when it did not leave: no Envoy event id, or status held, cancelled, refused, unreachable or error"},
			"replies":       map[string]any{"type": "array", "description": "The agents' replies to it, as they came", "items": voiceReplySchema},
		}, "left_the_unit", "reason")},
		"replies": map[string]any{"type": "array", "description": "Replies that came in this exchange and answer no message of the page", "items": voiceReplySchema},
	},
}

// callStatusSchema is GET /api/status's call object, as call.Status gives it
// (C5).
var callStatusSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"state": map[string]any{
			"type":        "string",
			"enum":        []string{call.CallNone, call.CallChecking, call.CallLive},
			"description": "none; checking from a bot's join until its chat check; live after it, also while paused. Kept with event across restarts, so a restart in a call holds the gate as for a lost link until the bridge links again, or the call ends 2 minutes 15 seconds later.",
		},
		"event": map[string]any{"type": "string", "description": "The call's event id; empty with no call"},
		"link": map[string]any{
			"type":        "string",
			"enum":        []string{call.LinkUp, call.LinkDown, call.LinkVersionMismatch},
			"description": "up from the bridge's hello with a link version both sides accept; down; version_mismatch after the call pool's bridge named no link version this unit accepts",
		},
		"hears_room": map[string]any{"type": "boolean", "description": "Whether the call hears the office"},
		"build":      map[string]any{"type": "string", "enum": []string{call.BuildRelease, call.BuildCallfault}, "description": "This unit's build"},
		"link_versions": map[string]any{
			"type": "array", "items": map[string]any{"type": "integer"},
			"description": "The list the call pool's bridge named at its last link, kept across restarts; absent until that bridge has linked once",
		},
		"pi_link_versions": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "The list this unit accepts"},
		"rate_fault": map[string]any{
			"type":        []string{"object", "null"},
			"description": "null, or the bridge's last report that the call's audio was off its rate, until the next call starts",
			"properties": map[string]any{
				"samples_per_second": map[string]any{"type": "integer"},
				"at":                 map[string]any{"type": "string", "format": "date-time", "description": "When the report came, on this unit's clock"},
			},
		},
		"stats": map[string]any{
			"type":        "object",
			"description": "The call's readings for the live checks, from its start until the next call's",
			"properties": map[string]any{
				"delay_ms": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"call_to_office": map[string]any{
							"type":        []string{"object", "null"},
							"description": "The p50, p99 and p999 of the call mix's one-way delay change, in ms: each frame's receive time less its sender's clock, less the call's smallest, from 1 ms buckets 2 seconds either side of the first frame's; null before a frame",
							"properties": map[string]any{
								"p50":  map[string]any{"type": "integer"},
								"p99":  map[string]any{"type": "integer"},
								"p999": map[string]any{"type": "integer"},
							},
						},
					},
				},
				"delay_out_of_range": map[string]any{"type": "integer", "description": "The frames outside delay_ms's buckets"},
				"ping_rtt_ms": map[string]any{
					"type":        []string{"object", "null"},
					"description": "The p50, p999 and longest of the pings' round trips, in ms; null before one",
					"properties": map[string]any{
						"p50":  map[string]any{"type": "integer"},
						"p999": map[string]any{"type": "integer"},
						"max":  map[string]any{"type": "integer"},
					},
				},
				"late_frames": map[string]any{
					"type":       "object",
					"properties": map[string]any{"call_input": map[string]any{"type": "integer", "description": "Call mix frames that came after their time had played"}},
				},
				"link_down_count":   map[string]any{"type": "integer", "description": "The link's downs in the call, the one a restart in it makes included"},
				"link_down_gaps_ms": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Each ended link-down's length, in order"},
			},
		},
	},
}

// meetingSchema is one meeting as GET /api/meetings lists it
// (storage.Meeting).
var meetingSchema = map[string]any{
	"type": "object",
	"required": []string{"id", "event_id", "title", "description", "start_at", "end_reason", "generation", "notes_version", "notes_status",
		"envoy_publish_status", "gdrive_folder_id", "sync_state", "created_at", "updated_at", "session_ids", "issues"},
	"properties": map[string]any{
		"id":          map[string]any{"type": "string", "description": "meeting- and its start, YYYYMMDDTHHMMSSZ in UTC, with -2, -3 … after it when another meeting has that id"},
		"event_id":    map[string]any{"type": "string", "description": "The calendar event the meeting is for; empty for an office meeting"},
		"title":       map[string]any{"type": "string", "description": "The event's title, or for an office meeting the title its notes gave it; empty until then, and again once a new generation empties the notes"},
		"description": map[string]any{"type": "string", "description": "The event's description; empty for an office meeting"},
		"start_at":    map[string]any{"type": "string", "format": "date-time"},
		"end_at":      map[string]any{"type": "string", "format": "date-time", "description": "Absent while the meeting is open"},
		"end_reason": map[string]any{
			"type":        "string",
			"enum":        []string{"", storage.MeetingEndWrapup, storage.MeetingEndSilence, storage.MeetingEndCallLeft},
			"description": "Why it ended: its wrap-up, 10 minutes with no new segment, or Ghost Wispr leaving its call; empty while it is open and for a meeting made with POST /api/meetings",
		},
		"generation":    map[string]any{"type": "integer", "description": "Moves with each deletion in, merge of, refinement of or delete of a member session; notes made at an older generation are stale"},
		"notes_version": map[string]any{"type": "integer", "description": "The current notes version, 0 before the first. A new generation that empties the notes makes a version too, whose notes are null"},
		"notes_status": map[string]any{
			"type": "string",
			"enum": []string{storage.NotesPending, storage.NotesRunning, storage.NotesCompleted, storage.NotesFailed},
		},
		"envoy_publish_status": map[string]any{"type": "string", "description": "Where the summary_ready of the current notes version stands; empty before the first version"},
		"gdrive_folder_id":     map[string]any{"type": "string", "description": "The meeting's own Google Drive folder, beside its sessions' folders, which holds its notes as notes.md; empty until its notes first reach Drive"},
		"sync_state": map[string]any{
			"type":        "string",
			"enum":        []string{"", storage.SyncStatePending, storage.SyncStateSynced, storage.SyncStateFailed},
			"description": "Whether the current notes version is in notes.md on Drive; empty before the first version. A failed sync is tried again at the next Drive sync sweep",
		},
		"created_at":  map[string]any{"type": "string", "format": "date-time"},
		"updated_at":  map[string]any{"type": "string", "format": "date-time"},
		"session_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Its recording sessions, by start"},
		"issues": map[string]any{
			"type":        "array",
			"description": "The issues the meeting is about, in the order named",
			"items": map[string]any{
				"type":     "object",
				"required": []string{"key", "source"},
				"properties": map[string]any{
					"key":    map[string]any{"type": "string"},
					"source": map[string]any{"type": "string", "enum": []string{storage.MeetingIssueEvent, storage.MeetingIssueSpoken, storage.MeetingIssueWritten}, "description": "Named by the calendar event, said in the meeting, or written by the meeting voice"},
				},
			},
		},
	},
}

// meetingNotesSchema is a meeting's notes (storage.Notes), or null.
var meetingNotesSchema = map[string]any{
	"type":        []string{"object", "null"},
	"description": "The current notes; null before the first version and for a version a deletion emptied. They quote nobody, and each time is an offset into the meeting, H:MM:SS",
	"properties": map[string]any{
		"attendees": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
			"name":      map[string]any{"type": "string"},
			"how_named": map[string]any{"type": "string", "enum": []string{storage.NamedMentioned, storage.NamedInferred, storage.NamedAttendeeNotes}, "description": "Said in the meeting, taken from its context, or taken from a note an attendee wrote on one of its issues"},
		}}},
		"bottom_line": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "3 to 5 statements"},
		"decisions": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
			"text":   map[string]any{"type": "string"},
			"status": map[string]any{"type": "string", "enum": storage.DecisionStatuses},
			"time":   map[string]any{"type": "string"},
		}}},
		"action_items": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
			"item_id":   map[string]any{"type": "integer", "description": "Its row in items"},
			"text":      map[string]any{"type": "string"},
			"owner":     map[string]any{"type": "string", "description": "The row's"},
			"due":       map[string]any{"type": "string", "description": "The row's"},
			"time":      map[string]any{"type": "string"},
			"settled":   map[string]any{"type": "boolean", "description": "Whether its owner said yes and it has a date"},
			"filed_key": map[string]any{"type": "string", "description": "The issue filed for it; empty until one is"},
		}}},
		"open_questions": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
			"text":  map[string]any{"type": "string"},
			"owner": map[string]any{"type": "string", "description": "Who finds out; empty when nobody was named"},
			"time":  map[string]any{"type": "string"},
		}}},
		"topics": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
			"title": map[string]any{"type": "string"},
			"body":  map[string]any{"type": "string"},
		}}},
		"issues": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "The meeting's issues, then the other keys the notes name"},
	},
}

// meetingDetailSchema is GET /api/meetings/{id}'s body, and POST
// /api/meetings' (meetingView): the meeting's fields, and beside them its
// notes, their markdown, its items and its note targets.
var meetingDetailSchema = map[string]any{
	"allOf": []map[string]any{
		meetingSchema,
		{
			"type":     "object",
			"required": []string{"notes", "notes_markdown", "items", "note_targets"},
			"properties": map[string]any{
				"notes":          meetingNotesSchema,
				"notes_markdown": map[string]any{"type": "string", "description": "The notes as a person reads them, as the Drive file holds them; for no notes, a line that says they are not made yet or were emptied"},
				"items": map[string]any{
					"type":        "array",
					"description": "Each decision, action item and open question recorded for the meeting, in the order recorded",
					"items": map[string]any{
						"type":     "object",
						"required": []string{"id", "meeting_id", "generation", "kind", "text", "status", "owner", "due", "filed_key"},
						"properties": map[string]any{
							"id":         map[string]any{"type": "integer"},
							"meeting_id": map[string]any{"type": "string"},
							"generation": map[string]any{"type": "integer", "description": "The meeting's generation when it was last recorded"},
							"kind":       map[string]any{"type": "string", "enum": []string{storage.ItemDecision, storage.ItemAction, storage.ItemQuestion}},
							"text":       map[string]any{"type": "string"},
							"status":     map[string]any{"type": "string", "description": "A decision's status, one of the notes' decision statuses; empty for the other kinds"},
							"owner":      map[string]any{"type": "string"},
							"due":        map[string]any{"type": "string"},
							"said_at":    map[string]any{"type": "string", "format": "date-time", "description": "Absent when not known"},
							"settled_at": map[string]any{"type": "string", "format": "date-time", "description": "When its owner said yes and it had a date; absent until then"},
							"filed_key":  map[string]any{"type": "string", "description": "The issue filed for it; empty until one is"},
						},
					},
				},
				"note_targets": map[string]any{
					"type":        "array",
					"description": "The issues someone asked to hold the notes, in the order asked",
					"items": map[string]any{
						"type":     "object",
						"required": []string{"meeting_id", "key", "artifact_slug", "requester", "requested_at", "written_version", "withdrawal_written"},
						"properties": map[string]any{
							"meeting_id":         map[string]any{"type": "string"},
							"key":                map[string]any{"type": "string"},
							"artifact_slug":      map[string]any{"type": "string", "description": "The document on the issue: meeting-YYYY-MM-DD, with -2, -3 … when an earlier meeting of that day has it"},
							"requester":          map[string]any{"type": "string", "description": "Who asked; empty when no name was heard"},
							"requested_at":       map[string]any{"type": "string", "format": "date-time"},
							"written_version":    map[string]any{"type": "integer", "description": "The highest notes version written there, 0 before the first"},
							"withdrawn_at":       map[string]any{"type": "string", "format": "date-time", "description": "When someone asked to take the notes off the issue; absent while they stay. The issue gets no further version"},
							"withdrawn_by":       map[string]any{"type": "string", "description": "Who asked to take the notes off; absent while they stay, or when no name was heard"},
							"withdrawal_written": map[string]any{"type": "boolean", "description": "Whether the issue's last version, which says the notes were withdrawn, is written; written only when the issue had a version of the notes"},
						},
					},
				},
			},
		},
	},
}

// OpenAPISpec returns the OpenAPI 3.1.0 specification for the Ghost Wispr API.
func OpenAPISpec() map[string]any {
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "Ghost Wispr API",
			"description": "REST API for Ghost Wispr meeting transcription and summarization. One authorization admits each request before any route runs (README \"Who may use the API\"): every route but /call admits the unit itself and a member's own device through Tailscale Serve, with no credential, and an agent or a service by a Google ID token for public_url of an account the table names (bearerAuth); /call admits only the call pools' accounts, also by that token. A unit that sets GHOST_WISPR_AUTH_TOKEN also takes Basic auth (basicAuth), before the table. Every POST, PATCH, PUT and DELETE, and the /ws and /call WebSocket handshakes, whose Origin header names another site (or null) gets 403: only the host the request came to and the unit's public_url are accepted. A request with no Origin header, such as curl's, is accepted.",
			"version":     "1.0.0",
		},
		"servers": []map[string]any{
			{
				"url":         "http://localhost:8080",
				"description": "Development server",
			},
		},
		"paths": map[string]any{
			// Health check endpoints
			"/healthz/live": map[string]any{
				"get": map[string]any{
					"summary":     "Liveness probe",
					"description": "Check if the service is running",
					"tags":        []string{"health"},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Service is alive",
						},
					},
				},
			},
			"/healthz/ready": map[string]any{
				"get": map[string]any{
					"summary":     "Readiness probe",
					"description": "Check if the service is ready to handle requests. While capture is paused or resuming, a microphone that is closed and a Deepgram connection that is not made yet are reported as paused or resuming, not as faults: a unit that starts paused connects to Deepgram only when it resumes. Resuming lasts from a resume until the microphone has started, or the start failed, for at most 30 seconds, or for as long as the microphone waits for speech on the Jabra to end before it opens; Deepgram then connects in the background, and is reported as reconnecting until it has. With no Deepgram API key, Deepgram is a fault whether paused or not. While no audio reaches the recording (capture_state no_audio on /api/status), the microphone is reported as no_audio and the service is not ready.",
					"tags":        []string{"health"},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Service is ready",
						},
						"503": map[string]any{
							"description": "A component is not ready; the body names each component's state",
						},
					},
				},
			},

			// Version endpoint
			"/api/version": map[string]any{
				"get": map[string]any{
					"summary":     "Get version info",
					"description": "Returns build version, commit hash, and build time",
					"tags":        []string{"system"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Version information",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"version":    map[string]any{"type": "string"},
											"commit":     map[string]any{"type": "string"},
											"build_time": map[string]any{"type": "string"},
										},
									},
								},
							},
						},
					},
				},
			},

			// Search endpoint
			"/api/search": map[string]any{
				"get": map[string]any{
					"summary":     "Full-text search",
					"description": "Search across all sessions with optional date and preset filters",
					"tags":        []string{"search"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "q",
							"in":          "query",
							"description": "Search query",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "date_from",
							"in":          "query",
							"description": "Filter sessions from this date (RFC3339Nano format)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "date_to",
							"in":          "query",
							"description": "Filter sessions until this date (RFC3339Nano format)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "preset",
							"in":          "query",
							"description": "Filter by summary preset name",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "speaker",
							"in":          "query",
							"description": "Filter by speaker name or index (e.g., 'Ben' or '0')",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Search results",
						},
					},
				},
			},

			// Semantic search endpoint
			"/api/search/semantic": map[string]any{
				"get": map[string]any{
					"summary":     "Semantic search",
					"description": "Search across sessions using semantic similarity (embedding-based). The response model is the model reported by the embedding provider for that query.",
					"tags":        []string{"search"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "q",
							"in":          "query",
							"description": "Query text for semantic search",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "limit",
							"in":          "query",
							"description": "Maximum number of results (default 10)",
							"required":    false,
							"schema":      map[string]any{"type": "integer"},
						},
						{
							"name":        "date_from",
							"in":          "query",
							"description": "Filter results from this date (RFC3339Nano format)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "date_to",
							"in":          "query",
							"description": "Filter results until this date (RFC3339Nano format)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Semantic search results with similarity scores",
						},
						"501": map[string]any{
							"description": "Semantic search unavailable (no embedding provider configured)",
						},
					},
				},
			},

			// Event polling endpoint
			"/api/events": map[string]any{
				"get": map[string]any{
					"summary":     "Poll for events",
					"description": "Get events with cursor-based pagination and optional type filtering",
					"tags":        []string{"events"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "cursor",
							"in":          "query",
							"description": "Event ID cursor for pagination (default 0)",
							"required":    false,
							"schema":      map[string]any{"type": "integer"},
						},
						{
							"name":        "limit",
							"in":          "query",
							"description": "Maximum number of events to return (default 50, max 200)",
							"required":    false,
							"schema":      map[string]any{"type": "integer"},
						},
						{
							"name":        "types",
							"in":          "query",
							"description": "Comma-separated event types to filter (e.g., 'session_ended,summary_ready')",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Events with pagination info",
						},
					},
				},
			},
			// Session management endpoints
			"/api/sessions/start": map[string]any{
				"post": map[string]any{
					"summary":     "Start a new session",
					"description": "Begin recording a new meeting session",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"title_hint": map[string]any{"type": "string"},
									},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Session started",
						},
						"409": map[string]any{
							"description": "A session is already active, or capture is paused",
						},
					},
				},
			},
			"/api/sessions/current/stop": map[string]any{
				"post": map[string]any{
					"summary":     "Stop current session",
					"description": "Stop the currently active session",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Session stopped",
						},
					},
				},
			},
			"/api/sessions/{id}/stop": map[string]any{
				"post": map[string]any{
					"summary":     "Stop specific session",
					"description": "Stop a specific session by ID",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Session stopped",
						},
					},
				},
			},

			// Session listing and retrieval
			"/api/sessions": map[string]any{
				"get": map[string]any{
					"summary":     "List sessions",
					"description": "Get sessions for a specific date",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "date",
							"in":          "query",
							"description": "Date in YYYY-MM-DD format (defaults to today)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "include_discarded",
							"in":          "query",
							"description": "Include discarded sessions",
							"required":    false,
							"schema":      map[string]any{"type": "boolean"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "List of sessions. Each has test_session, a boolean: true for a test session, which an acceptance step opened with POST /api/resume?test_session=true and deletes, and whose words never leave the unit (no summary, refinement, Drive upload, embedding, Envoy event or merge); false for every other session",
						},
					},
				},
			},
			"/api/sessions/aggregate": map[string]any{
				"get": map[string]any{
					"summary":     "Aggregate sessions",
					"description": "Get aggregated session statistics grouped by date or preset",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "group_by",
							"in":          "query",
							"description": "Group by 'date' or 'preset' (defaults to 'date')",
							"required":    false,
							"schema":      map[string]any{"type": "string", "enum": []string{"date", "preset"}},
						},
						{
							"name":        "date_from",
							"in":          "query",
							"description": "Filter sessions from this date",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "date_to",
							"in":          "query",
							"description": "Filter sessions until this date",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "preset",
							"in":          "query",
							"description": "Filter by summary preset name",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Aggregated session data",
						},
					},
				},
			},
			"/api/sessions/{id}": map[string]any{
				"get": map[string]any{
					"summary":     "Get session details",
					"description": "Retrieve full details and segments for a specific session",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Session details with segments. session.test_session is true for a test session (see GET /api/sessions), false otherwise",
						},
					},
				},
				"patch": map[string]any{
					"summary":     "Update session",
					"description": "Update session title",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"title": map[string]any{"type": "string"},
									},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Updated session",
						},
					},
				},
				"delete": map[string]any{
					"summary":     "Delete session",
					"description": "Delete a session, the sessions merged into it, every stored event that names one of them (so /api/events no longer serves their transcript, summary, or refinement, summary and sync statuses), every GET /api/status warning that names one of them, their words in the search index, and their audio files. Every connected web client is sent a session_deleted websocket event with their ids only. The deleted rows and events are then erased from the database's write-ahead log and the pre-migration backup.",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"204": map[string]any{
							"description": "Session deleted",
						},
						"409": map[string]any{
							"description": "The session is active, is part of another merge, or it or a merged source still has a deleted segment on Google Drive; delete it after its Drive files are replaced",
						},
					},
				},
			},

			// Session merge
			"/api/sessions/merge": map[string]any{
				"post": map[string]any{
					"summary":     "Merge sessions",
					"description": "Merge multiple sessions into one",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"session_ids": map[string]any{
											"type":  "array",
											"items": map[string]any{"type": "string"},
										},
									},
									"required": []string{"session_ids"},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Merged session",
						},
						"409": map[string]any{
							"description": "A session to merge is still recording, was already merged or discarded, is a test session (which never merges), or still has a deleted segment on Google Drive, the merged session's id is already taken, or a deleted session with that id still has audio being erased (try again in a few minutes); the message names the session and the reason",
						},
					},
				},
			},

			// Meetings
			"/api/meetings": map[string]any{
				"get": map[string]any{
					"summary":     "List meetings",
					"description": "The meetings that started on a date, by start: each the recording sessions from its start to its end, and the notes made of them. GET /api/meetings/{id} gives a meeting's notes.",
					"tags":        []string{"meetings"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "date",
							"in":          "query",
							"description": "Date in YYYY-MM-DD format, of the meeting's start in UTC (defaults to today)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The meetings of the date",
							"content": map[string]any{
								"application/json": map[string]any{"schema": map[string]any{"type": "array", "items": meetingSchema}},
							},
						},
					},
				},
				"post": map[string]any{
					"summary":     "Make a meeting over existing sessions",
					"description": "Makes an ended meeting from start_at to end_at over the ended sessions that started in that time and are in no meeting, with an empty end_reason: for a recording replayed for a quality check, or a meeting held without \"Wispr\". Its notes are made as any ended meeting's are.",
					"tags":        []string{"meetings"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"required": true,
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type":     "object",
									"required": []string{"start_at", "end_at"},
									"properties": map[string]any{
										"start_at": map[string]any{"type": "string", "format": "date-time", "description": "RFC 3339"},
										"end_at":   map[string]any{"type": "string", "format": "date-time", "description": "RFC 3339, after start_at"},
									},
								},
							},
						},
					},
					"responses": map[string]any{
						"201": map[string]any{
							"description": "The meeting made, as GET /api/meetings/{id} gives it",
							"content": map[string]any{
								"application/json": map[string]any{"schema": meetingDetailSchema},
							},
						},
						"400": map[string]any{"description": "The body is not JSON, a time is not RFC 3339, or end_at is not after start_at"},
						"409": map[string]any{"description": "The bounds overlap another meeting's"},
						"422": map[string]any{"description": "No ended session that is in no meeting started in the bounds"},
					},
				},
			},
			"/api/meetings/{id}": map[string]any{
				"get": map[string]any{
					"summary":     "Get a meeting and its notes",
					"description": "The meeting's fields, and its current notes as JSON and as markdown, its decisions, action items and open questions as recorded, and the issues someone asked to hold its notes. Each new notes version replaces the last; a deletion in a member session empties them at once, as a version of its own.",
					"tags":        []string{"meetings"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Meeting ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The meeting",
							"content": map[string]any{
								"application/json": map[string]any{"schema": meetingDetailSchema},
							},
						},
						"404": map[string]any{"description": "No meeting has this id"},
					},
				},
			},

			// Session audio and context
			"/api/sessions/{id}/audio": map[string]any{
				"get": map[string]any{
					"summary":     "Get session audio",
					"description": "Download audio file for a session: audio/mpeg for an MP3, audio/wav for a WAV, such as a test session's recording",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Audio file",
							"content": map[string]any{
								"audio/mpeg": map[string]any{},
								"audio/wav":  map[string]any{},
							},
						},
					},
				},
			},

			// Session segments endpoint
			"/api/sessions/{id}/segments": map[string]any{
				"get": map[string]any{
					"summary":     "Get session segments",
					"description": "Get transcript segments for a session with optional speaker filter",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "speaker",
							"in":          "query",
							"description": "Filter by speaker name or index (e.g., 'Ben' or '0')",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Transcript segments",
						},
					},
				},
			},
			"/api/sessions/{id}/segments/{segmentID}": map[string]any{
				"delete": map[string]any{
					"summary":     "Delete one session segment",
					"description": "Permanently remove one ended session segment, by the action mode names. mode=text (\"Delete text\") removes the segment's words from the transcript, the refined transcript, the summary (made again), search, embeddings and stored events, on the session and every session merged into it, and records where the words are in the recording, which it leaves unchanged, so a later refinement leaves them out; the Drive transcript and summary are updated in place by the next sync, so their links stay and their version history keeps the old text. mode=text_and_audio (\"Delete text and audio\") also cuts the segment out of the recording and replaces the session's transcript, summary and recording files in Drive, deleting the old files with their version history, so their links change. The cut reaches 0.45 s past the segment's words on each side, into the neighbouring speech, and a batch transcription of the cut recording must hear none of the segment's words within 0.5 s of the cut beyond the neighbouring words there; a check must also hear the cut, or it is tried once more: it must hold words, and a word within 0.5 s of the cut when the cut leaves neighbouring words there. A cut with a word heard, or that no check could hear, is widened to 0.6 s, then 0.8 s, and the deletion refused, changing nothing, when the widest cut is too. The check, and a later \"Delete text\", use the batch model that timed the segment's words, which a merged session's recordings can each have their own of. Either refusal puts a status warning naming the session and the segment's time, never its words, kept in the database across restarts and merges until the segment's words are gone (by \"Delete text\", a later cut, or the session's deletion); a later cut of a touching neighbour trims the refused span rather than dropping it. Either mode refuses, changing nothing, a segment whose words cannot be found in the recording.",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "segmentID",
							"in":          "path",
							"description": "Segment ID",
							"required":    true,
							"schema":      map[string]any{"type": "integer", "format": "int64"},
						},
						{
							"name":        "mode",
							"in":          "query",
							"description": "The deletion action: text (\"Delete text\") or text_and_audio (\"Delete text and audio\"). There is no default.",
							"required":    true,
							"schema":      map[string]any{"type": "string", "enum": []string{"text", "text_and_audio"}},
						},
						{
							"name":        "revision",
							"in":          "query",
							"description": "The transcript revision carried by the selected segment. Timed segments use a positive revision; an untimed segment from a source with no recording uses 0 with mode=text only. A changed revision returns 409; refresh and try again.",
							"required":    true,
							"schema":      map[string]any{"type": "integer", "minimum": 0},
						},
					},
					"responses": map[string]any{
						"204": map[string]any{"description": "Segment deleted"},
						"400": map[string]any{"description": "Missing or invalid mode or transcript revision"},
						"404": map[string]any{"description": "Session or segment not found"},
						"409": map[string]any{"description": "Session is still recording or refining, an earlier deletion is recovering, the transcript changed (refresh and try again), or part of this conversation's merge history can't be traced, so nothing in it can be deleted safely"},
					},
				},
			},
			"/api/sessions/{id}/context": map[string]any{
				"get": map[string]any{
					"summary":     "Get context window",
					"description": "Get transcript segments around a specific query match",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "q",
							"in":          "query",
							"description": "Query text to find in transcript",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "seconds",
							"in":          "query",
							"description": "Context window size in seconds (defaults to 300)",
							"required":    false,
							"schema":      map[string]any{"type": "number"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Context segments",
						},
					},
				},
			},
			"/api/sessions/{id}/voice-tasks": map[string]any{
				"get": map[string]any{
					"summary":     "List the questions to agents",
					"description": "The questions the meeting voice sent the agents that hold issues, in this session and in the sessions merged into it, oldest first: the issue, the agent it went to, where each question stands, when it was asked and when its answer was spoken, and the agent's answer as written. The written answer is the agent's own text and can quote the asker. The unit keeps it with the session, and only deleting the session erases it.",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The session's questions to agents, oldest first; an empty list when the voice asked none",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type": "array",
										"items": map[string]any{
											"type":     "object",
											"required": []string{"id", "issue_key", "holder", "state", "asked_at", "answer_written"},
											"properties": map[string]any{
												"id":             map[string]any{"type": "string", "description": "The Envoy event id of the message that carried the question"},
												"issue_key":      map[string]any{"type": "string", "description": "The issue the question is about"},
												"holder":         map[string]any{"type": "string", "description": "The agent the question went to, as its Envoy address (session:<id>)"},
												"state":          map[string]any{"type": "string", "enum": []string{"working", "done", "cancelled", "replaced"}, "description": "working: no answer yet; done: the agent answered; cancelled: the exchange that asked ended before an answer; replaced: a later question to the same agent took its place"},
												"asked_at":       map[string]any{"type": "string", "format": "date-time"},
												"spoken_at":      map[string]any{"type": "string", "format": "date-time", "description": "When the voice spoke the answer; absent until it does"},
												"answer_written": map[string]any{"type": "string", "description": "The agent's answer as written, in plain text; empty until it answers. A cancelled or replaced question keeps an answer that came after"},
											},
										},
									},
								},
							},
						},
						"403": map[string]any{"description": "Invalid session id"},
						"404": map[string]any{"description": "No such session"},
					},
				},
			},
			"/api/sessions/{id}/voice-record": map[string]any{
				"get": map[string]any{
					"summary":     "List the meeting voice's record",
					"description": "The meeting voice's record of this session and of the sessions merged into it, one entry for each exchange, as they happened: what the room said and what the voice said, each function call with its status, each write with its link and each message to an agent with the agents' replies to it. A reply that answers no message of the page stands in the exchange it came in. Write and message rows include the model's supplied argument text; call rows include it only for writes refused after pause. Deleting the session erases its record from the unit, and deleting a segment erases what the room and the voice said in it; a write or a message that left the unit stays where it went, and no delete on the Pi reaches it, as left_the_unit says beside each one that left.",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The session's exchanges, as they happened; an empty list when the voice had none",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type":  "array",
										"items": voiceExchangeSchema,
									},
								},
							},
						},
						"403": map[string]any{"description": "Invalid session id"},
						"404": map[string]any{"description": "No such session"},
						"500": map[string]any{"description": "The record could not be read"},
					},
				},
			},
			"/api/sessions/{id}/joined-agents": map[string]any{
				"get": map[string]any{
					"summary":     "List the agents that joined the meeting",
					"description": "The agents that joined this recording session's meeting and have not left, in the order they joined. An agent joins, asks for the floor and leaves with Envoy messages to the unit's own Envoy session; it leaves when it says so, when the session ends, or when Envoy lists it as not live for 10 minutes. The list lives only while the session records: an ended session lists none.",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The joined agents; an empty list when none joined, or the meeting voice is off",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type": "array",
										"items": map[string]any{
											"type":     "object",
											"required": []string{"agent", "issue_key", "title", "joined_at"},
											"properties": map[string]any{
												"agent":     map[string]any{"type": "string", "description": "The agent's Envoy session id"},
												"issue_key": map[string]any{"type": "string", "description": "The issue it joined on; empty when it named none"},
												"title":     map[string]any{"type": "string", "description": "The issue's title, else the agent's Envoy title"},
												"joined_at": map[string]any{"type": "string", "format": "date-time"},
											},
										},
									},
								},
							},
						},
						"403": map[string]any{"description": "Invalid session id"},
					},
				},
			},
			"/api/voice/join-message": map[string]any{
				"get": map[string]any{
					"summary":     "The message that tells an agent to join the meeting",
					"description": "The message a person sends an agent through Dispatch (the Agents page, or dispatch send-to-agent) to have it join the meeting the unit records: the unit's Envoy session id and the whole floor protocol, so an agent with an older copy of the Ghost Wispr skill can follow it. It changes nothing.",
					"tags":        []string{"voice"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "issue",
							"in":          "query",
							"description": "The issue the agent joins on, such as ABC-12; its key becomes a keyterm of the live transcript and names the agent in the room",
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The join message",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type":       "object",
										"required":   []string{"message"},
										"properties": map[string]any{"message": map[string]any{"type": "string"}},
									},
								},
							},
						},
						"400": map[string]any{"description": "issue is not an issue key"},
						"503": map[string]any{"description": "No agent can join now: the meeting voice is off, or the unit has no Envoy session"},
					},
				},
			},

			// Session actions
			"/api/sessions/{id}/resummarize": map[string]any{
				"post": map[string]any{
					"summary":     "Resummarize session",
					"description": "Generate a new summary for a session with optional preset. The session keeps its title and current summary until the new one is stored; if making it fails, it keeps them, and summary_status becomes failed with summary_error saying why (error_message keeps the last sync's error); a completed summary clears summary_error",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"preset": map[string]any{"type": "string"},
									},
								},
							},
						},
					},
					"responses": map[string]any{
						"202": map[string]any{
							"description": "Resummarization triggered",
						},
					},
				},
			},
			"/api/sessions/{id}/retry-summary": map[string]any{
				"post": map[string]any{
					"summary":     "Retry summary generation",
					"description": "Retry generating summary for a session",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Retry triggered",
						},
					},
				},
			},
			"/api/sessions/{id}/retry-sync": map[string]any{
				"post": map[string]any{
					"summary":     "Retry sync",
					"description": "Start syncing the session to Google Drive again, in the background: a session waiting for its retry, or whose retries ran out (failed), or whose Drive folder was deleted (REMOTE_DELETED) once Drive shows the folder restored. A session synced before keeps its Drive folder.",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Sync started",
						},
						"404": map[string]any{
							"description": "No such session",
						},
						"409": map[string]any{
							"description": "No sync can start for this session (already synced, being synced now, or its Drive folder is still in the trash or gone); the error says why",
						},
						"503": map[string]any{
							"description": "Google Drive sync is off, or Drive did not answer whether a deleted session's folder is back; the error says which",
						},
					},
				},
			},
			"/api/sessions/{id}/retry-refinement": map[string]any{
				"post": map[string]any{
					"summary":     "Retry refinement",
					"description": "Retry refining session summary",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "id",
							"in":          "path",
							"description": "Session ID",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"202": map[string]any{
							"description": "Retry started in the background",
						},
						"409": map[string]any{
							"description": "No local recording or Drive copy can be restored for this session",
						},
					},
				},
			},

			// Dates endpoint
			"/api/dates": map[string]any{
				"get": map[string]any{
					"summary":     "Get available dates",
					"description": "List all dates with recorded sessions",
					"tags":        []string{"sessions"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "List of dates",
						},
					},
				},
			},

			// Control endpoints
			"/api/pause": map[string]any{
				"post": map[string]any{
					"summary":     "Pause recording",
					"description": "Stop microphone capture: no audio reaches the recording or Deepgram, the active session ends, and no session starts until resume. A recording unit goes to listening while the paused listener can run (voice.paused_listener on, in a build that has it, with the Jabra's mute button attached): the light goes off and only the listener holds the microphone, for the start phrase alone. Otherwise, and always without the listener, it goes to closed: the microphone closes. A paused unit stays as it is.",
					"tags":        []string{"control"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"204": map[string]any{
							"description": "Paused",
						},
						"500": map[string]any{
							"description": "The pause was applied but its persistent state could not be saved",
						},
					},
				},
			},
			"/api/resume": map[string]any{
				"post": map[string]any{
					"summary":     "Resume recording",
					"description": "Resume a persisted pause. A configured, present recording light confirms red before the request returns, then confirms it again before the gate opens. A later failure keeps capture paused and sends status_changed to clients. Audio flows once the paused session has ended and the microphone restarts.",
					"tags":        []string{"control"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "test_session",
							"in":          "query",
							"description": "true makes the capture this resume opens a test span, until a resume without it: its sessions are test sessions, which an acceptance step records, reads and deletes. Their words never leave the unit: no summary, refinement, Drive upload, embedding or Envoy event, and no merge. Their recordings are kept as WAV, the 16-bit mono PCM captured, with no MP3 encode. Only a process on the unit may ask for it (a loopback connection with no X-Forwarded-For), and only while capture is paused.",
							"required":    false,
							"schema":      map[string]any{"type": "string", "enum": []string{"true"}},
						},
					},
					"responses": map[string]any{
						"204": map[string]any{
							"description": "Resume request accepted; clients receive status_changed if a later gate-open check refuses capture",
						},
						"400": map[string]any{
							"description": "test_session has a value other than true",
						},
						"403": map[string]any{
							"description": "test_session asked by a caller that is not a process on the unit",
						},
						"409": map[string]any{
							"description": "test_session asked while capture is not paused",
						},
						"500": map[string]any{
							"description": "The recording light could not be confirmed at request time or persistent state could not be saved; capture stays paused. With test_session, also a unit with no session manager to keep test sessions; capture stays paused",
						},
						"503": map[string]any{
							"description": "test_session asked of a unit that cannot start test sessions",
						},
					},
				},
			},
			"/api/close": map[string]any{
				"post": map[string]any{
					"summary":     "Close the microphone",
					"description": "Move the unit to closed from every state, as the Jabra's mute button does: no audio reaches the recording or Deepgram, the active session ends, the paused listener stops, the microphone closes, and the Jabra's ring shows Muted. Only a resume opens it again.",
					"tags":        []string{"control"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"204": map[string]any{
							"description": "Closed",
						},
						"500": map[string]any{
							"description": "The microphone closed but its persistent state could not be saved",
						},
						"503": map[string]any{
							"description": "This unit has no capture controls",
						},
					},
				},
			},
			"/api/session/end": map[string]any{
				"post": map[string]any{
					"summary":     "End current session",
					"description": "End the currently active session",
					"tags":        []string{"control"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"204": map[string]any{
							"description": "Session ended",
						},
					},
				},
			},

			// Status endpoint
			"/api/status": map[string]any{
				"get": map[string]any{
					"summary":     "Get system status",
					"description": "Get current system status: paused (the pause switch, on in both listening and closed), capturing (the microphone is capturing and audio is flowing), listener_ready (whether a pause would go to listening now: the paused listener is on, its spotter has loaded and the Jabra's button is attached; a pause before then closes the microphone, and it stays closed once the listener is ready), capture_state (paused while the microphone is closed, listening while the switch is off and only the paused listener holds the microphone, for the start phrase alone, with the light off, light_unavailable while the switch is on but the recording light is missing or does not read back red, so nothing is captured until it does, link_lost while the switch is on but a call's link to the call bridge is lost, also from a start in the middle of a call, so nothing is captured until the bridge links again or the call ends 2 minutes 15 seconds after the loss, resuming from a resume until the microphone has started, or the start failed, for at most 30 seconds, or for as long as the microphone waits for speech on the Jabra to end before it opens, stalled, mic_unavailable, no_audio once no audio has reached the recording for 2 seconds: the microphone is closed, and the recording light off, until it opens again, or capturing), kept_raw_recordings and kept_raw_bytes (every raw recording the app keeps in the audio directory: those of sessions that ended without a recording, which it tries again to save after every Drive sync sweep, those beside a saved recording, which it erases once Drive has it, and those it neither saves nor erases; a warning that tells these apart once they take more than a tenth of the audio budget, or as soon as there is one when the budget is 0, no limit), kept_raw_by_hand (the sessions of the raw recordings the app neither saves nor erases, which wait for a person to recover or delete them), gc_hold (null, or the last GC pass held back because it could not check that Drive still has the sessions: reason, since, disk_used_bytes and disk_total_bytes of the audio directory's filesystem; with a warning), unverified_sessions (sessions synced by an earlier version that GC keeps until a sync re-checks their documents on Drive; with a warning while there are any), unit_only_sessions (sessions marked REMOTE_DELETED whose audio is still on this unit: their Drive folder is gone or unreadable, so the unit holds the only copy; with a warning while there are any, until a retry syncs them), notices (what the web UI shows apart from warnings, about a state the configuration chose: while it names an Envoy hub (envoy_hub_url) with envoy_enabled false, one notice says no session event goes to the hub and each completed summary waits until Envoy is on again, and, with no concierge.envoy_url, that the voice cannot ask an issue's agent; empty otherwise), the active session, and call: the call and the call bridge's link, as the 200 answer's schema gives them",
					"tags":        []string{"system"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "System status",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"call": callStatusSchema,
											"voice": map[string]any{
												"type":        "object",
												"description": "The meeting voice's counts since the service started",
												"properties": map[string]any{
													"mid_answer_gaps": map[string]any{
														"type":        "integer",
														"description": "Times GPT-Live's audio resumed after a quiet of 2 s or more in the middle of an answer whose text had all come; each can record words as heard before they played (README, Meeting voice)",
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},

			// The call bridge's link
			"/call": map[string]any{
				"get": map[string]any{
					"summary":     "The call bridge's link",
					"description": "A WebSocket for the call bridge alone (the link of README \"WS /call\"): the authorization admits only the accounts whose rows name /call, by a Google ID token for public_url, and refuses every other caller from the start, also while auth.enforce is false. One bridge at a time: the account the table gives call_preference takes /call from another holder, whose link closes; a dial of the holder's own account takes /call from its earlier connection once the unit has heard nothing on that connection for as long as counts the link down, 250 ms in a call after the chat check, else 750 ms, and gets 409 before that; any other second client gets 409. The unit sends its hello first. While a call goes on, only its own bridge or the preferred one changes it: another bridge's link closes with 1013 call_held before the unit's hello.",
					"tags":        []string{"call"},
					"security":    []map[string][]string{{"bearerAuth": {}}},
					"responses": map[string]any{
						"101": map[string]any{"description": "The link is open"},
						"400": map[string]any{"description": "Not a WebSocket handshake, such as a HEAD: it takes nothing from the bridge that holds /call"},
						"401": map[string]any{"description": "No token, or a token that fails a test"},
						"403": map[string]any{"description": "A principal the table does not admit to /call, or a handshake whose Origin names another site"},
						"409": map[string]any{"description": "Another call bridge holds /call"},
						"503": map[string]any{"description": "This unit runs no call link"},
					},
				},
			},

			// Presets endpoint
			"/api/presets": map[string]any{
				"get": map[string]any{
					"summary":     "Get available presets",
					"description": "List all available summary presets",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Available presets",
						},
					},
				},
			},

			// Config endpoints
			"/api/config": map[string]any{
				"get": map[string]any{
					"summary":     "Get configuration",
					"description": "Get current application configuration",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Configuration",
							"content": map[string]any{
								"application/json": map[string]any{"schema": configSchema},
							},
						},
					},
				},
				"patch": map[string]any{
					"summary":     "Update configuration",
					"description": "Update application configuration (JSON merge patch)",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{"schema": configSchema},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Updated configuration",
							"content": map[string]any{
								"application/json": map[string]any{"schema": configSchema},
							},
						},
						"400": map[string]any{
							"description": "An invalid setting, such as a negative GC limit, a key for a provider that does not sign in with one, a key for a provider whose auth.read_only is true, a model no provider serves, or a field the settings do not have; nothing is changed",
						},
						"404": map[string]any{
							"description": "A change to a summarization preset the configuration does not hold that does not create it: a new preset names all four of its fields (description, system_prompt, user_template, model), with a user_template; anything less is an update to a preset deleted elsewhere. Nothing is changed",
						},
					},
				},
			},
			"/api/providers": map[string]any{
				"get": map[string]any{
					"summary":     "Check the model providers",
					"description": "Each provider the configuration names: how the unit signs in to it and whether that worked, and the roles in use that call it. A check signs in (a key is set, a Google token is minted, an OpenAI token is exchanged) and, where the API has a cheap read the credential must pass, makes it. Checks are kept for 5 minutes; refresh=1 checks every provider now. No key or token is served.",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "refresh",
							"in":          "query",
							"required":    false,
							"schema":      map[string]any{"type": "string", "enum": []string{"1"}},
							"description": "1 checks every provider now instead of keeping a check younger than 5 minutes",
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The providers, by name",
							"content": map[string]any{
								"application/json": map[string]any{"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"providers": map[string]any{
											"type": "array",
											"items": map[string]any{
												"type": "object",
												"properties": map[string]any{
													"name":       map[string]any{"type": "string"},
													"api":        map[string]any{"type": "string", "enum": config.APIs},
													"url":        map[string]any{"type": "string", "description": "The base URL the unit calls"},
													"auth":       map[string]any{"type": "string", "enum": config.AuthKinds, "description": "The sign-in kind"},
													"sign_in":    map[string]any{"type": "string", "description": "How the provider signs in, in words"},
													"key_env":    map[string]any{"type": "string", "description": "api_key: the variable that holds the key"},
													"key_set":    map[string]any{"type": "boolean", "description": "api_key: whether the variable holds a key"},
													"checked":    map[string]any{"type": "boolean", "description": "A check ran"},
													"asked":      map[string]any{"type": "boolean", "description": "The provider's answers proved every model its roles call, or refused one; false when a minted or exchanged token is the check's only proof, when a Vertex AI provider cannot count one of its models (an embedding model's), when the check reads only the provider's account (Deepgram's projects, the ElevenLabs user, Cloud Text-to-Speech's voices) while a role calls a model on it, or when a role's model has no cheap call (a speech model), even after the provider answered other reads"},
													"ok":         map[string]any{"type": "boolean", "description": "The check signed in and, when asked, the provider took the credential; a provider whose read is its model list also lists, and answers a cheap call of, each model its roles call"},
													"message":    map[string]any{"type": "string", "description": "What the check found, or why it failed"},
													"checked_at": map[string]any{"type": "string", "format": "date-time"},
													"roles": map[string]any{
														"type":        "array",
														"items":       map[string]any{"type": "string"},
														"description": "The roles in use that call the provider, by their config keys, such as transcription.model or voice.dgagent.provider; empty when none does",
													},
												},
											},
										},
									},
								}},
							},
						},
						"501": map[string]any{
							"description": "This build checks no providers",
						},
					},
				},
			},
			"/api/tts/speak": map[string]any{
				"post": map[string]any{
					"summary":     "Speak text through the speaker",
					"description": "Speaks text with the text-to-speech role (tts.model), in voice or tts.voice. It waits in its queue while a voice exchange holds the speaker, and answers once the speech is synthesized, with the model and voice that spoke in the X-Ghost-Wispr-TTS-Model and X-Ghost-Wispr-TTS-Voice headers.",
					"tags":        []string{"tts"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"required": true,
						"content": map[string]any{
							"application/json": map[string]any{"schema": map[string]any{
								"type":     "object",
								"required": []string{"text"},
								"properties": map[string]any{
									"text":  map[string]any{"type": "string", "description": "What to say"},
									"voice": map[string]any{"type": "string", "description": "The voice, as the tts model names it; absent is tts.voice"},
								},
							}},
						},
					},
					"responses": map[string]any{
						"202": map[string]any{
							"description": "Synthesized and queued: {id, status}; GET /api/tts/status/{id} follows it",
							"headers": map[string]any{
								"X-Ghost-Wispr-TTS-Model": map[string]any{"schema": map[string]any{"type": "string"}, "description": "The model that spoke"},
								"X-Ghost-Wispr-TTS-Voice": map[string]any{"schema": map[string]any{"type": "string"}, "description": "The voice that spoke"},
							},
						},
						"400": map[string]any{"description": "No text, or a body that is not JSON"},
						"429": map[string]any{"description": "The queue is full, or too many requests"},
						"500": map[string]any{"description": "The speech could not be queued, or its synthesis could not be waited for"},
						"501": map[string]any{"description": "Text-to-speech is not configured: no tts.model"},
						"502": map[string]any{"description": "The provider failed to synthesize the speech"},
						"503": map[string]any{"description": "No speaker, or the speaker did not play the synthesized speech"},
					},
				},
			},
			"/api/config/presets/{name}/test": map[string]any{
				"post": map[string]any{
					"summary":     "Test preset",
					"description": "Test a summary preset on a specific session",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "name",
							"in":          "path",
							"description": "Preset name",
							"required":    true,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"session_id": map[string]any{"type": "string"},
									},
									"required": []string{"session_id"},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Test result",
						},
					},
				},
			},
			"/api/config/presets/generate": map[string]any{
				"post": map[string]any{
					"summary":     "Generate preset",
					"description": "Generate a new summary preset from description",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"description": map[string]any{"type": "string"},
									},
									"required": []string{"description"},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Generated preset",
						},
					},
				},
			},
			"/api/config/presets/refine": map[string]any{
				"post": map[string]any{
					"summary":     "Refine preset",
					"description": "Refine an existing preset based on feedback",
					"tags":        []string{"config"},
					"security":    apiSecurity,
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"name":     map[string]any{"type": "string"},
										"feedback": map[string]any{"type": "string"},
									},
									"required": []string{"name", "feedback"},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "The refined preset's description, system_prompt, user_template and model, and from: the preset the refinement started from, as the unit held it. A field equal in both is one the refinement did not change.",
						},
					},
				},
			},

			// Restore endpoint
			"/api/restore/gdrive": map[string]any{
				"post": map[string]any{
					"summary":     "Restore from Google Drive",
					"description": "Restore sessions from Google Drive backup",
					"tags":        []string{"backup"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Restore result",
						},
					},
				},
			},

			// Logs endpoint
			"/api/logs": map[string]any{
				"get": map[string]any{
					"summary":     "Get logs",
					"description": "Retrieve application logs",
					"tags":        []string{"system"},
					"security":    apiSecurity,
					"parameters": []map[string]any{
						{
							"name":        "level",
							"in":          "query",
							"description": "Log level filter: debug, info, warn or error, in any case. ALL, or no level, returns every level",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
						{
							"name":        "limit",
							"in":          "query",
							"description": "Maximum number of log entries to return",
							"required":    false,
							"schema":      map[string]any{"type": "integer"},
						},
						{
							"name":        "since",
							"in":          "query",
							"description": "Return logs since this timestamp (RFC3339Nano format)",
							"required":    false,
							"schema":      map[string]any{"type": "string"},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Log entries",
						},
					},
				},
			},

			// Diagnostic endpoints
			"/api/diagnostic/mic": map[string]any{
				"post": map[string]any{
					"summary":     "Diagnose microphone",
					"description": "Run microphone diagnostics",
					"tags":        []string{"diagnostic"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Diagnostic report",
						},
					},
				},
			},

			// Test endpoints (only in test mode)
			"/api/test/fault/deepgram-disconnect": map[string]any{
				"post": map[string]any{
					"summary":     "Inject Deepgram disconnect fault",
					"description": "Trigger a Deepgram disconnection (test mode only)",
					"tags":        []string{"test"},
					"security":    apiSecurity,
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Fault injected",
						},
					},
				},
			},

			// OpenAPI spec endpoint
			"/api/openapi.json": map[string]any{
				"get": map[string]any{
					"summary":     "Get OpenAPI specification",
					"description": "Returns the OpenAPI 3.1.0 specification for this API",
					"tags":        []string{"system"},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "OpenAPI specification",
							"content": map[string]any{
								"application/json": map[string]any{},
							},
						},
					},
				},
			},
		},
		"webhooks": map[string]any{
			"envoyEvent": map[string]any{
				"post": map[string]any{
					"summary":     "Session event published to the Envoy hub",
					"description": "With envoy_enabled, Ghost Wispr publishes session_started, session_ended and summary_ready to the Envoy hub's listener at envoy_hub_url, POST /v1/messages/publish, over the tailnet: with the unit's broker token (brokerToken) when GHOST_WISPR_ENVOY_BROKER_URL names the secrets broker, and with no credential otherwise. Envoy stores each under notifications.ghostwispr.<session>.{session.started,session.ended,summary.ready}. No event carries a session's title, summary or transcript: Envoy keeps every event for 72 hours and no deletion can recall it. An event says which session it is, when it ran, and where to read its current text: session_url on this unit, and the session's Drive folder. Every send of one event carries the same idempotency_key, so Envoy stores and delivers a resend once.",
					// The publish presents the broker token, or no credential on a unit
					// that names no broker; never the API's own schemes.
					"security": []map[string][]string{{"brokerToken": {}}, {}},
					"requestBody": map[string]any{
						"required": true,
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type":     "object",
									"required": []string{"source", "topic", "message", "payload", "idempotency_key"},
									"properties": map[string]any{
										"source":          map[string]any{"type": "string", "enum": []string{"ghostwispr"}},
										"topic":           map[string]any{"type": "string", "description": "notifications.ghostwispr.<session>.<event>, the session id's . * > / and whitespace written as _"},
										"message":         map[string]any{"type": "string", "description": "ghostwispr <event> for session <session>; Envoy's payload_summary"},
										"payload":         map[string]any{"type": "string", "contentMediaType": "application/json", "contentSchema": envoyPayloadSchema},
										"idempotency_key": map[string]any{"type": "string", "format": "uuid", "description": "The name-based UUID of the event's delivery id: <session>.<event>, and .<version> for summary_ready; meeting:<meeting_id>.summary_ready.<version> for a meeting's notes"},
									},
								},
							},
						},
					},
					"responses": map[string]any{
						"200": map[string]any{"description": "Envoy stored the event, or already held it"},
					},
				},
			},
		},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "JWT",
					"description":  "A Google ID token whose audience is the unit's public_url, signed RS256 by Google, unexpired, with a verified email that names an account the authorization table (auth.rows) admits to the route. A token that fails a test gets 401, and never falls back to another identity.",
				},
				"basicAuth": map[string]any{
					"type":        "http",
					"scheme":      "basic",
					"description": "HTTP Basic Authentication with username 'ghost-wispr' and token from GHOST_WISPR_AUTH_TOKEN environment variable, only on a unit that sets it; it applies before the authorization table, and the office Pi sets none",
				},
				"brokerToken": map[string]any{
					"type":        "http",
					"scheme":      "DPoP",
					"description": "What the unit presents to the Envoy hub, not what this API takes: the secrets broker's access token, traded for the unit's Google identity under its Envoy session id, as Authorization: DPoP <token> beside a DPoP proof (RFC 9449) of the key it is bound to, when GHOST_WISPR_ENVOY_BROKER_URL names the broker",
				},
			},
		},
		"security": apiSecurity,
	}
}

// OpenAPISpecJSON returns the OpenAPI spec as JSON bytes.
func OpenAPISpecJSON() ([]byte, error) {
	return json.Marshal(OpenAPISpec())
}
