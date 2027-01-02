# Spoken clips for the Pi's acceptance steps

Each clip is mono PCM16 WAV, as `aplay` plays it into the ALSA loopback
(`deploy/pi/accept-voice.sh`, `play_clip`). A fixture beside a clip names it and says what the
check expects of what the clip asks for; `--script` takes another fixture, whose clip paths are
read against that file's own directory.

| File | What it says | Used by |
| --- | --- | --- |
| `file-title.wav` | "Whisper, file an issue in SMOKE: office voice filing check." | `accept-voice.sh --step write-title`, through `file-title.json` |
| `file-title-yes.wav` | "Whisper, yes, I do." | the same step, when Wispr asked "Do you mean the SMOKE project?" |

Both clips are synthetic speech at 24 kHz. `file-title.wav` lasts 4.32 s. It names a project and a
title and says nothing else, which is the request `--step write-title` checks: Wispr must file on it
without asking the room for a description. The project in the clip's words is SMOKE, so run the step
with `--project SMOKE`; a run against another project needs a clip that names that project, and a
fixture that says so.

`file-title-yes.wav` lasts 2.00 s. It opens with the wake word, since the step plays it after the
exchange of the question has ended. It names no project, so a fixture for another project can use it
too.
