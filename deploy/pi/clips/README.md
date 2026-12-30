# Spoken clips for the Pi's acceptance steps

Each clip is mono PCM16 WAV, as `aplay` plays it into the ALSA loopback
(`deploy/pi/accept-voice.sh`, `play_clip`). A fixture beside a clip names it and says what the
check expects of what the clip asks for; `--script` takes another fixture, whose clip paths are
read against that file's own directory.

| File | What it says | Used by |
| --- | --- | --- |
| `file-title.wav` | "Whisper, file an issue in SMOKE: office voice filing check." | `accept-voice.sh --step write-title`, through `file-title.json` |

`file-title.wav` is synthetic speech, 24 kHz, 4.32 s. It names a project and a title and says
nothing else, which is the request `--step write-title` checks: Wispr must file on it without
asking the room for a description. The project in the clip's words is SMOKE, so run the step with
`--project SMOKE`; a run against another project needs a clip that names that project, and a fixture
that says so.
