#!/usr/bin/env bash
# The meeting voice's acceptance steps on the Pi (slice 1), run as the ghost-wispr user. Each check
# in the voice's verification document whose run line is `bash deploy/pi/accept-voice.sh --step
# NAME` is one --step here. With no --step the driver runs the exchange step: a spoken question
# goes in through the ALSA loopback, and the driver checks the voice events on /ws and the chime and
# speech the speaker plays, which it records from the loopback's other side.
#
# The microphone is the loopback in every step that plays sound, never the room. The steps that time
# sound at the Jabra (wake-sound, playback-cancel, pause-closes-vendors, ask-agent) leave the
# speaker on the Jabra and record it with the rig microphone beside it, after a person confirms the
# rig on the terminal. Every step that changes the unit refuses to start unless it is paused with no
# session active, and afterwards puts back the .env byte for byte and the saved capture state it
# read first.
# One step records the room: measure-echo, measurement 1, with a person at the Pi who tells the room
# that a test recording runs, on the unit as it runs, its .env and its microphone untouched; it
# deletes each test recording session it opens and puts capture back as it found it.
# With --unit NAME the run is on that user unit as it runs, such as ghost-wispr-branch.service, the
# pull request's build that branch-run.sh runs in the release's place: the driver never starts,
# stops or restarts a unit and never writes the .env. Each setting a step would write into the .env
# must be in the unit's environment already, and its exit puts capture back through the API alone.
# What a step runs itself is the unit's own binary (its ExecStart), with its main process's
# environment.
set -uo pipefail

# The unit the run is on: ghost-wispr.service, the release, which each step that changes it
# restarts on the run's settings; or, with --unit, a unit the run takes as it runs (attached).
unit=ghost-wispr.service
attached=false
readonly api=http://127.0.0.1:8080
readonly ws_url=ws://127.0.0.1:8080/ws
# The unit's directory (.env, ghost-wispr.yaml, ghost-wispr.local.yaml, the binary), ALSA's card
# listing, and the kernel's random UUIDs (reach's control); the tests name their own.
readonly deploy_dir=${GHOST_WISPR_DEPLOY_DIR:-/opt/ghost-wispr}
readonly env_file=$deploy_dir/.env
# The config the unit loads, and its local settings file, the settings saved on the page, which the
# unit reads over it (README, "Configuration"): ghost-wispr.yaml and ghost-wispr.local.yaml in the
# unit's directory, until select_config reads the unit's GHOST_WISPR_CONFIG.
config_file=$deploy_dir/ghost-wispr.yaml
local_config_file=$deploy_dir/ghost-wispr.local.yaml
readonly binary=$deploy_dir/ghost-wispr
readonly asound_root=${GHOST_WISPR_ASOUND_ROOT:-/proc/asound}
readonly uuid_source=${GHOST_WISPR_UUID_SOURCE:-/proc/sys/kernel/random/uuid}
# The run's sound: the microphone captures the loopback's device 0 (docs/pi-setup.md, "Inject
# speech for acceptance"), which plays what goes into device 1. In the steps that read the speaker
# from the loopback, it plays into device 0, subdevice 1, whose sound the driver records from
# device 1, subdevice 1. A speaker_device with a colon is used as the PCM it names
# (internal/audio/alsa_cards.go, playbackDevice).
readonly loopback_mic=GHOST_WISPR_MIC_DEVICE=Loopback
readonly loopback_speaker='GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1'
readonly voice_on=GHOST_WISPR_VOICE_ENABLED=true
# The exchange step's voice: GPT-Live on the exchange loop.
readonly voice_gptlive=GHOST_WISPR_VOICE_ENGINE=gptlive
readonly injection_device=plughw:CARD=Loopback,DEV=1
readonly speaker_capture=plughw:CARD=Loopback,DEV=1,SUBDEV=1
# Every recording: 24 kHz mono PCM16, 2 bytes a sample, after the 44-byte header arecord writes.
# recording-times.awk, beside this file, gives the times of its sounds on the driver's clock.
readonly sample_rate=24000
readonly sample_bytes=2
readonly wav_header_bytes=44
recording_times=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/recording-times.awk
readonly recording_times
# pi-lib.sh, beside this file too, gives durable_rename, by which each write of .env goes in place
# (replace_env).
# shellcheck source=pi-lib.sh
source "${recording_times%/*}/pi-lib.sh" || {
  printf 'REFUSED: cannot read %s, which the driver reads beside itself\n' "${recording_times%/*}/pi-lib.sh"
  exit 1
}
# Silence on the loopback is digital zeros. A gap of 150 ms ends a sound; closer sounds merge.
# The rig microphone hears the room, so its threshold is set from the room's own level.
readonly loopback_threshold_db=-50
readonly silence_seconds=0.15 silence_ms=150
# A wake sound at the rig can be heard for at most 400 ms (words_heard). The answer sound lasts
# 660 ms and plays only once an agent's answer is ready.
readonly sound_max_ms=400
# The wake PCM lasts 240 ms. A sound longer than it may include speech merged by the silence
# detector; neither its end nor a later sound identifies where that speech began.
readonly wake_pcm_us=240000
# The same sound, played the same way into the same room, is heard for as long each time, give or
# take this much. The playback-cancel step first plays the wake sound alone (ghost-wispr play-sound)
# to learn how long the rig hears it there: a louder sound's echo stays above the threshold for
# longer, so no fixed length fits every build.
readonly chime_tolerance_ms=20
# A sound may start this much before the event that names it: the voice can start the chime just
# before it sends voice_wake, and logs a sentence just after its first frame is written.
readonly lead_ms=100
# A stop leaves at least this much silence at the Jabra; a pause between sentences is shorter.
readonly stop_silence_ms=1000
# Between two calls the Output is idle for longer than its 300 ms close.
readonly idle_seconds=1
# The longest wait for the service to answer after a start: its start waits for the network and
# the clock first.
readonly restart_seconds=120
# The bounds of the voice's verification checks.
readonly wake_median_ms=300 wake_max_ms=400
# No audio of a cancelled input may be heard this long after its cancel (c-playback-pi).
readonly cancel_heard_ms=20
# The start sound plays at the first audio that reaches the recording after a resume: the rig hears
# it start within this long of the step reading capture resumed (/api/status, read every 200 ms).
readonly start_sound_max_ms=500
# measure-echo: Deepgram's last results for a sound reach the session within this long of its end,
# so each part waits this long before the pause that ends its test session.
readonly settle_seconds=5
# measure-echo: the longest wait for one line of the unit's speech to be synthesized and played.
readonly speak_wait_s=300
# measure-echo: the longest a test session takes to end after the pause, while the unit saves its
# recording, and so the longest a delete waits for it.
readonly save_seconds=300

step=exchange
question=
follow_up=
request_words=
go_ahead=
second_question=
calls=40
stops=100
engines=()
rig_mic=
project=
script=
keep=false
event_timeout=60
answer_timeout=300
chime_ms=400
speech_ms=3000
playback_seconds=600
phrase=
speech=
cpu_seconds=600
hub_seconds=20
threads=1
played_text=
read_text=
played_seconds=300
runs=3

usage() {
  cat <<EOF
Usage: deploy/pi/accept-voice.sh [--step NAME] [options]

Run on the Pi as the ghost-wispr user, outside meetings. The steps that read the service's journal
use sudo -n, as the Pi keeps no user journal. The steps that play sound need the unit paused with
no session active, and the ALSA loopback loaded (sudo modprobe snd-aloop; docs/pi-setup.md,
"Inject speech for acceptance").

Steps:
  exchange (default)  question to GPT-Live, its chime, speech and confirmed record, then a second
                      question whose answer is cut at onset to check the record. Needs --question
                      and --second-question (a question with an answer longer than 5 s).
  late-answer         a web question whose answer arrives after the exchange ends, then --go-ahead.
                      Checks the held record before and after the recording session ends.
  wake-text           what the unit told the voice at a wake, in each of the three states: a new
                      session, where nothing is held; a web question whose late answer is held and
                      decided, then --go-ahead; and the same answer still undecided, cut by
                      --go-ahead. One test session for each, read from the journal's wake_told
                      line, and deleted at the exit. Needs --question and --go-ahead.
  wake-sound          --calls N calls; wake_heard to the wake sound at the Jabra. Needs --question,
                      --rig-mic.
  reach               the Pi reaches Dispatch, the Envoy hub and its NATS port, and its own Envoy
                      session is live. Changes nothing. Its control runs first: each probe must
                      report the failure where it cannot pass, at a loopback port nothing listens on
                      (ss -ltn), and the registry probe for a fresh random session id the hub does
                      not hold. A probe that reports success there is blind: the step prints
                      UNKNOWN naming it and makes none of its real reads.
  agent-send-state    a test Envoy session sends the voice a message while nothing records. Envoy
                      must answer that sender the state connected and the recipient state live, and
                      the voice must then tell that session that nobody heard the message. It
                      starts, stops and restarts no unit and writes no .env; it sends the voice one
                      message, and refuses while a meeting records.
  ask-agent           ask "Ghost Wispr test agent" in --question, then play --go-ahead for its reply
                      and an unsolicited message. Needs --request-words and --rig-mic.
  write-acts          file, comment, put notes, ask and undo through the loopback.
                      Needs --project and --script; writes only to a scratch project. UNKNOWN when
                      Dispatch's people directory does not list the ask's recipient, or its scratch
                      issue is created with an assignee or a route; the filed issue must have neither.
                      It deletes its test session and recording on exit. With --keep, it first saves
                      the finished session and voice-record JSON. If it cannot save valid JSON, it
                      leaves the test session and prints the command to delete it after recovery.
  follow-up           GPT-Live's first audio and its exchange's 10 s window, four rounds for each
                      --engine (gptlive, dgagent; default gptlive) on the loopback: --question, then,
                      without waiting for voice_spoken, --follow-up 7 s, 11 s, 7 s and 11 s after the
                      voice's last word on the speaker. The voice must answer the 7 s follow-ups and
                      not the 11 s ones; a build that logs exchange_end must log it 9500 to 10500 ms
                      after the last word, and first_audio -500 to 100 ms from the voice's first sound.
                      Each round's numbers are a NOTE line, and all of them one JSON line.
  playback-cancel     --stops N stops by POST /api/pause during the answer to --question, which
                      cancels the speaker's output; capture resumes after each. It reads when the
                      speech ends at the Jabra after each, and underruns over --playback-seconds of
                      playback. It first plays the wake sound and the start sound alone (ghost-wispr
                      play-sound), to learn how long the rig hears each. Needs --rig-mic.
  states              the three capture states with the paused listener on: the page, POST
                      /api/close, --phrase into the loopback, and a person's presses of the power
                      and Jabra buttons, each read by /api/status, the light, the saved state, the
                      microphone's capture device and the person's look at the Jabra ring. In
                      listening, no socket to Deepgram or OpenAI, and the Envoy hub's sockets grow
                      by at most 2048 bytes over --hub-seconds of --speech. Needs a person.
  listener-cpu        the whole process's CPU in listening against closed, --cpu-seconds each,
                      quiet and with --speech played; the difference at most 25 % of one core.
                      --threads N runs the spotter on N threads: the check's control.
  measure-echo        measurement 1 (c-m1-echo), with a person at the Pi, on the unit as it runs:
                      its own microphone and speaker, the Jabra, its .env untouched and no
                      restart. Whether the Jabra sends audio over USB while its ring shows Muted;
                      the share of --played-text's words a laptop loudspeaker beside the Jabra puts
                      in Deepgram's transcript (the control), then the share the Jabra itself puts
                      there, speaking it through POST /api/tts/speak for --played-seconds; and the
                      share of --read-text's words that --played-text does not hold, read by two
                      people over the Jabra's speech, that the transcript loses. It records the room
                      in test sessions, which it deletes, and leaves any ordinary session that
                      starts meanwhile, whose part it reports UNKNOWN. Needs a person.
  pause-closes-vendors  20 pauses during an answer per --engine; time the voice socket's close and
                      silence at the Jabra. Needs --question and --rig-mic.
  agent-join          c-join-pi in loopback mode, with no person: the unit restarts with its
                      microphone and speaker on the ALSA loopback (nothing plays in the room), a
                      plain resume starts an ordinary meeting, and --speech plays into it at
                      least every 30 s until the pause. Two test Envoy sessions join it with JOIN
                      and read the ranges their pointers name, one leaves with LEAVE and the
                      other with the meeting, and the page lists each join and leave. It then
                      deletes one line's words with "Delete text" and reads the meeting again.
                      A pointer must come within 90 s after the unit stored the line it names,
                      and the step prints that time. It prints counts and times, never a word.
                      Its exit restores the .env, restarts the unit paused, and deletes each
                      meeting it recorded, on the unit and on Drive. Needs --speech.
  seal-retry          a meeting's refinement that waits for its sealed lines, cut off by a stop, is
                      retried once by the next start and completes. With no person: the step
                      restarts the unit on the loopback (its .env put back at the exit), and each of
                      --runs meetings is an ordinary one it starts with POST /api/resume, fills by
                      playing --speech into the loopback, and ends with POST /api/pause, with a test
                      Envoy session joined. Before the pause the step puts a hold in the unit's
                      database (seal-hold.sql beside this file) that refuses to end that agent's
                      join alone, so the end's refinement waits; once the journal says so, the step
                      stops the unit at once (systemctl --user stop), drops the hold, starts it, and
                      reads refinement_status until completed or 15 minutes. A run is proven
                      interrupted when the journal holds, in order, for its meeting: the wait
                      (operation end_session), the stop that ended it, the next start's owed retry,
                      one retry, and the completion. Its controls: an ordinary end first, which must
                      read as no retry, and a stop after the last completion, which must owe none.
                      A run whose stop missed the wait is UNKNOWN; the step passes only when each
                      refinement completed and at least one run is proven. It prints counts and
                      states, never a word, drops any hold an earlier run left (at its start, with
                      the unit stopped) and its own (at its exit), and deletes each meeting it
                      recorded, on the unit and on Drive. A session active at its start is UNKNOWN,
                      before any change. Needs --speech.

Options:
  --question WAV --follow-up WAV --go-ahead WAV --second-question WAV
                      spoken clips, made with any speech synthesizer; each goes into the
                      microphone's side of the loopback
  --request-words TEXT  words in the ask-agent question the probe must receive
  --calls N --stops N counts (defaults $calls, $stops)
  --engine NAME       follow-up, pause-closes-vendors: repeatable (default gptlive for follow-up,
                      gptlive and dgagent for pause-closes-vendors); write-acts: one voice (default
                      gptlive)
  --rig-mic PCM       the USB microphone about 30 cm from the Jabra, such as plughw:CARD=Mic,DEV=0
  --keep              keep the recordings and captures, and print where
  --event-timeout S   the longest wait for each event (default $event_timeout)
  --answer-timeout S  the longest wait for an agent's answer (default $answer_timeout)
  --chime-ms MS       exchange: the latest the chime may start after the wake, the timing log's
                      wake_heard, or voice_wake on a build that logs none (default $chime_ms)
  --speech-ms MS      exchange: the latest speech may start after the question (default $speech_ms)
  --playback-seconds S
                      playback-cancel: the playback that the underrun check needs (default $playback_seconds)
  --phrase WAV        states: "Wispr, start recording", spoken
  --speech WAV        states, listener-cpu: speech that is not the phrase
  --cpu-seconds S     listener-cpu: each of its four windows (default $cpu_seconds)
  --hub-seconds S     states: the window of speech in listening for the Envoy hub check (default $hub_seconds)
  --threads N         states, listener-cpu: the spotter's threads, 1 to 8 (default $threads)
  --played-text FILE  measure-echo: the known speech, one paragraph a line, each short enough for the
                      unit to synthesize within its 30 s limit, none saying "Wispr": the Jabra speaks
                      it a line at a time, and a person plays it once from a laptop's loudspeaker
  --read-text FILE    measure-echo: the known text two people read aloud over the Jabra's speech;
                      at least 20 of its words must be words --played-text does not hold
  --played-seconds S  measure-echo: the Jabra's speech with nobody reading (default $played_seconds)
  --runs N            seal-retry: the meetings whose wait the step interrupts (default $runs)
  --unit NAME         run the step on the user unit NAME as it runs, such as ghost-wispr-branch.service,
                      the pull request's build that deploy/pi/branch-run.sh starts. Only states,
                      reach and agent-send-state run with --unit, and the last two write nothing on
                      the unit; every other step prints UNKNOWN: it runs against the release after
                      the merge.
                      The driver never starts, stops or restarts a unit and never writes .env: each
                      setting the step would write there must be in NAME's environment already
                      (branch-run.sh --env), or the step prints UNKNOWN naming it, by its name and the
                      value it needs. Its exit puts capture back through the API. UNKNOWN when NAME is
                      not active. What states runs itself (light-state) is NAME's own binary, its
                      ExecStart, with the environment of its main process alone; each setting the
                      step reads (the Dispatch and Envoy URLs, the token) is that environment's, as
                      the recorder reads it, else that of the config NAME loads (GHOST_WISPR_CONFIG),
                      never .env's. UNKNOWN when NAME has no main process, its ExecStart is not one
                      command run as that process, its binary cannot run, or NAME restarted or ended
                      before the first change, while the driver waited for /ws. reach uses no proxy
                      with --unit, and is UNKNOWN when NAME's environment names an HTTP proxy. If
                      NAME restarted or ended during the run, the exit fails and leaves what answers
                      alone, but for a pause if it captures.
  --project KEY --script FILE
                      write-acts: scratch project and JSON fixture. The fixture has file, notes,
                      ask, comment and undo objects, each with a clip path; file also has title
                      and text, notes/ask/comment each have text, and ask has asked_of (the
                      recipient's email). Paths are relative to the JSON file.
                      The first clip files the named issue in the project; later clips refer to
                      that issue. The undo clip asks to undo the comment. The text values are
                      distinctive words expected in each resulting entity.

Each check prints one PASS or FAIL line; the first FAIL ends a step that changes the unit, and a step
that only reads makes all its reads first. UNKNOWN means a check read nothing it could judge, read
times whose bounds cannot decide it, or would run a probe its control shows is blind. measure-echo
prints each of its readings as a MEASURED line, which no bound passes or fails. Exit status: 0 all
passed, 1 a check failed or the driver refused to start, 2 UNKNOWN, 130 interrupted.
Every exit after the first change restores the unit; with --unit, through the API alone.
EOF
}

usage_error() {
  printf 'accept-voice.sh: %s\n' "$*" >&2
  usage >&2
  exit 1
}

pass() { printf 'PASS: %s\n' "$*"; }

note() { printf 'NOTE: %s\n' "$*"; }

fail() {
  printf 'FAIL: %s\n' "$*"
  exit 1
}

unknown() {
  printf 'UNKNOWN: %s\n' "$*"
  exit 2
}

# refuse REASON: decline to start; nothing has changed yet.
refuse() {
  printf 'REFUSED: %s\n' "$*"
  exit 1
}

whole_number() { [[ $1 =~ ^[0-9]+$ ]]; }

# The time scale, for accept_voice_test.sh's fake Pi alone: with GHOST_WISPR_TIME_SCALE=S, the
# driver's clock (now_ms, the sampler's and the poller's: mono_py) runs 1/S times as fast as
# CLOCK_MONOTONIC, each of its sleeps takes S of its length, and its wall clock (wall_s) runs at its
# clock's pace, so that every wait, window and timeout it times takes S of the real time and keeps
# its ratio to every other. The fake Pi's clocks run at the same scale. A Pi's clocks run at the real
# pace: 1, the default. S is a decimal above 0 and at most 1, with up to three places;
# time_scale_milli is S in thousandths, 250 for 0.25. accept_voice_test.sh runs the lines between the
# two markers, unset and set, and reads mono_py's clock the same ways.
# time-scale:start
readonly time_scale=${GHOST_WISPR_TIME_SCALE:-1}
[[ $time_scale =~ ^(0\.[0-9]{1,3}|1(\.0{1,3})?)$ && ! $time_scale =~ ^0\.0+$ ]] \
  || refuse "GHOST_WISPR_TIME_SCALE is \"$time_scale\": the time scale is a decimal above 0 and at most 1, with up to three places"
time_scale_milli=$((${time_scale%%.*} * 1000))
if [[ $time_scale == *.* ]]; then
  time_scale_milli=${time_scale#*.}000
  time_scale_milli=$((${time_scale%%.*} * 1000 + 10#${time_scale_milli:0:3}))
fi
readonly time_scale_milli

# sleep SECONDS: every sleep of the driver, on its clock: SECONDS, a decimal with up to six places,
# times the time scale in real time.
sleep() {
  if ((time_scale_milli == 1000)); then
    command sleep "$@"
    return
  fi
  local whole=${1%%.*} frac=000000 us
  [[ $1 == *.* ]] && frac=${1#*.}000000
  us=$(((10#${whole:-0} * 1000000 + 10#${frac:0:6}) * time_scale_milli / 1000))
  command sleep "$((us / 1000000)).$(printf '%06d' $((us % 1000000)))"
}

# wall_s: set wall_now to the wall clock, in Unix seconds, the driver's one read of it: at a time
# scale other than 1, CLOCK_MONOTONIC's offset from it added to the driver's clock, as the fake Pi's
# wall clock runs. It runs in the driver's own shell: called inside a process substitution's $(...),
# its now_ms read no time from the clock's coprocess (measure-echo's session listing, 2026-12-16).
wall_now=
wall_s() {
  if ((time_scale_milli == 1000)); then
    wall_now=$EPOCHSECONDS
  else
    wall_now=$(now_ms)
    wall_now=$((EPOCHSECONDS + wall_now * (1000 - time_scale_milli) / 1000000))
  fi
}
# time-scale:end

while (($#)); do
  case $1 in
    --step | --question | --follow-up | --request-words | --go-ahead | --second-question | --calls | --stops | --engine | --rig-mic | \
      --event-timeout | --answer-timeout | --chime-ms | --speech-ms | --playback-seconds | --phrase | \
      --speech | --cpu-seconds | --hub-seconds | --threads | --script | --project | --played-text | \
      --read-text | --played-seconds | --runs | --unit)
      (($# >= 2)) || usage_error "$1 needs a value"
      case $1 in
        --step) step=$2 ;;
        --question) question=$2 ;;
        --follow-up) follow_up=$2 ;;
        --request-words) request_words=$2 ;;
        --go-ahead) go_ahead=$2 ;;
        --second-question) second_question=$2 ;;
        --calls) calls=$2 ;;
        --stops) stops=$2 ;;
        --engine) engines+=("$2") ;;
        --rig-mic) rig_mic=$2 ;;
        --event-timeout) event_timeout=$2 ;;
        --answer-timeout) answer_timeout=$2 ;;
        --chime-ms) chime_ms=$2 ;;
        --speech-ms) speech_ms=$2 ;;
        --playback-seconds) playback_seconds=$2 ;;
        --phrase) phrase=$2 ;;
        --speech) speech=$2 ;;
        --cpu-seconds) cpu_seconds=$2 ;;
        --hub-seconds) hub_seconds=$2 ;;
        --threads) threads=$2 ;;
        --played-text) played_text=$2 ;;
        --read-text) read_text=$2 ;;
        --played-seconds) played_seconds=$2 ;;
        --runs) runs=$2 ;;
        --unit) unit=$2 attached=true ;;
        --project) project=$2 ;;
        --script) script=$2 ;;
      esac
      shift 2
      ;;
    --keep)
      keep=true
      shift
      ;;
    --help)
      usage
      exit 0
      ;;
    *) usage_error "unknown argument: $1" ;;
  esac
done
for value in "$calls" "$stops" "$event_timeout" "$answer_timeout" "$chime_ms" "$speech_ms" \
  "$playback_seconds" "$cpu_seconds" "$hub_seconds" "$threads" "$played_seconds" "$runs"; do
  whole_number "$value" || usage_error "not a whole number: $value"
done
if [[ $attached == true && ! $unit =~ ^[A-Za-z0-9][A-Za-z0-9:_.@-]*\.service$ ]]; then
  usage_error "--unit takes the name of a user unit, such as ghost-wispr-branch.service, not $unit"
fi
readonly unit attached

# Every step that changes the unit restarts it on the loopback (restarts_unit), but measure-echo,
# which runs on the unit as it is. seal-retry stops and starts it on the loopback too, as its check
# needs. With --unit no step restarts it: each runs on the unit as it runs.
restarts_unit=true
case $step in
  ask-agent | write-acts) changes_unit=true ;;
  measure-echo) changes_unit=true restarts_unit=false ;;
  agent-join | seal-retry) changes_unit=true ;;
  exchange | late-answer | follow-up | wake-sound | playback-cancel | pause-closes-vendors | states | listener-cpu) changes_unit=true ;;
  wake-text) changes_unit=true ;;
  reach | agent-send-state) changes_unit=false ;;
  *) usage_error "unknown step: $step" ;;
esac
# With --unit, the run is on a pull request's build as it runs (branch-run.sh): it runs states, which
# the states check's control needs, and reach and agent-send-state, the steps that change nothing on
# the unit. Every other step runs against the release after the merge, and prints UNKNOWN, naming
# itself, before any change.
if [[ $attached == true ]]; then
  case $step in
    states | reach | agent-send-state) ;;
    *) unknown "$step with --unit: this step does not run on a pull request's build; it runs against the release after the merge. With --unit the driver runs states, reach and agent-send-state" ;;
  esac
fi
if [[ $step == exchange && -n $go_ahead ]]; then
  unknown 'exchange: --go-ahead is not supported by this step; use --step ask-agent'
fi

# need FLAG VALUE WHAT: collect what a step needs and was not given.
missing=()
need() {
  [[ -n $2 ]] || missing+=("$1 ($3)")
}

readonly rig_need='the USB microphone about 30 cm from the Jabra'
case $step in
  exchange)
    need --question "$question" 'the spoken question'
    need --second-question "$second_question" '"Wispr, count slowly from one to twenty"'
    ;;
  wake-text)
    need --question "$question" 'a web question whose answer comes after the exchange ends and runs long'
    need --go-ahead "$go_ahead" '"Wispr, go ahead"'
    ;;
  late-answer)
    need --question "$question" 'a web question likely to take longer than the exchange'
    need --go-ahead "$go_ahead" '"Wispr, go ahead"'
    ;;
  write-acts)
    need --project "$project" 'a scratch Dispatch project'
    need --script "$script" 'the write-acts JSON fixture'
    ((${#engines[@]} <= 1)) || usage_error 'write-acts takes at most one --engine'
    ((${#engines[@]} > 0)) || engines=(gptlive)
    [[ ${engines[0]} == gptlive || ${engines[0]} == dgagent ]] || usage_error 'write-acts engine must be gptlive or dgagent'
    [[ -z $project || $project =~ ^[[:upper:]][[:upper:][:digit:]]*$ ]] || usage_error '--project must be an uppercase project key'
    ;;
  ask-agent)
    need --question "$question" 'a question to Ghost Wispr test agent'
    need --request-words "$request_words" 'words of the request in the question'
    need --go-ahead "$go_ahead" '"Wispr, go ahead"'
    need --rig-mic "$rig_mic" "$rig_need"
    ;;
  wake-sound)
    need --question "$question" 'a spoken call: "Wispr, what is happening with ..."'
    need --rig-mic "$rig_mic" "$rig_need"
    ;;
  follow-up)
    need --question "$question" 'a spoken question that starts with the name, such as "Wispr, what is the capital of France?"'
    need --follow-up "$follow_up" 'a spoken follow-up without the name, such as "And what is the capital of Italy?"'
    ((${#engines[@]} > 0)) || engines=(gptlive)
    for engine in "${engines[@]}"; do
      [[ $engine == gptlive || $engine == dgagent ]] || usage_error "follow-up engine must be gptlive or dgagent, not $engine"
    done
    ;;
  playback-cancel)
    need --question "$question" 'a question whose answer lasts more than 3 s'
    need --rig-mic "$rig_mic" "$rig_need"
    ;;
  pause-closes-vendors)
    need --question "$question" 'a question whose answer lasts more than 3 s'
    need --rig-mic "$rig_mic" "$rig_need"
    ((${#engines[@]} > 0)) || engines=(gptlive dgagent)
    for engine in "${engines[@]}"; do
      [[ $engine == gptlive || $engine == dgagent ]] || usage_error "pause-closes-vendors: unknown voice $engine"
    done
    ;;
  states)
    need --phrase "$phrase" '"Wispr, start recording", spoken'
    need --speech "$speech" 'speech that is not the phrase, such as "Wispr, stop recording"'
    ((threads >= 1 && threads <= 8)) || usage_error "--threads takes 1 to 8"
    ;;
  listener-cpu)
    need --speech "$speech" 'recorded speech that is not the phrase, several seconds long'
    ((threads >= 1 && threads <= 8)) || usage_error "--threads takes 1 to 8"
    ((cpu_seconds >= 1)) || usage_error '--cpu-seconds takes at least 1'
    ;;
  measure-echo)
    need --played-text "$played_text" 'the known speech the Jabra and a laptop play, one paragraph a line'
    need --read-text "$read_text" 'the known text two readers read over the Jabra'"'"'s speech'
    ((played_seconds >= 1)) || usage_error '--played-seconds takes at least 1'
    ;;
  seal-retry)
    need --speech "$speech" 'recorded speech, several seconds long, which the step plays into the loopback for each meeting'
    runs=$((10#$runs))
    ((runs >= 1)) || usage_error '--runs takes at least 1'
    ;;
esac
((${#missing[@]} == 0)) || unknown "$step needs: $(printf '%s; ' "${missing[@]}" | sed 's/; $//')"

service() {
  XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)} systemctl --user "$@" "$unit"
}

# api_status [SECONDS]: GET /api/status, given SECONDS (5 by default) to answer.
api_status() {
  curl --fail --silent --show-error --max-time "${1:-5}" "$api/api/status"
}

api_get() {
  curl --fail --silent --show-error --max-time 10 "$api$1"
}

api_post() {
  curl --fail --silent --show-error --max-time 30 --request POST "$api$1"
}

# The driver's clock is CLOCK_MONOTONIC, the clock the voice also writes each event's at_mono_ns on
# (internal/monoclock): a step of the wall clock (settimeofday, an NTP step) moves neither, so the
# driver compares its times with the voice's across one. Bash reads only the wall clock, so mono_py
# reads the monotonic one: as the coprocess mono_clock, which answers each line with the time
# (start_mono_clock), as the recording's sampler (start_recording) and as the playback poller
# (start_poller), at the time scale (GHOST_WISPR_TIME_SCALE), as its waits are (nap). Every time the
# driver compares is on this clock; the wall clock serves only journalctl's --since, which takes a
# wall time.
read -r -d '' mono_py <<'EOF'
import array
import collections
import glob
import io
import itertools
import json
import math
import os
import re
import signal
import subprocess
import sys
import time
import wave

HEADER = 44
# The time scale in thousandths, as the driver checked it (time_scale_milli): this clock runs
# 1000/SCALE_MILLI times as fast as CLOCK_MONOTONIC.
SCALE_MILLI = round(float(os.environ.get("GHOST_WISPR_TIME_SCALE") or 1) * 1000)


def us():
    return time.monotonic_ns() * 1000 // SCALE_MILLI // 1000


def nap(seconds):
    """Wait SECONDS on this clock: SECONDS at the time scale in real time."""
    time.sleep(seconds * SCALE_MILLI / 1000)


def alive(pid):
    try:
        with open("/proc/%d/stat" % pid) as f:
            return f.read().rsplit(")", 1)[1].split()[0] != "Z"
    except (OSError, IndexError):
        return False


class Stop(Exception):
    pass


def stop(*_):
    raise Stop


def clock():
    """One line out, the time in microseconds, for each line in. Ctrl-C reaches the driver's whole
    process group, and the driver needs its clock to restore the unit after one: it is ignored here,
    and the clock ends when the driver closes its end."""
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, signal.SIG_IGN)
    for _ in sys.stdin:
        sys.stdout.write("%d\n" % us())
        sys.stdout.flush()


def size_reader(path):
    """A read of the bytes arecord has written: the length of the file, through the fd arecord holds
    it open by while /proc shows one (pid, once known), else through its path. Never arecord's
    offset in it: arecord seeks back to rewrite the header when it ends (alsa-utils aplay.c,
    end_wave), and an offset read then is not what the file holds. It gives 0 while there is no
    file and none was seen, and None when the read fails, or the file is gone once seen: arecord
    never removes it."""
    fd, seen = None, False

    def find(pid):
        for name in os.listdir("/proc/%d/fd" % pid):
            try:
                if os.path.samefile("/proc/%d/fd/%s" % (pid, name), path):
                    return name
            except OSError:
                pass
        return None

    def read(pid):
        nonlocal fd, seen
        if pid is not None:
            try:
                if fd is None:
                    fd = find(pid)
                if fd is not None:
                    held = os.stat("/proc/%d/fd/%s" % (pid, fd))
                    # The fd still names the file: a number arecord closed and reused for
                    # another file gives no size.
                    if os.path.samestat(held, os.stat(path)):
                        seen = True
                        return held.st_size
                    fd = None
            except OSError:
                fd = None
        try:
            size = os.stat(path).st_size
        except FileNotFoundError:
            return None if seen else 0
        except OSError:
            return None
        seen = True
        return size

    return read


def capture_state(root, pid):
    """The state of the capture substream arecord (pid) holds, from its /proc/asound status under
    root, as RUNNING, and its trigger_time, which the kernel sets at every start, stop (an
    overrun's included), pause, suspend and resume, as exact (seconds, nanoseconds): the kernel
    prints it "%lld.%09lld" (sound/core/pcm.c, snd_pcm_substream_proc_status_read), and a float
    would hold two triggers 1 ns apart as one (Sol's review of #149 at 44738566). Only that form
    counts: seconds as "%lld" prints a time, with no redundant leading zero and within signed 64
    bits, then nine digits (Sol's review of #159 at 75a99ec1). None for a trigger_time missing or in
    any other form, inf and nan among them; (None, None) when no substream names it. The kernel
    pads the keys ("owner_pid   :")."""
    for status in glob.glob(os.path.join(root, "card*", "pcm*c", "sub*", "status")):
        try:
            with open(status) as f:
                fields = {k.strip(): v.strip() for k, v in (line.split(":", 1) for line in f if ":" in line)}
        except OSError:
            continue
        if fields.get("owner_pid") == str(pid):
            trigger = re.fullmatch(r"(0|[1-9][0-9]*)\.([0-9]{9})", fields.get("trigger_time", ""))
            if trigger and int(trigger[1]) < 1 << 63:
                return fields.get("state"), (int(trigger[1]), int(trigger[2]))
            return fields.get("state"), None
    return None, None


def record(path, anchors, pidfile, root):
    """The recording's sampler, started before arecord: every 10 ms until arecord has written a
    sample, then every 0.5 s, and once more at SIGTERM, after arecord has ended, it writes an anchor,
    "US BYTES BEFORE_US", the times read after and before the size; before the first sample, a read
    that finds only the header is an anchor too, and after it none is written. It prints "ready"
    after its first read, before which arecord does not start, and learns arecord's pid from
    PIDFILE. Before the first sample, a read that found less than the header, or no file yet, came
    before the capture began: the last such read's time, read before the size, is the start. It
    prints "started US" once arecord has written a sample, "stopped" if arecord ends before, and
    "timeout" if it has written none within 5 s of its pid; a sample counts even when found after the
    5 s. A sample found before the pid, which the driver writes after it starts arecord, is an
    anchor without a floor, and the reads go on every 10 ms until the pid comes; as the substream's
    state could not be read while those samples landed, no anchor keeps its floor, and it prints
    "discontinuous US UNWATCHED". Each read from the first sample on, once the pid is known, is
    followed by a read of the state of the capture substream arecord holds (capture_state under
    ROOT). Only when that state is RUNNING, from the trigger of the first such read, is the anchor
    written with BEFORE_US, the floor that bounds later samples from below; otherwise it is written
    "US BYTES", a late bound alone. The first such read could follow a restart that came after the
    file's first samples, so before the first samples every size read is preceded by a state read
    too: unless each shows no substream, the substream never triggered (no run yet), or RUNNING
    from the one trigger the first anchor's read shows, no anchor keeps its floor. An overrun
    (XRUN), a suspend or a restart (another trigger) prints
    "discontinuous US STATE" once: arecord may not live to report it. A substream gone is arecord
    closing its capture, as it does as it ends, and breaks nothing unless samples land after it: a
    write arecord held across an overrun and finished as it closed (Sol's review of #149 at
    b7edd969). So on finding it gone the size is read again at once, and that read or any later one
    that finds the file longer than at the close prints "discontinuous US CLOSED". A state read
    after the size can be later than it, never earlier."""
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    signal.signal(signal.SIGTERM, stop)
    read = size_reader(path)
    out = open(anchors, "a", buffering=1)
    pid, deadline, started, ready, trigger = None, None, None, False, None
    # The first discontinuity seen, printed after "started": the driver reads that line second.
    # closed is the file's size when the substream was first found gone.
    broken, reported, closed = None, False, None
    # Before the first samples, every state read (once the pid is known) is kept: the run the first
    # samples come from must be the one the first anchor's state shows. An XRUN seen while the file
    # held only its header, then a prepare and a start before the next read, left no trace in the
    # first anchor's own reads (Sol's review of #162 at 15c3a91f). early_trigger is the trigger of
    # the RUNNING reads before the first samples, early_broken the first sign of a run that stopped
    # or restarted there.
    early_trigger, early_broken = None, None

    def watched(prior):
        """Keep what a state read before the first samples shows. The kernel sets the trigger at
        every start, stop (an overrun's included), pause, suspend and resume, and an ordinary
        prepare leaves it (sound/core/pcm_native.c, snd_pcm_trigger_tstamp); a substream never
        started shows 0, and so does OPEN, even after a run, as snd_pcm_status64 returns before
        copying it."""
        nonlocal early_trigger, early_broken
        state, now = prior
        if state is None or early_broken is not None:
            return
        if now is None:
            early_broken = "NO-TRIGGER"
        elif state == "RUNNING":
            if early_trigger is None:
                early_trigger = now
            elif now != early_trigger:
                early_broken = "RESTARTED"
        elif state in ("OPEN", "SETUP", "PREPARED"):
            if now != (0, 0) or early_trigger is not None:
                early_broken = "RESTARTED"
        else:
            early_broken = state

    def anchored(seen, size, before, first=False):
        """Write the anchor of a read with samples, its floor only if the substream ran on. For the
        FIRST anchor, the state reads before it (watched) must show no run that stopped or
        restarted, and any RUNNING among them the trigger the read after its size shows."""
        nonlocal broken, trigger, closed
        state, now_trigger = capture_state(root, pid)
        if first and broken is None:
            if early_broken is not None:
                broken = "discontinuous %d %s" % (seen, early_broken)
            elif early_trigger is not None and now_trigger != early_trigger:
                broken = "discontinuous %d RESTARTED" % seen
        if state == "RUNNING" and now_trigger is None:
            # RUNNING with no trigger_time in the kernel's form shows nothing about a restart (Sol's
            # reviews of #149 at 9b3d27cb and 44738566): no floor, now or after.
            out.write("%d %d\n" % (seen, size))
            if broken is None:
                broken = "discontinuous %d NO-TRIGGER" % seen
            return
        if state == "RUNNING" and trigger is None and broken is None:
            trigger = now_trigger
        if state == "RUNNING" and now_trigger == trigger and closed is None and broken is None:
            out.write("%d %d %d\n" % (seen, size, before))
            return
        out.write("%d %d\n" % (seen, size))
        if state is None:
            again = read(pid)
            if closed is None:
                closed = size
            if broken is None and (again is None or again > closed or size > closed):
                broken = "discontinuous %d CLOSED" % seen
            return
        if broken is None:
            broken = "discontinuous %d %s" % (seen, "RESTARTED" if state == "RUNNING" else state)

    def report():
        nonlocal reported
        if broken is not None and not reported:
            print(broken, flush=True)
            reported = True

    def follow():
        """Read every 0.5 s until arecord has ended. It is a function of its own so that a SIGTERM at any
        point of it reaches the except below. CPython compiles a loop's jump back to its next pass
        outside the exception table of the try around it where the loop's body ends in an `if` (3.13.5
        and 3.14.4), and on 3.13.5 in each `while` that has a test. Python can run a signal's handler
        at that jump. A call is in the table, wherever the function it calls is stopped."""
        while alive(pid):
            nap(0.5)
            before = us()
            size = read(pid)
            seen = us()
            if size is not None and size > HEADER:
                anchored(seen, size, before)
                report()

    try:
        while True:
            if pid is None:
                try:
                    with open(pidfile) as f:
                        pid = int(f.read())
                    deadline = us() + 5_000_000
                except (OSError, ValueError):
                    pass
            before = us()
            if pid is not None:
                watched(capture_state(root, pid))
            size = read(pid)
            seen = us()
            if size is not None and size > HEADER and pid is None:
                # A sample before arecord's pid: the driver writes the pid after it starts arecord,
                # and a loaded machine can delay that past arecord's first write (c28 of #156, where
                # the loop below then failed on the missing pid and wrote no anchor after this one).
                # The substream's state needs the pid, so a late bound alone, and no floor after: a
                # restart while these samples landed would go unseen.
                out.write("%d %d\n" % (seen, size))
                if broken is None:
                    broken = "discontinuous %d UNWATCHED" % seen
            elif size is not None and size > HEADER:
                anchored(seen, size, before, first=True)
                break
            if size is not None and size == HEADER:
                out.write("%d %d %d\n" % (seen, size, before))
            if size is not None and size < HEADER:
                started = before
            if not ready:
                print("ready", flush=True)
                ready = True
            if pid is not None and not alive(pid):
                print("stopped", flush=True)
                return
            if deadline is not None and seen >= deadline:
                print("timeout", flush=True)
                return
            nap(0.01)
        if started is None:
            print("no read came before the capture", flush=True)
            return
        print("started %d" % started, flush=True)
        report()
        follow()
        # arecord ended before the SIGTERM came: the SIGTERM, still on its way, must not stop the
        # last anchor, which is what bounds a sound that runs to the file's end.
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
    except Stop:
        pass
    # A discontinuity that the last read found, if SIGTERM came before it was printed.
    if started is not None:
        report()
    # arecord has ended: the file is whole.
    try:
        size = os.stat(path).st_size
    except OSError:
        return
    out.write("%d %d\n" % (us(), size))


def poll(status, log):
    """The playback poller: every 5 ms, the speaker substream's state, "MS STATE", the time read
    after the status."""
    out = open(log, "a", buffering=1)
    while True:
        try:
            with open(status) as f:
                content = f.read()
        except OSError:
            content = ""
        now = us() // 1000
        match = re.search(r"state: ([A-Z_]+)", content)
        out.write("%d %s\n" % (now, match.group(1) if match else "CLOSED"))
        nap(0.005)


def duration(path):
    """The length of the WAV file at PATH in whole milliseconds, rounded down, from its frames and
    rate as the wave module reads them."""
    with wave.open(path) as w:
        print(w.getnframes() * 1000 // w.getframerate())


def samples_of(path, rate):
    """The samples of the WAV file arecord wrote at PATH, mono PCM16 at RATE: its format from the
    wave module, and its samples from the 44-byte header on, as many as the file holds. arecord
    writes the data chunk's size only when it ends, so the file's size, not the header's, counts."""
    with open(path, "rb") as f:
        data = f.read()
    with wave.open(io.BytesIO(data[:HEADER])) as w:
        got = (w.getnchannels(), w.getsampwidth(), w.getframerate())
    if got != (1, 2, rate) or data[36:40] != b"data":
        raise ValueError("%s is not mono PCM16 at %d Hz with its data at byte 44: %r" % (path, rate, got))
    samples = array.array("h")
    samples.frombytes(data[HEADER:HEADER + (len(data) - HEADER) // 2 * 2])
    if sys.byteorder == "big":
        samples.byteswap()
    return samples


def runs(samples, loud_from, min_quiet, at=0):
    """Print "sound ON OFF" for each sound in SAMPLES, the recording's samples from index AT on, in
    sample indices of the recording: a sample is loud when its magnitude is at least LOUD_FROM, and a
    silence is a run of at least MIN_QUIET quiet samples. A sound runs from its first loud sample to
    one past its last, and holds the shorter quiet runs inside it."""
    on = off = None
    for loud, run in itertools.groupby(map(loud_from.__le__, map(abs, samples))):
        # The last of enumerate(run, 1) is the run's length, counted in C, not one Python step a sample.
        n = collections.deque(enumerate(run, 1), maxlen=1)[0][0]
        if loud:
            if on is None:
                on = at
            elif at - off >= min_quiet:
                print("sound %d %d" % (on, off))
                on = at
            off = at + n
        at += n
    if on is not None:
        print("sound %d %d" % (on, off))


def sounds(path, rate, threshold_db, silence_s):
    """The sounds in the recording at PATH, in sample indices, exact at any length: a sample is loud
    when its magnitude is at least THRESHOLD_DB of full scale, as ffmpeg's silencedetect counts it
    (silence is under noise * 32767), and a silence is a run of quiet samples at least SILENCE_S long.
    It prints "samples N", then "sound ON OFF" for each sound (runs)."""
    samples = samples_of(path, rate)
    print("samples %d" % len(samples))
    runs(samples, math.ceil(10 ** (threshold_db / 20) * 32767), round(silence_s * rate))


def loud(path, rate, magnitude, silence_s, start, end):
    """The sounds in the recording at PATH as sounds prints them, a sample loud when its magnitude is
    at least MAGNITUDE, over its samples from START to END, one past, or to its last sample when it
    holds fewer: "samples N", N that end, then each sound's place in the whole recording. A sound that
    began before START starts at START. The follow-up step reads the recording so far with it, up to
    the bytes the sampler's last anchor found, and the whole recording once it ends."""
    samples = samples_of(path, rate)
    end = min(end, len(samples))
    print("samples %d" % end)
    runs(samples[start:end], magnitude, round(silence_s * rate), start)


def watch_onset(path, rate, anchors, ws, residency, timeout, url):
    """Find the second wake, skip its sound, and pause at the next onset."""
    deadline = time.monotonic() + timeout
    decoder = json.JSONDecoder()
    wake = None
    while time.monotonic() < deadline and wake is None:
        with open(ws) as f:
            text = f.read()
        events, pos = [], 0
        while pos < len(text):
            while pos < len(text) and text[pos].isspace():
                pos += 1
            if pos == len(text):
                break
            try:
                event, pos = decoder.raw_decode(text, pos)
            except ValueError:
                break
            if event.get("type") == "voice_wake":
                events.append(event)
        if len(events) >= 2:
            wake = events[1].get("at_mono_ns")
        if wake is None:
            time.sleep(0.01)
    if type(wake) is not int:
        return 2
    offset = 0
    if residency:
        with open(anchors) as f:
            for line in f:
                fields = line.split()
                if len(fields) >= 2 and int(fields[0]) <= wake // 1000 - 100000 - int(residency):
                    offset = max(offset, (int(fields[1]) - HEADER) // 2)
    quiet, seen, active = 0, False, False
    threshold = math.ceil(10 ** (-50 / 20) * 32767)
    while time.monotonic() < deadline:
        with open(path, "rb") as f:
            f.seek(HEADER + offset * 2)
            data = f.read()
        samples = array.array("h", data[:len(data) // 2 * 2])
        if sys.byteorder == "big":
            samples.byteswap()
        for sample in samples:
            if abs(sample) >= threshold:
                if seen and not active and quiet >= rate * 150 // 1000:
                    return subprocess.run(["curl", "--fail", "--silent", "--show-error",
                                           "--max-time", "30", "--request", "POST", url]).returncode
                seen, active, quiet = True, True, 0
            elif active:
                quiet += 1
                if quiet >= rate * 150 // 1000:
                    active = False
            elif seen:
                quiet += 1
        offset += len(samples)
        time.sleep(0.01)
    return 2


def peak(path, rate):
    """The loudest sample of the recording at PATH, in dB of full scale, to 0.1 dB, as ffmpeg's
    volumedetect prints max_volume; -91.0 for a file of silence."""
    samples = samples_of(path, rate)
    loudest = max(map(abs, samples), default=0)
    print("%.1f" % (20 * math.log10(loudest / 32768) if loudest else -91.0))


def words(path):
    """The words of the text at PATH as measure-echo counts them: in lower case, each run of letters
    and digits one word, held together across an apostrophe inside it (don't), so that capitals,
    punctuation and hyphens neither make nor break a match. A curly apostrophe reads as a straight
    one."""
    with open(path, encoding="utf-8", errors="replace") as f:
        text = f.read().lower().replace("\u2019", "'").replace("\u02bc", "'")
    return re.findall(r"[^\W_]+(?:'[^\W_]+)*", text)


def matched(reference, transcript, exclude=None):
    """How many of the words of the text at REFERENCE the transcript at TRANSCRIPT holds, in the
    order the text has them: the length of the longest common subsequence of the two lists of words,
    so that each word of the text counts at most once, and the transcript's other words count for
    nothing unless one is the same word in its place. With EXCLUDE, the text's words are only those
    the text at EXCLUDE does not hold, so that no word of it can count: the readers' words without
    the Jabra's. It prints "HELD WORDS", WORDS the count of the text's words it scored."""
    text, heard = words(reference), words(transcript)
    if exclude is not None:
        excluded = set(words(exclude))
        text = [word for word in text if word not in excluded]
    previous = [0] * (len(heard) + 1)
    for word in text:
        current = [0]
        for j, other in enumerate(heard):
            current.append(previous[j] + 1 if word == other else max(previous[j + 1], current[j]))
        previous = current
    print("%d %d" % (previous[-1], len(text)))


mode = sys.argv[1]
if mode == "clock":
    clock()
elif mode == "record":
    record(sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5])
elif mode == "poll":
    poll(sys.argv[2], sys.argv[3])
elif mode == "duration":
    duration(sys.argv[2])
elif mode == "sounds":
    sounds(sys.argv[2], int(sys.argv[3]), float(sys.argv[4]), float(sys.argv[5]))
elif mode == "loud":
    loud(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), float(sys.argv[5]), int(sys.argv[6]), int(sys.argv[7]))
elif mode == "watch-onset":
    sys.exit(watch_onset(sys.argv[2], int(sys.argv[3]), *sys.argv[4:7], int(sys.argv[7]), sys.argv[8]))
elif mode == "peak":
    peak(sys.argv[2], int(sys.argv[3]))
elif mode == "matched":
    matched(*sys.argv[2:5])
EOF
readonly mono_py

# exec_py PID DIR BINARY ARGS...: exec BINARY ARGS in DIR with the environment of process PID
# (/proc/PID/environ) alone, every entry as it holds it, so that the environment passes through
# neither a command line nor the driver's shell (unit_command with --unit). A process whose
# environment reads nothing runs nothing.
read -r -d '' exec_py <<'EOF'
import os
import signal
import sys

pid, directory, argv = sys.argv[1], sys.argv[2], sys.argv[3:]
env = {}
try:
    with open("/proc/%s/environ" % pid, "rb") as f:
        data = f.read()
except OSError:
    data = b""
for entry in data.split(b"\0"):
    name, sep, value = entry.partition(b"=")
    if sep and name:
        env[name] = value
if not env:
    sys.stderr.write("cannot read the environment of process %s, which runs %s\n" % (pid, argv[0]))
    sys.exit(1)
# Python ignores these; the binary gets them as the driver has them.
for sig in (signal.SIGPIPE, signal.SIGXFSZ):
    signal.signal(sig, signal.SIG_DFL)
try:
    os.chdir(directory)
    os.execve(argv[0], argv, env)
except OSError as error:
    sys.stderr.write("cannot run %s: %s\n" % (argv[0], error.strerror))
    sys.exit(127)
EOF
readonly exec_py

# start_mono_clock: the driver's clock coprocess, mono_clock.
start_mono_clock() {
  coproc mono_clock { exec python3 -c "$mono_py" clock 2>/dev/null; }
}

# now_ms: the driver's clock, CLOCK_MONOTONIC, in milliseconds.
now_ms() {
  local now
  printf '\n' >&"${mono_clock[1]}" && IFS= read -r now <&"${mono_clock[0]}" && [[ $now =~ ^[0-9]+$ ]] \
    || unknown "the driver's clock (python3, CLOCK_MONOTONIC) gave no time"
  printf '%s\n' "$((now / 1000))"
}

# percentile P VALUES...: the nearest-rank Pth percentile: the value at rank ceil(P/100 * count).
percentile() {
  local p=$1
  shift
  printf '%s\n' "$@" | sort -n | awk -v p="$p" '
    { v[NR] = $1 }
    END { r = int((p * NR + 99) / 100); if (r < 1) r = 1; print v[r] }'
}

maximum() {
  printf '%s\n' "$@" | sort -n | tail -n 1
}

# wait_for_status SECONDS: wait until /api/status answers; set status_json to its answer. Like every
# wait, it runs in the driver's own shell, never in a command substitution: a Ctrl-C there reaches
# the INT trap at once, while a $(...) that waits goes on waiting when the child it waits on handles
# the Ctrl-C itself and exits 0, and the trap runs only when that wait ends.
status_json=
wait_for_status() {
  local deadline=$(($(now_ms) + $1 * 1000))
  while :; do
    status_json=$(api_status 2>/dev/null) && return 0
    (($(now_ms) < deadline)) || return 1
    sleep 0.5
  done
}

# env_value KEY: KEY's value in the unit's environment; it fails when nothing sets KEY. For
# ghost-wispr.service, the .env's as systemd reads it: the last assignment, without surrounding
# quotes. With --unit never the .env's: the value in the environment of the unit's main process
# (unit_process, from attach_binary), which unit_command gives the unit's binary too, and where the
# build's own settings (branch-run.sh --env) win over the .env's.
env_value() {
  local entry
  if [[ $attached == true ]]; then
    while IFS= read -r -d '' entry; do
      if [[ $entry == "$1="* ]]; then
        printf '%s\n' "${entry#*=}"
        return 0
      fi
    done 2>/dev/null <"/proc/$unit_process/environ"
    return 1
  fi
  awk -v key="$1" '
    { line = $0; sub(/^[[:space:]]*(export[[:space:]]+)?/, "", line) }
    index(line, key "=") == 1 { value = substr(line, length(key) + 2); found = 1 }
    END {
      if (!found) exit 1
      if (value ~ /^".*"$/ || value ~ /^\047.*\047$/) value = substr(value, 2, length(value) - 2)
      print value
    }' "$env_file"
}

# env_source: what env_value reads, for a message: the .env, or with --unit the environment of the
# unit's main process.
env_source() {
  if [[ $attached == true ]]; then
    printf 'the environment of %s (process %s)' "$unit" "$unit_process"
  else
    printf '%s' "$env_file"
  fi
}

# yaml_value PARENT KEY: KEY's value in the unit's config, under the top-level PARENT, or at the top
# level with PARENT empty: the local settings file's value when it sets KEY, else the release
# config's. It fails when neither sets it.
yaml_value() {
  { [[ -f $local_config_file ]] && yaml_file_value "$local_config_file" "$1" "$2"; } \
    || yaml_file_value "$config_file" "$1" "$2"
}

# yaml_file_value FILE PARENT KEY: KEY's value in FILE, as yaml_value reads it. It fails when FILE
# does not set it.
yaml_file_value() {
  awk -v parent="$2" -v key="$3" '
    /^[^[:space:]#][^:]*:/ {
      current = $0; sub(/:.*/, "", current)
      if (parent == "" && current == key) { value = $0; sub(/^[^:]*:[[:space:]]*/, "", value); found = 1 }
      next
    }
    parent != "" && current == parent && $0 ~ ("^[[:space:]]+" key ":") {
      value = $0; sub(/^[[:space:]]+[^:]*:[[:space:]]*/, "", value); found = 1
    }
    END {
      if (!found) exit 1
      sub(/[[:space:]]+#.*$/, "", value)
      if (value ~ /^".*"$/ || value ~ /^\047.*\047$/) value = substr(value, 2, length(value) - 2)
      print value
    }' "$1" 2>/dev/null
}

# yaml_value_moved KEY: voice.KEY as the recorder reads it from its config files: the local settings
# file before the release config, and in each file voice.KEY, else concierge.KEY, its name before the
# Concierge's URLs moved to voice, which the recorder reads as voice.KEY (config.moveSettings). It
# fails when neither file sets either.
yaml_value_moved() {
  local file
  for file in "$local_config_file" "$config_file"; do
    [[ -f $file ]] || continue
    if yaml_file_value "$file" voice "$1" || yaml_file_value "$file" concierge "$1"; then
      return 0
    fi
  done
  return 1
}

# setting ENV_KEY PARENT KEY: a setting as the recorder resolves it (config.applyEnvOverrides): its
# environment's (env_value), else the local settings file's, else the release config's, with the
# voice's Dispatch and Envoy URLs read under their old names too (yaml_value_moved). An empty value in
# the environment is no setting; the recorder trims the voice's Dispatch and Envoy URLs before that
# test, and the microphone after it, and takes any other value as it is.
setting() {
  local value
  if value=$(env_value "$1" 2>/dev/null) && [[ -n $value ]]; then
    case $1 in
      GHOST_WISPR_VOICE_DISPATCH_URL | GHOST_WISPR_VOICE_ENVOY_URL)
        value=$(trimmed "$value")
        [[ -z $value ]] || {
          printf '%s\n' "$value"
          return 0
        }
        ;;
      GHOST_WISPR_MIC_DEVICE)
        trimmed "$value"
        return 0
        ;;
      *)
        printf '%s\n' "$value"
        return 0
        ;;
    esac
  fi
  case $2.$3 in
    voice.dispatch_url | voice.envoy_url) yaml_value_moved "$3" ;;
    *) yaml_value "$2" "$3" ;;
  esac
}

# go_space: the characters Go's unicode.IsSpace takes, which strings.TrimSpace removes from a
# setting's ends, as the bytes that encode them: \t \n \v \f \r and space, U+0085, U+00A0, U+1680,
# U+2000 to U+200A, U+2028, U+2029, U+202F, U+205F and U+3000.
readonly go_space=(' ' $'\t' $'\n' $'\v' $'\f' $'\r' $'\xc2\x85' $'\xc2\xa0' $'\xe1\x9a\x80'
  $'\xe2\x80\x80' $'\xe2\x80\x81' $'\xe2\x80\x82' $'\xe2\x80\x83' $'\xe2\x80\x84' $'\xe2\x80\x85'
  $'\xe2\x80\x86' $'\xe2\x80\x87' $'\xe2\x80\x88' $'\xe2\x80\x89' $'\xe2\x80\x8a' $'\xe2\x80\xa8'
  $'\xe2\x80\xa9' $'\xe2\x80\xaf' $'\xe2\x81\x9f' $'\xe3\x80\x80')

# trimmed VALUE: VALUE without the white space at its ends, as Go's strings.TrimSpace leaves it,
# whatever the driver's locale: each go_space character, compared byte by byte (the C locale).
trimmed() {
  local LC_ALL=C value=$1 space again=true
  while [[ $again == true ]]; do
    again=false
    for space in "${go_space[@]}"; do
      if [[ $value == "$space"* ]]; then
        value=${value#"$space"}
        again=true
      fi
      if [[ $value == *"$space" ]]; then
        value=${value%"$space"}
        again=true
      fi
    done
  done
  printf '%s\n' "$value"
}

# unit_binary and unit_process: with --unit, the binary the unit runs and its main process, whose
# environment unit_command gives that binary (attach_binary).
unit_binary=
unit_process=
# One command as `systemctl show --property=ExecStart --value` prints it (systemd 255):
# { path=PATH ; argv[]=ARGV ; ignore_errors=no ; start_time=[...] ; stop_time=[...] ; pid=PID ; ... }
readonly exec_start_re='^\{ path=([^ ;]+) ; .* pid=([0-9]+) ; [^{]*\}$'

# attach_binary: with --unit, before any change, read the binary the unit runs: the path of its one
# ExecStart command, as systemd shows it with the pid it runs as, which must be the unit's main
# process, whose environment unit_command gives it. UNKNOWN when it cannot be read, so the driver
# never runs the release's binary in the build's place.
attach_binary() {
  local exec_start shown main_pid path pid
  main_pid=$(service show --property=MainPID --value 2>/dev/null)
  if ! { whole_number "$main_pid" && ((main_pid > 0)); }; then
    unknown "$unit has no main process (MainPID ${main_pid:-unread}), so the binary it runs cannot be read; the driver changed nothing"
  fi
  exec_start=$(service show --property=ExecStart --value 2>/dev/null)
  # Its commands on one line, for the message: systemd shows each on a line of its own.
  shown=${exec_start//$'\n'/ }
  [[ $exec_start =~ $exec_start_re && $exec_start != *'path='*'path='* ]] \
    || unknown "cannot read the binary $unit runs: its ExecStart is not one command with its path and pid (${shown:-nothing}); the driver changed nothing"
  path=${BASH_REMATCH[1]} pid=${BASH_REMATCH[2]}
  [[ $pid == "$main_pid" ]] \
    || unknown "$unit's ExecStart runs as process $pid, not its main process $main_pid; the driver changed nothing"
  [[ -x $path ]] || unknown "cannot run $path, the binary $unit runs; the driver changed nothing"
  unit_binary=$path
  unit_process=$main_pid
}

# attached_unit_unchanged: with --unit, after a wait (the /ws subscription) and right before the
# first change, require the unit still active with the main process whose binary and environment
# attach_binary read. A unit that restarted runs another process; one that ended, whose branch-run.sh
# cleanup starts the release again at the same address, would have the driver change the release.
# UNKNOWN when either happened. Without --unit, nothing to check.
attached_unit_unchanged() {
  local state pid
  [[ $attached == true ]] || return 0
  state=$(service is-active 2>/dev/null)
  pid=$(service show --property=MainPID --value 2>/dev/null)
  [[ $state == active && $pid == "$unit_process" ]] \
    || unknown "$unit restarted or ended while the driver waited (process $unit_process, now ${pid:-none}, ${state:-unread}): the binary and environment the driver read are another process's; the driver changed nothing. Run the step again"
}

# unit_was_replaced PREFIX: with --unit, at the exit, whether the unit restarted or ended during the
# run (attached_unit_unchanged's test). If it did, what answers on the API is another process, the
# release that branch-run.sh's cleanup starts at the same address or the build restarted, whose
# capture is not the run's to put back: it prints FAIL, PREFIX first, and returns 0 after one change
# at most. The run's resume is saved (cmd/ghost-wispr/pause_state.go), so a new process starts
# capturing from it: if it captures, it is paused, a change that opens no microphone; it is never
# resumed or closed, and none of its sessions is deleted. It returns 1, with nothing changed, when the
# unit is the one the run found, and without --unit.
# shellcheck disable=SC2329 # The EXIT trap calls it, through restore_attached.
unit_was_replaced() {
  local state pid status_json
  [[ $attached == true ]] || return 1
  state=$(service is-active 2>/dev/null)
  pid=$(service show --property=MainPID --value 2>/dev/null)
  [[ $state == active && $pid == "$unit_process" ]] && return 1
  printf 'FAIL: %s %s restarted or ended during the run (process %s, now %s, %s): what answers on %s is another process, whose capture the driver does not put back\n' \
    "$1" "$unit" "$unit_process" "${pid:-none}" "${state:-unread}" "$api"
  if status_json=$(api_status 2>/dev/null) && jq -e '.paused == false' >/dev/null <<<"$status_json"; then
    if api_post /api/pause >/dev/null; then
      note 'what answers now was capturing, as the saved resume of the run makes a new process start: the driver paused it (POST /api/pause), which opens no microphone'
    else
      printf 'FAIL: %s POST /api/pause to what answers now failed, and it may be capturing the room\n' "$1"
    fi
  fi
  return 0
}

# select_config: the config the unit loads (config.PathFromEnvironment): GHOST_WISPR_CONFIG in its
# environment (env_value: the .env's, or with --unit its main process's), else ghost-wispr.yaml, a
# relative path in deploy_dir, where both units run (files/ghost-wispr.service and branch-run.sh set
# WorkingDirectory=/opt/ghost-wispr); and the local settings file beside it
# (config.LocalSettingsPath). setting reads these.
select_config() {
  local path
  path=$(env_value GHOST_WISPR_CONFIG 2>/dev/null) || path=
  [[ -n $path ]] || path=ghost-wispr.yaml
  [[ $path == /* ]] || path=$deploy_dir/$path
  config_file=$path
  if [[ $path == *.yaml ]]; then
    local_config_file=${path%.yaml}.local.yaml
  else
    local_config_file=$path.local
  fi
}

# unit_command ARGS...: run the unit's binary as the unit runs it, in its directory, with its
# environment, never on a command line. For ghost-wispr.service, the release's binary with the .env's
# variables, exported in a subshell. With --unit, the binary the unit runs (attach_binary) with the
# environment of its main process (/proc/PID/environ) alone, every key as the unit holds it, through
# exec_py, so that no value passes through the driver's shell: what states runs itself (light-state)
# is the build's own, and a variable the driver holds and the unit does not, such as a token, never
# reaches it.
unit_command() {
  if [[ $attached == true ]]; then
    python3 -c "$exec_py" "$unit_process" "$deploy_dir" "$unit_binary" "$@"
    return
  fi
  (
    cd -- "$deploy_dir" || exit 1
    while IFS= read -r line || [[ -n $line ]]; do
      [[ $line =~ ^[[:space:]]*(export[[:space:]]+)?([A-Za-z_][A-Za-z0-9_]*)=(.*)$ ]] || continue
      name=${BASH_REMATCH[2]}
      value=${BASH_REMATCH[3]}
      if [[ $value =~ ^\"(.*)\"$ || $value =~ ^\'(.*)\'$ ]]; then
        value=${BASH_REMATCH[1]}
      fi
      export "$name=$value"
    done <"$env_file"
    exec "$binary" "$@"
  )
}

# subcommand_missing RC ERRORS: the binary answered as a build without the subcommand does: the
# light command's usage, exit 2 (cmd/ghost-wispr/hardware.go, runLightCommand).
subcommand_missing() {
  [[ $1 == 2 ]] && grep -Fq 'usage: ghost-wispr <light-off|light-state>' "$2"
}

# http_get URL [TOKEN]: GET URL, with TOKEN as a bearer token kept off the command line. It sets
# http_code (000 when nothing answered) and leaves the body in $http_body.
http_get() {
  local url=$1 token=${2:-}
  http_body="$work_dir/http.body"
  : >"$http_body"
  if [[ -n $token ]]; then
    http_code=$(curl --silent --max-time 10 --output "$http_body" --write-out '%{http_code}' \
      --config <(printf 'header = "Authorization: Bearer %s"\n' "$token") "$url" 2>/dev/null)
  else
    http_code=$(curl --silent --max-time 10 --output "$http_body" --write-out '%{http_code}' "$url" 2>/dev/null)
  fi
  [[ $http_code =~ ^[0-9]{3}$ ]] || http_code=000
}

# http_says: what the answer says: 000 as no connection, else the code and the body's error.
http_says() {
  if [[ $http_code == 000 ]]; then
    printf '000, no connection'
  else
    printf '%s %s' "$http_code" "$(jq -r '.error // .message // empty' "$http_body" 2>/dev/null | head -c 200)"
  fi
}

# ws_event TYPE N: the Nth /ws message of TYPE so far in this unit run, or nothing. The capture
# holds the messages' payloads one after another, as curl prints them; jq stops at a message still
# arriving.
ws_event() {
  jq -c -n --arg type "$1" --argjson n "$2" \
    '[limit($n; inputs | select(type == "object" and .type == $type))] | select(length == $n) | last' \
    "$ws_capture" 2>/dev/null
}

# ws_count TYPE: how many /ws messages of TYPE came so far in this unit run.
ws_count() {
  jq -n --arg type "$1" '[inputs | select(type == "object" and .type == $type)] | length' "$ws_capture" 2>/dev/null || printf 0
}

# wait_for_event TYPE N DEADLINE_MS: wait until the Nth /ws message of TYPE has come; set event_json
# to it. Run it in the driver's own shell (wait_for_status says why).
event_json=
wait_for_event() {
  while :; do
    event_json=$(ws_event "$1" "$2")
    [[ -n $event_json ]] && return 0
    (($(now_ms) < $3)) || return 1
    sleep 0.1
  done
}

# ws_ended: why no event can come any more, if the subscription has ended.
ws_ended() {
  kill -0 "$ws_pid" 2>/dev/null || printf ' (the /ws subscription ended: %s)' "$(tr '\n' ' ' <"$ws_err")"
}

# deepgram_connected: the last status /ws gave for Deepgram is connected.
deepgram_connected() {
  jq -e -n '[inputs | select(type == "object" and .type == "component_status" and .component == "deepgram")] | last | .status == "connected"' \
    "$ws_capture" >/dev/null 2>&1
}

# time_ms RFC3339: the time (UTC, as Go writes it) in Unix milliseconds, on the wall clock: only for
# a time the service gives on the wall clock alone, compared with another of its wall times.
time_ms() {
  jq -r -n --arg t "$1" '$t
    | capture("^(?<s>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(\\.(?<f>[0-9]+))?Z$")
    | ((.s + "Z") | fromdateiso8601) * 1000 + (((.f // "") + "000")[0:3] | tonumber)' 2>/dev/null
}

# mono_ms JSON: the at_mono_ns of a voice event, a timing line or a test agent's step, on now_ms's
# clock (CLOCK_MONOTONIC), in milliseconds; nothing when it has none.
mono_ms() {
  jq -r '(.at_mono_ns | numbers) / 1000000 | floor' <<<"$1" 2>/dev/null
}

# check_voice_event NAME EVENT [SESSION]: a voice event carries session_id, its time and nothing
# else of its own, never words; given SESSION, its session_id is that one. It sets event_at to the
# event's time on now_ms's clock, at_mono_ns, and fails the run when a check fails, so it runs in the
# main shell, not in $(...).
event_at=
check_voice_event() {
  local name=$1 event=$2 want=${3:-} extra got
  extra=$(jq -r '(keys - ["session_id", "timestamp", "at_mono_ns", "type", "version"]) | join(", ")' <<<"$event") \
    || unknown "$name: cannot read the event: $event"
  [[ -z $extra ]] || fail "$name: carries a field other than type, version, timestamp, at_mono_ns and session_id: $extra"
  jq -e 'has("session_id") and (.session_id | type == "string")' >/dev/null <<<"$event" || fail "$name: has no session_id: $event"
  got=$(jq -r '.session_id' <<<"$event")
  if [[ -n $want && $got != "$want" ]]; then
    fail "$name: session_id \"$got\", want \"$want\" from voice_exchange_started"
  fi
  event_at=$(mono_ms "$event")
  whole_number "$event_at" || unknown "$name: no at_mono_ns, its time on the monotonic clock, so it cannot be compared with the driver's: this build does not give it: $event"
}

# journal_lines: what the service's running process wrote to the journal. The Pi keeps no user
# journal, so this reads the system journal as root, the user unit's lines from its main process,
# in this boot and since this unit run's restart: a process ID recurs, within a boot and across
# boots of a persistent journal. --since takes a wall time (restart_wall_s, from wall_s), the one use
# of the wall clock here.
journal_lines() {
  sudo -n journalctl _SYSTEMD_USER_UNIT="$unit" _PID="$unit_pid" -o cat --boot=0 --since "@$((restart_wall_s - 1))" 2>"$work_dir/journal.err"
}

# journal_error: what the last journal read printed on stderr, to say why a read failed.
journal_error() {
  [[ -s $work_dir/journal.err ]] && printf ': %s' "$(head -c 300 "$work_dir/journal.err" | paste -sd ' ' -)"
}

# journal_records MESSAGE: the service's JSON log records with that message, compact, one a line.
# The service's logger (internal/logging, New) writes the message under the key "message".
journal_records() {
  journal_lines | jq -R -c --arg message "$1" 'fromjson? | select(type == "object" and .message == $message)' 2>/dev/null
}

# timing_lines: journal_lines for a check that reads the voice's timing lines ("voice timing"):
# every such check reads through it. The voice's journal (internal/voice, journal.go) drops a line
# when it holds 1,024 unwritten, and its worker then logs "voice: journal dropped N lines" before
# its next write. A check on the lines that remain can pass on a partial set (Sol's rebase check of
# #274): with a line dropped, the first line of its kind after a time is a later one, and a line
# a check needs absent is absent. So with a drop notice in the run's window the read fails, and
# journal_error names the count: each caller reports UNKNOWN. With no notice no line was dropped.
timing_lines() {
  local lines dropped
  lines=$(journal_lines) || return 1
  dropped=$(grep -oE 'voice: journal dropped [0-9]+ lines' <<<"$lines" | awk '{ n += $4 } END { print n + 0 }')
  if ((dropped > 0)); then
    printf "the service's voice journal dropped %d lines since the restart (\"voice: journal dropped\"), so its timing lines are incomplete\n" \
      "$dropped" >"$work_dir/journal.err"
    return 3
  fi
  printf '%s\n' "$lines"
}

# timing_records MESSAGE: journal_records of the voice's timing lines, read through timing_lines.
timing_records() {
  timing_lines | jq -R -c --arg message "$1" 'fromjson? | select(type == "object" and .message == $message)' 2>/dev/null
}

# timing_events: the voice timing log since the restart: {event, session_id, reason, input, speech,
# at, at_us, audible_us, lead_us, err_us, disruptions, exchanges, complete}: at on now_ms's clock
# (at_mono_ns), -1 for a line without one, and at_us the same in microseconds. speech is the number
# the speaker gives each speech (internal/audio, SpeechEvent.Speech), on its first_audio, speech_end
# and audible lines, or -1. An "audible" line also gives, in microseconds on now_ms's clock, when its
# sound's first sample left the speaker's buffer (audible_mono_ns, -1 without), how much earlier the
# sound can be (audible_lead_ns) and how far off the time can be (audible_err_ns), each rounded
# outwards, and the disruptions the speaker had had by then. A delivery_settled line gives the
# exchanges whose delivery rows it covers, comma-separated, and whether every delivery write was
# stored (complete, null without). A mid_answer_gap line (GPT-Live's audio resumed after 2 s or more
# in the middle of an answer whose text had all come) gives the quiet in milliseconds (gap_ms, -1
# without).
timing_events() {
  timing_records 'voice timing' | jq -c '{event: (.event // ""), session_id: (.session_id // ""),
    reason: (.reason // ""), input: (.input // ""),
    speech: ((.speech | tonumber?) // -1),
    at: ((((.at_mono_ns | tonumber?) // -1000000) / 1000000) | floor),
    at_us: ((((.at_mono_ns | tonumber?) // -1000) / 1000) | floor),
    audible_us: ((((.audible_mono_ns | tonumber?) // -1000) / 1000) | floor),
    lead_us: ((((.audible_lead_ns | tonumber?) // 0) / 1000) | ceil),
    err_us: ((((.audible_err_ns | tonumber?) // 0) / 1000) | ceil),
    disruptions: ((.disruptions | tonumber?) // -1),
    exchanges: ((.exchanges // "") | tostring),
    complete: (if (.complete | type) == "boolean" then .complete else null end),
    gap_ms: ((.gap_ms | tonumber?) // -1)}' 2>/dev/null
}

# delivery_settled_of SESSION EXCHANGE FROM_MS: "complete", "incomplete" or nothing: the first
# delivery_settled line at or after FROM whose recording session is SESSION and whose exchanges hold
# EXCHANGE, and whether every delivery write of that conversation was stored. The line covers the
# conversation's said and heard rows and their delivery decisions, not its tool rows, call statuses
# or agent replies. Another conversation's line, of an earlier exchange whose reader ended late,
# covers none of this exchange's rows (Sol's sixth review of #274).
delivery_settled_of() {
  timing_events | jq -r -n --arg s "$1" --arg n "$2" --argjson from "$3" \
    '[inputs | select(.event == "delivery_settled" and .session_id == $s and .at >= $from
       and (.exchanges | split(",") | index($n)) != null)] | min_by(.at) // empty
     | if .complete == true then "complete" else "incomplete" end'
}

# audible_of INPUT FROM_MS TO_MS: "AUDIBLE_US LEAD_US ERR_US DISRUPTIONS" of the first "audible"
# line for the speaker's INPUT (chime or voice) in audible_lines whose sound left the speaker's
# buffer from FROM to TO, or nothing. The service logs one as each speech on an input starts, timed
# by the stream's own account of its playback (internal/audio, AudibleEvent): the device plays the
# sample a latency later, the same for every input. audible_lines is the timing log's audible and
# first_audio lines (timing_events), read once, before the step stops its recording and reads the
# rest of the journal.
audible_lines=
audible_of() {
  jq -r -n --arg input "$1" --argjson from "$(($2 * 1000))" --argjson to "$(($3 * 1000))" \
    '[inputs | select(.event == "audible" and .input == $input and .audible_us >= $from and .audible_us <= $to)]
     | min_by(.audible_us) // empty | "\(.audible_us) \(.lead_us) \(.err_us) \(.disruptions)"' <<<"$audible_lines"
}

# audible_of_speech FIRST_MS: the voice's "audible" measurement for the speech whose first_audio is
# FIRST_MS. Repeated identical measurements count once; different times, leads, errors or disruption
# counts for one speech are ambiguous. "none" means no speech or matching audible line. A different
# speech's line, such as a cancelled word's, never times the answer.
audible_of_speech() {
  jq -r -n --argjson first "$1" \
    '[inputs] as $all
     | [$all[] | select(.event == "first_audio" and .at == $first) | .speech] | unique as $speeches
     | if ($speeches | length) > 1 then "ambiguous"
       elif ($speeches | length) == 0 or $speeches[0] < 0 then "none"
       else [$all[] | select(.event == "audible" and .input == "voice" and .speech == $speeches[0])]
         | unique_by(.audible_us, .lead_us, .err_us, .disruptions) as $lines
         | if ($lines | length) == 0 then "none" elif ($lines | length) > 1 then "ambiguous"
           else $lines[0] | "\(.audible_us) \(.lead_us) \(.err_us) \(.disruptions)" end
       end' <<<"$audible_lines"
}

# timing_first EVENT FROM_MS TO_MS: the time of the first EVENT in the timing log in [FROM, TO], on
# now_ms's clock, or nothing.
timing_first() {
  timing_events | jq -r -n --arg e "$1" --argjson from "$2" --argjson to "$3" \
    '[inputs | select(.event == $e and .at >= $from and .at <= $to) | .at] | min // empty'
}

# wait_for_timing EVENT AFTER_MS DEADLINE_MS: wait until the timing log holds EVENT at or after
# AFTER_MS; set timing_at to the first one's time.
timing_at=
wait_for_timing() {
  local found
  while :; do
    found=$(timing_first "$1" "$2" 9999999999999) \
      || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    if [[ -n $found ]]; then
      timing_at=$found
      return 0
    fi
    (($(now_ms) < $3)) || return 1
    sleep 0.2
  done
}

# timing_fail REASON: a timing line did not come. With no "voice timing" line at all since the
# restart, the build does not write the log, and the step read nothing: UNKNOWN. With lines that
# have no at_mono_ns, the build gives no time the driver can compare with its own: UNKNOWN.
# Otherwise FAIL.
timing_fail() {
  local events
  events=$(timing_events) || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
  [[ -n $events ]] \
    || unknown "voice timing log: the journal of $unit holds no \"voice timing\" line since its restart; this build does not write the timing log"
  jq -e -s 'all(.at >= 0)' >/dev/null <<<"$events" \
    || unknown "voice timing log: a \"voice timing\" line has no at_mono_ns, its time on the monotonic clock; this build does not give it, so its times cannot be compared with the driver's"
  fail "$1"
}

# check_timing_log: the driver can read ghost-wispr.service's journal since its restart; the
# service writes "ghost-wispr: starting" there at each start. A blind read would make every missing
# timing line look like a voice that did nothing.
check_timing_log() {
  local deadline=$(($(now_ms) + 10000)) lines
  while :; do
    lines=$(journal_lines) || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    # Read journalctl to completion before looking for the marker. With pipefail, grep -q
    # closing a full pipe early would turn a readable journal into a failed read (SIGPIPE).
    grep -Fq 'ghost-wispr: starting' <<<"$lines" && break
    (($(now_ms) < deadline)) \
      || unknown "voice timing log: sudo journalctl _SYSTEMD_USER_UNIT=$unit _PID=$unit_pid shows nothing from the service since its restart, so its timing lines cannot be read"
    sleep 0.5
  done
  pass "voice timing log: the journal of $unit reads from its restart"
}

# database_of PID: the SQLite database the process holds open, as accept-slice3.sh's db_scan finds
# it: the one *.db among its open files.
database_of() {
  local fd target db=
  for fd in /proc/"$1"/fd/*; do
    target=$(readlink -- "$fd" 2>/dev/null) || continue
    case $target in
      *.db)
        [[ -z $db || $db == "$target" ]] || return 1
        db=$target
        ;;
    esac
  done
  [[ -n $db ]] && printf '%s\n' "$db"
}

# app_state DB KEY: the value the unit keeps under KEY in app_state, or "missing". The Pi has no
# sqlite3 command, so Python's sqlite3 module reads it, read-only; a read beside the running
# service is safe. capture_paused is the saved pause switch (storage.AppStateCapturePaused), which
# restorePause reads at start; voice_envoy_session_id is the unit's Envoy session
# (envoy.LoadEnvoyState).
app_state() {
  python3 - "$1" "$2" <<'EOF'
import pathlib
import sqlite3
import sys

connection = sqlite3.connect(pathlib.Path(sys.argv[1]).as_uri() + "?mode=ro", uri=True, timeout=10)
row = connection.execute("SELECT value FROM app_state WHERE key = ?", (sys.argv[2],)).fetchone()
print("missing" if row is None else row[0])
EOF
}

# write_capture_state DB VALUE: write the saved pause switch back, as SetAppState writes it, and
# print what the database then holds. Only while the service is stopped.
# shellcheck disable=SC2329 # The EXIT trap calls it, through restore.
write_capture_state() {
  python3 - "$1" "$2" <<'EOF'
import sqlite3
import sys

connection = sqlite3.connect(sys.argv[1], timeout=10)
with connection:
    connection.execute(
        "INSERT INTO app_state(key, value) VALUES('capture_paused', ?) "
        "ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        (sys.argv[2],),
    )
row = connection.execute("SELECT value FROM app_state WHERE key = 'capture_paused'").fetchone()
connection.close()
print("missing" if row is None else row[0])
EOF
}

# service_database: the database the running service holds open.
service_database() {
  local pid
  pid=$(service show --property=MainPID --value 2>/dev/null)
  whole_number "$pid" && ((pid > 0)) || return 1
  database_of "$pid"
}

# replace_env: put standard input in place as the unit's .env, in the mode the .env has, through a
# temporary file beside it that pi-lib.sh's durable_rename syncs and renames over it: after a power
# cut, .env is the old one or the whole new one, never empty.
replace_env() {
  local tmp
  tmp=$(mktemp -p "$deploy_dir" .env.accept-voice.XXXXXX) || return 1
  if ! { cat >"$tmp" && chmod --reference="$env_file" -- "$tmp" && durable_rename "$tmp" "$env_file"; }; then
    rm -f -- "$tmp"
    return 1
  fi
}

# restore: put the unit back as the run found it: pause capture, stop the service, write back the
# .env byte for byte and the saved capture state, start the service, and read it paused. Each
# step prints its line and the next step runs whatever happened; it returns 1 if any step failed.
# With --unit it restarts nothing: restore_attached puts capture back through the API.
# shellcheck disable=SC2329 # The EXIT trap calls it.
restore() {
  local result=0 stopped=false value status_json
  if [[ $attached == true ]]; then
    restore_attached
    return
  fi
  if api_status >/dev/null 2>&1; then
    if api_post /api/pause >/dev/null; then
      pass 'restore: capture paused (POST /api/pause)'
    else
      printf 'FAIL: restore: POST /api/pause failed; the saved capture state written back below still makes the next start paused\n'
      result=1
    fi
  else
    note "restore: $unit did not answer, so there was nothing to pause"
  fi
  if service stop; then
    stopped=true
    pass "restore: $unit stopped"
  else
    printf 'FAIL: restore: could not stop %s\n' "$unit"
    result=1
  fi
  if replace_env <"$saved_env" && cmp -s -- "$saved_env" "$env_file"; then
    env_restored=true
    pass "restore: .env is byte for byte as before (cmp): $env_file"
  else
    printf 'FAIL: restore: could not put the saved copy back as %s and sync it; put back %s by hand\n' "$env_file" "$saved_env"
    result=1
  fi
  if [[ $stopped != true ]]; then
    printf 'FAIL: restore: the saved capture state was not written back, because %s did not stop\n' "$unit"
    result=1
  elif value=$(write_capture_state "$database" "$saved_state") && [[ $value == "$saved_state" ]]; then
    pass "restore: the saved capture state is $saved_state again (capture_paused in $database)"
  else
    printf 'FAIL: restore: the saved capture state in %s is %s, want %s\n' "$database" "${value:-unreadable}" "$saved_state"
    result=1
  fi
  service start || {
    printf 'FAIL: restore: could not start %s\n' "$unit"
    result=1
  }
  if wait_for_status "$restart_seconds" && jq -e '.paused == true' >/dev/null <<<"$status_json"; then
    pass 'restore: /api/status reads paused'
  else
    printf 'FAIL: restore: /api/status does not read paused after the restart: %s\n' "${status_json:-no answer}"
    result=1
  fi
  return "$result"
}

# capture_back PREFIX CURRENT: put capture, CURRENT (/api/status capture_state) after a pause, back
# to the state the run found (found_capture) through the API: close it (POST /api/close) when the
# run found it closed (paused) and it is not, as a pause leaves a unit whose paused listener is on
# listening; resume and pause it again when the run found it listening and it is not, as the Jabra's
# button leaves it closed. Each change prints its line, PREFIX first. It returns 1 if a change
# failed, and 2 with nothing changed when the unit was replaced (unit_was_replaced).
# shellcheck disable=SC2329 # The EXIT trap calls it, through restore_attached and join_cleanup.
capture_back() {
  if [[ $found_capture == paused && $2 != paused ]]; then
    # The unit is read again right before each change: a request above may have outlived it.
    unit_was_replaced "$1" && return 2
    if api_post /api/close >/dev/null; then
      pass "$1 capture closed (POST /api/close), as the step found it"
    else
      printf 'FAIL: %s POST /api/close failed\n' "$1"
      return 1
    fi
  elif [[ $found_capture == listening && $2 != listening ]]; then
    # Closed, as by the Jabra's button: a resume and a pause bring it back to listening.
    unit_was_replaced "$1" && return 2
    if api_post /api/resume >/dev/null && api_post /api/pause >/dev/null; then
      pass "$1 capture resumed and paused again (POST /api/resume, POST /api/pause), to listening as the step found it"
    else
      printf 'FAIL: %s POST /api/resume then POST /api/pause failed\n' "$1"
      return 1
    fi
  fi
  return 0
}

# restore_attached: with --unit, put capture back as the run found it through the API alone, never
# with a start, stop or restart of the unit or a write of its .env: pause capture, then close it, or
# resume and pause it again, to the state the run found (closed or listening); then read that
# capture, the saved capture state, the .env and the unit's process are as the run found them
# (unit_as_found). Each prints its line and the next runs whatever happened; it returns 1 if any
# failed.
# shellcheck disable=SC2329 # The EXIT trap calls it, through restore.
restore_attached() {
  local result=0 status_json current
  if unit_was_replaced 'restore:'; then
    return 1
  fi
  if ! status_json=$(api_status 2>/dev/null); then
    printf 'FAIL: restore: %s does not answer on %s/api/status, so capture was not put back\n' "$unit" "$api"
    result=1
  else
    if jq -e '.paused == false' >/dev/null <<<"$status_json"; then
      if api_post /api/pause >/dev/null; then
        pass 'restore: capture paused (POST /api/pause)'
      else
        printf 'FAIL: restore: POST /api/pause failed\n'
        result=1
      fi
      status_json=$(api_status 2>/dev/null)
    fi
    current=$(jq -r '.capture_state // empty' <<<"$status_json" 2>/dev/null)
    capture_back 'restore:' "$current"
    case $? in
      1) result=1 ;;
      2) return 1 ;;
    esac
  fi
  unit_as_found 'restore:' || result=1
  return "$result"
}

# unit_as_found PREFIX: wait, for at most the event timeout, until capture is in the state the run
# found it in (found_capture), then read that the saved capture state, the .env (env_sum) and the
# unit's process (found_pid) are as the run found them. Each check prints its line, PREFIX first,
# and it returns 1 if any failed. It uses no fail or unknown, which would end the exit.
# shellcheck disable=SC2329 # The EXIT trap calls it, through restore and echo_cleanup.
unit_as_found() {
  local result=0 current deadline value pid
  deadline=$(($(now_ms) + event_timeout * 1000))
  until current=$(api_status 2>/dev/null | jq -r '.capture_state // empty' 2>/dev/null) && [[ $current == "$found_capture" ]]; do
    (($(now_ms) < deadline)) || break
    sleep 0.2
  done
  value=$(app_state "$database" capture_paused 2>/dev/null) || value=
  if [[ $current == "$found_capture" && $value == "$saved_state" ]]; then
    pass "$1 capture is $found_capture again, as the step found it (/api/status capture_state), with the saved state $saved_state (capture_paused in $database)"
  else
    printf 'FAIL: %s capture is %s with the saved state %s; the step found it %s with %s\n' \
      "$1" "${current:-unreadable}" "${value:-unreadable}" "$found_capture" "$saved_state"
    result=1
  fi
  if [[ $(sha256sum <"$env_file" 2>/dev/null) == "$env_sum" ]]; then
    pass "$1 .env is byte for byte as the step found it (sha256sum): $env_file"
  else
    printf 'FAIL: %s %s is not as the step found it\n' "$1" "$env_file"
    result=1
  fi
  pid=$(service show --property=MainPID --value 2>/dev/null)
  if [[ -n $found_pid && $pid == "$found_pid" ]]; then
    pass "$1 $unit ran as process $pid throughout: the step did not restart it, so it records from the microphone it started with"
  else
    printf 'FAIL: %s %s runs as process %s, not %s, the process the step found\n' "$1" "$unit" "${pid:-none}" "${found_pid:-unread}"
    result=1
  fi
  return "$result"
}

changed=false
env_restored=false
secret_dir=
work_dir=
ws_pid=
arecord_pid=
anchor_pid=
poller_pid=
speak_pid=
watcher_pid=
probe_pid=
step_unknown=false
step_failed=false
# measure-echo has begun to change the unit: its exits clean up (echo_cleanup), never restore.
echo_started=false
# agent-join has begun to record a meeting: its exits delete what it recorded (join_cleanup), and
# then restore the .env and the unit.
join_started=false
# seal-retry: whether its hold may be in the unit's database; its exits drop it (seal_cleanup)
# before restore puts the unit back.
seal_hold_placed=false
# seal-retry: whether the step's own stop left the unit stopped; its exits start it again
# (seal_cleanup) before they delete its meetings.
seal_unit_stopped=false
write_dispatch_url=
write_token=
write_actor=
write_probe=
write_issue=
write_ask=
write_session=
write_tracking=false
write_event_scope=false

# on_exit: every exit after the first change restores the unit, and a restore that fails makes
# the run fail; for measure-echo, which changes neither .env nor the service, the exit deletes its
# test sessions and puts capture back instead (echo_cleanup). A second Ctrl-C must not cut the
# restore short, so it ignores INT, TERM and HUP, and so does each command it runs. The saved .env
# is removed once it is back in place, and kept, with its path printed, when it is not.
# shellcheck disable=SC2329 # The EXIT trap.
on_exit() {
  local status=$?
  trap - EXIT
  # The cleanup runs to its end: a signal, or a write to an output whose reader has gone, does not
  # stop it (a write there fails, and the cleanup goes on).
  trap '' INT TERM HUP PIPE
  if [[ $step == write-acts && $write_tracking == true ]]; then
    stop_recording
    stop_poller
    stop_speaking
  else
    stop_background
  fi
  if [[ $step == write-acts ]] && ! write_cleanup; then
    [[ $status == 2 ]] || status=1
  fi
  if [[ $step == wake-text ]] && ! wake_text_cleanup; then
    status=1
  fi
  stop_ws
  # seal-retry drops its hold first, and starts the unit again when the step's own stop left it
  # stopped, so that the cleanup below reads and deletes through a unit that runs.
  if [[ $step == seal-retry ]] && ! seal_cleanup; then
    status=1
  fi
  # agent-join and seal-retry delete the meetings they recorded while the unit that recorded them
  # still runs, so that a restart cuts short no sync the cleanup waits on for a Drive folder;
  # restore then puts the .env back and leaves the unit paused.
  if [[ $join_started == true ]]; then
    if ! join_cleanup; then
      status=1
      [[ $step != seal-retry || ! -e $seal_marker ]] \
        || note "$step: cleanup: $seal_marker still names the test agents whose meetings are not all deleted; the next run of this step deletes them"
    elif [[ $step == seal-retry ]] && ! seal_unmark; then
      status=1
    fi
  fi
  if [[ $changed == true ]] && ! restore; then
    status=1
  fi
  if [[ $echo_started == true ]] && ! echo_cleanup; then
    status=1
  fi
  if [[ $attached == true || $changed != true || $env_restored == true ]]; then
    rm -rf -- "$secret_dir"
  else
    note "the saved copy of $env_file is kept at $secret_dir/env"
  fi
  if [[ $keep == true && -n $work_dir ]]; then
    note "kept the recordings and captures in $work_dir"
  else
    rm -rf -- "$work_dir"
  fi
  if [[ $changed == true ]]; then
    note 'the ALSA loopback stays loaded; unload it with sudo modprobe -r snd-aloop when no run needs it'
  fi
  exit "$status"
}

# stop_background: end the speaker recording, the playback poller, the /ws subscription, the test
# agent, and measure-echo's speech while the readers read.
# shellcheck disable=SC2329 # The EXIT trap calls it.
stop_background() {
  if [[ -n $watcher_pid ]]; then
    kill "$watcher_pid" 2>/dev/null
    wait "$watcher_pid" 2>/dev/null
    watcher_pid=
  fi
  stop_recording
  stop_poller
  stop_ws
  stop_speaking
  stop_probe
}

# stop_probe: end the test agent of a step that left one running (agent-send-state's, which waits
# for the voice's notice). The step backgrounds unit_command, a function, so probe_pid is the shell
# that runs it and the agent is that shell's child: a kill of the shell alone leaves the test Envoy
# session registered until its own --wait ends, and it can still answer the voice after the step
# printed its verdict.
# shellcheck disable=SC2329 # stop_background calls it, from the EXIT trap.
stop_probe() {
  if [[ -n $probe_pid ]]; then
    pkill -P "$probe_pid" 2>/dev/null
    kill "$probe_pid" 2>/dev/null
    wait "$probe_pid" 2>/dev/null
    probe_pid=
  fi
}

stop_ws() {
  if [[ -n $ws_pid ]]; then
    kill "$ws_pid" 2>/dev/null
    wait "$ws_pid" 2>/dev/null
    ws_pid=
  fi
}

# shellcheck disable=SC2329 # The INT, TERM and HUP traps.
interrupted() {
  note "interrupted by $1; restoring the unit"
  exit "$2"
}

trap on_exit EXIT
trap 'interrupted INT 130' INT
trap 'interrupted TERM 143' TERM
trap 'interrupted HUP 129' HUP
# A write to an output whose reader has gone (the tee of "... | tee log" that a Ctrl-C ended) raises
# SIGPIPE, which by default ends the driver with no cleanup. It exits through on_exit instead, as the
# other signals do, with the status the signal gives (141), and prints nothing, since the output is
# gone.
trap 'exit 141' PIPE

for command in curl jq python3 systemctl journalctl sudo; do
  command -v "$command" >/dev/null || refuse "missing required command: $command"
done
start_mono_clock
work_dir=$(mktemp -d) || refuse 'cannot make a private directory'

# ---- the unit's run: the service on the loopback, capturing ----

unit_runs=0
unit_pid=
restart_wall_s=0
voice_off_reason=

# attach_run SETTING...: with --unit, the run is on the unit as it runs: its process must be the one
# the driver found, never restarted, and each KEY=VALUE the step would write into the .env must be
# in that process's environment already (/proc/PID/environ, which its own user reads). Each one that
# is not is UNKNOWN, by its name and wanted value alone, and the run ends there, before any change:
# the environment holds the unit's secrets, so the driver prints none of its values. It sets
# status_json, unit_pid, and restart_wall_s, when the process started, from which its journal is
# read.
attach_run() {
  local setting key entry started unmet=0
  local -A running=()
  status_json=$(api_status 2>/dev/null) || unknown "$step: cannot read $api/api/status of $unit"
  unit_pid=$(service show --property=MainPID --value 2>/dev/null)
  [[ $unit_pid == "$found_pid" ]] \
    || unknown "$step: $unit runs as process ${unit_pid:-none}, not $found_pid, the process the driver found; the driver changed nothing"
  [[ -r /proc/$unit_pid/environ ]] || unknown "$step: cannot read the environment of $unit (process $unit_pid)"
  while IFS= read -r -d '' entry; do
    if [[ $entry == ?*=* && -z ${running[${entry%%=*}]+set} ]]; then
      running[${entry%%=*}]=${entry#*=}
    fi
  done <"/proc/$unit_pid/environ"
  for setting in "$@"; do
    key=${setting%%=*}
    if [[ -z ${running[$key]+set} ]]; then
      printf 'UNKNOWN: %s: %s runs without %s; the step needs %s\n' "$step" "$unit" "$key" "$setting"
      unmet=$((unmet + 1))
    elif [[ ${running[$key]} != "${setting#*=}" ]]; then
      printf 'UNKNOWN: %s: %s runs with %s set to another value; the step needs %s\n' "$step" "$unit" "$key" "$setting"
      unmet=$((unmet + 1))
    fi
  done
  if ((unmet > 0)); then
    note "the driver changed nothing. Start the build with every setting the step needs: deploy/pi/branch-run.sh RUN_ID$(printf ' --env %s' "$@") (docs/pi-setup.md, \"Run a pull request's build\")"
    exit 2
  fi
  started=$(service show --property=ExecMainStartTimestamp --value --timestamp=unix 2>/dev/null)
  [[ $started =~ ^@([0-9]+)$ ]] \
    || unknown "$step: cannot read when $unit started (ExecMainStartTimestamp), from which its journal is read"
  restart_wall_s=${BASH_REMATCH[1]}
}

# start_unit_run SETTING...: put the service on the run's settings, each KEY=VALUE written into the
# .env in place of the .env's own KEY, then subscribe to /ws and resume capture, from the loopback.
# With --unit, the unit must run with each SETTING already (attach_run), and nothing is written or
# restarted. It returns 3, with voice_off_reason set, when the service started with its meeting
# voice off.
start_unit_run() {
  local setting keys=() pattern status_json environment
  stop_recording
  stop_ws
  if [[ $attached == true ]]; then
    attach_run "$@"
  else
    for setting in "$@"; do
      keys+=("${setting%%=*}")
    done
    pattern=$(
      IFS='|'
      printf '%s' "${keys[*]}"
    )
    # A restart from capturing would start capturing: pause first, so the run's start is paused.
    if status_json=$(api_status 2>/dev/null) && jq -e '.paused == false' >/dev/null <<<"$status_json"; then
      api_post /api/pause >/dev/null || fail 'loopback: POST /api/pause before the restart failed'
    fi
    {
      awk -v pattern="^[[:space:]]*(export[[:space:]]+)?($pattern)=" '$0 !~ pattern' "$saved_env"
      printf '%s\n' "$@"
    } | replace_env || fail "loopback: could not write $env_file"
    wall_s
    restart_wall_s=$wall_now
    service restart || fail "loopback: could not restart $unit"
    wait_for_status "$restart_seconds" || fail "loopback: $unit did not answer within $restart_seconds s of its restart"
    unit_pid=$(service show --property=MainPID --value 2>/dev/null)
    environment=$(tr '\0' '\n' <"/proc/$unit_pid/environ") || fail "loopback: cannot read the environment of $unit (process $unit_pid)"
    for setting in "$@"; do
      grep -Fqx -- "$setting" <<<"$environment" || fail "loopback: $unit does not run with $setting"
    done
  fi
  pass "loopback: $unit runs with $*"
  voice_off_reason=$(jq -r '[.warnings[]? | strings | select(startswith("The meeting voice is off: "))][0] // ""
    | ltrimstr("The meeting voice is off: ")' <<<"$status_json")
  [[ -z $voice_off_reason ]] || return 3
  jq -e '.paused == true' >/dev/null <<<"$status_json" || fail "loopback: $unit did not start paused"
  subscribe_ws
  # The run's first change is the resume below, which with --unit reads the unit last, after the
  # clock and right before the POST, and only then arms the exit's restore (resume_capture's ARM).
  if [[ $step == write-acts ]]; then
    resume_capture '' '/api/resume?test_session=true' changed
  else
    resume_capture '' '' changed
  fi
  pass "capture: resumed on the loopback in $capturing_ms ms"
  pass "deepgram: connected $connected_ms ms after the resume"
}

# subscribe_ws: subscribe to /ws for this run of the unit, before its resume, so that the
# subscription sees Deepgram connect, and wait for its connection event.
subscribe_ws() {
  local deadline
  unit_runs=$((unit_runs + 1))
  ws_capture="$work_dir/ws.$unit_runs.json"
  ws_err="$work_dir/ws.$unit_runs.err"
  curl --silent --show-error --no-buffer "$ws_url" >"$ws_capture" 2>"$ws_err" &
  ws_pid=$!
  deadline=$(($(now_ms) + event_timeout * 1000))
  if ! wait_for_event connection 1 "$deadline"; then
    # With --unit, a unit that ended while the driver waited is named first.
    attached_unit_unchanged
    if [[ -s $ws_capture ]]; then
      unknown "/ws: no connection event in $event_timeout s; it read: $(head -c 300 "$ws_capture")"
    fi
    unknown "/ws: read nothing in $event_timeout s, not even its connection event$(ws_ended)"
  fi
  pass "/ws: subscribed; its connection event came in $(($(now_ms) - deadline + event_timeout * 1000)) ms"
}

# resume_capture PREFIX [PATH [ARM]]: POST PATH (default resume_path), then wait, within the event
# timeout, for capture and for Deepgram to connect. resume_sent is when the driver sent it, and
# capturing_ms and connected_ms how long after it each came. PREFIX starts each FAIL. With ARM, the
# name of the flag that arms the exit's restore (changed) or measure-echo's cleanup (echo_started),
# the resume is the run's first change: the driver reads its clock, then the unit
# (attached_unit_unchanged), then sets ARM, then POSTs, so that nothing that waits lies between its
# last read of the unit and the POST.
# The resume a step makes when it names none: a plain one, or a test span for wake-text, whose
# sessions are then test sessions, whose words never leave the unit and which its exit deletes.
resume_path=/api/resume
resume_sent=
capturing_ms=
connected_ms=
resume_capture() {
  local status_json deadline path=${2:-$resume_path}
  resume_sent=$(now_ms)
  if [[ -n ${3:-} ]]; then
    attached_unit_unchanged
    printf -v "$3" '%s' true
  fi
  api_post "$path" >/dev/null || fail "${1}capture: POST $path failed"
  deadline=$((resume_sent + event_timeout * 1000))
  until status_json=$(api_status 2>/dev/null) && jq -e '.capture_state == "capturing"' >/dev/null <<<"$status_json"; do
    (($(now_ms) < deadline)) || fail "${1}capture: not capturing within $event_timeout s of the resume: $(jq -c . <<<"${status_json:-null}" 2>/dev/null)"
    sleep 0.2
  done
  capturing_ms=$(($(now_ms) - resume_sent))
  until deepgram_connected; do
    (($(now_ms) < deadline)) || fail "${1}deepgram: not connected within $event_timeout s of the resume$(ws_ended)"
    sleep 0.1
  done
  connected_ms=$(($(now_ms) - resume_sent))
}

# start_voice_run SETTING...: start_unit_run for a step whose voice must be on: a voice this build
# refuses is UNKNOWN, any other reason it is off a FAIL.
start_voice_run() {
  start_unit_run "$@" && return 0
  if [[ $voice_off_reason == *'not in this build'* ]]; then
    unknown "$step: this build refuses the voice: $voice_off_reason"
  fi
  fail "$step: the meeting voice is off: $voice_off_reason"
}

# play_clip NAME FILE: play FILE into the microphone's side of the loopback; it returns once the clip
# has played. Its audio begins no earlier than clip_started, read just before aplay starts, and ends
# no later than clip_ended, read once aplay has returned, which it does only after it drains the
# clip. The audio lasts clip_ms, the WAV's length rounded down (mono_py duration), so it begins no
# later than clip_start_late, clip_ended less clip_ms, and ends no earlier than clip_end_early,
# clip_started plus clip_ms. aplay's own start and exit fall between the two bounds, and a loaded
# machine can widen them; a check on a time from a clip's start or end decides only where its
# verdict holds across them.
clip_started=
clip_ended=
clip_ms=
clip_start_late=
clip_end_early=
play_clip() {
  clip_ms=$(python3 -c "$mono_py" duration "$2" 2>"$work_dir/duration.err") \
    || unknown "$1: cannot read the length of $2 as a WAV file: $(tail -n 3 "$work_dir/duration.err" | tr '\n' ' ')"
  whole_number "$clip_ms" || unknown "$1: read no length from $2: $clip_ms"
  clip_started=$(now_ms)
  aplay -q -D "$injection_device" "$2" 2>"$work_dir/aplay.err" \
    || fail "$1: aplay could not play $2 into $injection_device: $(tr '\n' ' ' <"$work_dir/aplay.err")"
  clip_ended=$(now_ms)
  clip_end_early=$((clip_started + clip_ms))
  clip_start_late=$((clip_ended - clip_ms))
  note "$1: played into $injection_device in $((clip_ended - clip_started)) ms, a $clip_ms ms clip"
}

# wait_spoken N DEADLINE_MS NAME: wait for this unit run's Nth voice_spoken.
wait_spoken() {
  wait_for_event voice_spoken "$1" "$2" || fail "$3: no voice_spoken within $event_timeout s$(ws_ended)"
}

# ---- recordings ----

# A time no sound can reach: the open end of a window that runs to the end of a recording, and the
# missing bound of a time that has none.
readonly never_ms=9999999999999

# start_recording DEVICE FILE: record DEVICE to FILE with arecord, until stop_recording. A sampler
# (mono_py record) writes anchors, "US BYTES BEFORE_US" lines: by the driver's clock US
# (CLOCK_MONOTONIC, in microseconds, read just after the size), BYTES of the file were written, and
# at BEFORE_US (read just before the size) no more than BYTES were. recording-times.awk bounds each
# sound's time with the anchors after it, late only by how late its best anchor was read
# (analyse_recording). The sampler reads the file's length, through arecord's own fd where /proc
# shows it, and the clock in the same process: no fork comes between the size and the clock. It
# never reads arecord's offset in the file, which arecord rewinds to rewrite the header as it ends.
#
# The recording starts between two times. recording_started is the earlier: arecord opens its
# device, then creates the file and writes its whole 44-byte header, and only then reads, which
# starts the capture (alsa-utils aplay.c capture(): set_params, then the file, begin_wave, then
# pcm_read; for arecord the start threshold is one frame). So a read of the file's size that found
# less than the header, or no file yet, came before the capture began, and the last such read is
# recording_started. The sampler starts first, and arecord only once it has read, so that some read
# comes before arecord and the last comes as late as the polls can make it. A read that fails finds
# nothing and moves nothing; so does a file missing once the sampler has seen it, as arecord never
# removes its file. The later time is the first read that finds a sample, the first anchor:
# recording-times.awk bounds the file's first sample from above with it. An arecord slow to open
# its device makes no time late. One held back between its header and its first read would make
# every time counted from recording_started early by as long; a read that finds only the header is
# an anchor too, so that the capture's buffer bounds those times instead (capture_residency_us).
# That bound holds only while no captured sample waits past the buffer: arecord runs without -q, so
# that it reports a suspend as well as an overrun (alsa-utils aplay.c, suspend() and xrun()), and
# the sampler reports a capture substream that stops running (an overrun or a suspend arecord may
# not live to report, as when it is stopped in a stalled write); either way the early bounds come
# from the start alone (analyse_recording). arecord runs with LC_ALL=C, so that it prints those in
# the English analyse_recording reads whatever the caller's locale: gettext translates them
# ("Überlauf" in German), and with the C locale it ignores LANGUAGE too (Sol's review of #162 at
# 15c3a91f).
recording=
anchors_file=
recording_cut=false
recording_started=
sampler_said=
start_recording() {
  recording=$2
  anchors_file="$recording.anchors"
  recording_cut=false
  sampler_status=0
  : >"$anchors_file"
  : >"$recording.sampler"
  rm -f -- "$recording.pid"
  python3 -c "$mono_py" record "$recording" "$anchors_file" "$recording.pid" "$asound_root" \
    >"$recording.sampler" 2>"$work_dir/sampler.err" &
  anchor_pid=$!
  sampler_line 1
  [[ $sampler_said == ready ]] || unknown "recording: the sampler of $recording said: $sampler_said"
  LC_ALL=C arecord -D "$1" -f S16_LE -r "$sample_rate" -c 1 -t wav --buffer-time=40000 --period-time=10000 \
    "$recording" 2>"$work_dir/arecord.err" &
  arecord_pid=$!
  if ! { printf '%s\n' "$arecord_pid" >"$recording.pid.tmp" && mv -- "$recording.pid.tmp" "$recording.pid"; }; then
    unknown "recording: cannot give the sampler arecord's process id"
  fi
  sampler_line 2
  case $sampler_said in
    started\ *) recording_started=${sampler_said#started } ;;
    stopped) unknown "recording: arecord stopped: $(tr '\n' ' ' <"$work_dir/arecord.err")" ;;
    timeout) unknown "recording: arecord wrote no audio from $1 within 5 s" ;;
    *) unknown "recording: the sampler of $recording said: $sampler_said" ;;
  esac
  whole_number "$recording_started" || unknown "recording: the sampler of $recording gave no start: $sampler_said"
  capture_buffer
  note "recording: from $1"
}

# capture_buffer: set capture_residency_us to the longest a sample can stay captured and not yet in
# the file while arecord runs with no overrun, from the hw_params of the capture substream arecord
# holds (its status names it as owner_pid): two periods and the buffer, and capture_irq_us.
# - A sample reaches ALSA's buffer within a period of its capture: a capture driver moves its
#   position on at least once a period. snd-usb-audio does so in URBs of at most 1 ms of audio
#   (sound/usb/endpoint.c, data_ep_set_params: urb_packs is at most packs_per_ms), and snd-aloop on
#   its period timer.
# - Without an overrun, ALSA's buffer never holds a buffer's worth, so a sample is read from it
#   within a buffer of its arrival. arecord then writes the period it read before the buffer can
#   fill again: within a period of the sample's arrival and a buffer, as the period it read spans a
#   period.
# capture_irq_us allows 1 ms for the interrupt that delivers a period: an assumption of the rig,
# not a bound, as a machine can hold an interrupt back for longer. Empty when no substream names
# arecord.
readonly capture_irq_us=1000
capture_residency_us=
capture_buffer() {
  local status key value rate='' period='' buffer='' owner=''
  capture_residency_us=
  for status in "$asound_root"/card*/pcm*c/sub*/status; do
    [[ -r $status && -r ${status%/status}/hw_params ]] || continue
    owner=
    while IFS=: read -r key value; do
      [[ ${key//[[:space:]]/} == owner_pid ]] && owner=${value//[[:space:]]/}
    done <"$status"
    [[ $owner == "$arecord_pid" ]] || continue
    while IFS=: read -r key value; do
      value=${value#"${value%%[![:space:]]*}"}
      case ${key//[[:space:]]/} in
        rate) rate=${value%% *} ;;
        period_size) period=$value ;;
        buffer_size) buffer=$value ;;
      esac
    done <"${status%/status}/hw_params"
    break
  done
  if whole_number "$rate" && whole_number "$period" && whole_number "$buffer" && ((rate > 0)); then
    capture_residency_us=$((((buffer + 2 * period) * 1000000 + rate - 1) / rate + capture_irq_us))
  fi
}

# sampler_line N: set sampler_said to the sampler's Nth line, once it has written it. The sampler
# gives up 5 s after arecord's start on the monotonic clock; this wait only bounds a sampler that
# never answers.
sampler_line() {
  local deadline tick
  deadline=$(($(now_ms) + 60000))
  exec {tick}<> <(:)
  until sampler_said=$(sed -n "$1p" "$recording.sampler" 2>/dev/null) && [[ -n $sampler_said ]]; do
    kill -0 "$anchor_pid" 2>/dev/null \
      || unknown "recording: the sampler of $recording ended without its line $1: $(head -c 300 "$work_dir/sampler.err" | tr '\n' ' ')"
    (($(now_ms) < deadline)) || unknown "recording: the sampler of $recording did not answer within 60 s"
    read -r -t 0.01 -u "$tick" _ || true
  done
  exec {tick}>&-
}

# stop_recording: end the recording. On SIGTERM arecord finishes the file's header and drops what it
# had captured but not yet written. Every sample in the file was captured before arecord ended, so a
# last anchor, which the sampler takes once arecord has ended and it gets SIGTERM, bounds the end of
# the file too. An arecord that already ended on its own cut the recording short, which
# analyse_recording reports. sampler_status is the sampler's exit status: it ends 0 on SIGTERM, so
# any other status, or anything on its stderr, is a sampler that failed partway, whose anchors stop
# where it failed (c28 of #156 read that as "after its last anchor").
sampler_status=0
stop_recording() {
  if [[ -n $arecord_pid ]]; then
    kill -TERM "$arecord_pid" 2>/dev/null || recording_cut=true
    wait "$arecord_pid" 2>/dev/null
    arecord_pid=
  fi
  if [[ -n $anchor_pid ]]; then
    kill -TERM "$anchor_pid" 2>/dev/null
    wait "$anchor_pid" 2>/dev/null
    sampler_status=$?
    anchor_pid=
  fi
}

# analyse_recording THRESHOLD_DB: read the sounds in the recording (mono_py sounds, in sample
# indices, exact at any length: a place ffmpeg prints in %.6g is good only to 10 ms past 1000 s, and
# playback-cancel records for about 20 minutes). sound_on and sound_off hold each sound's onset and
# end on the driver's clock, never early; sound_on_early and sound_off_early the same times, never
# late; sound_len its length in the file, in microseconds; sound_gap_min the silence before it, from
# the end of the sound before it (or from the file's start), never long; sound_at and sound_until its
# onset and end as sample indices in the recording, exact. The recording shows every sound that
# starts before recording_end_early (recording-times.awk). A true time lies between its two bounds,
# and a check decides PASS or FAIL only where it holds for every time between them, else UNKNOWN.
#
# Every time here is when a sound reached the rig microphone. A USB microphone captures a sound a
# little after it arrives: its converter's filter and its USB audio class transfer, which moves audio
# in 1 ms frames, take about 1 to 2 ms. mic_delay_us allows for 2 ms: every early bound and every
# silence's lower bound is that much earlier or shorter (recording-times.awk), so a verdict on the
# edge of a bound, such as words that begin less than 2 ms after the go-ahead, reads UNKNOWN. The
# 2 ms is an assumption of the rig, not a measured bound: a microphone slower than that can make an
# early bound late by the difference. A late bound needs no allowance: the sound came no later than
# its capture.
readonly mic_delay_us=2000
sound_on=()
sound_off=()
sound_on_early=()
sound_off_early=()
sound_len=()
sound_gap_min=()
sound_at=()
sound_until=()
recording_end_early=
# recording_continuous is true when the recording is shown to have lost no capture: a capture
# substream names arecord, arecord reported no overrun and no suspend, and every state read after a
# size showed it running from its first trigger. Only then does the time between two sounds count
# in samples of the file (answer_earliest).
recording_continuous=false
analyse_recording() {
  analyse_sounds sounds "$recording" "$sample_rate" "$1" "$silence_seconds"
}

# analyse_sounds MODE ARGS...: analyse_recording, from the sounds mono_py's MODE finds with ARGS:
# sounds at a level in dB of full scale, or loud at a sample magnitude (the follow-up step's level).
analyse_sounds() {
  local analysis floor=$capture_residency_us
  analysis=$(python3 -c "$mono_py" "$@" 2>"$work_dir/sounds.err") \
    || unknown "recording: cannot read the sounds of $recording: $(tail -n 3 "$work_dir/sounds.err" | tr '\n' ' ')"
  [[ $recording_cut == false ]] \
    || unknown "recording: arecord stopped before the step ended it, so the recording does not cover the step: $(tr '\n' ' ' <"$work_dir/arecord.err")"
  if [[ $sampler_status != 0 || -s $work_dir/sampler.err ]]; then
    local first last
    first=$(head -n 1 "$work_dir/sampler.err")
    last=$(tail -n 1 "$work_dir/sampler.err")
    [[ $last != "$first" ]] || last=
    unknown "recording: the sampler of $recording failed (exit status $sampler_status), so its anchors stop where it failed and no time after can be bounded by them: ${first:-it wrote nothing}${last:+ … $last}"
  fi
  recording_continuous=false
  # An overrun or a suspend drops what ALSA's buffer held, and a sample can then stay captured and
  # not yet in the file for longer than capture_residency_us: the early bounds come from the start
  # alone. So do they when the sampler saw the capture substream stop running, which arecord may
  # never report, as when the step stops it in a stalled write.
  local discontinuous
  discontinuous=$(sed -n 's/^discontinuous [0-9]* \(.*\)/\1/p' "$recording.sampler" | head -n 1)
  if [[ -z $floor ]]; then
    note "recording: no capture substream names arecord, so the recording's early bounds come from its start alone"
  elif [[ $(<"$work_dir/arecord.err") == *overrun* ]]; then
    floor=
    note "recording: arecord reported an overrun, so the recording's early bounds come from its start alone"
  elif [[ $(<"$work_dir/arecord.err") == *Suspended* ]]; then
    floor=
    note "recording: arecord reported a suspend, so the recording's early bounds come from its start alone"
  elif [[ $discontinuous == UNWATCHED ]]; then
    floor=
    note "recording: arecord wrote its first samples before the sampler knew its process, so the capture substream's state could not show it ran on from them, and the recording's early bounds come from its start alone"
  elif [[ $discontinuous == NO-TRIGGER ]]; then
    floor=
    note "recording: the capture substream arecord held showed RUNNING with no trigger_time in the kernel's form (seconds and nine digits of nanoseconds), which cannot show it ran on without a restart, so the recording's early bounds come from its start alone"
  elif [[ -n $discontinuous ]]; then
    floor=
    note "recording: the capture substream arecord held read $discontinuous during the recording, so the recording's early bounds come from its start alone"
  fi
  [[ -n $floor ]] && recording_continuous=true
  sound_times "$analysis" "$floor"
}

# sound_times ANALYSIS FLOOR_US: sound_on to sound_until and recording_end_early, as
# analyse_recording describes them, and recording_samples, the samples read, from what mono_py's
# sounds or loud printed (ANALYSIS), through recording-times.awk and the anchors written so far;
# with FLOOR_US empty, every early bound comes from the recording's start alone.
recording_samples=
sound_times() {
  local kind rest on off len on_early off_early gap at until
  sound_on=()
  sound_off=()
  sound_on_early=()
  sound_off_early=()
  sound_len=()
  sound_gap_min=()
  sound_at=()
  sound_until=()
  recording_end_early=
  recording_samples=${1%%$'\n'*}
  recording_samples=${recording_samples#samples }
  while read -r kind rest; do
    case $kind in
      sound)
        read -r on off len on_early off_early gap at until <<<"$rest"
        sound_on+=("$on")
        sound_off+=("$off")
        sound_on_early+=("$on_early")
        sound_off_early+=("$off_early")
        sound_len+=("$len")
        sound_gap_min+=("$gap")
        sound_at+=("$at")
        sound_until+=("$until")
        ;;
      end) recording_end_early=$rest ;;
      error) unknown "recording: $recording: $rest" ;;
    esac
  done < <(awk -v rate="$sample_rate" -v header="$wav_header_bytes" -v frame="$sample_bytes" \
    -v started_us="$recording_started" -v mic_delay_us="$mic_delay_us" -v floor_us="$2" -f "$recording_times" "$anchors_file" - <<<"$1")
  [[ $recording_end_early =~ ^[0-9]+$ && $recording_samples =~ ^[0-9]+$ ]] \
    || unknown "recording: the times of $recording could not be read"
}

# onset_between FROM_LOW FROM_HIGH TO_MS: the first sound whose onset lies at or after FROM, a time
# known to lie in [FROM_LOW, FROM_HIGH], and before TO. maybe_sound is the first sound whose onset
# may lie there: its late bound at FROM_LOW or later and its early bound before TO. found_sound is
# the first whose onset certainly does: its early bound at FROM_HIGH or later and its late bound
# before TO. The first onset there lies in [onset_low, onset_high]: no earlier than FROM_LOW or
# maybe_sound's early bound, and no later than found_sound's late bound. It returns 0 with
# found_sound set; 2 with only maybe_sound set, as a sound may start there or none may; and 1 when
# no sound may start there, which the recording shows only for a window that ends by
# recording_end_early.
maybe_sound=
found_sound=
onset_low=
onset_high=
onset_between() {
  local i
  maybe_sound=
  found_sound=
  onset_low=
  onset_high=
  for i in "${!sound_on[@]}"; do
    ((sound_on[i] >= $1 && sound_on_early[i] < $3)) || continue
    if [[ -z $maybe_sound ]]; then
      maybe_sound=$i
      onset_low=$((sound_on_early[i] > $1 ? sound_on_early[i] : $1))
    fi
    if ((sound_on_early[i] >= $2 && sound_on[i] < $3)); then
      found_sound=$i
      onset_high=${sound_on[i]}
      return 0
    fi
  done
  [[ -n $maybe_sound ]] && return 2
  return 1
}

# cancel_heard STOP_MS NEXT_MS LIMIT: set heard_ms to how long after STOP the rig still heard sound
# before NEXT, the next sound the step expects, from the sounds before the LIMITth (the next
# question's chime, or all of them): the end of the last sound that spans STOP or starts after it,
# so a word after any pause or silence counts; 0 when the rig was quiet from STOP. heard_ms counts
# every sound that may start before NEXT, at its end's late bound, so the true time is no longer;
# heard_early_ms only those that certainly do, at its end's early bound, so the true time is no
# shorter. It fails when the recording does not show that the rig heard sound up to STOP (within a
# pause of silence_ms): a sound that certainly began by STOP and certainly lasted to STOP less
# silence_ms. Without one the cancel is untimed. It leaves out the start sounds of the resumes after
# the stops (start_sounds), which are no audio of the cancelled answer.
heard_ms=
heard_early_ms=
cancel_heard() {
  local i heard_up_to=false
  heard_ms=0
  heard_early_ms=0
  for ((i = 0; i < $3; i++)); do
    [[ ${start_sounds-} == *" $i "* ]] && continue
    ((sound_on_early[i] < $2)) || continue
    ((sound_off[i] > $1 + heard_ms)) && heard_ms=$((sound_off[i] - $1))
    ((sound_on[i] < $2)) || continue
    ((sound_off_early[i] > $1 + heard_early_ms)) && heard_early_ms=$((sound_off_early[i] - $1))
    ((sound_on[i] <= $1 && sound_off_early[i] >= $1 - silence_ms)) && heard_up_to=true
  done
  [[ $heard_up_to == true ]]
}

# ---- the rig microphone ----

# confirm_rig: a person confirms the rig microphone and a quiet room on the terminal, before any
# change. The rig records the room beside the Jabra for the run; its recording is deleted at the
# end unless --keep.
confirm_rig() {
  local card answer
  if [[ $rig_mic =~ CARD=([^,]+) ]]; then
    card=${BASH_REMATCH[1]}
    grep -Eq "^card [0-9]+: $card " <<<"$(arecord -l 2>/dev/null)" \
      || unknown "$step: the rig microphone $rig_mic is not connected: arecord -l lists no card $card"
  fi
  printf 'PERSON: %s records the room beside the Jabra while this step runs, and the recording is deleted at the end. Check that it stands about 30 cm from the Jabra and that nobody in the room speaks during the run. Type yes to go on: ' "$rig_mic"
  if ! read -r -t 600 answer || [[ $answer != yes ]]; then
    printf '\n'
    unknown "$step: no person confirmed the rig microphone and a quiet room on the terminal; this step needs one"
  fi
  # A terminal echoes the answer and its newline; piped input does not.
  [[ -t 0 ]] || printf '\n'
}

# calibrate_rig: record 2 s of the room with the voice silent, and set rig_threshold_db 10 dB above
# its peak (mono_py peak), so that the room's own sound is silence to analyse_recording.
rig_threshold_db=
calibrate_rig() {
  local tone="$work_dir/rig-room.$unit_runs.wav" peak
  arecord -q -D "$rig_mic" -f S16_LE -r "$sample_rate" -c 1 -t wav -d 2 "$tone" 2>"$work_dir/arecord.err" \
    || unknown "rig microphone: arecord could not record from $rig_mic: $(tr '\n' ' ' <"$work_dir/arecord.err")"
  peak=$(python3 -c "$mono_py" peak "$tone" "$sample_rate" 2>"$work_dir/peak.err") \
    || unknown "rig microphone: cannot read $tone: $(tail -n 3 "$work_dir/peak.err" | tr '\n' ' ')"
  [[ $peak =~ ^-?[0-9]+(\.[0-9]+)?$ ]] || unknown "rig microphone: read no level from $tone"
  rig_threshold_db=$(awk -v peak="$peak" 'BEGIN { t = peak + 10; if (t < -50) t = -50; printf "%d", t }')
  ((rig_threshold_db <= -12)) \
    || unknown "rig microphone: the room peaks at $peak dB with the voice silent, too loud to tell the Jabra from the room"
  pass "rig microphone: the room peaks at $peak dB with the voice silent; sound starts at $rig_threshold_db dB"
}

# start_rig_run: the service with the voice on and the speaker on the Jabra, its timing log
# readable, the room measured, and the rig recording.
start_rig_run() {
  start_voice_run "$loopback_mic" "$voice_on" "$@"
  check_timing_log
  calibrate_rig
  start_recording "$rig_mic" "$work_dir/rig.$unit_runs.wav"
  sleep "$idle_seconds"
}

# analyse_rig: stop the rig recording and read its sounds; a recording with none could not hear the
# Jabra.
analyse_rig() {
  sleep 1.5
  stop_recording
  analyse_recording "$rig_threshold_db"
  ((${#sound_on[@]} > 0)) \
    || unknown "rig microphone: no sound above $rig_threshold_db dB in the whole run: it could not hear the Jabra"
}

# undecided WHAT LOW HIGH LIMIT: UNKNOWN, as WHAT lies between LOW and HIGH ms (HIGH never_ms when
# the recording sets no upper bound), and LIMIT lies between them too.
undecided() {
  (($3 < never_ms)) \
    || unknown "$1: no less than $2 ms, but the recording cannot show that it is within $4 ms"
  unknown "$1: between $2 and $3 ms, so whether it is within $4 ms is not known: the recording's times for it may be up to $(($3 - $2)) ms late"
}

# ---- steps ----
# Dispatch writes use the Pi's token and its current Envoy actor. The token and JSON body are
# passed to curl on file descriptors, not in its argument list.
write_request() {
  local method=$1 path=$2 body=${3:-}
  http_body="$work_dir/write-http.body"
  http_code=$(curl --silent --max-time 10 --output "$http_body" --write-out '%{http_code}' \
    --request "$method" --config <(printf 'header = "Authorization: Bearer %s"\n' "$write_token") \
    --header 'Content-Type: application/json' --data-binary @<(printf '%s' "$body") "$write_dispatch_url$path" 2>/dev/null)
  [[ $http_code =~ ^[0-9]{3}$ ]] || http_code=000
  [[ $http_code == 2?? ]]
}

write_close() {
  local key=$1 body
  body=$(jq -cn --arg id "$write_actor" '{body:"Voice acceptance scratch issue; closing after the run.",actor:{kind:"session",id:$id}}')
  write_request POST "/api/v1/issues/$key/messages" "$body" || return 1
  body=$(jq -cn --arg id "$write_actor" '{status:"done",actor:{kind:"session",id:$id}}')
  write_request POST "/api/v1/issues/$key/status-change" "$body"
}

# When our resume was refused, name starts without treating them as ours.
write_unowned_starts() {
  local n=1 event id
  [[ -n ${ws_capture:-} ]] || return 0
  while :; do
    event=$(ws_event session_started "$n") || return 1
    [[ -n $event ]] || return 0
    id=$(jq -r '.session_id // empty' <<<"$event")
    [[ -z $id ]] || printf '%s\n' "$id"
    n=$((n + 1))
  done
}

# Inventory supplements the old stream only for reporting. It never grants
# authority to delete a session.
write_report_unowned() {
  local events= id event_ok=true inventory_ok=true count=0
  local -A reported=()
  events=$(write_unowned_starts) || event_ok=false
  while IFS= read -r id; do
    [[ $id =~ ^[A-Za-z0-9_-]+$ && -z ${reported[$id]+x} ]] || continue
    reported[$id]=1
    note "$id is kept and unowned"
    count=$((count + 1))
  done <<<"$events"
  if new_sessions; then
    for id in "${new_ids[@]}" "${new_ordinary[@]}"; do
      [[ $id =~ ^[A-Za-z0-9_-]+$ && -z ${reported[$id]+x} ]] || continue
      reported[$id]=1
      note "$id is kept and unowned"
      count=$((count + 1))
    done
  else
    inventory_ok=false
  fi
  if ((count == 0)) && [[ $event_ok != true || $inventory_ok != true ]]; then
    printf 'UNKNOWN: write-acts: cannot identify retained unowned sessions\n'
    return 1
  fi
}


# Only keys obtained from this run's create response or its validated file_issue row are closed.
write_cleanup() {
  local result=0 body key id started
  if [[ $changed == true ]]; then
    if ! api_post /api/pause >/dev/null 2>&1; then
      printf 'FAIL: write-acts: could not pause before scratch cleanup\n'
      printf 'NOTE: write-acts: scratch cleanup was not attempted while the unit might still write; issues: %s %s; ask: %s\n' \
        "${write_probe:-none}" "${write_issue:-none}" "${write_ask:-none}"
      return 1
    fi
  fi
  if [[ -n $write_ask ]]; then
    body=$(jq -cn --arg id "$write_actor" '{kind:"retracted",reason:"Voice acceptance complete",actor:{kind:"session",id:$id}}')
    if ! write_request POST "/api/v1/asks/$write_ask/resolve" "$body"; then
      printf 'FAIL: write-acts: could not retract this run'"'"'s ask %s: %s\n' "$write_ask" "$(http_says)"
      result=1
    fi
  fi
  for key in "$write_issue" "$write_probe"; do
    [[ -n $key ]] || continue
    if ! write_close "$key"; then
      printf 'FAIL: write-acts: could not close this run'"'"'s issue %s: %s\n' "$key" "$(http_says)"
      result=1
    else
      http_get "$write_dispatch_url/api/v1/issues/$key" "$write_token"
      if [[ $http_code != 200 ]] || ! jq -e --arg key "$key" '.key == $key and .status == "done"' "$http_body" >/dev/null; then
        printf 'FAIL: write-acts: cannot confirm this run'"'"'s issue %s is closed\n' "$key"
        result=1
      fi
    fi
  done
  if [[ $write_tracking == true ]]; then
    started=
    if [[ $write_event_scope != true ]]; then
      # No subscription was opened after our successful resume. All starts
      # visible on the earlier subscription are unowned.
      write_report_unowned || result=1
    elif [[ -n ${ws_capture:-} ]]; then
      started=$(ws_event session_started 1)
    fi
    id=$(jq -r '.session_id // empty' <<<"${started:-null}" 2>/dev/null)
    if [[ $write_event_scope != true ]]; then
      :
    elif [[ -z $id ]]; then
      if ! new_sessions || ((${#new_ids[@]} > 0)); then
        printf 'FAIL: write-acts: cannot identify the test session from its session_started event\n'
        result=1
      fi
    elif [[ -n $write_session && $write_session != "$id" ]]; then
      printf 'FAIL: write-acts: session_started names %s but the voice exchange names %s; neither was deleted\n' "$id" "$write_session"
      result=1
    elif [[ ! $id =~ ^[A-Za-z0-9_-]+$ || -n ${known_session[$id]+x} ]]; then
      printf 'FAIL: write-acts: session_started named an invalid or earlier session; it was not deleted\n'
      result=1
    elif ! write_cleanup_session "$id"; then
      result=1
    fi
  fi
  return "$result"
}
# A kept record must be complete before the recorder's delete removes it.
write_cleanup_session() {
  local id=$1 state deadline record
  deadline=$(($(now_ms) + save_seconds * 1000))
  while :; do
    http_get "$api/api/sessions/$id"
    if [[ $http_code == 404 && $keep != true ]]; then
      pass "write-acts: test session $id is already absent"
      return 0
    fi
    if [[ $http_code != 200 ]] ||
       ! jq -e --arg id "$id" '.session.id == $id and .session.test_session == true and
         (.session.status == "active" or .session.status == "ended" or .session.status == "discarded") and
         (.segments | type == "array")' "$http_body" >/dev/null 2>&1; then
      printf 'FAIL: write-acts: cannot validate test session %s; leave it for recovery: curl --request DELETE %s/api/sessions/%s\n' "$id" "$api" "$id"
      return 1
    fi
    state=$(jq -r '.session.status' "$http_body")
    if [[ $keep != true || $state != active ]]; then
      break
    fi
    if (($(now_ms) >= deadline)); then
      printf 'FAIL: write-acts: test session %s did not finish; leave it for recovery: curl --request DELETE %s/api/sessions/%s\n' "$id" "$api" "$id"
      return 1
    fi
    sleep 0.5
  done
  if [[ $keep == true ]]; then
    record="$work_dir/write-voice-record-$id.json"
    if ! cp "$http_body" "$work_dir/write-session-$id.json" ||
       ! api_get "/api/sessions/$id/voice-record" >"$record" ||
       ! jq -e --arg id "$id" 'type == "array" and all(.[]; .session_id == $id)' "$record" >/dev/null 2>&1; then
      printf 'FAIL: write-acts: cannot save valid evidence for test session %s; leave it for recovery: curl --request DELETE %s/api/sessions/%s\n' "$id" "$api" "$id"
      return 1
    fi
  fi
  if delete_session "$id"; then
    pass "write-acts: deleted test session $id and its recording"
    return 0
  fi
  printf 'FAIL: write-acts: %s\n' "$delete_says"
  return 1
}

write_record() {
  write_record_json=$(api_get "/api/sessions/$write_session/voice-record") \
    || unknown 'write-acts: cannot read the session voice record'
  jq -e 'type == "array"' >/dev/null 2>&1 <<<"$write_record_json" \
    || unknown 'write-acts: invalid voice record'
}

# The nth row of a name is taken from this recorder session, not another merged session.
write_row() {
  local name=$1 n=$2 deadline=$3
  while :; do
    write_record
    write_row_json=$(jq -c --arg session "$write_session" --arg name "$name" --argjson n "$n" \
      '[.[] | select(.session_id == $session) | .writes[]? | select(.name == $name)] | .[$n - 1] // empty' <<<"$write_record_json")
    [[ -n $write_row_json ]] && return 0
    (($(now_ms) < deadline)) || unknown "write-acts: no $name row in this session"
    sleep 0.2
  done
}

write_status() {
  local name=$1 n=$2 wanted=$3 deadline=$4 status
  while :; do
    write_row "$name" "$n" "$deadline"
    status=$(jq -r '.status // empty' <<<"$write_row_json")
    [[ $status == "$wanted" || ($wanted == settled && -n $status && $status != held) ]] && return 0
    [[ $status == held ]] || fail "write-acts: $name status $status, want $wanted"
    (($(now_ms) < deadline)) || unknown "write-acts: $name stayed held"
    sleep 0.2
  done
}

write_read() {
  http_get "$write_dispatch_url$1" "$write_token"
  [[ $http_code == 200 ]] || unknown "write-acts: cannot read $1: $(http_says)"
}

# Match a text marker without treating capitalization as a content change.
write_has_text() {
  python3 -c 'import sys
text = sys.stdin.read()
raise SystemExit(0 if sys.argv[1].casefold() in text.casefold() else 1)
' "$1"
}

step_write_acts() {
  local fixture_dir body key name index clip expected act link id deadline kind path field created row_at status spec comment_link= comment_id= comment_act=
  local -A clips texts
  local -a queue=(file notes ask comment undo)
  spec=$(api_get /api/openapi.json) || unknown 'write-acts: cannot read test-session support'
  jq -e '.paths["/api/resume"].post.parameters // [] | any(.name == "test_session")' >/dev/null <<<"$spec" \
    || unknown 'write-acts: this unit does not support test sessions'
  [[ -r $script ]] || unknown "write-acts: cannot read fixture $script"
  jq -e 'type == "object" and
    ([.file,.notes,.ask,.comment,.undo] | all(type == "object" and (.clip | type == "string" and length > 0))) and
    ([.file.title,.file.text,.notes.text,.ask.text,.ask.asked_of,.comment.text] | all(type == "string" and length > 0)) and
    (.ask.asked_of | test("^[^@[:space:]]+@[^@[:space:]]+$"))' \
    "$script" >/dev/null 2>&1 || unknown 'write-acts: invalid fixture'
  fixture_dir=$(cd -- "$(dirname -- "$script")" && pwd) || unknown 'write-acts: cannot locate fixture directory'
  for name in file notes ask comment undo; do
    clip=$(jq -r --arg n "$name" '.[$n].clip' "$script")
    [[ $clip == /* ]] || clip="$fixture_dir/$clip"
    [[ -r $clip ]] || unknown "write-acts: cannot read $name clip $clip"
    clips[$name]=$clip
    texts[$name]=$(jq -r --arg n "$name" '.[$n].text // ""' "$script")
  done
  write_dispatch_url=$(setting GHOST_WISPR_VOICE_DISPATCH_URL voice dispatch_url) \
    || unknown 'write-acts: no Dispatch URL'
  write_dispatch_url=${write_dispatch_url%/}
  write_token=$(env_value GHOST_WISPR_DISPATCH_TOKEN) && [[ -n $write_token ]] \
    || unknown 'write-acts: no Pi Dispatch token'
  write_actor=$(app_state "$database" voice_envoy_session_id) && [[ -n $write_actor && $write_actor != missing ]] \
    || unknown 'write-acts: no Pi Envoy session'

  expected=$(jq -r '.ask.asked_of' "$script")
  write_read /api/v1/people
  jq -e --arg email "$expected" 'type == "array" and any(.[]; (.email // "" | ascii_downcase) == ($email | ascii_downcase))' \
    "$http_body" >/dev/null || unknown "write-acts: Dispatch's people directory does not list $expected"

  body=$(jq -cn --arg project "$project" --arg actor "$write_actor" \
    --arg title "Voice acceptance preflight $$" '{project:$project,title:$title,spec:"A temporary voice acceptance permission check.",unassigned:true,actor:{kind:"session",id:$actor}}')
  write_request POST /api/v1/issues "$body" || unknown "write-acts: scratch project create refused: $(http_says)"
  key=$(jq -r '.key // empty' "$http_body")
  [[ $key =~ ^${project}-[0-9]+$ ]] || unknown 'write-acts: scratch create returned no issue key in the requested project'
  write_probe=$key
  jq -e 'has("assignee") and has("route") and .assignee == null and .route == null' "$http_body" >/dev/null \
    || unknown "write-acts: scratch issue $key was created with an assignee or a route; this Dispatch does not create an unassigned issue"
  write_close "$write_probe" || unknown "write-acts: scratch issue close refused: $(http_says)"
  key=$write_probe
  write_probe=
  write_read "/api/v1/issues/$key"
  jq -e --arg key "$key" '.key == $key and .status == "done"' "$http_body" >/dev/null \
    || fail 'write-acts: scratch issue was not closed'
  pass 'write-acts: scratch issue created and closed with the Pi token'
  wall_s
  echo_day=$(date -u -d "@$wall_now" +%F)
  sessions_listed || unknown 'write-acts: cannot list sessions before capture'
  for id in "${listed_ids[@]}"; do
    known_session[$id]=1
  done
  write_tracking=true

  start_voice_run "$loopback_mic" "$loopback_speaker" "$voice_on" "GHOST_WISPR_VOICE_ENGINE=${engines[0]}"
  # The old subscription can still deliver starts from before the accepted
  # resume. A fresh one establishes the ownership boundary without a clock.
  stop_ws
  subscribe_ws
  write_event_scope=true
  while ((${#queue[@]})); do
    name=${queue[0]}
    queue=("${queue[@]:1}")
    case $name in file) kind=file_issue; index=1 ;; notes) kind=put_notes; index=1 ;;
      ask) kind=ask_person; index=1 ;; comment) kind=comment; index=1 ;; undo) kind=undo; index=1 ;; esac
    play_clip "$name" "${clips[$name]}"
    deadline=$(($(now_ms) + answer_timeout * 1000))
    if [[ -z $write_session ]]; then
      wait_for_event session_started 1 "$deadline" || unknown 'write-acts: no recorder session start event'
      write_session=$(jq -r '.session_id // empty' <<<"$event_json")
      [[ $write_session =~ ^[A-Za-z0-9_-]+$ && -z ${known_session[$write_session]+x} ]] \
        || unknown 'write-acts: recorder session start has no new valid session'
      wait_for_event voice_exchange_started 1 "$deadline" || unknown 'write-acts: no voice exchange event'
      check_voice_event voice_exchange_started "$event_json" "$write_session"
    fi
    write_row "$kind" "$index" "$deadline"
    act=$(jq -r '.act // empty' <<<"$write_row_json")
    [[ -n $act ]] || unknown "write-acts: $kind row has no act id"
    if [[ $name == file ]]; then
      # An issue Dispatch created but did not confirm unassigned and unrouted comes back as an error
      # row that keeps its link (dispatch_assigned): the issue is still this run's to close.
      write_status "$kind" "$index" settled "$deadline"
      status=$(jq -r '.status // empty' <<<"$write_row_json")
      link=$(jq -r '.link // empty' <<<"$write_row_json")
      [[ $status == ok || ($status == error && -n $link) ]] || fail "write-acts: $kind status $status, want ok"
    else
      write_status "$kind" "$index" ok "$deadline"
      link=$(jq -r '.link // empty' <<<"$write_row_json")
    fi
    [[ -n $link ]] || fail "write-acts: $kind has no record link"
    if [[ $name == file ]]; then
      key=${link#dispatch://}
      [[ $key =~ ^${project}-[0-9]+$ ]] || fail "write-acts: filed issue $link is outside the scratch project; it was not changed by cleanup"
      row_at=$(time_ms "$(jq -r '.at // empty' <<<"$write_row_json")")
      whole_number "$row_at" || unknown 'write-acts: file_issue row has no readable time'
      write_read "/api/v1/issues/$key/events?after=0&limit=1&order=asc"
      created=$(jq -r --arg key "$key" --arg actor "$write_actor" \
        '[.[] | select(.type == "issue.created" and .issue_key == $key and .actor.kind == "session" and .actor.id == $actor) | .created_at] | if length == 1 then .[0] else empty end' "$http_body")
      created=$(time_ms "$created")
      whole_number "$created" || unknown "write-acts: cannot identify the creation of $key by the Pi"
      ((created >= row_at)) || unknown "write-acts: $key predates this run's file request"
      write_issue=$key
      [[ $status == ok ]] \
        || fail "write-acts: file_issue status error ($(jq -r '.reason // "no reason"' <<<"$write_row_json")): Dispatch created $key but the write was not confirmed"
      [[ $(jq -r '.target // empty' <<<"$write_row_json") == "$project" ]] \
        || fail 'write-acts: file_issue row names the wrong project'
      jq -er '.text | strings' <<<"$write_row_json" | write_has_text "${texts[file]}" \
        || fail 'write-acts: file_issue row has the wrong text'
      write_read "/api/v1/issues/$key"
      expected=$(jq -r '.file.title' "$script")
      jq -e --arg key "$key" --arg title "$expected" '.key == $key and ((.title // "") | ascii_downcase) == ($title | ascii_downcase)' "$http_body" >/dev/null \
        || fail 'write-acts: filed issue has the wrong key or title'
      jq -e 'has("assignee") and has("route") and .assignee == null and .route == null' "$http_body" >/dev/null \
        || fail "write-acts: filed issue $key has an assignee or a route"
      write_read "/api/v1/issues/$key/artifacts/spec/text"
      jq -er '.markdown | strings' "$http_body" | write_has_text "${texts[file]}" \
        || fail 'write-acts: filed issue has the wrong text'
    elif [[ $name == undo ]]; then
      [[ $link == "$comment_link" ]] || fail 'write-acts: undo does not name the comment'
      [[ $(jq -r '.target // empty' <<<"$write_row_json") == "$comment_act" ]] || fail 'write-acts: undo names another act'
      write_read "/api/v1/comments/$comment_id"
      jq -e '.comment.deleted_at != null and (.comment.body // "") == ""' "$http_body" >/dev/null \
        || fail 'write-acts: undone comment is not marked deleted'
    else
      [[ $(jq -r '.target // empty' <<<"$write_row_json") == "$write_issue" ]] \
        || fail "write-acts: $kind targeted another issue"
      case $name in
        notes|comment) [[ $link == "dispatch://$write_issue/comment/"* ]] || fail "write-acts: invalid $kind link"; id=${link##*/}; path="/api/v1/comments/$id"; field=comment ;;
        ask) [[ $link == "dispatch://$write_issue/ask/"* ]] || fail 'write-acts: invalid ask link'; id=${link##*/}; path="/api/v1/asks/$id"; field=ask ;;
      esac
      [[ $id =~ ^[A-Za-z0-9_-]+$ ]] || fail "write-acts: invalid $kind id"
      jq -er '.text | strings' <<<"$write_row_json" | write_has_text "${texts[$name]}" \
        || fail "write-acts: $kind row has the wrong text"
      write_read "$path"
      jq -e --arg field "$field" --arg id "$id" --arg issue "$write_issue" --arg actor "$write_actor" \
        '.[$field] | .id == $id and .issue_key == $issue and .author.kind == "session" and .author.id == $actor' \
        "$http_body" >/dev/null || fail "write-acts: $kind does not belong to this run's issue and actor"
      [[ $name != ask ]] || write_ask=$id
      jq -er --arg field "$field" '.[$field] | (.body // .question // "") | strings' "$http_body" \
        | write_has_text "${texts[$name]}" \
        || fail "write-acts: $kind read back the wrong text"
      if [[ $name == ask ]]; then
        expected=$(jq -r '.ask.asked_of' "$script")
        jq -e --arg expected "$expected" \
          '(.ask.waiting_on_person // "" | ascii_downcase) == ($expected | ascii_downcase)' "$http_body" >/dev/null \
          || fail 'write-acts: ask_person waits on the wrong person'
      fi
      if [[ $name == comment ]]; then comment_link=$link; comment_id=$id; comment_act=$act; fi
    fi
    pass "write-acts: $kind row $act and $link, read back from Dispatch"
  done
}


# Read one exchange of the recording session, excluding rows of merged sessions.
exchange_record() {
  local data
  data=$(api_get "/api/sessions/$1/voice-record") || unknown "$step: cannot read the voice record"
  jq -ce --arg session "$1" --argjson exchange "$2" \
    '[.[] | select(.session_id == $session and .exchange == $exchange)] | .[0] // {said:[],held:[],uncertain:[]}' \
    <<<"$data" || unknown "$step: invalid voice record"
}

# check_exchange_record SESSION NUMBER MODE [FROM]: exchange NUMBER's voice rows. normal: the first
# read with words of the voice and none pending decides, and one under said passes. control, for
# the pause control: a row under said fails at any read; the record is judged once complete, on a
# read begun after the unit's delivery_settled line after FROM, which it logs once its record queue
# has written and decided every said and heard row of the conversation the pause closed: its own
# line, naming this session and this exchange (delivery_settled_of), not an earlier conversation's.
# A read with no pending row is no such barrier: a later run of the cut answer can still be on its
# way (Sol's fifth review of #274). The check reads only said rows (the record's said, uncertain and
# held lists), which the line covers. A line that says a delivery write was lost leaves the record
# incomplete: UNKNOWN.
check_exchange_record() {
  local session=$1 number=$2 mode=$3 from=${4:-} deadline record said uncertain pending settled=
  deadline=$(($(now_ms) + 30000))
  while :; do
    if [[ $mode == control ]]; then
      settled=$(delivery_settled_of "$session" "$number" "$from") \
        || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    fi
    record=$(exchange_record "$session" "$number") || unknown 'exchange: cannot read the voice record'
    said=$(jq '[.said[]? | select((.text // "") != "")] | length' <<<"$record")
    uncertain=$(jq '[.uncertain[]? | select((.text // "") != "")] | length' <<<"$record")
    pending=$(jq '[.uncertain[]? | select(.pending == true)] | length' <<<"$record")
    if [[ $mode == control ]]; then
      ((said == 0)) || fail 'exchange: words the pause cut are recorded as heard'
      if [[ -n $settled ]]; then
        [[ $settled == complete ]] \
          || unknown "exchange: the unit could not store every delivery row of exchange $number; its record is incomplete"
        ((pending == 0)) || fail "exchange: exchange $number still has pending words once the unit wrote its record"
        ((uncertain > 0)) || unknown 'exchange: the record holds no words of the voice'
        return
      fi
      (($(now_ms) < deadline)) \
        || unknown "exchange: no delivery_settled line for exchange $number within 30 s; the record of the paused conversation may be incomplete"
    elif ((said + uncertain > 0 && pending == 0)); then
      ((said > 0)) || fail 'exchange: the answer was not confirmed heard'
      pass 'exchange: the record confirms voice audio played'
      return
    elif (($(now_ms) >= deadline)); then
      ((pending == 0)) || fail "exchange: exchange $number still has pending words after 30 s"
      unknown 'exchange: the record holds no words of the voice'
    fi
    sleep 0.5
  done
}

# step_exchange: one question on GPT-Live (voice.engine gptlive), the exchange loop's voice. Its
# events: voice_wake at the wake, voice_exchange_started once GPT-Live's session opened or its kept
# session unmuted (which can come before the question ends) and the exchange had its recording
# session, voice_spoken once its first speech in the exchange ended. The chime is timed from the
# wake on the unit's clock, the timing log's wake_heard: a build up to 6e44ac48 sent the voice_wake
# of an exchange that starts its recording session only once that session started, at the
# question's first final transcript, a second or more after the chime (internal/voice/supervisor.go). On
# a build that logs no wake_heard, it is timed from voice_wake.
step_exchange() {
  local wake exchange spoken wake_ms exchange_ms spoken_ms session question_started question_ended question_end_early
  local rc heard_ms from_ms from_name chime_low chime_high chime_len from_low from_high speech_low speech_high first_audio_ms
  start_voice_run "$loopback_mic" "$loopback_speaker" "$voice_on" "$voice_gptlive"
  start_recording "$speaker_capture" "$work_dir/speaker.wav"
  play_clip question "$question"
  question_started=$clip_started
  question_ended=$clip_ended
  question_end_early=$clip_end_early

  wait_for_event voice_wake 1 $((question_ended + event_timeout * 1000)) \
    || fail "voice_wake: none within $event_timeout s of the end of the question$(ws_ended)"
  wake=$event_json
  check_voice_event voice_wake "$wake"
  wake_ms=$event_at
  pass "voice_wake $((wake_ms - question_started)) ms after the question began; session_id $(jq '.session_id' <<<"$wake")"

  wait_for_event voice_exchange_started 1 $((wake_ms + event_timeout * 1000)) \
    || fail "voice_exchange_started: none within $event_timeout s of voice_wake$(ws_ended)"
  exchange=$event_json
  check_voice_event voice_exchange_started "$exchange"
  exchange_ms=$event_at
  session=$(jq -r '.session_id' <<<"$exchange")
  [[ -n $session ]] || fail 'voice_exchange_started: its session_id is empty'
  ((exchange_ms >= wake_ms)) || fail "voice_exchange_started: $((wake_ms - exchange_ms)) ms before voice_wake"
  pass "voice_exchange_started $((exchange_ms - wake_ms)) ms after voice_wake, once GPT-Live's session opened or unmuted and the exchange had its recording session; session_id \"$session\""

  wait_for_event voice_spoken 1 $((exchange_ms + event_timeout * 1000)) \
    || fail "voice_spoken: none within $event_timeout s of voice_exchange_started$(ws_ended)"
  spoken=$event_json
  check_voice_event voice_spoken "$spoken" "$session"
  spoken_ms=$event_at
  pass "voice_spoken $((spoken_ms - exchange_ms)) ms after voice_exchange_started; same session_id"

  # A short tail, then the recording ends and is read: a chime soon after the wake, and speech soon
  # after the end of the question. Each is the first sound from its start on, and its delay lies
  # between two bounds.
  sleep 0.3
  stop_recording
  # By voice_spoken the exchange had its recording session, so the unit has written the timing lines
  # it held for that session, wake_heard among them.
  heard_ms=$(timing_first wake_heard "$question_started" "$never_ms") \
    || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
  if [[ -n $heard_ms ]]; then
    from_ms=$heard_ms from_name=wake_heard
    note "voice_wake came $((wake_ms - heard_ms)) ms after the timing log's wake_heard, from which the chime is timed"
  else
    from_ms=$wake_ms from_name=voice_wake
    note 'the timing log holds no wake_heard for the question, so the chime is timed from voice_wake'
  fi
  analyse_recording "$loopback_threshold_db"
  ((${#sound_on[@]} > 0)) \
    || unknown "speaker recording: no sound at all, though voice_spoken came: it could not hear the speaker"
  onset_between $((from_ms - lead_ms)) $((from_ms - lead_ms)) "$never_ms"
  rc=$?
  if ((rc == 1)); then
    ((from_ms + chime_ms <= recording_end_early)) \
      || unknown "chime: no sound in the speaker recording after $from_name, which shows every sound only up to $((recording_end_early - from_ms)) ms after it, less than $chime_ms ms"
    fail "chime: no sound in the speaker recording after $from_name"
  fi
  chime_low=$onset_low
  chime_high=$never_ms
  ((rc == 0)) && chime_high=$onset_high
  chime_len=${sound_len[${found_sound:-$maybe_sound}]}
  ((chime_low - from_ms <= chime_ms)) || fail "chime: no earlier than $((chime_low - from_ms)) ms after $from_name, more than $chime_ms ms"
  chime_low=$((chime_low - from_ms))
  ((chime_high < never_ms)) && chime_high=$((chime_high - from_ms))
  ((chime_high <= chime_ms)) || undecided "chime: its delay after $from_name" "$chime_low" "$chime_high" "$chime_ms"
  [[ $maybe_sound == "$found_sound" ]] || unknown 'chime: the recording cannot identify which sound is the wake'
  # A detector sound longer than the wake PCM may include speech. Its onset and the onset of
  # anything merged with it cannot be separated from this recording.
  ((chime_len <= wake_pcm_us)) || unknown 'chime and speech cannot be separated in the speaker recording'
  first_audio_ms=$(timing_first first_audio "$question_started" "$never_ms") \
    || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
  if [[ -z $first_audio_ms ]]; then
    note 'the timing log holds no first_audio for the question; speech wholly inside the chime cannot be seen'
  elif ((first_audio_ms <= sound_on[${found_sound:-$maybe_sound}] + wake_pcm_us / 1000)); then
    unknown 'chime and speech cannot be separated: first_audio may overlap the wake sound'
  fi
  # Search from the chime sound's end, rather than a fixed 400 ms after its onset: speech can
  # begin as soon as the chime has ended. The end is bounded on the recording's clock.
  from_low=${sound_off_early[${found_sound:-$maybe_sound}]}
  from_high=${sound_off[${found_sound:-$maybe_sound}]}
  onset_between "$from_low" "$from_high" "$never_ms"
  rc=$?
  if ((rc == 1)); then
    ((question_ended + speech_ms <= recording_end_early)) \
      || unknown "speech: no sound in the speaker recording after the chime, which shows every sound only up to $((recording_end_early - question_ended)) ms after the end of the question, less than $speech_ms ms"
    fail 'speech: no sound in the speaker recording after the chime'
  fi
  # The question ended between question_end_early and question_ended: the delay is no less than the
  # onset's early bound less the latest end, and no more than its late bound less the earliest.
  speech_low=$((onset_low - question_ended))
  speech_high=$never_ms
  ((rc == 0)) && speech_high=$((onset_high - question_end_early))
  ((speech_low <= speech_ms)) || fail "speech: no earlier than $speech_low ms after the end of the question, more than $speech_ms ms"
  ((speech_high <= speech_ms)) || undecided 'speech: its delay after the end of the question' "$speech_low" "$speech_high" "$speech_ms"
  pass "chime $chime_high ms after $from_name (no earlier than $chime_low ms); the sound lasts $((chime_len / 1000)) ms"
  pass "speech $speech_high ms after the end of the question (no earlier than $speech_low ms)"
  check_exchange_record "$session" 1 normal
  wait_for_timing exchange_end "$exchange_ms" "$(($(now_ms) + event_timeout * 1000))" \
    || unknown 'exchange: no exchange_end before the control'
  start_recording "$speaker_capture" "$work_dir/control.wav"
  python3 -c "$mono_py" watch-onset "$recording" "$sample_rate" "$anchors_file" "$ws_capture" "${capture_residency_us:-}" "$event_timeout" "$api/api/pause" \
    >"$work_dir/control-watch.out" 2>"$work_dir/control-watch.err" &
  watcher_pid=$!
  local first stop second_wake
  play_clip control "$second_question"
  wait_for_event voice_wake 2 "$(($(now_ms) + event_timeout * 1000))" \
    || unknown 'exchange: no second voice_wake'
  second_wake=$(mono_ms "$event_json")
  wait "$watcher_pid" || unknown 'exchange: could not pause at the answer onset'
  watcher_pid=
  stop_recording
  wait_for_timing first_audio "$second_wake" "$(($(now_ms) + event_timeout * 1000))" \
    || unknown 'exchange: no first_audio for the control'
  first=$timing_at
  wait_for_timing stop "$first" "$(($(now_ms) + event_timeout * 1000))" \
    || unknown 'exchange: no stop for the control'
  stop=$timing_at
  ((stop - first <= 700)) \
    || unknown 'exchange: the pause came too late to cut every word before its window could close'
  check_exchange_record "$session" 2 control "$stop"
  pass 'exchange: the pause control recorded no cut words as heard'
}

# The late answer is the held row of the question's exchange, exchange 1 of the recording session the
# question begins. Its voice_answer_ready names only that session. Each ready announces a held row
# or an agent's reply, which the record lists, stored before its ready is sent: when the session's
# record holds no reply and no held row of another exchange, every ready of the session is the
# answer's. No ready is matched to a row by when it came or when the record was read (Sol's third
# review of #274). One question per run: a second question in the same session could meet the
# first one's answer, still to come after its deadline.
step_late_answer() {
  local start session end ready times deadline by began data others record row id go_end rc wake chime spoken_count
  start_voice_run "$loopback_mic" "$loopback_speaker" "$voice_on" "$voice_gptlive"
  start_recording "$speaker_capture" "$work_dir/speaker.wav"
  start=$(now_ms)
  play_clip question "$question"
  deadline=$(($(now_ms) + answer_timeout * 1000))
  wait_for_event voice_exchange_started 1 "$deadline" || fail 'late-answer: no voice exchange'
  session=$(jq -r '.session_id // empty' <<<"$event_json")
  [[ -n $session ]] || unknown 'late-answer: exchange has no session'
  wait_for_timing exchange_end "$start" "$deadline" || unknown 'late-answer: no exchange_end'
  end=$timing_at
  # An acknowledgement inside the exchange is not the answer, which can still come late and be held.
  # Once the held row is there, its ready has event_timeout to follow. The step decides only on reads
  # begun at or after the time it waits until: a record response begun before it, which can take
  # seconds, may come back empty after the answer was stored and announced (Sol's fourth review of
  # #274).
  row= ready= by=$deadline
  while :; do
    began=$(now_ms)
    if [[ -z $row ]]; then
      record=$(exchange_record "$session" 1) || unknown 'late-answer: cannot read the voice record'
      row=$(jq -c '[.held[]? | select(.held == true and (.text // "") != "")][0] // empty' <<<"$record")
      if [[ -n $row ]]; then
        by=$(($(now_ms) + event_timeout * 1000))
        ((by > deadline)) || by=$deadline
      fi
    fi
    times=$(ws_session_times voice_answer_ready "$session")
    [[ $times != *none* ]] || unknown 'late-answer: voice_answer_ready has no monotonic time'
    ready=$(sort -n <<<"$times" | awk 'NF { print; exit }')
    [[ -n $row && -n $ready ]] && break
    ((began < by)) || break
    (($(now_ms) >= by)) || sleep 0.25
  done
  if [[ -z $row ]]; then
    [[ -z $(ws_after voice_spoken "$start" "$end") ]] \
      || unknown "late-answer: the backend answered inside the exchange and held no answer within $answer_timeout s; run the step again"
    [[ -n $ready ]] || fail 'late-answer: no voice_answer_ready and no held answer in the record'
    fail 'late-answer: no held answer in the record'
  fi
  [[ -n $ready ]] || fail "late-answer: no voice_answer_ready within $event_timeout s of the held answer"
  # Read after the first ready came: what it announces is in the record.
  data=$(api_get "/api/sessions/$session/voice-record") || unknown 'late-answer: cannot read the voice record'
  others=$(jq --arg session "$session" \
    '[.[] | select(.session_id == $session) | (select(.exchange != 1) | .held[]?), .replies[]?, (.messages[]? | .replies[]?)] | length' \
    <<<"$data") || unknown 'late-answer: invalid voice record'
  ((others == 0)) \
    || unknown "late-answer: the session holds held results besides the answer (agent replies or another exchange's words: $others); their voice_answer_ready cannot be told from the answer's"
  ((ready > end)) || fail 'late-answer: voice_answer_ready did not follow exchange_end'
  note "late-answer: voice_answer_ready $((ready - end)) ms after exchange_end"
  id=$(jq -r '.id' <<<"$row")
  spoken_count=$(ws_count voice_spoken)
  play_clip go-ahead "$go_ahead"
  go_end=$clip_ended
  wait_for_event voice_wake 2 "$(($(now_ms) + event_timeout * 1000))" \
    || fail 'late-answer: no wake for go-ahead'
  wake=$(mono_ms "$event_json")
  whole_number "$wake" || unknown 'late-answer: go-ahead wake has no monotonic time'
  wait_for_event voice_spoken "$((spoken_count + 1))" "$(($(now_ms) + event_timeout * 1000))" \
    || fail 'late-answer: no speech after go-ahead'
  sleep 0.3
  stop_recording
  analyse_recording "$loopback_threshold_db"
  onset_between "$((wake - lead_ms))" "$((wake - lead_ms))" "$never_ms"
  (( $? == 0 )) || unknown 'late-answer: cannot identify the go-ahead wake sound'
  chime=$onset_high
  onset_between "$((chime + sound_max_ms))" "$((chime + sound_max_ms))" "$never_ms"
  rc=$?
  ((rc == 0 && onset_low >= go_end)) || unknown 'late-answer: cannot identify a voice sound after go-ahead'
  api_post /api/pause >/dev/null || fail 'late-answer: POST /api/pause failed'
  deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    record=$(exchange_record "$session" 1) || unknown 'late-answer: cannot read the voice record'
    jq -e --argjson id "$id" 'any(.said[]?; .id == $id)' <<<"$record" >/dev/null \
      && fail 'late-answer: held words were recorded as said after the session ended'
    jq -e --argjson id "$id" 'any(.held[]?; .id == $id and .held == false)' <<<"$record" >/dev/null && break
    (($(now_ms) < deadline)) || fail 'late-answer: held row did not clear its held flag after session end'
    sleep 0.5
  done
  pass 'late-answer: the answer was held, spoken after go-ahead, and remains held after session end'
}

# ---- wake-text: what each wake told the voice (c-wake-pi) ----

# At each wake that told its voice, the unit writes one wake_told line to its timing log: which
# voice it told (gptlive or dgagent), which text it sent (held, or nothing-held when none is held)
# and how many results were held. It holds no word of the room, and a wake that could not tell its
# voice writes none (internal/voice/supervisor.go, wakeToldLocked; README, "wake_told"). The step
# runs one recorder session for each of the three states c-wake names, on GPT-Live, and reads in
# each the line of the wake it set up. A wake that came and wrote no line fails, also where the
# journal holds no timing line at all: the build this step checks writes one for each telling, so
# an empty read is no excuse. The one exception stays UNKNOWN: the unit's journal dropped lines
# ("voice: journal dropped", which it writes when 1,024 lines wait), so the line may be among them.
#
# It reads the record through the session's page (GET /api/sessions/ID/voice-record,
# internal/server/voice_record.go, voiceExchanges), which puts a word of the voice under held, with
# held true, once its delivery is decided held; under uncertain, with pending true and held false,
# while that delivery is undecided, whatever the record's own held column holds; and under uncertain
# without pending once it was left unknown. So the words of a late answer still undecided are read
# under uncertain and pending, never under held. GPT-Live decides a word only once its stream has had
# 2 s with no audio and no text (internal/voice/loop_held_undecided_gptlive_test.go), so a long
# answer still arriving is undecided.
#
# The cut state's line must still say held and count the late answer. The wake tells its voice what
# one read of the record holds (tellHeldLocked), and counts what it told: the held results of that
# read (internal/storage, HeldResultTexts). A row is a held result when the record's own held column
# is set, whatever its delivery (HeldResult): the voice sets it on every word it said while its
# audio was held, before that delivery is decided too. So the undecided late answer, which the page
# shows under uncertain with held false, is one held result to the wake, which tells it and writes
# held, and the cut leaves it held.
#
# The rows of one speech of one exchange are one held result (HeldResults), and the page's view says
# of no row which speech it is of (voiceWordsView); no line of the timing log gives the speeches of a
# held answer either, since speech is logged only for audio the speaker played. The step asks one
# question in each session, and in held and cut goes on only where the voice said nothing inside the
# exchange, so every word of the session's first exchange is the one late answer's, decided or not.
# The voice can give that answer as several speeches, each a result of its own, so the count a right
# wake gives is from 1 to the rows of words: 1 passes, a larger count the rows allow is UNKNOWN, and
# 0, more than the rows or no count fails. In the new session of nothing-held the count must be 0. A
# held result the step did not set up is UNKNOWN, as it is for late-answer. So is a state the step
# could not set up: no late answer came, or a part of it was decided before the wake that must cut it
# had read the record.
#
# The line counts from the start of the clip that woke the voice, not from the voice_wake event: the
# hub stamps voice_wake as it broadcasts it (internal/server/hub.go), which the loop queues behind
# whatever its effects queue runs then (internal/voice/supervisor.go, notifyLocked), while the unit
# stamps wake_told as the telling ends, on another goroutine (tellHeldLocked, wakeToldLocked).
# Nothing orders the two, so a right unit can stamp the line first. The wake comes after its clip
# began, and in held and cut the question's own line is older than the go-ahead's clip, since its
# answer had come before it. A second wake since the clip began would leave no line that can be read
# as this wake's, so it is UNKNOWN.
#
# Each resume is a test span (resume_path), so the three sessions are test sessions: their words
# never leave the unit, and the step's exit deletes them (wake_text_cleanup), as write-acts does.

# wake_record SESSION: one read of SESSION's voice record, begun when it is called:
# "WORDS OTHERS HELD PENDING LEFT IDS". Of the session's first exchange, WORDS is how many rows hold
# words of the voice (said, held or uncertain), HELD how many stand under held and are held still,
# PENDING how many stand under uncertain and are pending still, LEFT how many stand under uncertain
# and were left unknown, and IDS the pending rows' ids as a JSON list, or "none" where one of them
# has no id to read it again by. OTHERS is how many held results the step did not set up: another
# exchange's held words, an agent's reply, or a reply to a message, as step_late_answer's others
# counts them. What another exchange heard is left out: the wake of the held and cut states opens an
# exchange of its own, in which the voice says the answer it was holding.
wake_record() {
  local data
  data=$(api_get "/api/sessions/$1/voice-record") || return 1
  jq -r --arg session "$1" '
    [.[] | select(.session_id == $session)] as $mine
    | [$mine[] | select(.exchange == 1)] as $first
    | [$first[] | (.said[]?, .held[]?, .uncertain[]?) | select((.text // "") | test("\\S"))] as $words
    | [$first[] | .held[]? | select(.held == true and ((.text // "") | test("\\S")))] as $held
    | [$first[] | .uncertain[]? | select(((.text // "") | test("\\S")) and .pending == true)] as $pending
    | [$first[] | .uncertain[]? | select(((.text // "") | test("\\S")) and .pending != true)] as $left
    | [$mine[] | (select(.exchange != 1) | .held[]?), .replies[]?, (.messages[]? | .replies[]?)] as $others
    | [$pending[] | .id | numbers] as $ids
    | [($words | length), ($others | length), ($held | length), ($pending | length), ($left | length),
       (if ($ids | length) == ($pending | length) then ($ids | tojson) else "none" end)]
    | join(" ")' <<<"$data"
}

# wake_pending SESSION IDS: one read of SESSION's record, begun when it is called: "pending" where
# every row of IDS is in the first exchange still and all of that exchange's words of the voice stand
# under uncertain and pending, "decided" where one of those words does not, whether IDS names it or it
# came since, and "gone" where a row of IDS is no longer there at all.
wake_pending() {
  local data
  data=$(api_get "/api/sessions/$1/voice-record") || return 1
  jq -r --arg session "$1" --argjson ids "$2" '
    [.[] | select(.session_id == $session and .exchange == 1)] as $first
    | [$first[] | (.said[]?, .held[]?, .uncertain[]?) | .id] as $there
    | [$first[] | (.said[]?, .held[]?, (.uncertain[]? | select(.pending != true)))
       | select((.text // "") | test("\\S"))] as $decided
    | if $ids == [] or $ids - $there != [] then "gone"
      elif $decided == [] then "pending"
      else "decided" end' <<<"$data"
}

# wake_told_lines SESSION FROM_MS: each wake_told line of SESSION whose time on the driver's clock is
# FROM or later, one a line, as "VOICE TEXT HELD": "none" stands for a field the line does not hold,
# and HELD is "none" where its count is missing or is no number, so that no line reads as a count of
# 0 it never gave. A line with no time of its own belongs to no wake the driver can name and is left
# out, so a wake whose only line has none fails as one that wrote none.
wake_told_lines() {
  timing_records 'voice timing' | jq -r --arg session "$1" --argjson from "$2" \
    'select(.event == "wake_told" and (.session_id // "") == $session
       and ((((.at_mono_ns | tonumber?) // -1000000) / 1000000) | floor) >= $from)
     | [((.voice // "none") | tostring), ((.text // "none") | tostring),
        (if (.held | type) == "number" then (.held | tostring) else "none" end)] | join(" ")'
}

# wake_text_told STATE SESSION FROM_MS: wait, up to the event timeout, for a line of SESSION at FROM_MS
# or later; set told_lines to every such line, once one is there. No line fails, never UNKNOWN, also
# where the journal holds no timing line at all: this build writes one for each wake that told its
# voice. A journal that dropped lines is UNKNOWN, from wake_told_lines.
told_lines=
wake_text_told() {
  local deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    told_lines=$(wake_told_lines "$2" "$3") \
      || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    [[ -z $told_lines ]] || return 0
    (($(now_ms) < deadline)) \
      || fail "$step $1: the wake came and wrote no line of what it told its voice within $event_timeout s"
    sleep 0.2
  done
}

# wake_text_ended: wait, up to the event timeout, until the unit holds no recording session. The
# pause ends the state's session and the unit may still be saving its recording; that the next
# state's question opened a session of its own is the state's own check (wake_text_session).
wake_text_ended() {
  local deadline=$(($(now_ms) + event_timeout * 1000)) status_json
  while :; do
    if status_json=$(api_status 2>/dev/null) \
      && jq -e '(.active_session_id // "") == ""' >/dev/null <<<"$status_json"; then
      return 0
    fi
    (($(now_ms) < deadline)) || return 1
    sleep 0.2
  done
}

# The recorder session of the state before this one: each state needs a session of its own.
wake_text_session=
# Every session a state named, which the exit deletes (wake_text_cleanup).
wake_text_sessions=()

# wake_text_state STATE TEXT HELD: one recorder session in STATE, whose wake must have told the
# voice TEXT with HELD results: 0, or 1 for the one late answer the step sets up. It leaves the unit
# paused with that session ended.
wake_text_state() {
  local state=$1 want_text=$2 want_held=$3
  local start session end deadline by began wakes exchanges from record still
  local words others held pending left ids lines told_count voice text told_held
  wakes=$(ws_count voice_wake)
  exchanges=$(ws_count voice_exchange_started)
  start=$(now_ms)
  play_clip "$step $state question" "$question"
  # The wake of nothing-held is the question's: its line counts from the start of this clip.
  from=$clip_started
  deadline=$(($(now_ms) + answer_timeout * 1000))
  wait_for_event voice_exchange_started $((exchanges + 1)) "$(($(now_ms) + event_timeout * 1000))" \
    || fail "$step $state: no voice exchange for the question"
  session=$(jq -r '.session_id // empty' <<<"$event_json")
  [[ -n $session ]] || unknown "$step $state: the exchange has no session"
  [[ $session != "$wake_text_session" ]] \
    || unknown "$step $state: the question went on in the recorder session of the state before it, which the pause ended; each state needs a session of its own"
  wake_text_session=$session
  wake_text_sessions+=("$session")
  wait_for_event voice_wake $((wakes + 1)) "$(($(now_ms) + event_timeout * 1000))" \
    || fail "$step $state: no wake for the question"
  if [[ $state != nothing-held ]]; then
    wait_for_timing exchange_end "$start" "$deadline" || unknown "$step $state: no exchange_end within $answer_timeout s"
    end=$timing_at
    # As step_late_answer: what the room heard inside the exchange is no held result, and its words
    # would stand in the first exchange beside the late answer's.
    [[ -z $(ws_after voice_spoken "$start" "$end") ]] \
      || unknown "$step $state: the backend answered inside the exchange, so its words are no late answer; run the step again"
    by=$deadline
    while :; do
      began=$(now_ms)
      record=$(wake_record "$session") || unknown "$step $state: cannot read the voice record"
      read -r words others held pending left ids <<<"$record"
      if [[ $state == cut ]]; then
        # A wake that tells only the decided words writes the line of a wake that tells them all, so no
        # row of the answer may be decided.
        ((pending == words)) \
          || unknown "$step $state: the first read that held the late answer had its delivery decided in $((words - pending)) of its $words rows of words, so no wake can be shown to cut it; run the step again"
        ((pending == 0)) || break
      elif ((held > 0 && pending == 0 && left == 0)); then
        break
      fi
      ((began < by)) \
        || unknown "$step $state: no late answer in the state's own form in the record within $answer_timeout s; run the step again"
      sleep 0.25
    done
    [[ $state != cut || $ids != none ]] \
      || unknown "$step $state: a pending row of the record holds no id, so the step cannot read it again after the wake"
    wakes=$(ws_count voice_wake)
    play_clip "$step $state go-ahead" "$go_ahead"
    # The wake of held and cut is the go-ahead's: its line counts from the start of this clip, after
    # the question's own line.
    from=$clip_started
    wait_for_event voice_wake $((wakes + 1)) "$(($(now_ms) + event_timeout * 1000))" \
      || fail "$step $state: no wake for the go-ahead"
    if [[ $state == cut ]]; then
      # The cut state counts only where the answer was undecided when the wake read the record. The
      # unit sends voice_wake before that read and writes the line after it, so this read waits for the
      # line, and must hold all of the answer under uncertain and pending still.
      wake_text_told "$state" "$session" "$from"
      still=$(wake_pending "$session" "$ids") || unknown "$step $state: cannot read the voice record"
      [[ $still == pending ]] \
        || unknown "$step $state: the first read begun after the wake's line found the late answer $still, not pending, so the wake cannot be shown to have cut it; run the step again"
    fi
  fi
  # What the record must hold for the state: no word of the voice in the new session, and no held
  # result the step did not set up. The record only gains rows, so a read begun after the wake that
  # holds no word of the voice shows that the wake found none; in held and cut the wait above saw the
  # late answer's words before the wake, so this read holds them too.
  record=$(wake_record "$session") || unknown "$step $state: cannot read the voice record"
  read -r words others held pending left ids <<<"$record"
  ((others == 0)) \
    || unknown "$step $state: the session holds $others held results the step did not set up (another exchange's held words, or an agent's reply); run the step again"
  if ((want_held == 0)); then
    ((words == 0)) \
      || unknown "$step $state: the record holds words of the voice in a session whose wake must find none; run the step again"
  fi
  wake_text_told "$state" "$session" "$from"
  # The pause ends the state's recorder session, after which no wake of it can write a line, so the
  # step counts the wakes since the clip and their lines here.
  api_post /api/pause >/dev/null || fail "$step $state: POST /api/pause failed"
  wake_text_ended || note "$step $state: the unit still holds a recording session $event_timeout s after the pause"
  wakes=$(($(ws_count voice_wake) - wakes))
  ((wakes == 1)) \
    || unknown "$step $state: $wakes wakes came since the clip began, so no line can be read as this wake's; run the step again"
  lines=$(wake_told_lines "$session" "$from") \
    || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
  told_count=$(awk 'NF' <<<"$lines" | wc -l)
  ((told_count == 1)) || fail "$step $state: the wake wrote $told_count lines of what it told its voice, not one"
  read -r voice text told_held <<<"$lines"
  [[ $voice == gptlive ]] || fail "$step $state: the wake's line names the voice $voice, not gptlive"
  [[ $text == "$want_text" ]] || fail "$step $state: the wake's line says $text, not $want_text"
  whole_number "$told_held" || fail "$step $state: the wake's line gives no count of held results"
  if ((want_held == 0)); then
    ((told_held == 0)) || fail "$step $state: the wake's line says $told_held held results, not 0"
    pass "$step $state: the wake told $voice $text with the count 0, and the record holds no word of the voice"
    return
  fi
  ((told_held > 0)) || fail "$step $state: the wake's line says 0 held results, where the one late answer waits"
  ((told_held <= words)) \
    || fail "$step $state: the wake's line says $told_held held results, more than the record's rows of words ($words)"
  # The voice may have given the late answer as that many speeches, each a held result, and the
  # record does not say which speech a row is of.
  ((told_held == 1)) \
    || unknown "$step $state: the wake's line says $told_held held results, which the $words rows of words in the record allow: the late answer may have been that many speeches, and the record does not show it; run the step again"
  pass "$step $state: the wake told $voice $text with the count 1, the one late answer the step set up"
}

# wake_text_precondition: before any change, that the unit offers test sessions (test_session on
# POST /api/resume in GET /api/openapi.json). A build without them takes the flag as a plain resume,
# whose sessions, and the room's words in them, leave the unit.
wake_text_precondition() {
  local spec
  spec=$(api_get /api/openapi.json) || refuse "cannot read the unit's API description (GET /api/openapi.json)"
  jq -e '.paths["/api/resume"].post.parameters // [] | any(.name == "test_session")' >/dev/null <<<"$spec" \
    || refuse "this unit's build has no test sessions (GET /api/openapi.json lists no test_session on POST /api/resume): its sessions would leave the unit; install a release that has them"
}

# step_wake_text: the three states of c-wake, each in a recorder session of its own: a wake that
# finds nothing held, one that finds an answer held and decided, and one that cuts an answer still
# undecided.
step_wake_text() {
  resume_path='/api/resume?test_session=true'
  start_voice_run "$loopback_mic" "$loopback_speaker" "$voice_on" "$voice_gptlive"
  check_timing_log
  wake_text_state nothing-held nothing-held 0
  resume_capture "$step held: "
  wake_text_state held held 1
  resume_capture "$step cut: "
  wake_text_state cut held 1
}

# wake_text_cleanup: the exit of wake-text, once the run changed the unit. It pauses capture, which
# ends a session a state left open, and deletes each test session of the run: each a state named,
# and each other one session_started named on /ws, since a state can end before it names its own.
# A session the unit does not mark a test session it names and leaves: a person's resume opened it,
# and it is not the step's. It returns 1 when a session it should delete remains.
# shellcheck disable=SC2329 # The EXIT trap calls it.
wake_text_cleanup() {
  local result=0 id ids=()
  local -A seen=()
  [[ $changed == true ]] || return 0
  if ! api_post /api/pause >/dev/null 2>&1; then
    printf 'FAIL: %s: cleanup: POST /api/pause failed, so the sessions of the run were not deleted: %s\n' "$step" "${wake_text_sessions[*]:-none named}"
    return 1
  fi
  ids=("${wake_text_sessions[@]}")
  if [[ -n ${ws_capture:-} && -s $ws_capture ]]; then
    mapfile -t -O "${#ids[@]}" ids < <(jq -r -n 'inputs | select(type == "object" and .type == "session_started") | .session_id | strings' "$ws_capture" 2>/dev/null)
  fi
  for id in "${ids[@]}"; do
    [[ -n $id && -z ${seen[$id]+x} ]] || continue
    seen[$id]=1
    if [[ ! $id =~ ^[A-Za-z0-9_-]+$ ]]; then
      printf 'FAIL: %s: cleanup: /ws named a session with an invalid id; nothing was deleted for it\n' "$step"
      result=1
      continue
    fi
    http_get "$api/api/sessions/$id"
    if [[ $http_code == 404 ]]; then
      continue
    elif [[ $http_code != 200 ]]; then
      printf 'FAIL: %s: cleanup: GET /api/sessions/%s answered %s; delete it by hand: curl --request DELETE %s/api/sessions/%s\n' "$step" "$id" "${http_code:-nothing}" "$api" "$id"
      result=1
    elif ! jq -e '.session.test_session == true' "$http_body" >/dev/null 2>&1; then
      note "$step: cleanup: left session $id on the unit: it is no test session, so a person's resume opened it, not the step"
    elif delete_session "$id"; then
      pass "$step: cleanup: deleted test session $id"
    else
      printf 'FAIL: %s: cleanup: %s\n' "$step" "$delete_says"
      result=1
    fi
  done
  return "$result"
}

# ---- follow-up: the voice's first audio and its exchange's 10 s window ----

# The voice's loud level: a 20 ms frame is loud when it peaks at 1000 of 32767 or more (-30.3 dBFS),
# the level at which a GPT-Live speech opens, and from whose last loud frame the exchange's 10 s quiet
# window counts. A frame is loud when a sample in it is, so the step reads each sound from its first
# sample of that magnitude to one past its last (mono_py loud). The other steps' -50 dBFS level would
# move the voice's last word late: GPT-Live's quiet frames, of peaks near 100, come up to 1.9 s after
# its last loud frame.
readonly loud_magnitude=1000
# The voice's last word ends a loud sound followed by this long with no loud sample: a pause inside one
# GPT-Live answer can outlast 2 s, as run 1's 4,060 ms pause inside answer q18 did
# (voice-debug/s2-0m/run-20261214-2100/report.txt); D21 keeps the speech's Z at 2 s and raises this.
readonly last_word_quiet_ms=5000
# A 7 s round whose follow-up began more than this after the last word's early bound: the step found the
# voice's last word too late to play the follow-up 7 s after it (D21).
readonly follow_up_late_ms=8500
# Each round plays the follow-up this long after the voice's last word: inside the exchange's 10 s
# window, then after it, twice each.
readonly follow_up_gaps=(7000 11000 7000 11000)
# An 11 s round listens this long after its follow-up ends for an answer, and each round waits at most
# this long after the voice's last word for the exchange to end, before the next question.
readonly follow_up_listen_ms=15000
# On a build that logs exchange_end, its time after the voice's last word, and first_audio's after the
# onset of the answer, must lie within these.
readonly window_min_ms=9500 window_max_ms=10500
readonly lead_min_ms=-500 lead_max_ms=100
# The recording is read every this many seconds while it records.
readonly poll_seconds=0.25

# sleep_until MS: wait, in the driver's own shell, until its clock reads MS.
sleep_until() {
  local left
  left=$(($1 - $(now_ms)))
  ((left > 0)) || return 0
  sleep "$((left / 1000)).$(printf '%03d' $((left % 1000)))"
}

# ws_times TYPE: the time on now_ms's clock (at_mono_ns) of each /ws message of TYPE so far in this unit
# run, in order, one a line; a message without one is left out. jq prints each as it reads it, so a
# message still arriving ends the list without hiding the ones before it.
ws_times() {
  jq -r -n --arg type "$1" 'inputs | select(type == "object" and .type == $type) | (.at_mono_ns | numbers) / 1000000 | floor' \
    "$ws_capture" 2>/dev/null
}

# ws_after TYPE FROM_MS TO_MS: the time of the first /ws message of TYPE in [FROM, TO], or nothing.
ws_after() {
  ws_times "$1" | awk -v from="$2" -v to="$3" '$1 >= from && $1 <= to { print; exit }'
}

# ws_session_times TYPE SESSION: as ws_times, for the /ws messages of TYPE that name the recording
# session SESSION; a message without a monotonic time prints "none".
ws_session_times() {
  jq -r -n --arg type "$1" --arg session "$2" \
    'inputs | select(type == "object" and .type == $type and .session_id == $session)
      | if (.at_mono_ns | type) == "number" then .at_mono_ns / 1000000 | floor else "none" end' \
    "$ws_capture" 2>/dev/null
}

# place_before MS: a place in the recording a second or more before the time MS on the driver's clock,
# from its start: what the recording holds from there holds every sound that starts at MS or later.
place_before() {
  local place=$((($1 * 1000 - recording_started) * sample_rate / 1000000 - sample_rate))
  printf '%s\n' $((place > 0 ? place : 0))
}

# live_sounds FROM: read the recording while it records, at the loud level, from its sample FROM to the
# bytes the sampler's last anchor found, so that an anchor bounds every time: sound_on to sound_until,
# recording_end_early and recording_samples, as analyse_recording sets them. The early bounds come from
# the recording's start alone: these reads only time the step's clips and waits, which take late
# bounds, and every verdict comes from the whole recording once it ends. It returns 1 while no sample
# from FROM on is bounded.
live_sounds() {
  local bytes analysis
  bytes=$(awk 'NF >= 2 { b = $2 } END { print b + 0 }' "$anchors_file" 2>/dev/null) || bytes=0
  (((bytes - wav_header_bytes) / sample_bytes > $1)) || return 1
  analysis=$(python3 -c "$mono_py" loud "$recording" "$sample_rate" "$loud_magnitude" "$silence_seconds" "$1" \
    $(((bytes - wav_header_bytes) / sample_bytes)) 2>"$work_dir/sounds.err") \
    || unknown "recording: cannot read the sounds of $recording while it records: $(tail -n 3 "$work_dir/sounds.err" | tr '\n' ' ')"
  sound_times "$analysis" ''
}

# answer_from WAKE_MS END_LOW END_HIGH: where an answer to a question can start, from the sounds read:
# at or after the question's end, a time in [END_LOW, END_HIGH], and, when a sound starts within
# chime_ms of the wake (WAKE_MS, less lead_ms: the timing log's wake_heard, or voice_wake), which is
# the chime, after its end. answer_low and answer_high bound it. chime_identified is true only when
# the same first sound is certainly within the chime window and no longer than the 240 ms wake PCM;
# a missing or ambiguous chime, or speech merged into it, cannot identify the voice's first sound.
answer_low=
answer_high=
chime_identified=false
answer_from() {
  answer_low=$2
  answer_high=$3
  chime_identified=false
  onset_between $(($1 - lead_ms)) $(($1 - lead_ms)) $(($1 + chime_ms))
  case $? in
    0) [[ $maybe_sound != "$found_sound" ]] || ((sound_len[found_sound] > wake_pcm_us)) || chime_identified=true ;;
    2) onset_high=${sound_on[maybe_sound]} ;;
    *) return 0 ;;
  esac
  if [[ $chime_identified == true ]]; then
    ((sound_off_early[found_sound] > answer_low)) && answer_low=${sound_off_early[found_sound]}
    ((sound_off[found_sound] > answer_high)) && answer_high=${sound_off[found_sound]}
  fi
  return 0
}

# last_word FIRST: set word_sound to the first sound from sound FIRST on that last_word_quiet_ms with
# no loud sample follows, before the next sound or the end of what was read (recording_samples): the
# sound that ends the voice's last word. It fails when no sound does yet.
word_sound=
last_word() {
  local i next quiet=$((last_word_quiet_ms * sample_rate / 1000))
  word_sound=
  for ((i = $1; i < ${#sound_on[@]}; i++)); do
    next=$recording_samples
    ((i + 1 < ${#sound_on[@]})) && next=${sound_at[i + 1]}
    if ((next - sound_until[i] >= quiet)); then
      word_sound=$i
      return 0
    fi
  done
  return 1
}

# await_voice WAKE_FROM FROM_LOW FROM_HIGH UNTIL_MS: read the recording every poll_seconds while it
# records, from a second before FROM_LOW, until the voice speaks at or after FROM, a time in [FROM_LOW,
# FROM_HIGH], and then goes quiet for last_word_quiet_ms: heard_low and heard_high then bound the end
# of its last word, and it returns 0. With WAKE_FROM, a question's start, the voice speaks after the
# chime of the first wake from then on, when one has come (answer_from): its time is the timing log's
# wake_heard, read once /ws has a voice_wake, which a build up to 6e44ac48 sent a second after the
# chime (follow_up_round), or the voice_wake's own when the log holds no wake_heard yet: the unit
# writes an exchange's timing lines only once the exchange has its recording session. An exchange
# still open hears a question with no wake and no chime. It does not wait for voice_spoken, which a
# build can send at a gap in a word, or never. It returns 1 when no loud sound has started by
# UNTIL_MS, as the recording shows once it holds every sound up to then, and 3 when the voice spoke
# and did not go quiet within answer_timeout of FROM.
heard_low=
heard_high=
await_voice() {
  local start rc=1 wake=''
  start=$(place_before "$2")
  while :; do
    rc=1
    if live_sounds "$start"; then
      if [[ -n $1 && -z $wake && -n $(ws_after voice_wake "$1" "$never_ms") ]]; then
        wake=$(timing_first wake_heard "$1" "$never_ms") \
          || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
        [[ -n $wake ]] || wake=$(ws_after voice_wake "$1" "$never_ms")
      fi
      if [[ -n $wake ]]; then answer_from "$wake" "$2" "$3"; else answer_low=$2 answer_high=$3; fi
      onset_between "$answer_low" "$answer_high" "$never_ms"
      rc=$?
      if ((rc != 1)); then
        if last_word "$maybe_sound"; then
          heard_low=${sound_off_early[word_sound]}
          heard_high=${sound_off[word_sound]}
          return 0
        fi
        (($(now_ms) < $3 + answer_timeout * 1000)) || return 3
      elif ((recording_end_early >= $4)); then
        return 1
      fi
    fi
    if ((rc == 1 && $(now_ms) >= $4 + event_timeout * 1000)); then
      unknown "recording: $recording shows the speaker only up to $((recording_end_early - $4)) ms from a time it should have reached $((event_timeout * 1000)) ms ago: its sampler writes no anchor"
    fi
    sleep "$poll_seconds"
  done
}

# await_exchange_end FROM_MS DEADLINE_MS: before the next question, which would be part of an exchange
# still open, wait until the voice timing log holds an exchange_end at FROM or later, or until
# DEADLINE_MS: a build that logs none waits to the deadline.
await_exchange_end() {
  local found
  while :; do
    found=$(timing_first exchange_end "$1" "$never_ms") \
      || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    [[ -z $found ]] || return 0
    (($(now_ms) < $2)) || return 0
    sleep 0.5
  done
}

# span_text LOW HIGH: an interval for a line: "LOW to HIGH ms", "HIGH ms or less" when LOW is
# unbounded (-never_ms), "LOW ms or more" when HIGH is (never_ms).
span_text() {
  if (($1 <= -never_ms)); then
    printf '%s ms or less' "$2"
  elif (($2 >= never_ms)); then
    printf '%s ms or more' "$1"
  else
    printf '%s to %s ms' "$1" "$2"
  fi
}

# json_span [LOW HIGH]: the same interval in the step's JSON, [LOW, HIGH] with null for an unbounded
# end, or null with no interval.
json_span() {
  if (($# < 2)); then
    printf 'null'
  else
    printf '[%s,%s]' "$( (($1 <= -never_ms)) && printf null || printf '%s' "$1")" "$( (($2 >= never_ms)) && printf null || printf '%s' "$2")"
  fi
}

# within LOW HIGH MIN MAX: 0 when every time in [LOW, HIGH] lies in [MIN, MAX], 1 when none does, 2 when
# the interval crosses a limit, so that the recording's bounds cannot decide.
within() {
  (($1 >= $3 && $2 <= $4)) && return 0
  (($2 < $3 || $1 > $4)) && return 1
  return 2
}

# Each round's times on the driver's clock, from the step's own reads while it ran: round_state is
# heard (the voice answered the question and went quiet), no-answer or no-quiet; the question's clip
# (play_clip); the follow-up's clip; and round_until, when the round ended, as the next question
# began.
round_state=()
round_q_started=()
round_q_ended=()
round_q_end_early=()
round_f_started=()
round_f_ended=()
round_f_end_early=()
round_f_start_late=()
round_until=()

# follow_up_rounds ENGINE: the four rounds on the speaker recording that runs. Each plays the question
# and reads the recording while it records until the voice's last word, then plays the follow-up its
# gap after that word's late bound, so that the follow-up comes no earlier than the gap after the true
# last word. A 7 s round reads the answer to the follow-up and its last word, within the event
# timeout; an 11 s round listens follow_up_listen_ms after the follow-up ends. Each then waits for the
# exchange to end, at most follow_up_listen_ms after the later of the voice's last word and the
# follow-up's end: a follow-up the exchange hears moves its end, answered or not (internal/voice/supervisor.go,
# OnTranscript: room speech re-arms the quiet).
follow_up_rounds() {
  local engine=$1 r gap listen_until last_low last_high rc
  round_state=() round_q_started=() round_q_ended=() round_q_end_early=()
  round_f_started=() round_f_ended=() round_f_end_early=() round_f_start_late=() round_until=()
  for r in "${!follow_up_gaps[@]}"; do
    gap=${follow_up_gaps[r]}
    ((r == 0)) || round_until[r - 1]=$(now_ms)
    play_clip "follow-up $engine round $((r + 1)) question" "$question"
    round_q_started[r]=$clip_started round_q_ended[r]=$clip_ended round_q_end_early[r]=$clip_end_early
    await_voice "$clip_started" "$clip_end_early" "$clip_ended" $((clip_ended + event_timeout * 1000))
    rc=$?
    if ((rc != 0)); then
      round_state[r]=no-quiet
      ((rc == 1)) && round_state[r]=no-answer
      await_exchange_end "${round_q_started[r]}" $(($(now_ms) + follow_up_listen_ms))
      continue
    fi
    round_state[r]=heard
    last_low=$heard_low last_high=$heard_high
    sleep_until $((heard_high + gap))
    play_clip "follow-up $engine round $((r + 1)) follow-up" "$follow_up"
    round_f_started[r]=$clip_started round_f_ended[r]=$clip_ended
    round_f_end_early[r]=$clip_end_early round_f_start_late[r]=$clip_start_late
    listen_until=$((clip_ended + follow_up_listen_ms))
    ((gap < window_min_ms)) && listen_until=$((clip_ended + event_timeout * 1000))
    if await_voice '' "$clip_end_early" "$clip_ended" "$listen_until"; then
      last_low=$heard_low last_high=$heard_high
    fi
    await_exchange_end "$last_low" $(((last_high > clip_ended ? last_high : clip_ended) + follow_up_listen_ms))
  done
  round_until[${#follow_up_gaps[@]} - 1]=$(now_ms)
}

# The verdicts and numbers of the step, over its voices: the FAIL and UNKNOWN reasons and PASS lines it
# prints at its end, and each voice's object of the JSON line.
follow_fails=()
follow_unknowns=()
follow_passes=()
follow_engines=()
# Over one voice's rounds: the widest exchange_end and first-audio intervals of its PASS lines.
follow_ee_low=
follow_ee_high=
follow_lead_low=
follow_lead_high=

# never_spoke R TIMING: round R's question had no answer of the voice's: no first_audio in the voice
# timing log (TIMING) and no voice_spoken on /ws from the question's start until the follow-up began.
never_spoke() {
  local from=${round_q_started[$1]} to=$((round_f_started[$1] - 1))
  [[ -z $(ws_after voice_spoken "$from" "$to") ]] || return 1
  [[ -z $(jq -r -n --argjson from "$from" --argjson to "$to" \
    '[inputs | select(.event == "first_audio" and .at >= $from and .at <= $to) | .at] | min // empty' <<<"$2") ]]
}

# follow_up_round ENGINE R LOGGED TIMING: round R's verdicts and numbers, from the whole recording (the
# sounds analyse_sounds read), the voice timing log since the restart (TIMING, timing_events) and /ws,
# into follow_fails and follow_unknowns, one NOTE line and round_json. LOGGED is true when the build
# logs exchange_end. L is the end of the voice's last word, between its two bounds; each number is an
# interval that holds the true one.
# - On a build that logs exchange_end, a round whose question brought no first_audio and no
#   voice_spoken fails: the voice never spoke, and nothing is timed from the sound the step heard,
#   which is not the voice's (never_spoke).
# - The answer: the first sound after the question, and after its chime when the question brought a
#   wake (answer_from), and its last word. An exchange still open hears a question with none. The
#   chime is looked for from the timing log's wake_heard, the wake on the unit's clock: a build up to
#   6e44ac48 sent the voice_wake of an exchange that opens a meeting session only once that session
#   started, at the question's first final transcript, about a second after the question ends
#   (internal/voice/supervisor.go held it until the exchange had its session), while the chime plays at
#   the wake.
# - The voice's first sound: the first sound after the chime, from the wake on, which may come before
#   the question ends: GPT-Live can answer the bare wake word ("Go ahead.") while the question goes on,
#   in the speech that then carries the answer, and the exchange's first_audio is that speech's.
# - A voice_wake for the follow-up, which holds no wake word, makes the round UNKNOWN, before anything
#   else is read from it: a wake can open an exchange of its own, so an answer after it shows neither
#   an open 7 s window nor an 11 s one that did not close.
# - A 7 s round passes when a sound starts after the follow-up ends, within the event timeout: the
#   window is open. None, or one that may have started before the follow-up ended, is UNKNOWN: the
#   11 s rounds then show no closed window.
# - An 11 s round passes when no sound starts within follow_up_listen_ms after the follow-up ends, and
#   fails when one does.
# - The exchange's end: the first exchange_end of the round, less the end of the last sound before it,
#   the voice's last word in the exchange: the answer's in an 11 s round, the answer to the follow-up's
#   in a 7 s round, which continued the exchange. On a build that logs exchange_end it must lie within
#   [window_min_ms, window_max_ms], and the first-audio lead, the exchange's first_audio less the
#   voice's first sound, within [lead_min_ms, lead_max_ms]; elsewhere both are numbers alone. In a 7 s round
#   whose follow-up was not certainly answered, or brought a voice_wake, the end is a number alone: the
#   follow-up's words, heard, move it (internal/voice/supervisor.go, OnTranscript), from a time the step
#   cannot read, and a missing or late end there is no window fault.
round_json=
follow_up_round() {
  local engine=$1 r=$2 logged=$3 timing=$4 gap=${follow_up_gaps[$2]} label fails=${#follow_fails[@]} unknowns=${#follow_unknowns[@]}
  local rc=0 outcome=pass onset_lo=0 onset_hi=0 word_low=0 word_high=0 listen=0 to=0 ee='' ee_reason='' j=0 wake=null first_audio='' spoken_at=''
  local question_wake=false wake_at='' heard_at='' judged=true voice_lo=0 voice_hi=0 lead_readable=true
  local -a word=() follow=() lead=() spoken=() ended=() answer=() notes=()
  label="follow-up $engine round $((r + 1)) ($((gap / 1000)) s)"
  to=${round_until[r]}
  [[ ${round_state[r]} == heard ]] && to=$((round_f_started[r] - 1))
  wake_at=$(ws_after voice_wake "${round_q_started[r]}" "$to")
  heard_at=$(jq -r -n --argjson from "${round_q_started[r]}" --argjson to "$to" \
    '[inputs | select(.event == "wake_heard" and .at >= $from and .at <= $to) | .at] | min // empty' <<<"$timing")
  if [[ -n $wake_at ]]; then
    question_wake=true
  else
    notes+=("no voice_wake came for the question")
  fi
  case ${round_state[r]} in
    no-answer) follow_unknowns+=("$label: no voice sound within $event_timeout s of the end of the question") ;;
    no-quiet) follow_unknowns+=("$label: the voice did not go quiet for $last_word_quiet_ms ms within $answer_timeout s of the end of the question") ;;
  esac
  if [[ ${round_state[r]} == heard ]]; then
    answer_low=${round_q_end_early[r]} answer_high=${round_q_ended[r]}
    [[ -z $wake_at ]] || answer_from "${heard_at:-$wake_at}" "${round_q_end_early[r]}" "${round_q_ended[r]}"
    onset_between "$answer_low" "$answer_high" "$never_ms"
    rc=$?
    if ((rc == 1)) || ! last_word "$maybe_sound"; then
      follow_unknowns+=("$label: the whole recording does not show the answer and its last word that the step read while it recorded")
    elif [[ $logged == true ]] && never_spoke "$r" "$timing"; then
      # A build that logs exchange_end logs first_audio for each answer and sends voice_spoken:
      # with neither, the sound the step heard is not the voice's (the unit's error sound, when its
      # voice failed to answer, is one), and no window or lead is timed from it.
      word=($((${sound_off_early[word_sound]} - round_q_ended[r])) $((${sound_off[word_sound]} - round_q_end_early[r])))
      follow_fails+=("$label: the voice never spoke: no first_audio in the voice timing log and no voice_spoken came between the question and the follow-up, so the sound that ended $(span_text "${word[@]}") after the question is not the voice's last word, and no window is timed from it")
      notes+=("first_audio none" "voice_spoken none" "a sound that is not the voice's ended $(span_text "${word[@]}") after the question")
      word=()
    else
      onset_lo=$onset_low onset_hi=$never_ms
      ((rc == 0)) && onset_hi=$onset_high
      word_low=${sound_off_early[word_sound]} word_high=${sound_off[word_sound]}
      word=($((word_low - round_q_ended[r])) $((word_high - round_q_end_early[r])))
      follow=($((round_f_started[r] - word_high)) $((round_f_start_late[r] - word_low)))
      notes+=("the voice's last word ended $(span_text "${word[@]}") after the question" "the follow-up began $(span_text "${follow[@]}") after it")
      if ((gap < window_min_ms && follow[1] > follow_up_late_ms)); then
        follow_unknowns+=("$label: the step found the voice's last word too late to play the follow-up 7 s after it: the follow-up began up to ${follow[1]} ms after the last word's early bound, past $follow_up_late_ms ms")
      fi
      first_audio=$(jq -r -n --argjson from "${round_q_started[r]}" --argjson to "$word_high" \
        '[inputs | select(.event == "first_audio" and .at >= $from and .at <= $to) | .at] | min // empty' <<<"$timing")
      if [[ -n $first_audio ]]; then
        voice_lo=$onset_lo voice_hi=$onset_hi
        if [[ -n $heard_at || -n $wake_at ]]; then
          answer_from "${heard_at:-$wake_at}" "${heard_at:-$wake_at}" "${heard_at:-$wake_at}"
          if [[ $chime_identified == true ]] && ((first_audio <= sound_on[found_sound] + wake_pcm_us / 1000)); then
            lead_readable=false
            follow_unknowns+=("$label: first_audio may overlap the chime, so the voice's first sound cannot be read")
          elif [[ $chime_identified == true ]]; then
            onset_between "$answer_low" "$answer_high" "$never_ms"
            case $? in
              0) voice_lo=$onset_low voice_hi=$onset_high ;;
              2) voice_lo=$onset_low voice_hi=$never_ms ;;
              *) lead_readable=false; follow_unknowns+=("$label: no voice sound after the chime, so its first sound cannot be read") ;;
            esac
          else
            lead_readable=false
            follow_unknowns+=("$label: cannot identify the chime within $chime_ms ms of the wake, so the voice's first sound cannot be read")
          fi
        fi
        if [[ $lead_readable == true ]]; then
          lead=($((voice_hi >= never_ms ? -never_ms : first_audio - voice_hi)) $((first_audio - voice_lo)))
          notes+=("first_audio $(span_text "${lead[@]}") after the voice's first sound")
        else
          notes+=("first_audio lead unknown")
        fi
      else
        notes+=("first_audio none")
      fi
      spoken_at=$(ws_after voice_spoken "${round_q_started[r]}" $((round_f_started[r] - 1)))
      if [[ -n $spoken_at ]]; then
        spoken=($((spoken_at - word_high)) $((spoken_at - word_low)))
        notes+=("voice_spoken $(span_text "${spoken[@]}") after the last word")
      else
        notes+=("voice_spoken none")
      fi
      # The follow-up: a voice_wake for it, and a sound after it, before the next question began
      # (round_until), whose own voice_wake and chime are not the follow-up's.
      listen=$follow_up_listen_ms
      ((gap < window_min_ms)) && listen=$((event_timeout * 1000))
      to=$((round_f_ended[r] + listen < round_until[r] ? round_f_ended[r] + listen : round_until[r]))
      wake=false
      if [[ -n $(ws_after voice_wake "${round_f_started[r]}" "$to") ]]; then
        wake=true
        notes+=("a voice_wake came for the follow-up")
      fi
      ((gap < window_min_ms)) \
        || to=$((round_f_end_early[r] + listen < round_until[r] ? round_f_end_early[r] + listen : round_until[r]))
      onset_between "${round_f_end_early[r]}" "${round_f_ended[r]}" "$to"
      rc=$?
      if ((rc == 0)); then
        answer=($((onset_low - round_f_ended[r])) $((onset_high - round_f_end_early[r])))
      fi
      if ((gap < window_min_ms)); then
        if ((rc == 0)); then
          notes+=("the voice answered the follow-up $(span_text "${answer[@]}") after it ended")
        else
          notes+=("no answer to the follow-up")
        fi
      elif ((rc == 0)); then
        notes+=("a voice sound began $(span_text "${answer[@]}") after the follow-up ended")
      fi
      if [[ $wake == true ]]; then
        follow_unknowns+=("$label: a voice_wake came for the follow-up, which holds no wake word, so its answer does not show the exchange still open")
        ((gap >= window_min_ms)) || judged=false
      elif ((gap < window_min_ms)); then
        ((rc == 0)) || judged=false
        if ((rc == 2)); then
          follow_unknowns+=("$label: a sound starts $(span_text $((sound_on_early[maybe_sound] - round_f_ended[r])) $((sound_on[maybe_sound] - round_f_end_early[r]))) from the end of the follow-up, so whether the voice answered it after it ended is not known")
        elif ((rc == 1 && recording_end_early < to)); then
          follow_unknowns+=("$label: the recording shows the speaker only up to $((recording_end_early - round_f_ended[r])) ms after the follow-up ended, less than the $event_timeout s the voice has to answer it")
        elif ((rc == 1)); then
          follow_unknowns+=("$label: the voice did not answer a follow-up 7 s after its last word, so the 11 s rounds cannot show a closed window")
        fi
      elif ((rc == 0)); then
        follow_fails+=("$label: heard as a follow-up 11 s after the voice's last word: a voice sound began $(span_text "${answer[@]}") after the follow-up ended")
      elif ((round_f_ended[r] + listen > round_until[r])); then
        follow_unknowns+=("$label: the next question began $((round_until[r] - round_f_ended[r])) ms after the follow-up ended, before the $listen ms the round listens")
      else
        onset_between "${round_f_end_early[r]}" "${round_f_ended[r]}" $((round_f_ended[r] + listen))
        rc=$?
        if ((rc == 1 && recording_end_early >= round_f_ended[r] + listen)); then
          notes+=("no voice sound within $listen ms after the follow-up ended")
        elif ((rc == 1)); then
          follow_unknowns+=("$label: the recording shows the speaker only up to $((recording_end_early - round_f_ended[r])) ms after the follow-up ended, less than $listen ms")
        else
          follow_unknowns+=("$label: a sound starts $(span_text $((sound_on_early[maybe_sound] - round_f_ended[r])) $((sound_on[maybe_sound] - round_f_end_early[r]))) from the end of the follow-up, so whether it began within $listen ms of it is not known")
        fi
      fi
      # The exchange's end, from the voice's last word before it.
      read -r ee ee_reason < <(jq -r -n --argjson from "${round_q_started[r]}" --argjson to "${round_until[r]}" \
        '[inputs | select(.event == "exchange_end" and .at >= $from and .at < $to)] | min_by(.at) // empty | "\(.at) \(.reason)"' <<<"$timing")
      if [[ -n $ee ]]; then
        j=$word_sound
        while ((j + 1 < ${#sound_on[@]} && sound_on[j + 1] < ee)); do j=$((j + 1)); done
        ended=($((ee - sound_off[j])) $((ee - sound_off_early[j])))
        notes+=("exchange_end $(span_text "${ended[@]}") after the voice's last word (${ee_reason:-no reason})")
      else
        notes+=("exchange_end none")
      fi
      if [[ $logged == true && $judged == false ]]; then
        notes+=("exchange_end not judged: the follow-up's words, not certainly answered, move it")
      elif [[ $logged == true ]]; then
        if [[ -z $ee ]]; then
          follow_fails+=("$label: no exchange_end before the next question, $follow_up_listen_ms ms or more after the voice's last word: the exchange outlasted its 10 s window")
        else
          within "${ended[@]}" "$window_min_ms" "$window_max_ms"
          case $? in
            1) follow_fails+=("$label: exchange_end came $(span_text "${ended[@]}") after the voice's last word, outside $window_min_ms to $window_max_ms ms") ;;
            2) follow_unknowns+=("$label: exchange_end came $(span_text "${ended[@]}") after the voice's last word, so whether it is within $window_min_ms to $window_max_ms ms is not known") ;;
          esac
          ((ended[0] < follow_ee_low)) && follow_ee_low=${ended[0]}
          ((ended[1] > follow_ee_high)) && follow_ee_high=${ended[1]}
        fi
      fi
      if [[ $logged == true ]]; then
        if [[ -z $first_audio ]]; then
          follow_unknowns+=("$label: no first_audio for the exchange in the voice timing log, so its lead on the voice's first sound cannot be read")
        elif ((${#lead[@]} > 0)); then
          within "${lead[@]}" "$lead_min_ms" "$lead_max_ms"
          case $? in
            1) follow_fails+=("$label: first_audio came $(span_text "${lead[@]}") after the voice's first sound on the loopback, outside $lead_min_ms to $lead_max_ms ms") ;;
            2) follow_unknowns+=("$label: first_audio came $(span_text "${lead[@]}") after the voice's first sound on the loopback, so whether it is within $lead_min_ms to $lead_max_ms ms is not known") ;;
          esac
          ((lead[0] < follow_lead_low)) && follow_lead_low=${lead[0]}
          ((lead[1] > follow_lead_high)) && follow_lead_high=${lead[1]}
        fi
      fi
    fi
  fi
  outcome=pass
  ((${#follow_unknowns[@]} == unknowns)) || outcome=unknown
  ((${#follow_fails[@]} == fails)) || outcome=fail
  if ((${#notes[@]} > 0)); then
    note "$label: $(printf '%s; ' "${notes[@]}" | sed 's/; $//')"
  else
    note "$label: ${round_state[r]}"
  fi
  round_json=$(jq -cn --argjson round $((r + 1)) --argjson gap "$gap" --arg outcome "$outcome" \
    --argjson word "$(json_span "${word[@]}")" --argjson follow "$(json_span "${follow[@]}")" \
    --argjson lead "$(json_span "${lead[@]}")" --argjson spoken "$(json_span "${spoken[@]}")" \
    --argjson ended "$(json_span "${ended[@]}")" --arg reason "$ee_reason" \
    --argjson answer "$(json_span "${answer[@]}")" --argjson question_wake "$question_wake" --argjson wake "$wake" \
    '{round: $round, gap_ms: $gap, outcome: $outcome, last_word_after_question_ms: $word,
      follow_up_after_last_word_ms: $follow, first_audio_lead_ms: $lead, voice_spoken_after_last_word_ms: $spoken,
      exchange_end_after_last_word_ms: $ended, exchange_end_reason: (if $reason == "" then null else $reason end),
      follow_up_answer_after_clip_ms: $answer, question_wake: $question_wake, follow_up_wake: $wake}')
}

# follow_up_verdicts ENGINE: stop the recording, read it whole at the loud level, and judge each round
# (follow_up_round); then this voice's object of the JSON line and, when no round failed or was
# UNKNOWN, its PASS lines.
follow_up_verdicts() {
  local engine=$1 r timing logged=false fails=${#follow_fails[@]} unknowns=${#follow_unknowns[@]} rounds=()
  sleep 0.3
  stop_recording
  analyse_sounds loud "$recording" "$sample_rate" "$loud_magnitude" "$silence_seconds" 0 "$never_ms"
  timing=$(timing_events) || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
  jq -e -n 'any(inputs; .event == "exchange_end")' >/dev/null <<<"$timing" && logged=true
  [[ $logged == true ]] || note "follow-up $engine: this build logs no exchange_end: the clips decide the window"
  follow_ee_low=$never_ms follow_ee_high=$((-never_ms)) follow_lead_low=$never_ms follow_lead_high=$((-never_ms))
  for r in "${!follow_up_gaps[@]}"; do
    follow_up_round "$engine" "$r" "$logged" "$timing"
    rounds+=("$round_json")
  done
  follow_engines+=("$(jq -cn --arg engine "$engine" --argjson logged "$logged" --argjson rounds "[$(IFS=,; printf '%s' "${rounds[*]}")]" \
    '{engine: $engine, exchange_end_logged: $logged, rounds: $rounds}')")
  ((${#follow_fails[@]} == fails && ${#follow_unknowns[@]} == unknowns)) || return 0
  follow_passes+=("follow-up $engine: the voice answered both follow-ups 7 s after its last word, and neither 11 s after it")
  [[ $logged == true ]] || return 0
  follow_passes+=("follow-up $engine: exchange_end $(span_text "$follow_ee_low" "$follow_ee_high") after the voice's last word in every round, within $window_min_ms to $window_max_ms ms"
    "follow-up $engine: first_audio $(span_text "$follow_lead_low" "$follow_lead_high") after the voice's first sound in every round, within $lead_min_ms to $lead_max_ms ms")
}

# step_follow_up: the voice's first audio and the 10 s window of its exchange (R5), on the loopback with
# the speaker recorded, as the exchange step runs, for each --engine in turn: an engine
# this build refuses is UNKNOWN, and the step goes on to the next. Each voice runs four rounds
# (follow_up_rounds), judged once its recording ends (follow_up_verdicts). The step prints every
# number in one JSON line, then its FAIL lines, which come before any UNKNOWN, else its PASS and
# UNKNOWN lines.
step_follow_up() {
  local engine
  for engine in "${engines[@]}"; do
    if ! start_unit_run "$loopback_mic" "$loopback_speaker" "$voice_on" "GHOST_WISPR_VOICE_ENGINE=$engine"; then
      if [[ $voice_off_reason == *'not in this build'* ]]; then
        printf 'UNKNOWN: follow-up %s: this build refuses voice.engine %s: %s\n' "$engine" "$engine" "$voice_off_reason"
        step_unknown=true
        continue
      fi
      fail "follow-up $engine: the meeting voice is off: $voice_off_reason"
    fi
    check_timing_log
    start_recording "$speaker_capture" "$work_dir/speaker.$unit_runs.wav"
    sleep "$idle_seconds"
    follow_up_rounds "$engine"
    follow_up_verdicts "$engine"
  done
  printf 'JSON: %s\n' "$(jq -cn --argjson engines "[$(IFS=,; printf '%s' "${follow_engines[*]}")]" '{step: "follow-up", engines: $engines}')"
  if ((${#follow_fails[@]} > 0)); then
    printf 'FAIL: %s\n' "${follow_fails[@]}"
    exit 1
  fi
  ((${#follow_passes[@]} == 0)) || printf 'PASS: %s\n' "${follow_passes[@]}"
  if ((${#follow_unknowns[@]} > 0)); then
    printf 'UNKNOWN: %s\n' "${follow_unknowns[@]}"
    step_unknown=true
  fi
}

# step_wake_sound: verification c-wake-pi. Each call goes in with the Output closed (idle longer than
# its 300 ms close); the wake sound's arrival at the Jabra, at the rig microphone, is timed from the
# wake_heard line of the voice timing log.
step_wake_sound() {
  local i from to rc lows=() highs=() call_start=() call_wake=() median_low median_high max_low max_high
  start_rig_run
  for ((i = 1; i <= calls; i++)); do
    play_clip "call $i" "$question"
    call_start+=("$clip_started")
    wait_for_timing wake_heard "$clip_started" $((clip_ended + event_timeout * 1000)) \
      || timing_fail "wake-sound call $i: no wake_heard in the voice timing log within $event_timeout s of the call"
    call_wake+=("$timing_at")
    wait_spoken "$i" $((clip_ended + event_timeout * 1000)) "wake-sound call $i"
    sleep "$idle_seconds"
  done
  analyse_rig
  # Each call's wake sound is the first sound from its wake_heard (less lead_ms) to the next call, and
  # its delay lies between two bounds; so do the longest and the median.
  for ((i = 0; i < calls; i++)); do
    from=$((call_wake[i] - lead_ms))
    to=$never_ms
    ((i + 1 < calls)) && to=${call_start[i + 1]}
    onset_between "$from" "$from" "$to"
    rc=$?
    if ((rc == 1)); then
      ((to <= recording_end_early || call_wake[i] + wake_max_ms <= recording_end_early)) \
        || unknown "wake-sound call $((i + 1)): no sound at the rig microphone after its wake_heard, and the rig recording shows every sound only up to $((recording_end_early - call_wake[i])) ms after it, less than $wake_max_ms ms"
      fail "wake-sound call $((i + 1)): no sound at the rig microphone after its wake_heard"
    fi
    lows+=($((onset_low - call_wake[i])))
    if ((rc == 0)); then
      highs+=($((onset_high - call_wake[i])))
      note "wake-sound call $((i + 1)): the wake sound reached the rig microphone ${highs[i]} ms after wake_heard (no earlier than ${lows[i]} ms)"
    else
      highs+=("$never_ms")
      note "wake-sound call $((i + 1)): a sound may have reached the rig microphone ${lows[i]} ms after wake_heard, but the recording cannot show which sound is the wake sound"
    fi
  done
  max_low=$(maximum "${lows[@]}")
  max_high=$(maximum "${highs[@]}")
  median_low=$(percentile 50 "${lows[@]}")
  median_high=$(percentile 50 "${highs[@]}")
  ((max_low <= wake_max_ms)) || fail "wake-sound: a call took $max_low ms or more from wake_heard to the wake sound at the Jabra, more than $wake_max_ms ms"
  ((median_low <= wake_median_ms)) || fail "wake-sound: median $median_low ms or more from wake_heard to the wake sound at the Jabra, more than $wake_median_ms ms"
  ((max_high <= wake_max_ms)) || undecided 'wake-sound: the longest call from wake_heard to the wake sound at the Jabra' "$max_low" "$max_high" "$wake_max_ms"
  ((median_high <= wake_median_ms)) || undecided 'wake-sound: the median from wake_heard to the wake sound at the Jabra' "$median_low" "$median_high" "$wake_median_ms"
  pass "wake-sound: no call passed $wake_max_ms ms (the longest took $max_high ms, no less than $max_low ms, over $calls calls)"
  pass "wake-sound: median $median_high ms from wake_heard to the wake sound at the Jabra (no less than $median_low ms), at most $wake_median_ms ms"
}

# The probes of verification c-identity-live (step_reach). Each makes one read and judges it: it
# returns 0 when the read passes, else 1 with what it read in reach_says. The real reads and their
# control (reach_control) run the same functions, so the control tests the code that judges the
# real reads.
reach_says=

# reach_whoami URL TOKEN: Dispatch at URL answers whoami with TOKEN 200, with scopes [].
reach_whoami() {
  http_get "$1/api/v1/whoami" "$2"
  if [[ $http_code == 200 ]] && jq -e '.scopes == []' >/dev/null 2>&1 <"$http_body"; then
    return 0
  elif [[ $http_code == 200 ]]; then
    reach_says="200 with scopes $(jq -c '.scopes' "$http_body" 2>/dev/null), want []"
  else
    reach_says=$(http_says)
  fi
  return 1
}

# reach_projects URL TOKEN: Dispatch's API at URL answers its projects with TOKEN 200.
reach_projects() {
  http_get "$1/api/v1/projects" "$2"
  [[ $http_code == 200 ]] && return 0
  reach_says=$(http_says)
  return 1
}

# reach_sessions URL: the Envoy hub at URL answers /v1/sessions 200 with no Authorization header.
reach_sessions() {
  http_get "$1/v1/sessions"
  [[ $http_code == 200 ]] && return 0
  reach_says=$(http_says)
  return 1
}

# reach_nats HOST PORT: a TCP connection to HOST:PORT is greeted with a NATS INFO, as a NATS server
# greets every connection. The greeting is the function's own local, so no earlier read leaves one.
reach_nats() {
  local greeting
  greeting=$(curl --silent --max-time 3 "telnet://$1:$2" </dev/null 2>/dev/null)
  [[ $greeting == INFO\ * ]] && return 0
  reach_says="${greeting:+no NATS INFO: ${greeting:0:80}}${greeting:-no answer}"
  return 1
}

# reach_live URL ID: the Envoy hub at URL holds session ID live in GET /v1/registry/ID. It sets
# reach_state to the state the hub's answer names, empty when it names none.
reach_state=
reach_live() {
  http_get "$1/v1/registry/$2"
  reach_state=$(jq -r '.state // empty' "$http_body" 2>/dev/null)
  [[ $http_code == 200 && $reach_state == live ]] && return 0
  if [[ $http_code == 200 ]]; then
    reach_says="200 with ${reach_state:+state $reach_state}${reach_state:-no state}, not live"
  else
    reach_says=$(http_says)
  fi
  return 1
}

# unserved_port: the lowest TCP port that no socket on this machine listens on, at any address, as
# ss -ltnH lists the sockets now, so that a connection to it at 127.0.0.1 is refused at once;
# nothing when every port has a listener. It fails when ss cannot list them, with ss's error in
# $work_dir/ss.err.
unserved_port() {
  local listening
  listening=$(ss -ltnH 2>"$work_dir/ss.err") || return 1
  awk '{ n = split($4, part, ":"); busy[part[n]] }
    END { for (port = 1; port <= 65535; port++) if (!(port in busy)) { print port; exit } }' <<<"$listening"
}

# reach_check NAME WHERE PROBE ARGS...: one probe of reach's control, run at a target WHERE it
# cannot pass, must report the failure; one that reports success there is blind, and sets
# reach_blind. First it leaves a passing reading in what the probes share, http_code and the body
# file, so that a probe that judges a reading its own request did not make reports success.
reach_blind=false
reach_check() {
  local name=$1 where=$2
  shift 2
  http_code=200
  http_body="$work_dir/http.body"
  printf '{"scopes": [], "state": "live"}\n' >"$http_body"
  reach_says=
  if "$@"; then
    printf 'UNKNOWN: reach: control: the %s probe is blind: it reported success %s, so the step makes none of its real reads\n' "$name" "$where"
    reach_blind=true
  else
    pass "reach: control: the $name probe reported the failure ($reach_says) $where"
  fi
}

# reach_control TOKEN ENVOY_URL: c-identity-live's control, made before any real read. Each probe
# runs where it cannot pass: the Dispatch and hub probes, with the Pi's TOKEN as the real reads
# send it, at 127.0.0.1 on the lowest port nothing listens on (unserved_port); the NATS probe at that
# address and port, where nothing greets with INFO; and the registry probe on the real hub at
# ENVOY_URL, for a fresh random session id in the form of the unit's own (a UUID, as
# envoy.LoadEnvoyState makes it), which the hub does not hold. A probe that reports success there
# reports it whatever it reads: blind.
reach_control() {
  local port id
  port=$(unserved_port) \
    || unknown "reach: control: cannot list the TCP ports this machine listens on (ss -ltnH: $(head -c 300 "$work_dir/ss.err" | paste -sd ' ' -))"
  [[ -n $port ]] || unknown 'reach: control: found no free TCP port: ss -ltnH lists a listener on every port from 1 to 65535, so none refuses a connection'
  { read -r id <"$uuid_source"; } 2>/dev/null && [[ -n $id ]] \
    || unknown "reach: control: cannot read a random session id from $uuid_source"
  reach_check 'Dispatch whoami' "at http://127.0.0.1:$port, where nothing listens" reach_whoami "http://127.0.0.1:$port" "$1"
  reach_check 'Dispatch API (projects)' "at http://127.0.0.1:$port, where nothing listens" reach_projects "http://127.0.0.1:$port" "$1"
  reach_check 'Envoy hub /v1/sessions' "at http://127.0.0.1:$port, where nothing listens" reach_sessions "http://127.0.0.1:$port"
  reach_check 'NATS INFO' "at 127.0.0.1:$port, where nothing listens" reach_nats 127.0.0.1 "$port"
  reach_check /v1/registry "for session $id, which the hub does not hold" reach_live "$2" "$id"
}

# reach_proxy: with --unit, reach's requests and its NATS probe connect directly, as a build whose
# environment names no proxy does: every *_proxy variable of the driver's own shell, whatever its
# case, is cleared, so curl takes none (HTTP, HTTPS, telnet or ALL_PROXY). A unit whose environment
# names an HTTP proxy (HTTP_PROXY or HTTPS_PROXY, in either case, as Go's http.ProxyFromEnvironment
# reads them) makes reach UNKNOWN before any read, naming the variables and never their values: the
# driver's curl does not follow Go's proxy rules (NO_PROXY's forms, a proxy's default port). NO_PROXY
# alone names no proxy. Without --unit, the driver's own, as before.
reach_proxy() {
  local name value named=()
  [[ $attached == true ]] || return 0
  for name in HTTP_PROXY http_proxy HTTPS_PROXY https_proxy; do
    if value=$(env_value "$name" 2>/dev/null) && [[ -n $value ]]; then
      named+=("$name")
    fi
  done
  ((${#named[@]} == 0)) \
    || unknown "reach: $unit sends HTTP through a proxy (${named[*]}), whose rules the driver's curl does not follow; start the build without it, or run reach against the release after the merge"
  while IFS= read -r name; do
    [[ ${name,,} != *_proxy ]] || unset "$name"
  done < <(compgen -e)
}

# step_reach: verification c-identity-live. Its control runs first (reach_control); a blind probe
# makes the step UNKNOWN, and it makes none of its real reads. Each real read is independent, so it
# makes them all.
step_reach() {
  local dispatch_url envoy_url token host db session_id
  dispatch_url=$(setting GHOST_WISPR_VOICE_DISPATCH_URL voice dispatch_url) \
    || unknown 'reach: the unit names no Dispatch URL (voice.dispatch_url or GHOST_WISPR_VOICE_DISPATCH_URL)'
  envoy_url=$(setting GHOST_WISPR_VOICE_ENVOY_URL voice envoy_url) \
    || unknown 'reach: the unit names no Envoy hub URL (voice.envoy_url or GHOST_WISPR_VOICE_ENVOY_URL)'
  token=$(env_value GHOST_WISPR_DISPATCH_TOKEN 2>/dev/null) && [[ -n $token ]] \
    || unknown "reach: $(env_source) holds no GHOST_WISPR_DISPATCH_TOKEN"
  dispatch_url=${dispatch_url%/}
  envoy_url=${envoy_url%/}
  # The control and the real reads take the same proxy, the unit's with --unit.
  reach_proxy

  reach_control "$token" "$envoy_url"
  if [[ $reach_blind == true ]]; then
    step_unknown=true
    return
  fi

  if reach_whoami "$dispatch_url" "$token"; then
    pass 'reach: Dispatch whoami with the Pi'\''s token: 200, scopes []'
  else
    printf 'FAIL: reach: Dispatch whoami with the Pi'\''s token: %s\n' "$reach_says"
    step_failed=true
  fi
  if reach_projects "$dispatch_url" "$token"; then
    pass 'reach: Dispatch API (projects) with the Pi'\''s token: 200'
  else
    printf 'FAIL: reach: Dispatch API (projects) with the Pi'\''s token: %s\n' "$reach_says"
    step_failed=true
  fi
  if reach_sessions "$envoy_url"; then
    pass 'reach: Envoy hub /v1/sessions with no Authorization header: 200'
  else
    printf 'FAIL: reach: Envoy hub /v1/sessions with no Authorization header: %s\n' "$reach_says"
    step_failed=true
  fi
  # The unit's NATS is the Envoy hub's host, port 4222 (internal/envoy NATSURLFor).
  host=${envoy_url#*://}
  host=${host%%/*}
  host=${host%:*}
  if reach_nats "$host" 4222; then
    pass "reach: TCP to the hub's NATS port ($host:4222) answers with a NATS INFO"
  else
    printf 'FAIL: reach: TCP to the hub'\''s NATS port (%s:4222): %s\n' "$host" "$reach_says"
    step_failed=true
  fi
  db=$(service_database) || unknown "reach: $unit is not running for this user, so its Envoy session id cannot be read"
  session_id=$(app_state "$db" voice_envoy_session_id) || unknown "reach: cannot read app_state in $db"
  if [[ $session_id == missing ]]; then
    printf 'FAIL: reach: the unit has no Envoy session id (voice_envoy_session_id in %s): it never opened one\n' "$db"
    step_failed=true
    return
  fi
  if reach_live "$envoy_url" "$session_id"; then
    pass "reach: the unit's own Envoy session $session_id is live in /v1/registry"
  elif [[ $http_code == 200 ]]; then
    printf 'FAIL: reach: the unit'\''s own Envoy session %s is %s in /v1/registry, not live\n' "$session_id" "${reach_state:-unnamed}"
    step_failed=true
  else
    printf 'FAIL: reach: /v1/registry/%s: %s\n' "$session_id" "$reach_says"
    step_failed=true
  fi
}

# The test agent of the ask-agent and agent-send-state steps (ghost-wispr agent-probe): its output,
# one JSON line a step. Its process id, probe_pid, is declared with the other background pids, so the
# exit trap can end it (stop_probe).
probe_out=
probe_json=

# probe_step STEP DEADLINE_MS: wait for the test agent's first line of STEP, in probe_json. It
# fails once the agent has exited without it, or at the deadline.
probe_step() {
  local alive
  while :; do
    alive=true
    kill -0 "$probe_pid" 2>/dev/null || alive=false
    probe_json=$(jq -c --arg s "$1" 'select(.step == $s)' "$probe_out" 2>/dev/null | head -n 1)
    [[ -n $probe_json ]] && return 0
    [[ $alive == true ]] || return 1
    (($(now_ms) < $2)) || return 1
    sleep 0.2
  done
}

# probe_says: the test agent's last lines, to say why a step failed.
probe_says() {
  tail -n 3 "$probe_out" "$work_dir/probe.err" 2>/dev/null | tr '\n' ' ' | head -c 600
}

# ---- agent-send-state ----

# The message the step sends the voice, and the words of the voice's notice that nobody heard it
# (internal/voice, held.go). That notice is the voice's only reply to a message that arrives with no
# recording meeting.
readonly send_state_message='Ghost Wispr acceptance: is the voice connected? Nobody need answer this.'
readonly send_state_heard='nobody heard'
# What the test Envoy session answers the notice with: agent-probe replies to the first message it
# receives, and the voice then tells it too that nobody heard it. Neither message reaches a meeting,
# since the step runs with nothing recording.
readonly send_state_reply='Ghost Wispr acceptance: no answer is needed.'

# envoy_send URL SOURCE TARGET TEXT KEY: send TEXT from Envoy session SOURCE to session TARGET at the
# hub URL, as a session's own send does (internal/envoy, Session.Send: POST /v1/messages/send, a
# message that asks for no reply and replies to none). It sets send_state and send_recipient_state to
# what the answer names, each empty where it names none, also when the answer is no success: the hub
# names the state in a refusal too (internal/envoy, ListenerError). It fails when the answer is no
# success, leaving what it says in http_code and http_body (http_says).
send_state=
send_recipient_state=
envoy_send() {
  local body
  body=$(jq -cn --arg source "$2" --arg target "$3" --arg message "$4" --arg key "$5" \
    '{source: "agent", source_session: $source, target_session: $target, message: $message,
      idempotency_key: $key, expects_reply: false, urgency: "med"}')
  http_body="$work_dir/send.body"
  http_code=$(curl --silent --max-time 10 --output "$http_body" --write-out '%{http_code}' \
    --request POST --header 'Content-Type: application/json' \
    --data-binary @<(printf '%s' "$body") "$1/v1/messages/send" 2>/dev/null)
  [[ $http_code =~ ^[0-9]{3}$ ]] || http_code=000
  send_state=$(jq -r '.state // empty' "$http_body" 2>/dev/null)
  send_recipient_state=$(jq -r '.recipient_state // empty' "$http_body" 2>/dev/null)
  [[ $http_code == 2?? ]]
}

# step_agent_send_state: verification c-connected. A test Envoy session (ghost-wispr agent-probe, the
# unit's own Envoy client, as the unit runs it) registers at the hub; the driver sends the voice one
# message from that session and reads the state the hub answers the sender; then the voice must tell
# that session that nobody heard the message. The step changes nothing: it starts, stops and
# restarts no unit, writes no .env, and sends the unit's own API nothing, reading /api/status alone.
step_agent_send_state() {
  local envoy_url status_json active db session_id probe_session key from text
  envoy_url=$(setting GHOST_WISPR_VOICE_ENVOY_URL voice envoy_url) \
    || unknown 'agent-send-state: the unit names no Envoy hub URL, or the config it loads could not be read (voice.envoy_url or GHOST_WISPR_VOICE_ENVOY_URL)'
  envoy_url=${envoy_url%/}
  # While a meeting records the voice holds the message and tells its sender nothing, so the step
  # could not judge the notice. It changes nothing to make the unit idle: a person does.
  status_json=$(api_status) || refuse "cannot read $api/api/status"
  jq -e 'has("active_session_id") and (.active_session_id | type == "string")' >/dev/null <<<"$status_json" \
    || refuse '/api/status does not say whether a session is active (no active_session_id)'
  active=$(jq -r '.active_session_id' <<<"$status_json")
  [[ -z $active ]] || refuse "a session is active: $active; run the step outside a meeting"
  db=$(service_database) \
    || refuse "$unit is not running for this user, or holds no single database open: run as the ghost-wispr user"
  session_id=$(app_state "$db" voice_envoy_session_id) || unknown "agent-send-state: cannot read app_state in $db"
  if [[ $session_id == missing ]]; then
    printf 'FAIL: agent-send-state: the unit has no Envoy session id (voice_envoy_session_id in %s): it never opened one, so no agent can send it anything\n' "$db"
    step_failed=true
    return
  fi
  probe_out="$work_dir/probe.out"
  unit_command agent-probe --envoy "$envoy_url" --reply "$send_state_reply" --print --wait "$event_timeout" \
    >"$probe_out" 2>"$work_dir/probe.err" &
  probe_pid=$!
  probe_step registered $(($(now_ms) + event_timeout * 1000)) \
    || unknown "agent-send-state: the test Envoy session did not register within $event_timeout s: $(probe_says)"
  probe_session=$(jq -r '.session // empty' <<<"$probe_json")
  [[ -n $probe_session ]] || unknown "agent-send-state: the test Envoy session printed no session id: $(probe_says)"
  { read -r key <"$uuid_source"; } 2>/dev/null && [[ -n $key ]] \
    || unknown "agent-send-state: cannot read a random idempotency key from $uuid_source"
  if ! envoy_send "$envoy_url" "$probe_session" "$session_id" "$send_state_message" "$key"; then
    [[ -n $send_state ]] \
      || unknown "agent-send-state: the hub did not take the message, and named no state: $(http_says)"
    note "agent-send-state: the hub did not take the message ($(http_says)), and named the sender a state"
  fi
  # The hub names no recipient state where it answers no_receiver (its listener omits the field),
  # so a missing one decides nothing by itself: only an answer that names no state at all leaves
  # the step unable to judge.
  if [[ -z $send_state ]]; then
    unknown "agent-send-state: the hub's answer names the sender no state (recipient state ${send_recipient_state:-none}), so what Envoy tells a sender is not known"
  fi
  if [[ $send_state == connected && $send_recipient_state == live ]]; then
    pass "agent-send-state: Envoy answered the sender state $send_state, recipient state $send_recipient_state"
  else
    printf 'FAIL: agent-send-state: Envoy answered the sender state %s, recipient state %s, want connected and live: the voice takes no message into its conversation, as a session that registers no delivery mode does\n' \
      "$send_state" "${send_recipient_state:-none}"
    step_failed=true
  fi
  if ! probe_step received $(($(now_ms) + event_timeout * 1000)); then
    printf 'FAIL: agent-send-state: the voice told the test Envoy session nothing within %s s, so a sender does not learn that nobody heard its message: %s\n' \
      "$event_timeout" "$(probe_says)"
    step_failed=true
    return
  fi
  from=$(jq -r '.from // empty' <<<"$probe_json")
  text=$(jq -r '.text // empty' <<<"$probe_json")
  if [[ $from == "$session_id" && ${text,,} == *"$send_state_heard"* ]]; then
    pass "agent-send-state: the voice told the test Envoy session that nobody heard the message: $text"
  else
    printf 'FAIL: agent-send-state: %s told the test Envoy session "%s", which is no notice from the voice (%s) that nobody heard the message\n' \
      "${from:-nobody}" "$text" "$session_id"
    step_failed=true
  fi
}

# spoken_after SESSION FROM_MS DEADLINE_MS: wait for the first voice_spoken of SESSION timed at FROM
# or later on now_ms's clock; set event_json to it. A voice_spoken of another meeting, or one before
# FROM, is not it.
spoken_after() {
  local event at
  while :; do
    while IFS= read -r event; do
      at=$(mono_ms "$event")
      if whole_number "$at" && ((at >= $2)); then
        event_json=$event
        return 0
      fi
    done < <(jq -c -n --arg s "$1" 'inputs | select(type == "object" and .type == "voice_spoken" and .session_id == $s)' "$ws_capture" 2>/dev/null)
    (($(now_ms) < $3)) || return 1
    sleep 0.1
  done
}

# words_heard FROM_LOW FROM_HIGH TO_MS: set found_sound to the first sound at the rig that lasts
# longer than the wake sound can (sound_max_ms), so speech and not the wake sound that "Wispr, go
# ahead" itself brings, and whose onset may lie at or after FROM, a time known to lie in [FROM_LOW,
# FROM_HIGH], and before TO: its late bound at FROM_LOW or later and its early bound before TO. It
# succeeds when that onset certainly lies there: its early bound at FROM_HIGH or later, so the words
# began after FROM, and its late bound before TO. It fails with found_sound set when the bounds cannot
# tell, and with found_sound empty when no such sound may start there.
words_heard() {
  local i
  found_sound=
  for i in "${!sound_on[@]}"; do
    ((sound_len[i] > sound_max_ms * 1000 && sound_on[i] >= $1 && sound_on_early[i] < $3)) || continue
    found_sound=$i
    ((sound_on_early[i] >= $2 && sound_on[i] < $3))
    return
  done
  return 1
}

# answer_sound_matches SOUND: identify the answer chime's two G5-C6-E6 sequences in the
# actual recording, not merely an onset near answer-ready. A mismatch is inconclusive: room
# acoustics, noise, or speech overlapping the sound can hide the tones.
answer_sound_matches() {
  python3 - "$recording" "${sound_at[$1]}" "$sample_rate" <<'PY'
import array
import math
import sys
import wave

path, start, rate = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
with wave.open(path, "rb") as wav:
    if wav.getnchannels() != 1 or wav.getsampwidth() != 2 or wav.getframerate() != rate:
        sys.exit(1)
    wav.setpos(start)
    pcm = array.array("h", wav.readframes(round(rate * .56)))
if sys.byteorder == "big":
    pcm.byteswap()
frequencies = (783.99, 1046.50, 1318.51)
for offset, expected in ((.03, 0), (.11, 1), (.19, 2), (.36, 0), (.44, 1), (.52, 2)):
    begin = round(offset * rate)
    window = pcm[begin:begin + round(.02 * rate)]
    if len(window) != round(.02 * rate):
        sys.exit(1)
    powers = []
    for frequency in frequencies:
        coefficient = 2 * math.cos(2 * math.pi * frequency / rate)
        a = b = 0.0
        for sample in window:
            a, b = sample + coefficient * a - b, a
        powers.append(a * a + b * b - coefficient * a * b)
    if powers[expected] <= 0 or any(powers[expected] < 1.5 * power for i, power in enumerate(powers) if i != expected):
        sys.exit(1)
PY
}
# Compare each candidate with two independently played references from this recording.
# Alignment and gain absorb device latency and level, while the reference pair bounds
# repeatability. The result detects residuals above its reported fraction of chime RMS;
# speech below that resolution is not ruled out.
answer_sound_residual() {
  python3 - "$recording" "$sample_rate" "${sound_at[$1]}" "${sound_at[$2]}" "${sound_at[$3]}" "${sound_len[$1]}" "${sound_len[$2]}" "${sound_len[$3]}" <<'PY'
import array
import math
import sys
import wave

path, rate, first, second, candidate, *durations = sys.argv[1:]
rate = int(rate)
positions = list(map(int, (first, second, candidate)))
# Compare the entire detected candidate, including any sound joined to the
# reference's tail. The rest of the reference window is recorded silence.
length = (rate * max(map(int, durations)) + 999999) // 1000000
if length <= 0 or length > rate:
    sys.exit(1)
margin = round(rate * .006)
with wave.open(path, "rb") as wav:
    if wav.getnchannels() != 1 or wav.getsampwidth() != 2 or wav.getframerate() != rate:
        sys.exit(1)
    clips = []
    for position in positions:
        if position < margin:
            sys.exit(1)
        wav.setpos(position - margin)
        samples = array.array("h", wav.readframes(length + 2 * margin))
        if sys.byteorder == "big":
            samples.byteswap()
        if len(samples) != length + 2 * margin:
            sys.exit(1)
        clips.append(samples)

reference = clips[0][margin:margin + length]
reference_power = sum(x * x for x in reference)
if reference_power < length * 100 * 100:
    sys.exit(1)
def score(clip, shift, stride):
    target = clip[margin + shift:margin + shift + length]
    pairs = zip(reference[::stride], target[::stride])
    dot = xx = yy = 0
    for x, y in pairs:
        dot += x * y
        xx += x * x
        yy += y * y
    return dot / math.sqrt(xx * yy) if xx and yy else -1

def residual(clip):
    # Search coarse lags first, then refine at the recording's sample rate.
    step = 4
    coarse = max(range(-margin, margin + 1, step), key=lambda lag: score(clip, lag, step))
    shifts = range(max(-margin, coarse - step), min(margin, coarse + step) + 1)
    shift = max(shifts, key=lambda lag: score(clip, lag, 1))
    target = clip[margin + shift:margin + shift + length]
    gain = sum(x * y for x, y in zip(reference, target)) / reference_power
    if gain < .5 or gain > 2:
        return float("inf")
    scale = math.sqrt(reference_power / length) * gain
    block = max(1, round(rate * .04))
    return max(math.sqrt(sum((target[j] - gain * reference[j]) ** 2
                             for j in range(i, min(i + block, length))) / min(block, length - i)) / scale
               for i in range(0, length, block))

variation = residual(clips[1])
observed = residual(clips[2])
limit = max(.04, 3 * variation + .01)
if not math.isfinite(variation) or limit > .12:
    sys.exit(1)
print(f"{observed:.4f} {limit:.4f}")
if not math.isfinite(observed) or observed > limit:
    sys.exit(1)
PY
}


# Wait for both phases of LED 2's flash. An unreadable device is not evidence
# that the light flashed.
agent_flash() {
  local until_ms colour green=false dark=false read_any=false read_failed=false
  local began ended previous_start=0 coverage_start=0 covered=false
  until_ms=$(($(now_ms) + 5000))
  while (($(now_ms) < until_ms)); do
    began=$(now_ms)
    if colour=$(unit_command light-state --led 2 2>"$work_dir/light2.err"); then
      ended=$(now_ms)
      read_any=true
      case "$colour" in
        green | 0,255,0) green=true ;;
        off | 0,0,0) dark=true ;;
      esac
      [[ $green == true && $dark == true ]] && { pass 'ask-agent: LED 2 flashed green and off'; return; }
      # A read can occur anywhere between its start and end. To rule out
      # missing a 500 ms phase, cover a full second with every possible
      # interval between successive reads shorter than that phase.
      if ((previous_start == 0 || ended - previous_start >= 500)); then
        coverage_start=$ended
      elif ((began - coverage_start >= 1000)); then
        covered=true
      fi
      previous_start=$began
    else
      read_failed=true
      previous_start=0
    fi
    sleep 0.1
  done
  [[ $read_any == true ]] || unknown 'ask-agent: cannot read LED 2'
  [[ $read_failed == false ]] || unknown 'ask-agent: some LED 2 reads failed before its flash was observed'
  [[ $covered == true ]] || unknown 'ask-agent: LED 2 reads were too slow to establish whether it flashed'
  fail "ask-agent: LED 2 did not flash green and off (last reading $colour)"
}
agent_reply_row() {
  local session=$1 text=$2 deadline record
  deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    record=$(api_get "/api/sessions/$session/voice-record") || unknown 'ask-agent: cannot read the voice record'
    jq -e --arg text "$text" '[.. | objects | select(.text? == $text and .held? == true)] | length == 1' >/dev/null <<<"$record" && return
    (($(now_ms) < deadline)) || fail 'ask-agent: expected reply is not held in the voice record'
    sleep 0.2
  done
}


step_ask_agent() {
  local envoy_url session probe_session pi_session body deadline record ready1 ready2 go1 go2 early1 early2 start1 start2 spoken1 spoken2 i
  local reply='The fictional bridge is ready.' tell='The fictional bridge has new information.'
  local cal_from=() cal_to=() cal_until=() cal_sound=() residual residual_value residual_limit
  envoy_url=$(setting GHOST_WISPR_VOICE_ENVOY_URL voice envoy_url) \
    || unknown 'ask-agent: the unit names no Envoy URL'
  start_rig_run "$voice_gptlive"
  for i in 0 1; do
    play_alone answer
    cal_from+=("$alone_from")
    cal_to+=("$alone_to")
    sleep 1
    cal_until+=("$(now_ms)")
  done
  probe_out="$work_dir/probe.out"
  timeout "$((answer_timeout + event_timeout * 4))" "$binary" agent-probe --envoy "$envoy_url" \
    --reply "$reply" --print --wait "$answer_timeout" >"$probe_out" 2>"$work_dir/probe.err" &
  probe_pid=$!
  probe_step registered $(($(now_ms) + event_timeout * 1000)) || fail "ask-agent: probe did not register: $(probe_says)"
  probe_session=$(jq -r '.session' <<<"$probe_json")
  [[ -n $probe_session && $probe_session != null ]] || fail 'ask-agent: probe returned no session id'
  play_clip question "$question"
  wait_for_event voice_exchange_started 1 $(($(now_ms) + event_timeout * 1000)) || fail 'ask-agent: no exchange started'
  session=$(jq -r '.session_id // empty' <<<"$event_json")
  [[ -n $session ]] || fail 'ask-agent: exchange has no recording session'
  probe_step received $(($(now_ms) + answer_timeout * 1000)) || fail "ask-agent: probe received no request: $(probe_says)"
  pi_session=$(jq -r '.from // empty' <<<"$probe_json")
  body=$(jq -r '.text // empty' <<<"$probe_json")
  [[ -n $pi_session && $body == *"$request_words"* && $body == *"Recorder session $session"* && $body == *"capture clock"* && $body == *"UTC"* && $body == *"GET /api/sessions/$session/segments"* && $body == *"timestamp"* ]] \
    || fail 'ask-agent: request lacks its expected words or recording pointer'
  pass 'ask-agent: probe received the request words and recording pointer'
  deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    record=$(api_get "/api/sessions/$session/voice-record") || unknown 'ask-agent: cannot read the voice record'
    jq -e --arg target "$probe_session" '[.[].messages[]? | select(.name == "ask_agent" and (.target == $target or .target == ("session:" + $target)))] | length == 1' >/dev/null <<<"$record" && break
    (($(now_ms) < deadline)) || fail 'ask-agent: no message row for the probe'
    sleep 0.2
  done
  pass 'ask-agent: the message row names the probe'
  wait_for_event voice_answer_ready 1 $(($(now_ms) + answer_timeout * 1000)) || fail 'ask-agent: no answer-ready event for the reply'
  check_voice_event voice_answer_ready "$event_json" "$session"
  ready1=$event_at
  agent_reply_row "$session" "$reply"
  agent_flash
  # Let the 660 ms answer sound finish before the go-ahead opens the next exchange.
  sleep 1
  play_clip go-ahead "$go_ahead"
  go1=$clip_ended; early1=$clip_end_early; start1=$clip_started
  spoken_after "$session" "$go1" $((go1 + event_timeout * 1000)) || fail 'ask-agent: no voice_spoken after the first go-ahead'
  spoken1=$(mono_ms "$event_json")
  wait "$probe_pid" || fail "ask-agent: probe failed: $(probe_says)"
  probe_pid=
  "$binary" agent-probe --envoy "$envoy_url" --reply "$reply" --tell "$tell" --tell-to "$pi_session" \
    --wait "$event_timeout" >"$work_dir/tell.out" 2>"$work_dir/tell.err" \
    || fail 'ask-agent: unsolicited send failed'
  wait_for_event voice_answer_ready 2 $(($(now_ms) + answer_timeout * 1000)) || fail 'ask-agent: no answer-ready event for the unsolicited message'
  check_voice_event voice_answer_ready "$event_json" "$session"
  ready2=$event_at
  agent_reply_row "$session" "$tell"
  agent_flash
  sleep 1
  play_clip go-ahead "$go_ahead"
  go2=$clip_ended; early2=$clip_end_early; start2=$clip_started
  spoken_after "$session" "$go2" $((go2 + event_timeout * 1000)) || fail 'ask-agent: no voice_spoken after the second go-ahead'
  spoken2=$(mono_ms "$event_json")
  analyse_rig
  [[ $recording_continuous == true ]] \
    || unknown 'ask-agent: recording continuity was not established; speech may be missing'
  local ready_times=("$ready1" "$ready2") clip_starts=("$start1" "$start2") limit sound j
  for i in 0 1; do
    onset_between $((cal_from[i] - lead_ms)) $((cal_from[i] - lead_ms)) "${cal_to[i]}"
    [[ $? == 0 && $maybe_sound == "$found_sound" ]] \
      || unknown 'ask-agent: cannot identify the answer sound played alone for calibration'
    sound=$found_sound
    ((sound_off[sound] <= cal_until[i])) \
      || unknown 'ask-agent: the calibration sound did not end before the next activity'
    for j in "${!sound_on[@]}"; do
      ((j == sound)) && continue
      if ((sound_off[j] > cal_from[i] - lead_ms && sound_on_early[j] < cal_until[i])); then
        unknown 'ask-agent: another sound may overlap the answer calibration'
      fi
    done
    answer_sound_matches "$sound" \
      || unknown 'ask-agent: the calibration does not contain the answer sound notes'
    cal_sound+=("$sound")
  done
  for i in 0 1; do
    deadline=${ready_times[i]}
    limit=$((deadline + sound_max_ms))
    ((clip_starts[i] < limit)) && limit=${clip_starts[i]}
    onset_between $((deadline - lead_ms)) $((deadline - lead_ms)) "$limit"
    case $? in
      1)
        ((recording_end_early >= limit)) || unknown 'ask-agent: recording ended before the answer sound window'
        fail 'ask-agent: no answer sound at the Jabra'
        ;;
      2) unknown 'ask-agent: cannot bound the answer sound at the Jabra' ;;
    esac
    [[ $maybe_sound == "$found_sound" ]] || unknown 'ask-agent: more than one sound may start in the answer sound window'
    sound=$found_sound
    # A longer sound can contain speech joined to the chime; a short one cannot establish
    # all six notes. Do not turn either into evidence that the held answer stayed silent.
    ((sound_len[sound] >= 530000 && sound_len[sound] <= 800000)) \
      || unknown 'ask-agent: cannot distinguish the answer sound from speech at the Jabra'
    answer_sound_matches "$sound" \
      || unknown 'ask-agent: cannot distinguish the answer sound from speech at the Jabra'
    for j in "${!sound_on[@]}"; do
      ((j == sound)) && continue
      if ((sound_off[j] > deadline - lead_ms && sound_on_early[j] < clip_starts[i])); then
        unknown 'ask-agent: another sound may be speech before go-ahead'
      fi
    done
    ((sound_off[sound] <= clip_starts[i])) \
      || unknown 'ask-agent: the answer sound may overlap go-ahead'
    residual=$(answer_sound_residual "${cal_sound[0]}" "${cal_sound[1]}" "$sound") \
      || unknown 'ask-agent: calibration is unstable or the answer sound differs from the sound played alone'
    read -r residual_value residual_limit <<<"$residual"
    note "ask-agent: answer sound residual $residual_value of chime RMS, limit $residual_limit; speech below this resolution is not ruled out"
    pass 'ask-agent: answer sound reached the Jabra'
  done
  if ! words_heard "$early1" "$go1" "$spoken1"; then
    [[ -z $found_sound ]] || unknown 'ask-agent: cannot bound the first answer after go-ahead'
    fail 'ask-agent: no first answer heard after go-ahead'
  fi
  if ! words_heard "$early2" "$go2" "$spoken2"; then
    [[ -z $found_sound ]] || unknown 'ask-agent: cannot bound the unsolicited answer after go-ahead'
    fail 'ask-agent: no unsolicited answer heard after go-ahead'
  fi
  pass 'ask-agent: both answers were spoken after go-ahead'
}

# device_card DEVICE: the sound card a speaker_device or mic_device setting names: its CARD=, or the
# whole setting when it is a card's name; it fails for a PCM with no card, such as default.
device_card() {
  if [[ $1 =~ CARD=([^,]+) ]]; then
    printf '%s\n' "${BASH_REMATCH[1]}"
  elif [[ -n $1 && $1 != *:* ]]; then
    printf '%s\n' "$1"
  else
    return 1
  fi
}

# card_index CARD: the index of CARD in /proc/asound/cards, as the unit's findCard finds it: the
# card whose id is CARD, or holds it, or whose name holds it, in any case. It fails when none does.
card_index() {
  local line id name
  while IFS= read -r line; do
    [[ $line =~ ^[[:space:]]*([0-9]+)\ \[([^[:space:]]+)[[:space:]]*\]:\ (.*)$ ]] || continue
    id=${BASH_REMATCH[2]}
    name=${BASH_REMATCH[3]}
    if [[ ${id,,} == "${1,,}" || ${id,,} == *"${1,,}"* || ${name,,} == *"${1,,}"* ]]; then
      printf '%s\n' "${BASH_REMATCH[1]}"
      return 0
    fi
  done <"$asound_root/cards"
  return 1
}

# speaker_status: set status_path to the /proc status file of the speaker's playback
# substream: the card speaker_device names (as findCard finds it) and its first playback device.
speaker_status() {
  local device card dev index pcm
  device=$(setting GHOST_WISPR_SPEAKER_DEVICE '' speaker_device) || device=
  card=$(device_card "$device") \
    || unknown "playback-cancel: the speaker plays to \"${device:-default}\", which names no sound card whose status the step can read"
  [[ $device =~ DEV=([0-9]+) ]] && dev=${BASH_REMATCH[1]}
  index=$(card_index "$card") || unknown "playback-cancel: $asound_root/cards lists no card $card"
  if [[ -z ${dev:-} ]]; then
    pcm=$(find "$asound_root/card$index" -maxdepth 1 -name 'pcm*p' 2>/dev/null | LC_ALL=C sort | head -n 1)
    dev=${pcm##*/pcm}
    dev=${dev%p}
  fi
  status_path=$asound_root/card$index/pcm${dev}p/sub0/status
  [[ -r $status_path ]] || unknown "playback-cancel: cannot read $status_path"
}

# start_poller: read the speaker substream's status every 5 ms into poll_log, "MS STATE", on now_ms's
# clock (mono_py poll).
poll_log=
start_poller() {
  poll_log="$work_dir/playback.poll"
  : >"$poll_log"
  python3 -c "$mono_py" poll "$status_path" "$poll_log" 2>"$work_dir/poller.err" &
  poller_pid=$!
}

stop_poller() {
  if [[ -n $poller_pid ]]; then
    kill "$poller_pid" 2>/dev/null
    wait "$poller_pid" 2>/dev/null
    poller_pid=
  fi
}

# running_ms: how long the poller has seen the speaker stream running so far.
running_ms() {
  awk '{ if (state == "RUNNING") total += $1 - last; last = $1; state = $2 } END { print total + 0 }' "$poll_log"
}

# step_playback_cancel: verification c-playback-pi. No audio of the cancelled input may be heard
# cancel_heard_ms after the cancel, at the rig microphone: the last sound the rig hears from each
# stop (the stop line of the timing log) until its next question's chime can start, at least
# stop_silence_ms later, must end by then (cancel_heard), so that a word after a pause in the speech
# does not pass. The chime must be the chime alone, heard no longer than the calibration give or
# take chime_tolerance_ms; and nothing else may start after it before that question's answer can be
# heard, since the next question plays into the microphone, not the speaker. When the timing log
# gives "audible" times for the chime and the answer, the earliest the answer can be heard at the rig
# is the chime's onset in the same recording, in exact samples, plus the time between their audible
# times: the speaker's latency, the room and the rig's delay are the same for both, so they cancel
# (answer_earliest). Without them, the answer's first_audio, when the Output handed its first frame
# to the speaker, is the threshold. The calibration is how long the rig hears the wake sound played
# alone, as the voice plays it, through ghost-wispr play-sound at the step's start, before any
# question: in this room, at this threshold, with this build's sound. Nothing else plays after a
# stop: the voice has no stop sound. ALSA's queue is not the measure: after a cancel the Output can
# keep the stream running and fill it with silence. Underruns are the lines the speaker logs for
# each one; the poller's XRUN states cross-check them; the calibration plays before the poller
# starts, so that its stream, another process's, is not counted.
#
# Known limits. A leak can hide only where it runs into the next question's chime, with less than
# silence_ms between them: the part of it outside the chime must add at most chime_tolerance_ms to
# the chime as the rig hears it, and any of it that plays during the chime is not told apart. A leak
# that starts less than chime_attack_us, two audible_error_us, the voice's lead (its resampler's
# filter, about 1.4 ms) and the clock's 200 ppm before the next answer is heard, about 9 ms, is not
# told apart from the answer. Without audible times, or with a disruption between the chime's and the
# answer's, the window is the speaker's whole queue before first_audio, about 40 ms on the Pi: a leak
# that starts at or after first_audio is not told apart, and one that may start before it reads
# UNKNOWN.
#
# chime_attack_us is how late the rig can first hear the chime past its true start: its first note
# rises over 5 ms (internal/voice/chime.go) and is loud only at a peak of its 659 Hz sine, at most
# 0.8 ms on. audible_error_us is how far ALSA's account of when a sample leaves its buffer can be off
# for a USB speaker, which moves audio in 1 ms frames: an assumption of the rig, not a measured bound.
readonly chime_attack_us=6000 audible_error_us=1000

# answer_earliest WAKE_MS FIRST_MS CHIME: set answer_from to the earliest sample of the recording at
# which the rig can hear the answer whose first_audio is FIRST_MS, after the chime that starts sound
# CHIME, the question's wake sound (its wake_heard WAKE_MS). It fails, setting nothing and answer_why
# to why, when the recording is not shown continuous (recording_continuous); when the timing log
# gives no audible time for that chime, from lead_ms before WAKE_MS to wake_max_ms after it, or none
# for the answer's own speech, or more than one (audible_of_speech); when the speaker had a
# disruption between the two (a replay, an underrun or a failure), which can make the chime play
# later than its audible time; or when it gives the answer's no later than the chime's.
#
# Both sounds left the same Output for the same speaker, so the rig hears each a latency after its
# audible time, the same for both. The rig hears the answer's first sound (the time between their
# audible times) after the chime's first sample, at the rig's rate of the driver's clock, less 200
# ppm; the chime's first sample is no later than its onset in the recording, less chime_attack_us.
# Each term is taken at its earliest: the answer's time less its lead (its resampler's filter can
# sound before its first sample lands) and its error, the chime's plus its error, each less
# audible_error_us for the device's account, and rounded down a sample, so answer_from is never late.
# The time between the two counts in samples of the file only while the capture lost none between
# them: samples a capture overrun drops move every later sound earlier in the file (Sol's review of
# #156 at 053df77c), so the comparison needs the recording shown continuous.
answer_from=
answer_why=
answer_earliest() {
  local chime answer chime_at chime_err chime_seen answer_at answer_lead answer_err answer_seen gap_us
  if [[ $recording_continuous != true ]]; then
    answer_why='the recording is not shown continuous (an overrun, a suspend, a break in the capture substream, or no substream named), so the time between the chime and the answer does not count in its samples'
    return 1
  fi
  answer_why='the timing log gives no audible times for the chime and the answer'
  chime=$(audible_of chime $(($1 - lead_ms)) $(($1 + wake_max_ms)))
  [[ -n $chime ]] || return 1
  answer=$(audible_of_speech "$2")
  case $answer in
    none)
      answer_why="the timing log gives no audible time for the answer's own speech (the speech its first_audio names)"
      return 1
      ;;
    ambiguous)
      answer_why="the timing log gives more than one audible time, or first_audio, that could be the answer's own speech"
      return 1
      ;;
  esac
  read -r chime_at _ chime_err chime_seen <<<"$chime"
  read -r answer_at answer_lead answer_err answer_seen <<<"$answer"
  whole_number "$chime_at" && whole_number "$answer_at" && whole_number "$chime_err" && whole_number "$answer_lead" \
    && whole_number "$answer_err" && whole_number "$chime_seen" && whole_number "$answer_seen" || return 1
  if ((chime_seen != answer_seen)); then
    answer_why="the speaker had $((answer_seen - chime_seen)) disruptions (replays, underruns or failures) between the chime's audible time and the answer's, which can make the chime play later than its audible time"
    return 1
  fi
  gap_us=$(((answer_at - answer_lead - answer_err) - (chime_at + chime_err) - 2 * audible_error_us))
  if ((gap_us < 0)); then
    answer_why="the answer's audible time is within its error of the chime's"
    return 1
  fi
  answer_from=$((sound_at[$3] - chime_attack_us * sample_rate / 1000000 + gap_us * sample_rate * 4999 / (1000000 * 5000) - 1))
}
# leak_beside_chime I Q: set beside_fail, once, when two sounds each certainly end more than
# cancel_heard_ms after stop I and certainly start before the first_audio of question Q's answer.
# It leaves out the resume's start sound, including a sound that may start in its window when the
# recording cannot tell it apart. Of the remaining sounds, only the next question's chime may precede
# its answer's first_audio, so one of two such sounds is audio of the cancelled answer,
# whichever is the chime. That holds where the recording's times cannot tell which sound is the
# chime: after an overrun its early bounds come from its start alone, early by the audio the overrun
# dropped, and a word just before the chime may then start where the chime belongs (Sol's run of #149
# at 44738566 read UNKNOWN so). cancel_fail_proven reports it as a FAIL after any FAIL of how long a
# stop's speech was heard, which measures the tail, and before any UNKNOWN of the step.
leak_beside_chime() {
  local s count=0 stop=${stop_ats[$1]} first=${question_firsts[$2]}
  [[ -n $first && -z $beside_fail ]] || return 0
  for s in "${!sound_on[@]}"; do
    [[ ${start_sounds-} == *" $s "* ]] && continue
    # With the resume's start sound not told apart, a sound that may start where it belongs may be it.
    [[ ${start_unknown-} == *" $1 "* ]] && ((sound_on[s] >= resume_ats[$1] - lead_ms && sound_on_early[s] < resume_reads[$1] + start_sound_max_ms)) && continue
    ((sound_off_early[s] > stop + cancel_heard_ms && sound_on[s] < first)) && count=$((count + 1))
  done
  ((count < 2)) \
    || beside_fail="playback-cancel stop $(($1 + 1)): a sound at the rig microphone starts beside the next question's chime, before its answer's first audio: $count sounds there each end more than $cancel_heard_ms ms after the stop, where only the chime belongs, so at least one is audio of the cancelled answer (the recording's times cannot tell which is the chime)"
}
# cancel_fail_proven: FAIL with what the stops timed so far prove, if anything: a tail heard over
# cancel_heard_ms even at its early bound (the longest such), else two sounds beside a chime
# (beside_fail). A proven FAIL outranks a verdict the recording cannot decide, so every UNKNOWN of
# the step from its first stop's timing on comes through cancel_unknown, after it.
cancel_fail_proven() {
  local s worst=
  for s in "${!heard_early[@]}"; do
    ((heard_early[s] > cancel_heard_ms)) || continue
    [[ -n $worst ]] && ((heard[s] <= heard[worst])) || worst=$s
  done
  [[ -z $worst ]] \
    || fail "playback-cancel: a stop's speech was heard at the rig microphone ${heard[worst]} ms after it, more than $cancel_heard_ms ms (no earlier than ${heard_early[worst]} ms after it)"
  [[ -z $beside_fail ]] || fail "$beside_fail"
}
# cancel_unknown MESSAGE: UNKNOWN with MESSAGE, after any FAIL the stops timed so far prove.
cancel_unknown() {
  cancel_fail_proven
  unknown "$1"
}
# play_alone NAME: ghost-wispr play-sound NAME, Wispr's NAME sound played once alone on the speaker;
# alone_from and alone_to are when the step started it and when it returned.
alone_from=
alone_to=
play_alone() {
  local rc
  alone_from=$(now_ms)
  unit_command play-sound "$1" >"$work_dir/play-sound.out" 2>"$work_dir/play-sound.err"
  rc=$?
  alone_to=$(now_ms)
  subcommand_missing "$rc" "$work_dir/play-sound.err" \
    && unknown "$step: this build has no ghost-wispr play-sound, which plays the $1 sound alone to calibrate the rig"
  ((rc == 0)) \
    || unknown "$step: ghost-wispr play-sound $1 exited $rc, so the rig is not calibrated: $(head -c 300 "$work_dir/play-sound.err" | tr '\n' ' ')"
}
# calibration NAME FROM TO UNTIL NEXT LATER: how long the rig hears the NAME sound that play_alone
# played from FROM to TO: the first sound that starts then, which must end, with no other sound
# starting, before UNTIL, a quiet boundary before NEXT plays. It sets calib_sound and calib_sound_len (in us),
# or calib_why when the recording cannot tell which sound it is or how long the rig hears it alone,
# and notes how long LATER, the same sound after a stop, may be heard. A calibration decides only
# whether a later sound is that sound alone, so the step reads calib_why as UNKNOWN only after any
# FAIL.
calib_sound=
calib_sound_len=
calib_why=
calibration() {
  local ms
  calib_sound=
  calib_sound_len=
  calib_why=
  onset_between $(($2 - lead_ms)) $(($2 - lead_ms)) "$3"
  case $? in
    1) calib_why="playback-cancel: no sound at the rig microphone while ghost-wispr play-sound played the $1 sound alone" ;;
    2) calib_why="playback-cancel: a sound at the rig microphone starts between $((sound_on_early[maybe_sound] - $2)) and $((sound_on[maybe_sound] - $2)) ms from when ghost-wispr play-sound played the $1 sound alone, so whether it is the $1 sound is not known" ;;
    0)
      if ((maybe_sound != found_sound)); then
        calib_why="playback-cancel: a sound at the rig microphone may start before the one that starts while ghost-wispr play-sound played the $1 sound alone, so which one is the $1 sound is not known"
      else
        calib_sound=$found_sound
      fi
      ;;
  esac
  [[ -n $calib_sound ]] || return 0
  calib_sound_len=${sound_len[calib_sound]}
  ms=$(((calib_sound_len + 500) / 1000))
  ((sound_off[calib_sound] <= $4)) \
    || calib_why="playback-cancel: the sound at the rig microphone while ghost-wispr play-sound played the $1 sound alone is heard for $ms ms, into $5, so how long the rig hears the $1 sound alone is not known"
  ((calib_sound + 1 >= ${#sound_on[@]} || sound_on_early[calib_sound + 1] >= $4)) \
    || calib_why=${calib_why:-"playback-cancel: another sound at the rig microphone may start $((sound_on_early[calib_sound + 1] - sound_off[calib_sound])) ms after the $1 sound that ghost-wispr play-sound played alone, before $5, so how long the rig hears the $1 sound alone is not known"}
  [[ -n $calib_why ]] \
    || note "playback-cancel: calibration: the $1 sound played alone (ghost-wispr play-sound) is heard at the rig microphone for $ms ms above $rig_threshold_db dB; $6 after a stop may be heard for up to $((ms + chime_tolerance_ms)) ms (the calibration and $chime_tolerance_ms ms)"
}
step_playback_cancel() {
  local i q wake first spoken_count speech_at wait_ms pause_sent stop_ats=() resume_ats=() resume_reads=() question_starts=() question_wakes=()
  local question_firsts=() heard=() heard_early=() deadline max xruns streams ways next chime boundary_unknown
  local underruns played worst rc calib_from calib_to calib_until calib calib_len calib_ms calib_unknown audible_noted=
  local start_calib_from start_calib_to start_calib start_calib_len start_calib_unknown start_sounds=' ' start_unknown=' '
  local beside_fail=
  speaker_status
  start_rig_run
  # Leave quiet between calibration windows as well as before the first question.
  # The wake window ends halfway through that quiet, before the start sound's
  # conservative capture onset can reach back across its command boundary.
  play_alone wake
  calib_from=$alone_from calib_to=$alone_to
  sleep "$idle_seconds"
  calib_until=$((calib_to + idle_seconds * 500))
  play_alone start
  start_calib_from=$alone_from start_calib_to=$alone_to
  sleep "$idle_seconds"
  start_poller
  for ((i = 1; i <= stops; i++)); do
    play_clip "playback-cancel stop $i question" "$question"
    question_starts+=("$clip_started")
    wait_for_timing first_audio "$clip_started" $((clip_ended + event_timeout * 1000)) \
      || timing_fail "playback-cancel stop $i: the voice did not start speaking within $event_timeout s (no first_audio)"
    speech_at=$timing_at
    wake=$(timing_first wake_heard "$clip_started" "$speech_at") \
      || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    question_wakes+=("$wake")
    question_firsts+=("$speech_at")
    if ((i == 1)); then
      deadline=$(($(now_ms) + event_timeout * 1000))
      until awk -v from="$speech_at" '$1 >= from && $2 == "RUNNING" { found = 1 } END { exit !found }' "$poll_log"; do
        (($(now_ms) < deadline)) \
          || unknown "playback-cancel: the poller never saw $status_path running within $event_timeout s of the voice's first audio: it reads another device"
        sleep 0.1
      done
      pass "playback-cancel: the poller sees the speaker's stream run at $status_path"
    fi
    wait_ms=$((200 + RANDOM % 2300))
    sleep "$(awk -v ms=$((speech_at + wait_ms - $(now_ms))) 'BEGIN { printf "%.3f", (ms > 0 ? ms : 0) / 1000 }')"
    # The stop is a pause (POST /api/pause): its gate closing cancels the speaker's output (R3), so
    # the step times the output's cancel, not the voice's own stop. Capture resumes once the stop's
    # quiet has been recorded, and the resume plays the start sound, which the step tells apart by
    # its calibration.
    pause_sent=$(now_ms)
    api_post /api/pause >/dev/null || fail "playback-cancel stop $i: POST /api/pause failed"
    wait_for_timing stop "$pause_sent" $((pause_sent + event_timeout * 1000)) \
      || timing_fail "playback-cancel stop $i: no stop line in the timing log within $event_timeout s of POST /api/pause"
    stop_ats+=("$timing_at")
    sleep 1.5
    resume_capture "playback-cancel stop $i: "
    resume_ats+=("$resume_sent")
    resume_reads+=($((resume_sent + capturing_ms)))
    note "playback-cancel stop $i: POST /api/pause stopped the answer; capture resumed $((resume_sent - timing_at)) ms after the stop, and Deepgram connected $connected_ms ms after the resume"
    # Keep the next question's chime out of the resume's start sound. Allow its latest start,
    # the calibration command's full playback, and the same quiet interval used after calibration.
    sleep "$(awk -v ms=$((start_sound_max_ms + start_calib_to - start_calib_from + idle_seconds * 1000)) 'BEGIN { printf "%.3f", ms / 1000 }')"
  done
  # The underrun check needs its playback: answers to their end until there is enough.
  deadline=$(($(now_ms) + 3 * playback_seconds * 1000 + event_timeout * 1000))
  while (($(running_ms) < playback_seconds * 1000)); do
    (($(now_ms) < deadline)) || unknown "playback-cancel: only $(($(running_ms) / 1000)) s of playback in the time allowed; the underrun check needs $playback_seconds s"
    spoken_count=$(ws_count voice_spoken)
    play_clip 'playback-cancel playback' "$question"
    question_starts+=("$clip_started")
    wait_spoken $((spoken_count + 1)) $((clip_ended + event_timeout * 1000)) 'playback-cancel playback'
    wake=$(timing_first wake_heard "$clip_started" 9999999999999) \
      || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    first=$(timing_first first_audio "$clip_started" 9999999999999) \
      || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
    question_wakes+=("$wake")
    question_firsts+=("$first")
    sleep "$idle_seconds"
  done
  played=$(running_ms)
  stop_poller
  # The audible and first_audio lines, before the recording stops and the step reads the rest of the
  # journal: an answer's audible line is the one that names its first_audio's speech.
  audible_lines=$(timing_events | jq -c 'select(.event == "audible" or .event == "first_audio")') \
    || unknown "voice timing log: cannot read the journal of $unit (process $unit_pid)$(journal_error)"
  analyse_rig
  calibration wake "$calib_from" "$calib_to" "$calib_until" "the quiet before the start sound's calibration" 'a chime'
  calib=$calib_sound calib_len=$calib_sound_len calib_unknown=$calib_why
  calib_ms=$(((${calib_len:-0} + 500) / 1000))
  calibration start "$start_calib_from" "$start_calib_to" "${question_starts[0]}" "the step's first question" 'the start sound'
  start_calib=$calib_sound start_calib_len=$calib_sound_len start_calib_unknown=$calib_why
  boundary_unknown=
  # The start sound of each resume after a stop: the first sound that certainly starts from the
  # resume (less lead_ms) until start_sound_max_ms after the step read capture resumed. It must be
  # the start sound alone, and the stop's tail leaves it out (start_sounds). With no such sound told
  # apart, the stop's window ends at the resume (start_unknown), and the step is UNKNOWN.
  for i in "${!stop_ats[@]}"; do
    onset_between $((resume_ats[i] - lead_ms)) $((resume_ats[i] - lead_ms)) $((resume_reads[i] + start_sound_max_ms))
    rc=$?
    if ((rc == 0 && maybe_sound == found_sound)); then
      start_sounds+="$found_sound "
      if [[ -n $start_calib && -z $start_calib_unknown ]]; then
        ((sound_len[found_sound] <= start_calib_len + chime_tolerance_ms * 1000)) \
          || fail "playback-cancel stop $((i + 1)): the sound at the resume's start sound is not the start sound alone: it lasts $((sound_len[found_sound] / 1000)) ms, more than the calibration, the start sound played alone ($(((start_calib_len + 500) / 1000)) ms), by over $chime_tolerance_ms ms: audio of the cancelled answer runs into it"
      fi
      continue
    fi
    start_unknown+="$i "
    if ((rc == 1)); then
      boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): no sound at the rig microphone where the start sound of the resume after it belongs (up to $start_sound_max_ms ms after the step read capture resumed), so the stop's window ends at the resume"}
    else
      boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): a sound at the rig microphone may start where the start sound of the resume after it belongs, before the one that certainly does, so which one is the start sound is not known, and the stop's window ends at the resume"}
    fi
  done
  for i in "${!stop_ats[@]}"; do
    # Every sound that starts from the stop until the earliest the next question's chime can start
    # (its wake_heard, less lead_ms) is audio after the cancel. The first sound that starts where the
    # chime belongs (up to wake_max_ms after the wake) is taken for the chime, when it certainly
    # starts there and no sound before it may: it must be heard no longer than the calibration and
    # chime_tolerance_ms, and the next sound must not start before the answer's first_audio. With no
    # wake_heard or first_audio for that question, or no sound that is certainly the chime, the
    # window is not known: UNKNOWN, unless what was heard fails, or two sounds lie where only the
    # chime may (leak_beside_chime).
    next=$recording_end_early
    chime=${#sound_on[@]}
    for q in "${!question_starts[@]}"; do
      ((question_starts[q] > stop_ats[i])) || continue
      next=${question_starts[q]}
      if [[ -z ${question_wakes[q]} ]]; then
        boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): the timing log has no wake_heard for the next question, so where its chime belongs is not known"}
        break
      fi
      next=$((question_wakes[q] - lead_ms))
      onset_between "$next" "$next" $((question_wakes[q] + wake_max_ms))
      case $? in
        1)
          boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): no sound at the rig microphone where the next question's chime belongs (up to $wake_max_ms ms after its wake_heard), so the window's end is not known"}
          break
          ;;
        2)
          leak_beside_chime "$i" "$q"
          boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): a sound at the rig microphone starts between $((sound_on_early[maybe_sound] - question_wakes[q])) and $((sound_on[maybe_sound] - question_wakes[q])) ms from the next question's wake_heard, so whether it is the chime, or audio before it, is not known, nor the window's end"}
          break
          ;;
      esac
      if ((maybe_sound != found_sound)); then
        leak_beside_chime "$i" "$q"
        boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): a sound at the rig microphone may start where the next question's chime belongs before the one that certainly does, so which one is the chime is not known, nor the window's end"}
        break
      fi
      chime=$found_sound
      if [[ -n $calib && -z $calib_unknown ]]; then
        ((sound_len[chime] <= calib_len + chime_tolerance_ms * 1000)) \
          || fail "playback-cancel stop $((i + 1)): the sound at the next question's chime is not the chime alone: it lasts $((sound_len[chime] / 1000)) ms, more than the calibration, the wake sound played alone ($calib_ms ms), by over $chime_tolerance_ms ms"
      fi
      if [[ -z ${question_firsts[q]} ]]; then
        boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): the timing log has no first_audio for the next question's answer, so the quiet after its chime cannot be checked"}
      elif answer_earliest "${question_wakes[q]}" "${question_firsts[q]}" "$chime"; then
        # The answer is heard at the rig no earlier than sample answer_from: a sound after the chime
        # that starts before it is audio of the cancelled answer. The NOTE, before any verdict on
        # this stop, shows that the chime timed it (Sol's review of #156 at 21b41d02).
        note "playback-cancel stop $((i + 1)): the next answer is timed against its chime in the same recording"
        if ((chime + 1 < ${#sound_on[@]} && sound_at[chime + 1] < answer_from)); then
          fail "playback-cancel stop $((i + 1)): a sound at the rig microphone starts $(((answer_from - sound_at[chime + 1]) * 1000 / sample_rate)) ms or more before the next question's answer can be heard there (timed against its chime in the same recording): audio of the cancelled answer"
        fi
      else
        # No audible times this build, or none usable (answer_why): first_audio is when the
        # answer's first frame was handed to the speaker (internal/audio, Output.next reads the
        # clock before it writes the frame), so the answer is heard at it or later: a sound after
        # the chime that starts before it is audio of the cancelled answer, and one that may start
        # before it may be.
        if [[ $audible_noted != *"[$answer_why]"* ]]; then
          note "playback-cancel stop $((i + 1)): $answer_why, so a sound after its chime is timed against the answer's first_audio, and a leak that starts within the speaker's queue before it is not seen"
          audible_noted+="[$answer_why]"
        fi
        if ((chime + 1 < ${#sound_on[@]} && sound_on[chime + 1] < question_firsts[q])); then
          fail "playback-cancel stop $((i + 1)): a sound at the rig microphone starts $((sound_on[chime + 1] - sound_off[chime])) ms after the next question's chime ends, before its answer's first audio ($((question_firsts[q] - sound_on[chime + 1])) ms later): audio of the cancelled answer"
        elif ((chime + 1 < ${#sound_on[@]} && sound_on_early[chime + 1] < question_firsts[q])); then
          boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): a sound at the rig microphone starts between $((sound_on_early[chime + 1] - question_firsts[q])) and $((sound_on[chime + 1] - question_firsts[q])) ms from the next answer's first audio, after the chime, so whether it is audio of the cancelled answer is not known"}
        fi
      fi
      break
    done
    # Without the resume's start sound told apart, the stop's window ends at the resume.
    [[ $start_unknown == *" $i "* ]] && ((resume_ats[i] - lead_ms < next)) && next=$((resume_ats[i] - lead_ms))
    ((next <= recording_end_early)) \
      || boundary_unknown=${boundary_unknown:-"playback-cancel stop $((i + 1)): the rig recording shows every sound only up to $((recording_end_early - stop_ats[i])) ms after the stop, before the step's next sound after it"}
    ((next - stop_ats[i] >= stop_silence_ms)) \
      || cancel_unknown "playback-cancel stop $((i + 1)): the step's next sound came $((next - stop_ats[i])) ms after the stop, less than $stop_silence_ms ms"
    cancel_heard "${stop_ats[i]}" "$next" "$chime" \
      || cancel_unknown "playback-cancel stop $((i + 1)): the rig microphone did not hear the speech up to the stop, so it cannot time the cancel"
    heard+=("$heard_ms")
    heard_early+=("$heard_early_ms")
    note "playback-cancel stop $((i + 1)): the rig microphone heard sound until ${heard_ms} ms after the stop (no earlier than ${heard_early_ms} ms: the recording's times for it may be up to $((heard_ms - heard_early_ms)) ms late), then nothing but the resume's start sound until the step's next sound could start, $((next - stop_ats[i])) ms after it"
  done
  # The underruns first: a timing that cannot be decided must not hide them.
  streams=$(journal_records 'speaker stream' | jq -s 'length') \
    || cancel_unknown "playback-cancel: cannot read the speaker stream lines from the journal$(journal_error)"
  ((streams > 0)) || cancel_unknown "playback-cancel: the journal has no \"speaker stream\" line, so the speaker's underrun lines cannot be read"
  underruns=$(journal_records 'speaker underrun' | jq -s 'length') \
    || cancel_unknown "playback-cancel: cannot read the speaker underrun lines from the journal$(journal_error)"
  xruns=$(awk '{ if ($2 == "XRUN" && last != "XRUN") n++; last = $2 } END { print n + 0 }' "$poll_log")
  ((underruns == 0)) || fail "playback-cancel: the speaker logged $underruns underruns over $((played / 1000)) s of playback"
  ((xruns == 0)) || fail "playback-cancel: the speaker logged no underrun, but the poller saw its stream in XRUN $xruns times"
  pass "playback-cancel: 0 underruns over $((played / 1000)) s of playback ($streams speaker streams opened; the poller, which reads every 5 ms and can miss a short underrun, saw no XRUN)"
  # Each stop's true tail lies between its two bounds. PASS when even the late one is within
  # cancel_heard_ms; FAIL when even the early one is over; UNKNOWN otherwise, since the anchors that
  # timed the recording may have been read that late. A FAIL is proven, so it comes before an
  # unknown window's end, and that before an undecided tail, which the window bounds. A calibration
  # the recording cannot decide leaves only the chime checks undecided, so it comes last.
  max=$(maximum "${heard[@]}")
  cancel_fail_proven
  [[ -z $boundary_unknown ]] || unknown "$boundary_unknown"
  if ((max > cancel_heard_ms)); then
    worst=0
    for i in "${!heard[@]}"; do ((heard[i] > heard[worst])) && worst=$i; done
    unknown "playback-cancel: stop $((worst + 1))'s speech was heard at the rig microphone up to ${heard[worst]} ms after it, more than $cancel_heard_ms ms, but no earlier than ${heard_early[worst]} ms after it: the recording's times may be up to $((heard[worst] - heard_early[worst])) ms late, so whether it ended within $cancel_heard_ms ms is not known"
  fi
  [[ -z $calib_unknown ]] || unknown "$calib_unknown"
  [[ -z $start_calib_unknown ]] || unknown "$start_calib_unknown"
  pass "playback-cancel: no stop's speech was heard at the rig microphone $cancel_heard_ms ms after it, and the rig stayed quiet but for the resume's start sound until the step's next sound (the longest $max ms, over $stops stops)"
  ways=$(journal_records 'speaker cancel' | jq -r '.way // ""') \
    || unknown "playback-cancel: cannot read the speaker cancel lines from the journal$(journal_error)"
  note "playback-cancel: the speaker logged $(grep -c . <<<"$ways") cancels: $(grep -cx rewind <<<"$ways") by rewind, $(grep -cx drop <<<"$ways") by drop"
}

# ---- the three states and the paused listener (slice 4) ----

# The settings of a run with the paused listener: it needs the voice on (voice.enabled), and the
# spotter runs on --threads threads.
listener_settings() {
  printf '%s\n' "$voice_on" "GHOST_WISPR_VOICE_PAUSED_LISTENER=$1" "GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=$threads"
}

# start_listener_run on|off: the service on the loopback, capturing, with the listener on or off. A
# build without the listener warns so on /api/status, and the step cannot run: UNKNOWN. With the
# listener on, it returns once the listener is ready (wait_listener_ready).
start_listener_run() {
  local settings
  mapfile -t settings < <(listener_settings "$([[ $1 == on ]] && echo true || echo false)")
  start_voice_run "$loopback_mic" "${settings[@]}"
  status_json=$(api_status) || fail "$step: cannot read $api/api/status"
  if [[ $1 == on ]] && jq -e '[.warnings[]? | strings | select(contains("no paused listener"))] | length > 0' >/dev/null <<<"$status_json"; then
    unknown "$step: this build has no paused listener (built without -tags kws)"
  fi
  [[ $1 == off ]] || wait_listener_ready
}

# wait_listener_ready: wait, for up to --event-timeout, until /api/status reads listener_ready true:
# the listener is on, its spotter has loaded and the Jabra's button is attached. A pause before
# then closes the microphone, and it stays closed once the listener is ready (pause_state.go,
# Pause), so a step that paused at once would find closed where it wants listening. Only a read
# that curl completed within the time left, holding one JSON object whose listener_ready is the
# boolean true, ends the wait; a failed or malformed read is read again, and a read that ends
# after the deadline counts for nothing. A listener not ready by then, or a build whose
# /api/status does not say, is UNKNOWN.
wait_listener_ready() {
  local deadline=$(($(now_ms) + event_timeout * 1000)) left max ready=unread status
  while :; do
    left=$((deadline - $(now_ms)))
    ((left > 0)) || listener_not_ready "$ready"
    ((left <= 5000)) || left=5000
    printf -v max '%d.%03d' $((left / 1000)) $((left % 1000))
    ready=unread
    if status=$(api_status "$max" 2>/dev/null); then
      ready=$(jq -rs 'if length == 1 and (.[0] | type) == "object" then .[0] | if has("listener_ready") | not then "absent" elif .listener_ready == true then "true" elif .listener_ready == false then "false" else "not a boolean" end else "not one JSON object" end' <<<"$status" 2>/dev/null) \
        || ready='not JSON'
    fi
    (($(now_ms) < deadline)) || listener_not_ready "$ready" ' in a read that ended after the deadline'
    case $ready in
      true)
        pass "$step: the paused listener is ready (/api/status listener_ready true)"
        return 0
        ;;
      absent) unknown "$step: this build's /api/status has no listener_ready, so the step cannot wait for the paused listener before it pauses" ;;
    esac
    sleep 0.2
  done
}

# listener_not_ready READING [WHEN]: the wait's UNKNOWN, with the last reading of listener_ready.
listener_not_ready() {
  unknown "$step: the paused listener is not ready within $event_timeout s (/api/status listener_ready $1)${2:-}: its spotter has not loaded or the Jabra's button is not attached"
}

person_answer=
# ask_person TEXT: ask the person at the Pi, one line, and read their answer.
ask_person() {
  printf 'PERSON: %s\n' "$1"
  read -r -t 600 person_answer || unknown "$step: no person answered on the terminal; this step needs one at the Pi"
}

# mic_open: whether a capture substream of the loopback's device 0 is open: the device the unit's
# microphone, the recording one or the paused listener, captures from in an acceptance run.
mic_open() {
  local index status
  index=$(awk '$2 == "[Loopback" { print $1; exit }' "$asound_root/cards")
  [[ -n $index ]] || unknown "$step: $asound_root/cards lists no Loopback card"
  for status in "$asound_root/card$index"/pcm0c/sub*/status; do
    [[ -r $status ]] || unknown "$step: cannot read $status"
    [[ $(head -n 1 "$status") == closed ]] || return 0
  done
  return 1
}

# wait_capture_state STATE NAME: wait for /api/status's capture_state to be STATE.
wait_capture_state() {
  local deadline=$(($(now_ms) + event_timeout * 1000))
  until status_json=$(api_status 2>/dev/null) && jq -e --arg c "$1" '.capture_state == $c' >/dev/null <<<"$status_json"; do
    (($(now_ms) < deadline)) \
      || fail "$step: $2: /api/status reads capture_state $(jq -r '.capture_state // "nothing"' <<<"${status_json:-null}" 2>/dev/null), want $1 within $event_timeout s"
    sleep 0.2
  done
}

# check_state NAME STATE: after NAME, the unit is in STATE (recording, listening or closed): its
# /api/status, its light read back, its saved state, its microphone's capture device and, as the
# person sees it, its Jabra ring all say so (the meeting voice's control table of the three states).
check_state() {
  local name=$1 want=$2 capture light want_light saved want_saved open=closed want_open=open muted want_muted=no
  case $want in
    recording) capture=capturing want_light=red want_saved=0 ;;
    listening) capture=listening want_light=off want_saved=2 ;;
    closed) capture=paused want_light=off want_saved=1 want_open=closed want_muted=yes ;;
  esac
  wait_capture_state "$capture" "$name"
  light=$(unit_command light-state 2>"$work_dir/light.err") \
    || fail "$step: $name: ghost-wispr light-state failed: $(paste -sd ' ' "$work_dir/light.err")"
  [[ $light == "$want_light" ]] || fail "$step: $name: the light reads $light in $want, want $want_light"
  saved=$(app_state "$database" capture_paused) || unknown "$step: cannot read the saved capture state in $database"
  [[ $saved == "$want_saved" ]] || fail "$step: $name: the saved capture state is $saved in $want, want $want_saved"
  mic_open && open=open
  [[ $open == "$want_open" ]] || fail "$step: $name: the microphone's capture device is $open in $want, want $want_open"
  ask_person "Does the Jabra's ring show Muted now? Type yes or no."
  muted=${person_answer,,}
  [[ $muted == yes || $muted == no ]] || unknown "$step: $name: the person answered \"$person_answer\", not yes or no"
  [[ $muted == "$want_muted" ]] || fail "$step: $name: the person sees the Jabra ring Muted: $muted, in $want; want $want_muted"
  pass "$step: $name: $want: capture_state $capture, light $light, saved $saved, microphone $open, Jabra ring Muted $muted"
}

# press BUTTON: the person presses BUTTON once.
press() {
  ask_person "Press the $1 once, then type done."
}

# unit_sockets [all]: service-owned TCP sockets as "LOCAL PEER BYTES_SENT". The all mode includes
# every TCP state and sockets with no byte counter, so a closing socket cannot disappear from view.
unit_sockets() {
  local flags=-tinpH
  [[ ${1:-} != all ]] || flags=-tainpH
  ss "$flags" | awk -v pid="$unit_pid" -v all="${1:-}" '
    function flush() { if (mine && (bytes != "" || all == "all")) print local_address, peer, (bytes == "" ? "-" : bytes) }
    /^[[:upper:]][[:upper:][:digit:]-]*[[:space:]]/ {
      flush()
      mine = index($0, "pid=" pid ",") > 0
      local_address = $4; peer = $5; bytes = ""
    }
    mine && match($0, /bytes_sent:[0-9]+/) { bytes = substr($0, RSTART + 11, RLENGTH - 11) }
    END { flush() }
  '
}

# The same service-owned baseline socket must remain visible after the voice socket disappears.
# An empty or ownerless ss result is not evidence of a close.
vendor_read_sockets() {
  vendor_sockets=$(unit_sockets all) || unknown "$step: cannot read the service's sockets with ss"
  [[ -n $vendor_sockets ]] || unknown "$step: ss shows no readable service-owned sockets"
}

vendor_baseline_visible() {
  local local_addr peer sent
  while read -r local_addr peer sent; do
    [[ -n $local_addr && -n $peer ]] || continue
    if awk -v l="$local_addr" -v p="$peer" '$1 == l && $2 == p { found = 1 } END { exit !found }' <<<"$vendor_sockets"; then
      return 0
    fi
  done <<<"$vendor_baseline"
  unknown "$step: no baseline service socket remains visible in ss; the socket measurement is blind"
}

# Each round records independently, leaving the whole interval after the pause free of resume sounds.
step_pause_closes_vendors() {
  local engine host round local_addr peer sent candidates target_local target_peer
  local pause_sent pause_done read_start read_end first i heard_up_to_pause
  for engine in "${engines[@]}"; do
    case $engine in
      gptlive) host=api.openai.com ;;
      dgagent) host=agent.deepgram.com ;;
    esac
    start_voice_run "$loopback_mic" "$voice_on" "GHOST_WISPR_VOICE_ENGINE=$engine"
    check_timing_log
    calibrate_rig
    for ((round = 1; round <= 20; round++)); do
      start_recording "$rig_mic" "$work_dir/vendor.$unit_runs.$round.wav"
      sleep "$idle_seconds"
      vendor_read_sockets
      vendor_baseline=$vendor_sockets
      play_clip "$step $engine round $round question" "$question"
      wait_for_timing first_audio "$clip_started" $((clip_ended + event_timeout * 1000)) \
        || timing_fail "$step $engine round $round: no first_audio within $event_timeout s"
      first=$timing_at
      vendor_read_sockets
      vendor_baseline_visible
      candidates=0
      target_local= target_peer=
      while read -r local_addr peer sent; do
        [[ -n $local_addr && $peer == *:443 ]] || continue
        if awk -v l="$local_addr" -v p="$peer" '$1 == l && $2 == p { found = 1 } END { exit !found }' <<<"$vendor_baseline"; then
          continue
        fi
        if serves "$peer" "$host"; then
          candidates=$((candidates + 1))
          target_local=$local_addr target_peer=$peer
        fi
      done <<<"$vendor_sockets"
      ((candidates == 1)) || unknown "$step $engine round $round: ss found $candidates new sockets to $host, not one identifiable voice socket"
      pause_sent=$(now_ms)
      api_post /api/pause >/dev/null || fail "$step $engine round $round: POST /api/pause failed"
      pause_done=$(now_ms)
      while :; do
        read_start=$(now_ms)
        vendor_read_sockets
        read_end=$(now_ms)
        vendor_baseline_visible
        if ! awk -v l="$target_local" -v p="$target_peer" '$1 == l && $2 == p { found = 1 } END { exit !found }' <<<"$vendor_sockets"; then
          break
        fi
        ((read_start < pause_done + 500)) \
          || fail "$step $engine round $round: voice socket $target_local to $target_peer remained open more than 500 ms after pause"
        sleep 0.02
      done
      # An ss read straddles the instant it samples; do not date its result before the read ended.
      ((read_end <= pause_sent + 500)) \
        || unknown "$step $engine round $round: the voice socket closed by $((read_end - pause_sent)) ms after the pause request, but its deadline cannot be decided"
      sleep 2
      stop_recording
      analyse_recording "$rig_threshold_db"
      ((recording_end_early >= pause_done + 1500)) \
        || unknown "$step $engine round $round: the rig recording does not cover the silence after the pause"
      heard_up_to_pause=false
      for i in "${!sound_on[@]}"; do
        if ((sound_on[i] <= pause_sent && sound_off_early[i] >= pause_done - silence_ms && sound_off_early[i] > first)); then
          heard_up_to_pause=true
        fi
      done
      [[ $heard_up_to_pause == true ]] \
        || unknown "$step $engine round $round: the rig microphone did not hear the answer up to the pause"
      cancel_heard "$pause_sent" "$recording_end_early" "${#sound_on[@]}" \
        || unknown "$step $engine round $round: the rig microphone cannot time the answer's end"
      if ((heard_early_ms > pause_done - pause_sent + 500)); then
        fail "$step $engine round $round: sound continued for at least $((heard_early_ms - (pause_done - pause_sent))) ms after pause"
      fi
      ((heard_ms <= 500)) \
        || unknown "$step $engine round $round: sound ended between $((heard_early_ms - (pause_done - pause_sent))) and $heard_ms ms after pause, so the 500 ms limit cannot be decided"
      note "$step $engine round $round: socket closed within $((read_end - pause_sent)) ms; rig sound ended within $heard_ms ms"
      if ((round < 20)); then
        resume_capture "$step $engine round $round: "
      fi
    done
    pass "$step $engine: 20 rounds closed the voice socket and silenced the rig microphone within 500 ms"
  done
}

# serves PEER HOST: whether PEER, an address:443, serves a valid certificate for HOST. The request
# carries no key and no audio.
serves() {
  curl --silent --output /dev/null --max-time 10 --connect-to "$2:443:$1" "https://$2/"
}

# hub_bytes ADDRESSES: the bytes the service has sent on its sockets to the Envoy hub's ADDRESSES.
hub_bytes() {
  unit_sockets | awk -v addresses="$1" '
    BEGIN { n = split(addresses, list, " "); for (i = 1; i <= n; i++) hub[list[i]] }
    { peer = $2; sub(/:[0-9]+$/, "", peer); gsub(/^\[|\]$/, "", peer); if (peer in hub) total += $3 }
    END { print total + 0 }
  '
}

# check_listening_sends_nothing: in listening, the service holds no socket to Deepgram or OpenAI,
# and its sockets to the Envoy hub grow by at most 2048 bytes over --hub-seconds of speech that is not
# the phrase: registration and keepalives, never a message. Every other socket, such as Google's for
# Drive and Vertex, is listed and not counted.
check_listening_sends_nothing() {
  local sockets peer address kind vendors=0 envoy_url host addresses before after deadline
  envoy_url=$(setting GHOST_WISPR_VOICE_ENVOY_URL voice envoy_url) \
    || unknown "$step: the unit names no Envoy hub (voice.envoy_url)"
  host=${envoy_url#*://}
  host=${host%%/*}
  host=${host%:*}
  addresses=$(getent ahosts "$host" | awk '{ print $1 }' | LC_ALL=C sort -u | paste -sd ' ' -)
  [[ -n $addresses ]] || unknown "$step: $host, the Envoy hub, resolves to no address"
  sockets=$(unit_sockets) || unknown "$step: cannot read the service's sockets with ss"
  while read -r _ peer _; do
    [[ -n $peer ]] || continue
    address=${peer%:*}
    address=${address#[}
    address=${address%]}
    kind=other
    if [[ " $addresses " == *" $address "* ]]; then
      kind=hub
    elif [[ $peer == *:443 ]]; then
      if serves "$peer" api.deepgram.com; then
        kind=Deepgram
      elif serves "$peer" api.openai.com; then
        kind=OpenAI
      fi
    fi
    case $kind in
      hub) note "$step: listening: a socket to the Envoy hub at $peer, read by its bytes below" ;;
      other) note "$step: listening: a socket to $peer, not counted" ;;
      *)
        printf 'FAIL: %s: listening: the service holds a socket to %s at %s\n' "$step" "$kind" "$peer"
        vendors=$((vendors + 1))
        ;;
    esac
  done <<<"$sockets"
  ((vendors == 0)) || fail "$step: listening: $vendors socket(s) to a voice vendor"
  pass "$step: listening: no socket to Deepgram or OpenAI"

  before=$(hub_bytes "$addresses")
  deadline=$(($(now_ms) + hub_seconds * 1000))
  while (($(now_ms) < deadline)); do
    play_clip "$step" "$speech"
  done
  after=$(hub_bytes "$addresses")
  wait_capture_state listening 'speech that is not the phrase'
  if ((after - before > 2048)); then
    fail "$step: listening: the service sent $((after - before)) bytes to the Envoy hub ($host) during $hub_seconds s of speech, over 2048"
  fi
  pass "$step: listening: $((after - before)) bytes to the Envoy hub ($host) during $hub_seconds s of speech, at most 2048"
}

# step_states: the control table on the Pi, with the paused listener on and the loopback as the
# microphone, so that no room audio is captured; a person presses the buttons and reads the ring.
step_states() {
  local limit value
  ask_person 'This step needs you at the Pi: you press the power button and the Jabra mute button when asked, and say whether the Jabra ring shows Muted. Type yes to go on.'
  [[ ${person_answer,,} == yes ]] || unknown "$step: no person confirmed on the terminal"
  start_listener_run on
  for limit in LimitCORE MemorySwapMax; do
    value=$(service show --property="$limit" --value 2>/dev/null)
    [[ $value == 0 ]] || fail "$step: $unit's $limit is ${value:-unset}, want 0: the listener's ring could reach the disk"
  done
  pass "$step: $unit runs with LimitCORE=0 and MemorySwapMax=0"
  check_state 'the start' recording

  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
  check_state 'the page pause from recording' listening
  check_listening_sends_nothing
  play_clip "$step" "$phrase"
  check_state '"Wispr, start recording" in listening' recording
  press 'power button'
  check_state 'the power button from recording' listening
  press 'power button'
  check_state 'the power button from listening' recording
  press 'Jabra mute button'
  check_state 'the Jabra button from recording' closed
  play_clip "$step" "$phrase"
  sleep 3
  check_state '"Wispr, start recording" in closed, not heard' closed
  press 'power button'
  check_state 'the power button from closed' recording
  api_post /api/close >/dev/null || fail "$step: POST /api/close failed"
  check_state 'POST /api/close from recording' closed
  press 'Jabra mute button'
  check_state 'the Jabra button from closed' recording
  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
  check_state 'the page pause' listening
  press 'Jabra mute button'
  check_state 'the Jabra button from listening' closed
  api_post /api/close >/dev/null || fail "$step: POST /api/close failed"
  check_state 'POST /api/close from closed' closed
  api_post /api/resume >/dev/null || fail "$step: POST /api/resume failed"
  check_state 'the page resume from closed' recording
  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
  check_state 'the page pause' listening
  api_post /api/resume >/dev/null || fail "$step: POST /api/resume failed"
  check_state 'the page resume from listening' recording
  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
  check_state 'the page pause' listening
  api_post /api/close >/dev/null || fail "$step: POST /api/close failed"
  check_state 'POST /api/close from listening' closed
}

# process_ticks: the service's user and system CPU time, in clock ticks (/proc/PID/stat).
process_ticks() {
  awk '{ sub(/^.*\) /, ""); print $12 + $13 }' "/proc/$unit_pid/stat" 2>/dev/null
}

cpu_share=
# cpu_window KIND: the service's CPU share of one core, in percent, over --cpu-seconds, quiet or
# with --speech played into the loopback again and again.
cpu_window() {
  local before after deadline hz
  hz=$(getconf CLK_TCK) || unknown "$step: getconf CLK_TCK failed"
  before=$(process_ticks) || unknown "$step: cannot read /proc/$unit_pid/stat"
  deadline=$(($(now_ms) + cpu_seconds * 1000))
  if [[ $1 == speech ]]; then
    while (($(now_ms) < deadline)); do play_clip "$step" "$speech"; done
  fi
  while (($(now_ms) < deadline)); do sleep 0.5; done
  after=$(process_ticks) || unknown "$step: cannot read /proc/$unit_pid/stat"
  # CPU time against the real time the window took: --cpu-seconds at the time scale.
  cpu_share=$(awk -v t="$((after - before))" -v hz="$hz" -v s="$cpu_seconds" -v scale="$time_scale" 'BEGIN { printf "%.1f", 100 * t / hz / (s * scale) }')
}

# step_listener_cpu: the listener's CPU, as the whole process's in listening less its own in closed,
# quiet and with speech; each difference at most 25 % of one core.
step_listener_cpu() {
  local on_quiet on_speech off_quiet off_speech kind on off diff
  start_listener_run on
  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
  wait_capture_state listening 'the page pause with the listener on'
  cpu_window quiet
  on_quiet=$cpu_share
  cpu_window speech
  on_speech=$cpu_share
  wait_capture_state listening 'speech that is not the phrase'
  start_listener_run off
  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
  wait_capture_state paused 'the page pause with the listener off'
  cpu_window quiet
  off_quiet=$cpu_share
  cpu_window speech
  off_speech=$cpu_share
  for kind in quiet speech; do
    if [[ $kind == quiet ]]; then on=$on_quiet off=$off_quiet; else on=$on_speech off=$off_speech; fi
    diff=$(awk -v a="$on" -v b="$off" 'BEGIN { printf "%.1f", a - b }')
    if awk -v d="$diff" 'BEGIN { exit !(d <= 25) }'; then
      pass "$step: $kind: the listener takes $diff % of one core ($on % listening, $off % closed, $cpu_seconds s each, $threads thread(s))"
    else
      printf 'FAIL: %s: %s: the listener takes %s %% of one core (%s %% listening, %s %% closed, %s s each, %s thread(s)), over 25 %%\n' \
        "$step" "$kind" "$diff" "$on" "$off" "$cpu_seconds" "$threads"
      step_failed=true
    fi
  done
  [[ $step_failed == false ]] || exit 1
}

# ---- measurement 1: the Jabra's echo (c-m1-echo) ----

# measure-echo runs on the unit as a person left it: its own microphone and speaker, the Jabra, its
# .env and its process. It never writes the .env, restarts the unit or plays into the loopback. Each
# of its parts resumes capture as a test span (POST /api/resume?test_session=true, echo_resume), so
# that the unit opens a test session at the first words Deepgram hears: one whose words never leave
# the unit, with no summary, refinement, Drive upload, embedding or Envoy event. It pauses at the
# part's end (POST /api/pause), which ends that session; the part then reads the session's
# transcript and deletes it. The step's own sessions are those that started during its run, which
# the unit did not list before it began, and that the unit marks test sessions (test_session). A
# session that started during the run outside a test span, because someone resumed capture another
# way, is an ordinary one, perhaps a meeting: the step says so, never reads or deletes it, and makes
# the part it started in UNKNOWN. The step's exit (echo_cleanup) deletes any test session the step
# has not, and puts capture back as it found it.

# The resume of every part and of the exit's return to listening: a test span.
readonly echo_resume='/api/resume?test_session=true'

# The readers are scored on the words of the reading text that the known speech does not hold, so
# that the Jabra's own words never count as theirs; the reading text needs at least this many.
readonly reader_words_min=20

played_lines=()
mic_card=
jabra_index=
found_capture=
found_pid=
env_sum=
echo_day=
declare -A known_session=()
deleted_sessions=0

measured() { printf 'MEASURED: %s\n' "$*"; }

# share PART WHOLE: PART of WHOLE in percent, to 0.1.
share() {
  awk -v part="$1" -v whole="$2" 'BEGIN { printf "%.1f", 100 * part / whole }'
}

# sessions_listed: set listed_ids to every session the unit holds that started on the step's first
# day or today, in UTC as the unit dates them (GET /api/sessions?date=), discarded ones too, in the
# order they started, and listed_test to whether each is a test session (test_session true; a
# session that does not say so is not one). It returns 1 when a listing cannot be read.
listed_ids=()
declare -A listed_test=()
sessions_listed() {
  local day today listing rows id test
  wall_s
  today=$(date -u -d "@$wall_now" +%F)
  listed_ids=()
  listed_test=()
  while IFS= read -r day; do
    listing=$(api_get "/api/sessions?date=$day&include_discarded=true") || return 1
    jq -e 'type == "array"' >/dev/null <<<"$listing" || return 1
    rows=$(jq -r 'sort_by(.started_at) | .[] | select(.id | type == "string") | "\(.id)\t\(.test_session == true)"' <<<"$listing") || return 1
    while IFS=$'\t' read -r id test; do
      [[ -n $id ]] || continue
      listed_ids+=("$id")
      listed_test[$id]=$test
    done <<<"$rows"
  done < <(printf '%s\n' "$echo_day" "$today" | sort -u)
}

# new_sessions: set new_ids to the step's test sessions, those the unit lists that it did not list
# before the step and marks test sessions, and new_ordinary to the others it did not list before
# the step: ordinary sessions that started during the run, which each step judges for itself.
# measure-echo leaves them, since its own recordings are test sessions and an ordinary one is
# somebody else's; agent-join's cleanup deletes them, since its own presses of the power button
# opened them. It returns 1 when a listing cannot be read.
new_ids=()
new_ordinary=()
new_sessions() {
  local id
  new_ids=()
  new_ordinary=()
  sessions_listed || return 1
  for id in "${listed_ids[@]}"; do
    [[ -z ${known_session[$id]+x} ]] || continue
    if [[ ${listed_test[$id]} == true ]]; then
      new_ids+=("$id")
    else
      new_ordinary+=("$id")
    fi
  done
}

# echo_precondition: before any change, what measure-echo reads and what its exit puts back: that the
# unit's API offers test sessions (test_session on POST /api/resume in GET /api/openapi.json), for a
# build without them answers the flag as a plain resume, whose sessions leave the unit; the two
# texts, the reading text with at least reader_words_min words the known speech does not hold; the
# card of the unit's microphone (mic_device), the Jabra, whose USB stream the muted read reads; the
# capture state and the process the step found; the .env's checksum; and every session the unit
# holds already, which the step must leave.
echo_precondition() {
  local text device id spec counts
  spec=$(api_get /api/openapi.json) || refuse "cannot read the unit's API description (GET /api/openapi.json)"
  jq -e '.paths["/api/resume"].post.parameters // [] | any(.name == "test_session")' >/dev/null <<<"$spec" \
    || refuse "this unit's build has no test sessions (GET /api/openapi.json lists no test_session on POST /api/resume): its recordings would leave the unit; install a release that has them"
  for text in "$played_text" "$read_text"; do
    [[ -r $text ]] || refuse "cannot read $text"
    grep -q '[[:alnum:]]' "$text" || refuse "$text holds no words"
  done
  counts=$(python3 -c "$mono_py" matched "$read_text" /dev/null "$played_text" 2>"$work_dir/matched.err") \
    || refuse "cannot count the words of $read_text: $(tail -n 3 "$work_dir/matched.err" | tr '\n' ' ')"
  counts=${counts#* }
  whole_number "$counts" || refuse "cannot count the words of $read_text (read \"$counts\")"
  ((counts >= reader_words_min)) \
    || refuse "the reading text holds $counts words that the known speech does not hold, and needs at least $reader_words_min: the readers are scored on those words alone, so that the Jabra's own words never count as theirs, and a reading text that is the known speech has none ($read_text, $played_text)"
  mapfile -t played_lines < <(awk 'NF' "$played_text")
  device=$(setting GHOST_WISPR_MIC_DEVICE '' mic_device) || device=
  mic_card=$(device_card "$device") \
    || refuse "the unit's microphone, \"${device:-default}\", names no sound card: the step reads the Jabra's USB stream on its card"
  [[ ${mic_card,,} != *loopback* ]] || refuse "the unit's microphone is $mic_card: this step needs the Jabra"
  jabra_index=$(card_index "$mic_card") || refuse "$asound_root/cards lists no card $mic_card, the unit's microphone"
  found_capture=$(jq -r '.capture_state // empty' <<<"$status_json")
  [[ $found_capture == paused || $found_capture == listening ]] \
    || refuse "/api/status reads capture_state ${found_capture:-nothing}, not paused or listening"
  found_pid=$(service show --property=MainPID --value 2>/dev/null)
  env_sum=$(sha256sum <"$env_file") || refuse "cannot read $env_file"
  wall_s
  echo_day=$(date -u -d "@$wall_now" +%F)
  sessions_listed || refuse "cannot list the unit's sessions (GET /api/sessions?date=$echo_day)"
  for id in "${listed_ids[@]}"; do
    known_session[$id]=1
  done
}

# deepgram_drops: set drops to how many statuses other than connected /ws has given for Deepgram so
# far. A read can end in a message curl has not written whole yet, which jq refuses, so it reads
# again, up to 10 times 0.1 s apart.
drops=
deepgram_drops() {
  local try
  for ((try = 0; try < 10; try++)); do
    drops=$(jq -n '[inputs | select(type == "object" and .type == "component_status" and .component == "deepgram" and .status != "connected")] | length' \
      "$ws_capture" 2>/dev/null) && return
    sleep 0.1
  done
  unknown "$step: cannot read Deepgram's statuses on /ws in $ws_capture"
}

# begin_part PART: resume capture on the unit's own microphone as a test span (echo_resume), and
# wait for capture and for Deepgram to connect (resume_capture); part_drops is deepgram_drops then.
part_drops=0
begin_part() {
  resume_capture "$step: $1: " "$echo_resume"
  deepgram_drops
  part_drops=$drops
  pass "$step: $1: capture resumed on the unit's own microphone in $capturing_ms ms, and Deepgram connected $connected_ms ms after the resume"
}

# read_session ID TRANSCRIPT: wait, for at most save_seconds, until test session ID has ended (or the
# unit discarded it as short), then append the text of its segments to TRANSCRIPT and set
# session_segments to how many it has.
session_segments=
read_session() {
  local deadline=$(($(now_ms) + save_seconds * 1000)) json
  while :; do
    json=$(api_get "/api/sessions/$1") || fail "$step: cannot read test session $1 (GET /api/sessions/$1)"
    jq -e '.session.status | strings | . != "active"' >/dev/null <<<"$json" && break
    (($(now_ms) < deadline)) || fail "$step: test session $1 is still active $save_seconds s after the pause"
    sleep 0.5
  done
  session_segments=$(jq '[.segments[]?] | length' <<<"$json")
  jq -r '.segments[]?.text | strings' <<<"$json" >>"$2"
}

# delete_session ID: DELETE /api/sessions/ID, again each second while it answers 409 (the session is
# still ending, or a delete of it is still being recovered), for at most save_seconds. It returns 0
# once it answers 204, or 404, no such session: gone already. Otherwise it sets delete_says.
delete_says=
delete_session() {
  local deadline=$(($(now_ms) + save_seconds * 1000)) code
  while :; do
    code=$(curl --silent --show-error --max-time 30 --output "$work_dir/delete.out" --write-out '%{http_code}' \
      --request DELETE "$api/api/sessions/$1" 2>"$work_dir/delete.err")
    case $code in
      204 | 404) return 0 ;;
      409) (($(now_ms) < deadline)) || break ;;
      *) break ;;
    esac
    sleep 1
  done
  delete_says="DELETE /api/sessions/$1 answered ${code:-nothing}: $(cat "$work_dir/delete.out" "$work_dir/delete.err" 2>/dev/null | head -c 300 | tr '\n' ' ')"
  return 1
}

# end_part PART [TRANSCRIPT]: end PART. With TRANSCRIPT, it first waits settle_seconds, so that
# Deepgram's last results for the part's sound reach its session, and sets part_dropped when /ws gave
# Deepgram a status other than connected since the part began. It pauses capture, which ends the
# part's test session, then reads each test session (new_sessions), once it has ended, into
# TRANSCRIPT, and deletes it. An ordinary session that started during the part, which the step has
# not seen before, it names on a NOTE line and leaves, unread, and it sets part_ordinary to the ids
# of those sessions: the room's words of the part are then partly in a session the step does not
# read, and the part is UNKNOWN.
part_dropped=false
part_ordinary=
declare -A noted_ordinary=()
end_part() {
  local part=$1 transcript=${2:-/dev/null} id count=0
  part_dropped=false
  part_ordinary=
  if [[ -n ${2:-} ]]; then
    : >"$transcript"
    sleep "$settle_seconds"
    deepgram_drops
    ((drops == part_drops)) || part_dropped=true
  fi
  api_post /api/pause >/dev/null || fail "$step: $part: POST /api/pause failed"
  new_sessions || fail "$step: $part: cannot list the unit's sessions (GET /api/sessions)"
  for id in "${new_ordinary[@]}"; do
    [[ -z ${noted_ordinary[$id]+x} ]] || continue
    noted_ordinary[$id]=1
    part_ordinary+="${part_ordinary:+ }$id"
    note "$step: $part: session $id started during this part outside a test span, as an ordinary session (capture was resumed another way, such as by a button): the step leaves it on the unit and reads none of its words"
  done
  for id in "${new_ids[@]}"; do
    read_session "$id" "$transcript"
    delete_session "$id" || fail "$step: $part: $delete_says"
    deleted_sessions=$((deleted_sessions + 1))
    count=$((count + 1))
    pass "$step: $part: read and deleted test session $id ($session_segments segments)"
  done
  if ((count == 0)) && [[ -z $part_ordinary ]]; then
    note "$step: $part: no test session opened: Deepgram's transcript took no words"
  fi
}

# ordinary_unknown PART: when an ordinary session started during PART (part_ordinary), print that
# PART is UNKNOWN, set step_unknown, and return 0; otherwise return 1.
ordinary_unknown() {
  [[ -n $part_ordinary ]] || return 1
  printf 'UNKNOWN: %s: %s: an ordinary session started during this part (%s), outside a test span: the room'"'"'s words of this part are partly in it, and the step reads none of them, so it does not measure the part\n' \
    "$step" "$1" "$part_ordinary"
  step_unknown=true
}

# words_held TEXT TRANSCRIPT [EXCLUDE]: set held to how many of the words of TEXT the TRANSCRIPT holds
# in the text's order, and text_words to how many words TEXT holds (mono_py matched); with EXCLUDE,
# only the words of TEXT that the text EXCLUDE does not hold count, held or not.
held=
text_words=
words_held() {
  local counts
  counts=$(python3 -c "$mono_py" matched "$@" 2>"$work_dir/matched.err") \
    || unknown "$step: cannot count the words of $1 in the transcript: $(tail -n 3 "$work_dir/matched.err" | tr '\n' ' ')"
  read -r held text_words <<<"$counts"
  if ! { whole_number "$held" && whole_number "$text_words" && ((text_words > 0)); }; then
    unknown "$step: $1 holds no words to count (read \"$counts\")"
  fi
}

# usb_capture: the Jabra's USB capture stream as snd-usb-audio shows it in its card's stream files
# (/proc/asound/cardN/stream*, the "Status:" of the Capture section): Running while the Jabra sends
# capture packets over USB, Stop while it sends none; nothing when no file shows a Capture section.
usb_capture() {
  local file state found=
  for file in "$asound_root/card$jabra_index"/stream*; do
    [[ -r $file ]] || continue
    state=$(awk '/^Capture:/ { on = 1; next } /^[^[:space:]]/ { on = 0 } on && $1 == "Status:" { print $2; exit }' "$file")
    if [[ $state == Running ]]; then
      printf 'Running'
      return
    fi
    [[ -z $state ]] || found=$state
  done
  printf '%s' "$found"
}

# usb_says STATE: what a read of the Jabra's USB capture (usb_capture) showed.
usb_says() {
  if [[ -z $1 ]]; then
    printf "no stream file of card %s shows the Jabra's USB capture" "$jabra_index"
  else
    printf "the Jabra's USB capture reads %s" "$1"
  fi
}

# muted_read: whether the Jabra still sends audio over USB while Ghost Wispr shows its ring as Muted.
# Its control comes first: while the unit records from the Jabra, its USB capture must read Running,
# or a read of Stop later shows nothing. Then the person presses the Jabra's mute button and says
# whether the ring shows Muted, and the step reads the USB capture again. A read it cannot judge is
# UNKNOWN, and the step goes on to its other parts.
muted_read() {
  local before after capture
  before=$(usb_capture)
  if [[ $before != Running ]]; then
    printf 'UNKNOWN: %s: muted: %s while the unit records from it, so the step cannot read whether it sends audio while its ring shows Muted\n' \
      "$step" "$(usb_says "$before")"
    step_unknown=true
    return
  fi
  pass "$step: muted: the Jabra (card $jabra_index, $mic_card) sends audio over USB while the unit records from it: its capture stream reads Running"
  press 'Jabra mute button'
  ask_person "Does the Jabra's ring show Muted now? Type yes or no."
  case ${person_answer,,} in
    yes) ;;
    no)
      printf "UNKNOWN: %s: muted: the person sees the Jabra's ring not Muted after the press, so the step cannot read the Jabra while its ring shows Muted\n" "$step"
      step_unknown=true
      return
      ;;
    *)
      printf 'UNKNOWN: %s: muted: the person answered "%s", not yes or no\n' "$step" "$person_answer"
      step_unknown=true
      return
      ;;
  esac
  after=$(usb_capture)
  capture=$(api_status 2>/dev/null | jq -r '.capture_state // "nothing"' 2>/dev/null)
  case $after in
    Running) measured "$step: muted: the Jabra still sends audio over USB while its ring shows Muted: yes (its capture stream reads Running; /api/status reads capture_state ${capture:-nothing})" ;;
    Stop) measured "$step: muted: the Jabra still sends audio over USB while its ring shows Muted: no (its capture stream reads Stop; /api/status reads capture_state ${capture:-nothing})" ;;
    *)
      printf 'UNKNOWN: %s: muted: while its ring shows Muted, %s\n' "$step" "$(usb_says "$after")"
      step_unknown=true
      ;;
  esac
}

# speak_line TEXT BEGUN: speak TEXT through the unit's speaker: POST /api/tts/speak with {"text":
# TEXT}, in the unit's own voice, which answers once the unit has synthesized it and plays it after
# (again 6 s later while it answers 429: its queue is full, or ten requests came within a minute);
# the file BEGUN is made then. Then wait until GET /api/tts/status/ID reads it completed, and set
# spoken_ms to how long it played. These waits count sleeps, not the driver's clock: the readers'
# part speaks from a background subshell, which must not share the clock coprocess with the driver.
spoken_ms=
speak_line() {
  local code id answer tries
  jq -cn --arg text "$1" '{text: $text}' >"$work_dir/speak.json" || unknown "$step: jq cannot write the speech request"
  for ((tries = speak_wait_s / 6; ; tries--)); do
    code=$(curl --silent --show-error --max-time 60 --output "$work_dir/speak.out" --write-out '%{http_code}' --request POST \
      --header 'Content-Type: application/json' --data-binary "@$work_dir/speak.json" "$api/api/tts/speak" 2>"$work_dir/speak.err")
    if [[ $code != 429 ]] || ((tries == 0)); then
      break
    fi
    sleep 6
  done
  [[ $code == 202 ]] \
    || fail "$step: POST /api/tts/speak answered ${code:-nothing}: $(cat "$work_dir/speak.out" "$work_dir/speak.err" 2>/dev/null | head -c 300 | tr '\n' ' ')"
  id=$(jq -r '.id // empty' "$work_dir/speak.out" 2>/dev/null)
  [[ -n $id ]] || fail "$step: POST /api/tts/speak answered no request id: $(head -c 300 "$work_dir/speak.out")"
  : >"$2"
  for ((tries = speak_wait_s * 5; ; tries--)); do
    answer=$(api_get "/api/tts/status/$id") || fail "$step: cannot read GET /api/tts/status/$id"
    case $(jq -r '.status // empty' <<<"$answer") in
      completed) break ;;
      failed) fail "$step: the unit's speech $id failed: $(jq -r '.error // empty' <<<"$answer")" ;;
    esac
    ((tries > 0)) || fail "$step: the unit's speech $id did not end within $speak_wait_s s: $answer"
    sleep 0.2
  done
  spoken_ms=$(jq -r '.duration_ms | numbers | floor' <<<"$answer")
  if ! { whole_number "$spoken_ms" && ((spoken_ms > 0)); }; then
    fail "$step: the unit's speech $id completed having played ${spoken_ms:-no} ms (duration_ms of GET /api/tts/status/$id)"
  fi
}

# speak_lines PART MIN_MS [STOP]: speak --played-text's lines through the unit's speaker, in order and
# again from the first, until they have played MIN_MS in all and, given the file STOP, until it
# exists; the line under way then plays to its end. Each line that played goes into PART.played, the
# text the part's transcript is counted against, and PART.spoken gets "MS LINES" at the end; PART.begun
# is made once the first line plays.
speak_lines() {
  local part=$1 min_ms=$2 stop=${3:-} total=0 count=0 i=0
  : >"$work_dir/$part.played"
  while ((total < min_ms)) || [[ -n $stop && ! -e $stop ]]; do
    speak_line "${played_lines[i]}" "$work_dir/$part.begun"
    printf '%s\n' "${played_lines[i]}" >>"$work_dir/$part.played"
    total=$((total + spoken_ms))
    count=$((count + 1))
    i=$(((i + 1) % ${#played_lines[@]}))
  done
  printf '%s %s\n' "$total" "$count" >"$work_dir/$part.spoken"
}

# stop_speaking: end the readers' part's speech, the background subshell of speak_lines; the line
# the unit plays then ends by itself.
# shellcheck disable=SC2329 # The EXIT trap calls it, through stop_background.
stop_speaking() {
  if [[ -n $speak_pid ]]; then
    kill "$speak_pid" 2>/dev/null
    wait "$speak_pid" 2>/dev/null
    speak_pid=
  fi
}

# step_measure_echo: measurement 1, check c-m1-echo, in four parts, each its own test sessions:
# muted, the Jabra's USB capture while its ring shows Muted; control, the known speech from a laptop's
# loudspeaker beside the Jabra, which the transcript must hold some of, else UNKNOWN, and the Jabra
# plays nothing; echo, the same speech from the Jabra for --played-seconds with the room quiet: the
# share of its words the transcript holds; and readers, two people reading --read-text over the
# Jabra's speech: the share of their words the transcript loses, counted on the words of the reading
# text that the known speech does not hold, a finding above 20 % (the Jabra cuts people off while it
# plays), never a FAIL. A part during which Deepgram's stream dropped, or an ordinary session started,
# is UNKNOWN.
step_measure_echo() {
  local played_ms lines lost rc deadline begun="$work_dir/readers.begun" stop="$work_dir/readers.stop"
  ask_person "This step records the room through the Jabra into test recording sessions that it deletes at the end. It needs you, a second reader and a laptop with a loudspeaker at the Pi. Tell the people in the room that a test recording is running. Type yes to go on."
  [[ ${person_answer,,} == yes ]] || unknown "$step: no person confirmed on the terminal"
  echo_started=true
  subscribe_ws

  begin_part muted
  muted_read
  end_part muted
  ordinary_unknown muted || :

  begin_part control
  ask_person "Play the known speech, $played_text once through, from a laptop's loudspeaker beside the Jabra now, with the room quiet. Type done when it has ended."
  end_part control "$work_dir/control.transcript"
  if [[ -n $part_ordinary ]]; then
    unknown "$step: control: an ordinary session started during this part ($part_ordinary), outside a test span: the room's words of this part are partly in it, and the step reads none of them, so the step plays nothing through the Jabra"
  fi
  words_held "$played_text" "$work_dir/control.transcript"
  ((held > 0)) \
    || unknown "$step: control: the transcript holds none of the $text_words words the laptop loudspeaker played: it is blind to echo, so the step plays nothing through the Jabra"
  pass "$step: control: the transcript holds $held of the $text_words words the laptop loudspeaker played ($(share "$held" "$text_words") %), so it hears speech played beside the Jabra"

  ask_person "Keep the room quiet while the Jabra speaks the known speech for $played_seconds s. Type go when it is quiet."
  begin_part echo
  speak_lines echo $((played_seconds * 1000))
  end_part echo "$work_dir/echo.transcript"
  if [[ $part_dropped == true ]]; then
    printf "UNKNOWN: %s: echo: Deepgram's stream was not connected throughout the Jabra's speech (/ws gave Deepgram another status), so words the transcript lacks may be lost to that, not to the Jabra\n" "$step"
    step_unknown=true
  elif ! ordinary_unknown echo; then
    read -r played_ms lines <"$work_dir/echo.spoken"
    words_held "$work_dir/echo.played" "$work_dir/echo.transcript"
    measured "$step: echo: the transcript holds $held of the $text_words words the Jabra played ($(share "$held" "$text_words") %), over $lines lines and $((played_ms / 1000)) s of speech"
  fi

  begin_part readers
  speak_lines readers 0 "$stop" </dev/null &
  speak_pid=$!
  deadline=$(($(now_ms) + speak_wait_s * 1000))
  until [[ -e $begun ]]; do
    kill -0 "$speak_pid" 2>/dev/null || break
    (($(now_ms) < deadline)) || fail "$step: readers: the Jabra's speech did not begin within $speak_wait_s s"
    sleep 0.1
  done
  if [[ ! -e $begun ]]; then
    wait "$speak_pid"
    rc=$?
    speak_pid=
    exit "$((rc == 0 ? 1 : rc))"
  fi
  ask_person "Read the reading text, $read_text, aloud now, over the Jabra's speech: two readers at their seats take turns, a paragraph each, in order and in a normal voice. Type done when both have read all of it."
  : >"$stop"
  wait "$speak_pid"
  rc=$?
  speak_pid=
  ((rc == 0)) || exit "$rc"
  end_part readers "$work_dir/readers.transcript"
  if [[ $part_dropped == true ]]; then
    printf "UNKNOWN: %s: readers: Deepgram's stream was not connected throughout the readers' part (/ws gave Deepgram another status), so words the transcript lacks may be lost to that, not to the Jabra\n" "$step"
    step_unknown=true
    return
  fi
  ordinary_unknown readers && return
  words_held "$read_text" "$work_dir/readers.transcript" "$played_text"
  lost=$((text_words - held))
  measured "$step: readers: the transcript lost $lost of the $text_words words of the reading text that the known speech does not hold, read by the two readers over the Jabra's speech ($(share "$lost" "$text_words") %)"
  if ((lost * 5 > text_words)); then
    measured "$step: above 20 % lost: the Jabra cuts people off while it plays, so the stop phrase and the buttons are the only sure stops"
  else
    measured "$step: at most 20 % lost: the Jabra does not cut people off while it plays"
  fi
}

# echo_cleanup: on every exit once measure-echo has begun: pause capture, which ends any test
# session, and put it back as the step found it; delete every test session the step has not, and
# name each ordinary session that started during the run, which it leaves; and read that capture,
# the saved capture state, the .env and the unit's process are as the step found them. Each prints
# its line and the next runs whatever happened; it returns 1 if any failed. It uses no fail or
# unknown, which would end the exit.
# shellcheck disable=SC2329 # The EXIT trap calls it.
echo_cleanup() {
  local result=0 id status_json current
  if status_json=$(api_status 2>/dev/null); then
    if jq -e '.paused == false' >/dev/null <<<"$status_json"; then
      if api_post /api/pause >/dev/null; then
        pass "$step: cleanup: capture paused (POST /api/pause), which ends the test session"
      else
        printf 'FAIL: %s: cleanup: POST /api/pause failed\n' "$step"
        result=1
      fi
      status_json=$(api_status 2>/dev/null)
    fi
    current=$(jq -r '.capture_state // empty' <<<"$status_json" 2>/dev/null)
    if [[ $found_capture == paused && $current == listening ]]; then
      if api_post /api/close >/dev/null; then
        pass "$step: cleanup: capture closed (POST /api/close), as the step found it"
      else
        printf 'FAIL: %s: cleanup: POST /api/close failed\n' "$step"
        result=1
      fi
    elif [[ $found_capture == listening && $current == paused ]]; then
      # Closed by the Jabra's button: a resume and a pause bring it back to listening. The resume
      # is a test span too, so any session it opens keeps its words on the unit; it is deleted below.
      if api_post "$echo_resume" >/dev/null && api_post /api/pause >/dev/null; then
        pass "$step: cleanup: capture resumed as a test span and paused again (POST $echo_resume, POST /api/pause), to listening as the step found it"
      else
        printf 'FAIL: %s: cleanup: POST %s then POST /api/pause failed\n' "$step" "$echo_resume"
        result=1
      fi
    fi
  else
    printf 'FAIL: %s: cleanup: %s does not answer on %s/api/status\n' "$step" "$unit" "$api"
    result=1
  fi
  if new_sessions; then
    for id in "${new_ids[@]}"; do
      if delete_session "$id"; then
        deleted_sessions=$((deleted_sessions + 1))
        pass "$step: cleanup: deleted test session $id"
      else
        printf 'FAIL: %s: cleanup: %s\n' "$step" "$delete_says"
        result=1
      fi
    done
    for id in "${new_ordinary[@]}"; do
      note "$step: cleanup: left session $id on the unit: it started during the step outside a test span, an ordinary session, not the step's"
    done
  fi
  if new_sessions && ((${#new_ids[@]} == 0)); then
    pass "$step: no test session remains: the unit lists none of the $deleted_sessions the step opened, all deleted"
  else
    printf 'FAIL: %s: the test sessions %s remain, or the unit'"'"'s sessions cannot be listed; delete each by hand: curl --request DELETE %s/api/sessions/ID\n' \
      "$step" "${new_ids[*]:-}" "$api"
    result=1
  fi
  unit_as_found "$step:" || result=1
  return "$result"
}

# ---- agent-join ----

# The unit's pointer interval (voice.join_pointer_interval, 60 s as shipped): a joined agent gets at
# most one pointer in a round, and a round that names new lines starts no sooner than one interval
# after the start of the agent's previous round that sent it a pointer.
readonly pointer_interval_s=60
# The bound R3 gives a pointer: 90 s after the unit stores the line it names. It is the unit's
# pointer interval and one deadline of 30 s that covers each agent in each round (the spec's
# decision pointer-budget), and R3 states it at the shipped interval alone. Each window the step
# opens for a pointer is this long.
readonly pointer_window_s=$((pointer_interval_s + 30))
# How far the Pi's wall clock may move against CLOCK_MONOTONIC between a test Envoy session's
# registration and a pointer it got, for the step to measure that pointer from a line's stored time,
# which the unit gives on the wall clock alone (pointer_after_line). A slew of the clock moves it at
# most 500 ppm, 300 ms in the step's ten minutes; a step of it, as NTP makes one, moves it by the
# whole step, and every time measured across it by as much.
readonly wall_drift_ms=500
# How often the step plays --speech again while a meeting runs: twice in each window it judges, so
# that the unit has a line to name in it and the silence timeout (300 s on the Pi) never ends the
# recorder session before the step pauses it.
readonly speak_every_s=30
# The longest the step waits for a meeting's refinement, which replaces its lines and their times
# once, before the deletion reads them.
readonly refine_seconds=900
# The longest a test Envoy session of the step stays open. The step ends each one by closing its
# input; this bounds one left behind by a driver that was killed.
agent_wait_s=3600
# Google Drive, and the scope that deletes a folder the Pi's own identity made: drive.file covers
# the files the unit's service account created, which a meeting's folder is.
readonly drive_api=https://www.googleapis.com/drive/v3
readonly drive_scope=https://www.googleapis.com/auth/drive.file
# The labels of a pointer's fields, the whole of its body beside its prose.
readonly pointer_labels='session|since|to_ms|lines|ended|read'
# The Envoy session title ghost-wispr agent-probe registers with (cmd/ghost-wispr/agent_probe.go,
# OpenSession), which the page must give each test Envoy session: R2's list names the agent by the
# title its session carries, and an empty one names nobody.
readonly probe_title='Ghost Wispr test agent'
# The longest the cleanup waits for a meeting's Drive folder to be recorded. The unit records the
# folder while it syncs the meeting, which begins once the meeting's recording is saved, and the
# second meeting ends seconds before the cleanup runs.
readonly drive_folder_wait_s=120

# The hub and the voice's own Envoy session, which the step's agents send JOIN and LEAVE to.
envoy_url=
voice_session=
# The step's test Envoy sessions, A and B: one ghost-wispr agent-probe --listen each, which lives
# through the step. agent_in is the pipe the step writes a message a line on, agent_log what the
# agent printed, and agent_read how many of the messages it received the step has read, so each is
# read once and a pointer that came where none should is found by the next read.
# agent_offset is the Pi's wall clock less CLOCK_MONOTONIC as the agent stamped its registration
# (clock_offset), against which each pointer measured from a line's stored time is checked.
declare -A agent_pid=() agent_in=() agent_log=() agent_session=() agent_read=() agent_offset=()
# The recorder sessions the step started, which its cleanup deletes.
join_sessions=()
# When the step last played --speech, on the driver's clock.
spoke_at=0
# The message an agent received that the step read last, and the end of the range it names.
pointer_text=
# When the message the step read last reached its test Envoy session, on now_ms's clock: the
# at_mono_ns the agent stamped it with as it arrived, not when the step came to read it. Empty when
# the agent stamped none.
pointer_at=
pointer_to_ms=
# The whole line the agent printed for that message, which gives its wall time (at) too.
pointer_json=
# The lines a recorder session holds (count_lines) and the list that read gave (lines_read); when
# the step first saw the line wait_line waited for, on now_ms's clock (line_ms), and that line's
# stored time on the unit's wall clock, in Unix ms (line_stored_ms).
line_count=0
lines_read=
line_ms=0
line_stored_ms=

# speak_now: play --speech into the loopback (play_clip), one reading of the meeting. The step reads
# the lines the unit stored only to count them, and prints no word of them.
speak_now() {
  play_clip "$step: speech" "$speech"
  spoke_at=$(now_ms)
}

# join_pause and join_resume: end and start a meeting through the unit's API: POST /api/pause, and a
# plain POST /api/resume (no test_session), which opens an ordinary meeting, not a test session.
join_pause() {
  api_post /api/pause >/dev/null || fail "$step: POST /api/pause failed"
}
join_resume() {
  api_post /api/resume >/dev/null || fail "$step: POST /api/resume failed"
}

# keep_speaking: play --speech again once the last clip was speak_every_s ago, so that a wait of the
# step leaves no minute of the meeting silent.
keep_speaking() {
  (($(now_ms) - spoke_at < speak_every_s * 1000)) || speak_now
}

# agent_says NAME: the last lines test Envoy session NAME printed, to say why a step failed, with
# the text of each message it received left out: the probe prints every body whole (--print), and
# a body the step is there to catch is where the meeting's words would be.
agent_says() {
  {
    jq -Rc '. as $line | try (fromjson | del(.text)) catch $line' "${agent_log[$1]}" 2>/dev/null | tail -n 3
    tail -n 3 "$work_dir/agent-$1.err" 2>/dev/null
  } | tr '\n' ' ' | head -c 400
}

# agent_steps NAME STEP: how many lines of STEP (registered, told, received) NAME has printed.
agent_steps() {
  jq -n --arg step "$2" '[inputs | select(type == "object" and .step == $step)] | length' \
    "${agent_log[$1]}" 2>/dev/null || printf 0
}

# clock_offset JSON: a test agent's line's wall time (at) less the CLOCK_MONOTONIC reading it took
# with it (at_mono_ns), in ms: how far the Pi's wall clock stood from CLOCK_MONOTONIC as the agent
# stamped the line; nothing when the line lacks either.
clock_offset() {
  local at mono
  at=$(time_ms "$(jq -r '.at // empty' <<<"$1" 2>/dev/null)")
  mono=$(mono_ms "$1")
  whole_number "$at" && whole_number "$mono" && printf '%s\n' "$((at - mono))"
}

# start_agent NAME: open test Envoy session NAME on the unit's own Envoy client, as the unit runs it
# (ghost-wispr agent-probe --listen, internal/envoy), and read the session id it registers with the
# hub. Its standard input is a pipe: a line the step writes there is one message to the voice, and
# closing the pipe ends the agent.
start_agent() {
  local name=$1 fd held deadline line session
  local fifo="$work_dir/agent-$name.in" log="$work_dir/agent-$name.out"
  mkfifo "$fifo" || unknown "$step: cannot make $fifo, the pipe that carries $name's messages"
  : >"$log"
  # Opened for reading and writing, so neither end waits for the other: the agent's own open of it
  # returns at once. Its input ends only once no process holds a writer of the pipe, and a process
  # that holds a copy of this descriptor holds one, as every process started after this does unless
  # it closes it. So the agent's command closes each agent's input the step holds, its own and each
  # one opened before it, and the step's close in stop_agents then ends the agent's input, in
  # whichever order it stops the agents.
  exec {fd}<>"$fifo"
  agent_in[$name]=$fd
  agent_log[$name]=$log
  agent_read[$name]=0
  (
    for held in "${agent_in[@]}"; do
      exec {held}>&-
    done
    unit_command agent-probe --envoy "$envoy_url" --listen --tell-to "$voice_session" --print \
      --wait "$agent_wait_s"
  ) <"$fifo" >"$log" 2>"$work_dir/agent-$name.err" &
  agent_pid[$name]=$!
  deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    line=$(jq -c 'select(.step == "registered")' "$log" 2>/dev/null | head -n 1)
    session=$(jq -r '.session // empty' <<<"${line:-null}" 2>/dev/null)
    [[ -n $session ]] && break
    kill -0 "${agent_pid[$name]}" 2>/dev/null \
      || unknown "$step: test Envoy session $name ended before it registered: $(agent_says "$name")"
    (($(now_ms) < deadline)) \
      || unknown "$step: test Envoy session $name did not register within $event_timeout s: $(agent_says "$name")"
    sleep 0.2
  done
  agent_session[$name]=$session
  agent_offset[$name]=$(clock_offset "$line")
  pass "$step: test Envoy session $name registered with the hub as $session"
}

# send_agent NAME TEXT: test Envoy session NAME sends the voice TEXT, and the step waits for the
# line the agent prints once the hub has taken it.
send_agent() {
  local name=$1 text=$2 told deadline
  told=$(agent_steps "$name" told)
  printf '%s\n' "$text" >&"${agent_in[$name]}" \
    || fail "$step: cannot give test Envoy session $name the message $text to send"
  deadline=$(($(now_ms) + event_timeout * 1000))
  while (($(agent_steps "$name" told) <= told)); do
    kill -0 "${agent_pid[$name]}" 2>/dev/null \
      || fail "$step: test Envoy session $name ended before it sent $text: $(agent_says "$name")"
    (($(now_ms) < deadline)) \
      || fail "$step: test Envoy session $name did not send $text within $event_timeout s: $(agent_says "$name")"
    sleep 0.2
  done
  pass "$step: $name (${agent_session[$name]}) sent the voice $text"
}

# agent_message NAME: the next message test Envoy session NAME received that the step has not read,
# its text in pointer_text; 1 when it received none, and 2 when its log could not be read, which
# says nothing either way.
agent_message() {
  local next=$((agent_read[$1] + 1)) json
  json=$(jq -c -n --argjson n "$next" \
    '[limit($n; inputs | select(type == "object" and .step == "received"))] | select(length == $n) | last' \
    "${agent_log[$1]}" 2>/dev/null) || return 2
  [[ -n $json ]] || return 1
  agent_read[$1]=$next
  pointer_text=$(jq -r '.text // empty' <<<"$json")
  pointer_at=$(mono_ms "$json")
  pointer_json=$json
  return 0
}

# got_nothing NAME WHAT: whether test Envoy session NAME received nothing the step has not read.
# A log it cannot read and an agent that is no longer running both give no message for a reason
# that is not the unit's, so each is UNKNOWN here and never the quiet pass of an assertion that
# NAME was sent nothing.
got_nothing() {
  local status=0
  agent_message "$1" || status=$?
  ((status != 2)) \
    || unknown "$step: $2: cannot read what test Envoy session $1 received (${agent_log[$1]}): $(agent_says "$1")"
  kill -0 "${agent_pid[$1]}" 2>/dev/null \
    || unknown "$step: $2: test Envoy session $1 is no longer running, so the unit could have sent it a message it never printed: $(agent_says "$1")"
  ((status == 1))
}

# drain_messages NAME: read every message test Envoy session NAME has had, so that the next window
# of the step judges what comes in it alone.
drain_messages() {
  local status=0
  while :; do
    agent_message "$1" || { status=$?; break; }
  done
  ((status == 1)) \
    || unknown "$step: cannot read what test Envoy session $1 received (${agent_log[$1]}): $(agent_says "$1")"
}

# read_live_pointers NAME SESSION WHAT: read every message test Envoy session NAME has had, each of
# which must be a live pointer of recorder session SESSION, so that the next window counts its own.
read_live_pointers() {
  local status named
  while :; do
    agent_message "$1" || { status=$?; break; }
    named=$(pointer_field session "$pointer_text")
    [[ $named == "$2" && $(pointer_field ended "$pointer_text") == false ]] \
      || fail "$step: $1 got a pointer of recorder session ${named:-none}, ended: $(pointer_field ended "$pointer_text"), in $3, while recorder session $2 still recorded"
  done
  ((status == 1)) \
    || unknown "$step: cannot read what test Envoy session $1 received (${agent_log[$1]}): $(agent_says "$1")"
}

# wait_pointer NAME DEADLINE_MS: the next pointer of NAME, before DEADLINE_MS on the driver's clock,
# playing --speech again as the meeting needs it; 1 when none came. A log it cannot read is
# read again until the deadline, and is UNKNOWN there: no pointer in a window the step could not
# read is no answer about the unit.
wait_pointer() {
  local status
  while :; do
    agent_message "$1" && return 0
    status=$?
    if (($(now_ms) >= $2)); then
      ((status != 2)) \
        || unknown "$step: cannot read what test Envoy session $1 received (${agent_log[$1]}): $(agent_says "$1")"
      return 1
    fi
    keep_speaking
    sleep 0.5
  done
}

# pointer_by NAME FROM_MS WHAT: the next pointer of NAME the step has not read, within the
# pointer_window_s R3 gives it from FROM_MS, where the step opened the window on now_ms's clock; 1
# when none came in it. When it reached NAME is when NAME stamped it (pointer_at), not when the step
# came to read it, and one that came after the window fails. A pointer with no stamp that the step
# read within the window came within it; one it read later came at a time the step cannot know.
pointer_by() {
  local after
  wait_pointer "$1" "$(($2 + pointer_window_s * 1000))" || return 1
  if [[ ! $pointer_at =~ ^[0-9]+$ ]]; then
    after=$(($(now_ms) - $2))
    ((after <= pointer_window_s * 1000)) && return 0
    unknown "$step: $3 carries no time of its arrival (at_mono_ns), and the step read it $((after / 1000)) s after its window began, past the $pointer_window_s s R3 gives it, so when it came is not known: $(agent_says "$1")"
  fi
  after=$((pointer_at - $2))
  ((after <= pointer_window_s * 1000)) \
    || fail "$step: $3 reached $1 $after ms after its window began, later than the $pointer_window_s s R3 gives it"
}

# pointer_after_line NAME WHAT LINE: the next pointer of NAME the step has not read that names LINE,
# the line wait_line waited for, within the pointer_window_s R3 gives it after the unit stored LINE;
# 1 when none came in that time. A pointer whose range ends before LINE names lines stored before
# it, as the first round of a join does when its meeting already holds lines, so it is read and
# left behind, and the count of them is printed. R3 counts from the store, so the step measures
# from the line's stored time (line_stored_ms) to the wall time NAME stamped the pointer with as it
# arrived (at), and prints that time. The step's first read of the line comes later than the store,
# by its own polling and by how loaded the machine is, and a window opened at that read gives the
# unit that much more time: in this step's tests on a loaded machine, a window opened 33 s after the
# store saw a pointer sent 110 s after it come at 76 s. The step waits until pointer_window_s after
# that read (line_ms), which is no earlier than the store, so it misses no pointer that came in
# time, and it fails one that came later however late it read. The unit gives a line's stored time
# on the wall clock alone, so both times are wall times. NAME stamps each line with both clocks,
# read together (cmd/ghost-wispr/agent_probe.go, emit), and a pointer whose pair moved more than
# wall_drift_ms from the pair of NAME's registration, which came before the line, is UNKNOWN: the
# wall clock stepped between them, and the time measured across that step is off by it.
pointer_after_line() {
  local at offset drift after to skipped=0
  while :; do
    wait_pointer "$1" "$((line_ms + pointer_window_s * 1000))" || return 1
    to=$(pointer_field to_ms "$pointer_text")
    if ! whole_number "$to" || ((to >= line_stored_ms)); then
      break
    fi
    skipped=$((skipped + 1))
  done
  ((skipped == 0)) \
    || note "$step: $1 got $skipped pointers whose range ends before $3, which name lines stored before it, before the one that names it"
  at=$(time_ms "$(jq -r '.at // empty' <<<"$pointer_json" 2>/dev/null)")
  whole_number "$at" \
    || unknown "$step: $2 carries no wall time of its arrival (at), so the step cannot measure it from the stored time of $3: $(agent_says "$1")"
  offset=$(clock_offset "$pointer_json")
  [[ -n $offset && -n ${agent_offset[$1]} ]] \
    || unknown "$step: $2, or $1's registration, carries no CLOCK_MONOTONIC reading beside its wall time (at_mono_ns), so the step cannot show that the Pi's wall clock did not step between $3 and $2: $(agent_says "$1")"
  drift=$((offset - agent_offset[$1]))
  ((drift <= wall_drift_ms && -drift <= wall_drift_ms)) \
    || unknown "$step: the Pi's wall clock moved $drift ms against CLOCK_MONOTONIC between $1's registration and $2, more than the $wall_drift_ms ms a slew moves it, so the time from the stored time of $3, which the unit gives on the wall clock alone, is not known"
  after=$((at - line_stored_ms))
  ((after <= pointer_window_s * 1000)) \
    || fail "$step: $2 reached $1 $after ms after the unit stored $3, later than the $pointer_window_s s R3 gives it"
  pass "$step: $2 reached $1 $after ms after the unit stored $3, within the $pointer_window_s s R3 gives it"
}

# wait_last_pointer NAME FROM_MS SESSION: the next pointer of NAME that says its join is over,
# within the window R3 gives it from FROM_MS (pointer_by). A pointer of SESSION that says it is not
# over was sent while the meeting was still recording: the unit's round runs on its own interval,
# and between the step's last read and its pause stands a clip of --speech, whose line the unit
# stores, so such a round fires there on a unit that is doing exactly what R3 asks. Each of those is read and left behind, and the count of them is printed. It returns
# 1 when no last pointer came in time.
wait_last_pointer() {
  local skipped=0 named
  while :; do
    pointer_by "$1" "$2" "$1's last pointer" || return 1
    [[ $(pointer_field ended "$pointer_text") != true ]] || break
    named=$(pointer_field session "$pointer_text")
    [[ $named == "$3" ]] \
      || fail "$step: $1 got a pointer of recorder session ${named:-none} while it waited for the last pointer of $3"
    skipped=$((skipped + 1))
  done
  ((skipped == 0)) \
    || note "$step: $1 got $skipped pointers of recorder session $3 before its last one, each sent while the meeting still recorded"
}

# quiet_window NAME UNTIL_MS WHAT: wait to UNTIL_MS with --speech playing, and return 0 when NAME
# got no message in the meantime; otherwise the message is in pointer_text and it returns 1.
quiet_window() {
  while (($(now_ms) < $2)); do
    keep_speaking
    sleep 0.5
  done
  got_nothing "$1" "$3"
}

# count_lines SESSION WHAT: set line_count to the lines the unit holds in recorder session SESSION,
# and lines_read to the list it gave. WHAT names the read in the message when it cannot be made.
count_lines() {
  local lines
  lines=$(api_get "/api/sessions/$1/segments") \
    || unknown "$step: $2: cannot read the lines of recorder session $1 (GET /api/sessions/$1/segments)"
  lines_read=$lines
  line_count=$(jq 'if type == "array" then length else "none" end' <<<"$lines" 2>/dev/null)
  whole_number "$line_count" \
    || unknown "$step: $2: GET /api/sessions/$1/segments gave no list of lines"
}

# lines_since SESSION SINCE WHAT: set line_count to the lines of recorder session SESSION whose
# stored time is after SINCE, with no upper bound (GET /api/sessions/SESSION/segments?since=SINCE,
# whose until defaults to the end of the lines). It is how the step reads what a pointer's cursor
# leaves behind, which a wall-clock reading of its own cannot say.
lines_since() {
  local lines
  lines=$(api_get "/api/sessions/$1/segments?since=$2") \
    || unknown "$step: $3: cannot read the lines of recorder session $1 after $2 (GET /api/sessions/$1/segments?since=$2)"
  line_count=$(jq 'if type == "array" then length else "none" end' <<<"$lines" 2>/dev/null)
  whole_number "$line_count" \
    || unknown "$step: $3: GET /api/sessions/$1/segments?since=$2 gave no list of lines"
}

# refined_already SESSION WHAT: whether the unit has already replaced the lines and the times of
# recorder session SESSION (refinement_status completed in GET /api/sessions/SESSION). The
# replacement stores each line again at the meeting's start plus the word's offset
# (internal/storage/refined_segments.go), earlier than the live stamp a pointer's range was taken
# from, so once it has run no read of the unit's lines can say what a range held when the pointer
# went. A step that compared them anyway would fail a unit that did nothing wrong.
refined_already() {
  local detail
  detail=$(api_get "/api/sessions/$1") \
    || unknown "$step: $2: cannot read recorder session $1, so whether its lines have been replaced is not known (refinement_status in GET /api/sessions/$1)"
  [[ $(jq -r '.session.refinement_status // empty' <<<"$detail" 2>/dev/null) == completed ]]
}

# window_grew SESSION BEFORE WHAT: set line_count to the lines SESSION holds now, and report UNKNOWN
# when it holds no more than BEFORE: a window in which the unit stored no line judges no pointer, so
# a silent window is never a pass.
window_grew() {
  count_lines "$1" "$3"
  ((line_count > $2)) \
    || unknown "$step: $3: the unit stored no line of recorder session $1 in this window ($2 lines before it, $line_count after): the loopback was silent or the transcript heard nothing, so the window judges no pointer"
}

# pointer_in_window NAME FROM_MS SESSION BEFORE WHAT WINDOW: pointer_by NAME FROM_MS WHAT. When none
# came, the step ends: UNKNOWN when SESSION holds no more than BEFORE lines (window_grew, under
# WHAT), and otherwise a FAIL that names the window by WINDOW, such as "before its LEAVE".
pointer_in_window() {
  pointer_by "$1" "$2" "$5" && return 0
  window_grew "$3" "$4" "$5"
  fail "$step: $1 got no pointer in the $pointer_window_s s $6, in which the unit stored $((line_count - $4)) lines of recorder session $3"
}

# wait_line SESSION BEFORE WHAT: wait until the unit holds more than BEFORE lines of SESSION, and
# set line_ms to when the step first saw them, on now_ms's clock, and line_stored_ms to the stored
# time of the first of them (line_stored), on the unit's wall clock. The step reads every 0.5 s
# while nothing else holds it, but a clip of --speech it plays again, and a loaded machine, hold it
# longer: line_ms can come well after the store, and only line_stored_ms is the store's own time.
wait_line() {
  local deadline=$(($(now_ms) + answer_timeout * 1000))
  while :; do
    count_lines "$1" "$3"
    if ((line_count > $2)); then
      line_ms=$(now_ms)
      line_stored "$1" "$2" "$3"
      return 0
    fi
    (($(now_ms) < deadline)) \
      || fail "$step: $3: the unit stored no line of recorder session $1 within $answer_timeout s of the step playing --speech into the loopback"
    keep_speaking
    sleep 0.5
  done
}

# line_stored SESSION INDEX WHAT: set line_stored_ms to the stored time of the line at INDEX, from 0,
# in time order, of the lines count_lines read last, on the unit's wall clock in Unix ms: its
# timestamp, the time the unit cuts each pointer's range on (GET /api/sessions/SESSION/segments
# ?since=&until=). WHAT names the line in the message when the read gives no such time.
line_stored() {
  local stamp ms stored=()
  while IFS= read -r stamp; do
    ms=$(time_ms "$stamp")
    whole_number "$ms" \
      || unknown "$step: $3: a line of recorder session $1 gives no stored time the step can read (timestamp ${stamp:-none})"
    stored+=("$ms")
  done < <(jq -r '.[] | .timestamp // ""' <<<"$lines_read" 2>/dev/null)
  line_stored_ms=$(printf '%s\n' "${stored[@]}" | sort -n | awk -v n="$(($2 + 1))" 'NR == n')
  whole_number "$line_stored_ms" \
    || unknown "$step: $3: GET /api/sessions/$1/segments gave ${#stored[@]} lines with a stored time, not the $(($2 + 1)) the step counted"
}

# wait_meeting: the recorder session the step's resume started, in meeting_id, once the unit records and
# has heard words. A test session, whose words never leave the unit and which sends no pointer, is
# not the meeting this step needs.
meeting_id=
wait_meeting() {
  local deadline=$(($(now_ms) + answer_timeout * 1000)) detail id=''
  while :; do
    status_json=$(api_status 2>/dev/null) && id=$(jq -r '.active_session_id // empty' <<<"$status_json")
    [[ -n $id ]] && break
    (($(now_ms) < deadline)) \
      || fail "$step: the unit opened no recorder session within $answer_timeout s of the step playing --speech into the loopback"
    keep_speaking
    sleep 0.5
  done
  detail=$(api_get "/api/sessions/$id") || unknown "$step: cannot read recorder session $id"
  jq -e '.session.test_session != true' >/dev/null <<<"$detail" \
    || unknown "$step: the unit opened test session $id, whose words never leave it and which sends no pointer; this step needs a meeting that is not a test session"
  meeting_id=$id
  join_sessions+=("$id")
}

# wait_paused WHAT: wait for the unit to stop capturing, as POST /api/pause makes it, which ends the
# meeting it was recording.
wait_paused() {
  local deadline=$(($(now_ms) + event_timeout * 1000)) state=
  while :; do
    status_json=$(api_status 2>/dev/null) && state=$(jq -r '.capture_state // empty' <<<"$status_json")
    [[ -n $state && $state != capturing ]] && break
    (($(now_ms) < deadline)) \
      || fail "$step: $1: /api/status still reads capture_state ${state:-nothing} $event_timeout s after POST /api/pause"
    sleep 0.2
  done
}

# pointer_field LABEL TEXT: the value of the labelled field LABEL in a pointer's TEXT, or nothing.
pointer_field() {
  LC_ALL=C awk -v label="$1:" '
    index($0, label " ") == 1 { value = substr($0, length(label) + 2); sub(/[[:space:]]+$/, "", value); print value; exit }' <<<"$2"
}

# pointer_shape TEXT ENDED: whether TEXT is a pointer's body and nothing else: its prose, then its
# six labelled fields, each once, and after them nothing; or, when ENDED is true, one line more,
# the sentence a last pointer ends with (internal/voice/joined_agents.go, pointerText). A body of
# another shape may hold words of the meeting, which a pointer never does.
pointer_shape() {
  local tail=0
  [[ $2 != true ]] || tail=1
  LC_ALL=C awk -v labels="$pointer_labels" -v tail="$tail" '
    BEGIN { count = split(labels, list, "|"); for (i = 1; i <= count; i++) known[list[i]] }
    /^[[:space:]]*$/ { next }
    { label = $0; sub(/:.*/, "", label) }
    after == 0 && label in known && index($0, label ": ") == 1 { seen[label]++; fields++; next }
    fields > 0 { after++; next }
    { prose++ }
    END {
      for (label in known) if (seen[label] != 1) exit 1
      exit !(prose > 0 && after == tail)
    }' <<<"$1"
}

# pointer_last_line TEXT: the last line of a pointer's body that holds anything, which in a last
# pointer is the sentence after its fields.
pointer_last_line() {
  LC_ALL=C awk 'NF { line = $0 } END { print line }' <<<"$1"
}

# query_value NAME QUERY: the value parameter NAME carries in the query QUERY of an address, with
# its percent escapes undone. It prints nothing and fails when QUERY gives NAME no value, and when
# it gives NAME more than one: an id that carried a raw & into the address would do that, and the
# agent would read a range the pointer does not name.
query_value() {
  local -a pairs
  local pair value found=0
  IFS='&' read -ra pairs <<<"$2"
  for pair in "${pairs[@]}"; do
    [[ $pair == *=* && ${pair%%=*} == "$1" ]] || continue
    found=$((found + 1))
    value=${pair#*=}
  done
  ((found == 1)) || return 1
  value=${value//\\/\\\\}
  value=${value//+/ }
  printf '%b' "${value//%/\\x}"
}

# pointer_holds_line SESSION TEXT: whether TEXT holds, word for word, a line the unit stored in
# SESSION. The step's own control on R4: a pointer names lines and holds none of them.
pointer_holds_line() {
  local segments
  segments=$(api_get "/api/sessions/$1/segments") \
    || unknown "$step: cannot read the lines of recorder session $1 to read that the pointer holds none"
  jq -e --arg text "$2" '($text | ascii_downcase) as $sent
    | any(.[]?; ((.text // "") | ascii_downcase) as $line | ($line | length) >= 12 and ($sent | contains($line)))' \
    >/dev/null <<<"$segments" 2>/dev/null
}

# read_pointer NAME WHAT SESSION ENDED: judge the pointer test Envoy session NAME last got, in
# pointer_text: its shape and its fields, that it holds no line of the meeting, and that the range
# it names gives the unit as many lines as it says. ENDED is whether it must say the join is over.
# It sets pointer_to_ms, the cursor the agent keeps.
read_pointer() {
  local name=$1 what=$2 session=$3 ended=$4
  local p_session p_since p_to p_lines p_ended p_read path route query q_since q_until q_reader got
  pointer_shape "$pointer_text" "$ended" \
    || fail "$step: $what: the message is not a pointer's prose, its six labelled fields and, in a last pointer, one sentence after them, so it may hold words of the meeting"
  p_session=$(pointer_field session "$pointer_text")
  p_since=$(pointer_field since "$pointer_text")
  p_to=$(pointer_field to_ms "$pointer_text")
  p_lines=$(pointer_field lines "$pointer_text")
  p_ended=$(pointer_field ended "$pointer_text")
  p_read=$(pointer_field read "$pointer_text")
  [[ $p_session == "$session" ]] \
    || fail "$step: $what: the pointer names recorder session ${p_session:-none}, and the step is recording $session"
  if ! { whole_number "$p_since" && whole_number "$p_to" && whole_number "$p_lines"; }; then
    fail "$step: $what: the pointer's since (${p_since:-none}), to_ms (${p_to:-none}) or lines (${p_lines:-none}) is no whole number"
  fi
  [[ $p_ended == "$ended" ]] || fail "$step: $what: the pointer says ended ${p_ended:-nothing}, want $ended"
  [[ $ended == true ]] || ((p_to > p_since)) \
    || fail "$step: $what: the pointer's range ends where it starts or before it (since $p_since, to_ms $p_to)"
  if [[ $ended == true && $(pointer_last_line "$pointer_text") != *refinement_status* ]]; then
    fail "$step: $what: the last pointer does not end with where the refinement's one change to the lines and their times shows (refinement_status in GET /api/sessions/<id>)"
  fi
  # The three parameters the address must carry, by their values and not by the order they are
  # written in: the spec names the parameters, and the Go test pins the order
  # (internal/voice, TestAPointerNamesTheRangeInTheAddress).
  path=/${p_read#*://*/}
  route=${path%%\?*}
  query=''
  [[ $path != *'?'* ]] || query=${path#*\?}
  [[ $route == "/api/sessions/$session/segments" ]] \
    || fail "$step: $what: the address the pointer gives does not read the lines of recorder session $session: $route"
  q_since=$(query_value since "$query") \
    || fail "$step: $what: the address the pointer gives names no one since: $path"
  q_until=$(query_value until "$query") \
    || fail "$step: $what: the address the pointer gives names no one until: $path"
  q_reader=$(query_value reader "$query") \
    || fail "$step: $what: the address the pointer gives names no one reader: $path"
  [[ $q_since == "$p_since" && $q_until == "$p_to" ]] \
    || fail "$step: $what: the address the pointer gives reads ($q_since, $q_until], and the pointer names the range ($p_since, $p_to]"
  [[ $q_reader == "${agent_session[$name]}" ]] \
    || fail "$step: $what: the address the pointer gives names the reader $q_reader, and this agent is ${agent_session[$name]}"
  if pointer_holds_line "$session" "$pointer_text"; then
    fail "$step: $what: the pointer holds a line of the meeting word for word; a pointer names lines and holds none"
  fi
  # A last pointer's range is read after its meeting ended, so the replacement of its lines and
  # their times can have run first; what the range held then is no longer there to count.
  if [[ $ended == true ]] && refined_already "$session" "$what"; then
    unknown "$step: $what: the lines and the times of recorder session $session have already been replaced (refinement_status completed), and the pointer's range was taken from the times before them: the step cannot count what that range held when the pointer went"
  fi
  got=$(api_get "$path") \
    || fail "$step: $what: the agent cannot read the range the pointer names (GET $path)"
  got=$(jq 'if type == "array" then length else "none" end' <<<"$got" 2>/dev/null)
  [[ $got == "$p_lines" ]] \
    || fail "$step: $what: the range the pointer names gives $got lines, and the pointer says $p_lines"
  pointer_to_ms=$p_to
  pass "$step: $what: $p_lines lines in ($p_since, $p_to], ended $p_ended, and the range it names gives $got"
}

# joined_list SESSION WHAT: the unit's list of the agents that listen to recorder session SESSION
# (GET /api/sessions/SESSION/joined-agents), in joined_json. A 404 is a FAIL: the page is what R2
# requires, and a step that read a 404 as an empty list would pass on a unit that lists nobody.
# The message names what the step read, not why: a build with no such route and a session the unit
# does not have both answer 404, and a reader sent after the wrong one loses the time.
joined_json=
joined_list() {
  http_get "$api/api/sessions/$1/joined-agents"
  case $http_code in
    200) ;;
    404) fail "$step: $2: GET /api/sessions/$1/joined-agents answered 404, so the step read no list of the agents that listen to this meeting: either this build serves no such route, or the unit does not have this recorder session" ;;
    *) fail "$step: $2: GET /api/sessions/$1/joined-agents: $(http_says)" ;;
  esac
  joined_json=$(cat "$http_body")
  jq -e 'type == "array"' >/dev/null <<<"$joined_json" 2>/dev/null \
    || unknown "$step: $2: the joined-agents answer is no list of agents: $(head -c 200 "$http_body" | tr '\n' ' ')"
}

# joined_of NAME SESSION: the row of test Envoy session NAME in the list of SESSION, in joined_row;
# 1 when the list holds no row of its own for it.
joined_row=
joined_of() {
  joined_list "$2" "the page of recorder session $2"
  joined_row=$(jq -c --arg agent "${agent_session[$1]}" \
    'map(select(.agent == $agent)) | if length == 1 then .[0] else empty end' <<<"$joined_json" 2>/dev/null)
  [[ -n $joined_row ]]
}

# wait_listed NAME SESSION: wait for the page of recorder session SESSION to list test Envoy session
# NAME, with its Envoy session title and its join time, and no leave time yet. The title is waited
# for as the row is: a unit whose read of the hub's registry did not answer within its 5 s at the
# JOIN stores an empty title and fills it in a later round, so a title that is not there yet is a
# unit still working, and only one that is missing a whole pointer window later is a fault. It plays
# --speech again as the meeting needs it (keep_speaking), so that the wait leaves no minute silent.
wait_listed() {
  local row_by=$(($(now_ms) + event_timeout * 1000)) title_by listed_title=''
  title_by=$(($(now_ms) + pointer_window_s * 1000))
  while :; do
    if joined_of "$1" "$2"; then
      listed_title=$(jq -r '.title // ""' <<<"$joined_row")
      [[ $listed_title == "$probe_title" ]] && break
      (($(now_ms) < title_by)) \
        || fail "$step: the page of recorder session $2 lists $1 (${agent_session[$1]}) as \"$listed_title\" $pointer_window_s s after its JOIN, and the title of its Envoy session is \"$probe_title\": the page must name each agent by its title"
    else
      (($(now_ms) < row_by)) \
        || fail "$step: the page of recorder session $2 does not list $1 (${agent_session[$1]}) within $event_timeout s of its JOIN; it lists $(jq -c 'map(.agent)' <<<"$joined_json" 2>/dev/null)"
    fi
    keep_speaking
    sleep 0.5
  done
  jq -e '((.joined_at // "") | strings | length > 0) and ((.left_at // "") == "")' >/dev/null <<<"$joined_row" \
    || fail "$step: the page lists $1 with no join time, or with a leave time it has not had: $joined_row"
  pass "$step: the page of recorder session $2 lists $1 (${agent_session[$1]}) as \"$listed_title\", joined at $(jq -r '.joined_at' <<<"$joined_row")"
}

# wait_left NAME SESSION REASON: wait for the page of SESSION to show NAME's leave time, with the
# reason REASON, and keep that time, as the page gives it, in left_at. It plays --speech again as the
# meeting needs it (keep_speaking).
left_at=
wait_left() {
  local deadline=$(($(now_ms) + event_timeout * 1000)) why left=''
  while :; do
    joined_of "$1" "$2" \
      || fail "$step: the page of recorder session $2 no longer lists $1 (${agent_session[$1]}), which joined it"
    left=$(jq -r '(.left_at // "") | strings' <<<"$joined_row" 2>/dev/null)
    [[ -n $left ]] && break
    (($(now_ms) < deadline)) \
      || fail "$step: the page of recorder session $2 shows no leave time for $1 within $event_timeout s: $joined_row"
    keep_speaking
    sleep 0.5
  done
  why=$(jq -r '.leave_reason // ""' <<<"$joined_row")
  [[ $why == "$3" ]] || fail "$step: the page gives $1's leave the reason \"$why\", want \"$3\""
  left_at=$left
  pass "$step: the page of recorder session $2 shows $1 left at $left, reason $why"
}

# wait_refined SESSION: wait for the unit to finish refining recorder session SESSION, which replaces
# its lines and their times once (refinement_status in GET /api/sessions/SESSION).
wait_refined() {
  local deadline=$(($(now_ms) + refine_seconds * 1000)) detail state=
  while :; do
    detail=$(api_get "/api/sessions/$1") || unknown "$step: cannot read recorder session $1"
    state=$(jq -r '.session.refinement_status // empty' <<<"$detail")
    [[ $state == completed ]] && break
    case $state in
      failed | no_audio)
        unknown "$step: the refinement of recorder session $1 reads $state, so the step cannot delete a word of the lines it would have replaced"
        ;;
    esac
    (($(now_ms) < deadline)) \
      || unknown "$step: recorder session $1 was not refined within $refine_seconds s (refinement_status ${state:-nothing}); the deletion runs on the refined lines"
    sleep 1
  done
  pass "$step: the refinement of recorder session $1 completed, so its lines and their times are the refined ones"
}

# api_delete PATH: DELETE PATH on the unit; its code is in http_code and its body in $http_body.
api_delete() {
  http_body="$work_dir/api-delete.body"
  : >"$http_body"
  http_code=$(curl --silent --max-time 30 --output "$http_body" --write-out '%{http_code}' \
    --request DELETE "$api$1" 2>/dev/null)
  [[ $http_code =~ ^[0-9]{3}$ ]] || http_code=000
}

# delete_words SESSION: delete one line's words on the page ("Delete text": DELETE
# /api/sessions/SESSION/segments/ID?mode=text&revision=N), and read the whole recorder session
# again: it holds as many lines as before, and none of them holds the deleted words. The read
# before the deletion, which holds them, is the step's own control, and neither read prints a word.
# A read it could not make is UNKNOWN: a count that was never taken is no pass.
delete_words() {
  local detail segment revision text held before after
  detail=$(api_get "/api/sessions/$1") || unknown "$step: cannot read recorder session $1"
  segment=$(jq -r '[.segments[]? | select(((.text // "") | length) >= 12) | .id // empty] | last // empty' <<<"$detail")
  [[ -n $segment ]] \
    || unknown "$step: recorder session $1 holds no line of twelve characters or more, so a deletion of one has no control"
  text=$(jq -r --argjson id "$segment" 'first(.segments[]? | select(.id == $id) | .text)' <<<"$detail")
  revision=$(jq -r --argjson id "$segment" 'first(.segments[]? | select(.id == $id) | .transcript_revision // 0)' <<<"$detail")
  whole_number "$revision" || unknown "$step: line $segment of recorder session $1 gives no transcript revision"
  before=$(jq '.segments | if type == "array" then length else "none" end' <<<"$detail" 2>/dev/null)
  whole_number "$before" \
    || unknown "$step: the read before the deletion gives recorder session $1 no list of lines, so the read after it has no control"
  pass "$step: before the deletion, recorder session $1 gives line $segment, of ${#text} characters, in its $before lines: the control of the read after it"
  api_delete "/api/sessions/$1/segments/$segment?mode=text&revision=$revision"
  [[ $http_code == 204 ]] \
    || fail "$step: Delete text on line $segment of recorder session $1 answered $(http_says)"
  detail=$(api_get "/api/sessions/$1") || unknown "$step: cannot read recorder session $1 after the deletion"
  after=$(jq '.segments | if type == "array" then length else "none" end' <<<"$detail" 2>/dev/null)
  whole_number "$after" \
    || unknown "$step: the read after the deletion gives recorder session $1 no list of lines, so it says nothing about its words"
  # "Delete text" blanks one line's words and removes no line: a read that lost a line read another
  # recorder session, or the deletion took more than the words.
  ((after == before)) \
    || fail "$step: after Delete text on line $segment, recorder session $1 gives $after lines, and it gave $before before the deletion"
  held=$(jq --arg text "$text" '[.segments[]? | select(((.text // "") | ascii_downcase) | contains($text | ascii_downcase))] | length' <<<"$detail" 2>/dev/null)
  whole_number "$held" \
    || unknown "$step: the read after the deletion of line $segment could not be counted, so it says nothing about the words it holds"
  ((held == 0)) \
    || fail "$step: after Delete text on line $segment, recorder session $1 still gives its words in $held of its lines"
  pass "$step: after Delete text on line $segment, recorder session $1 gives its $after lines and none holds its ${#text} characters"
}

# drive_credentials: the file that holds the Pi's own Google identity, the one the unit syncs a
# meeting to Drive with and the step deletes its folder with.
# shellcheck disable=SC2329 # drive_folder_of and drive_token call it, from the EXIT trap.
drive_credentials() {
  local file
  file=$(setting GHOST_WISPR_GOOGLE_CREDENTIALS_FILE '' google_credentials_file) || file=
  printf '%s' "${file:-$deploy_dir/google-credentials.json}"
}

# drive_folder_of SESSION: set drive_folder to the Drive folder the unit synced recorder session
# SESSION into, which must be read before the session is deleted. The unit records the folder while
# it syncs the meeting, which begins once the meeting's recording is saved, so a unit that holds
# the Google identity its sync signs in with is waited on for drive_folder_wait_s: a meeting whose
# folder the step never learns is one it leaves on Drive. A session the unit discarded as short, or
# a test session, is never synced: session.Manager.endSession returns before the summary, which
# syncs a meeting, so no folder ever comes, and drive_never says which it is. It returns 0 with the
# folder, or with none when the unit has no identity to sync with or never syncs the session; 1
# when the session cannot be read, and 2 when the unit recorded no folder in that time.
drive_folder=
drive_never=
# shellcheck disable=SC2329 # join_cleanup calls it, from the EXIT trap.
drive_folder_of() {
  local deadline=$(($(now_ms) + drive_folder_wait_s * 1000)) detail
  while :; do
    drive_folder=
    drive_never=
    detail=$(api_get "/api/sessions/$1" 2>/dev/null) || return 1
    drive_folder=$(jq -r '(.session.gdrive_folder_id // "") | strings' <<<"$detail" 2>/dev/null)
    valid_drive_id "$drive_folder" && return 0
    drive_folder=
    drive_never=$(jq -r 'if .session.test_session == true then "a test session"
      elif .session.status == "discarded" then "a session the unit discarded as short"
      else empty end' <<<"$detail" 2>/dev/null)
    [[ -z $drive_never ]] || return 0
    [[ -r $(drive_credentials) ]] || return 0
    (($(now_ms) < deadline)) || return 2
    sleep 1
  done
}

# drive_token: an access token for the Pi's own Google identity, the one the unit syncs with, for
# the Drive scope alone (google_access_token, deploy/pi/pi-lib.sh). The token reaches curl on a file
# descriptor, never a command line, and nothing prints it. drive_says holds why there is none.
drive_access=
drive_says=
# shellcheck disable=SC2329 # drive_delete calls it, from the EXIT trap.
drive_token() {
  local token
  [[ -z $drive_access ]] || return 0
  token=$(google_access_token "$(drive_credentials)" "$drive_scope" 2>"$work_dir/drive-token.err") || {
    drive_says=$(tr '\n' ' ' <"$work_dir/drive-token.err")
    return 1
  }
  drive_access=$token
}

# drive_delete FOLDER: delete the Drive folder FOLDER with the Pi's own identity. It returns 0 once
# Drive answers that it is gone (204, or 404: gone already); otherwise drive_says holds the answer.
# shellcheck disable=SC2329 # join_cleanup calls it, from the EXIT trap.
drive_delete() {
  local code
  drive_token || return 1
  code=$(curl --silent --max-time 60 --output "$work_dir/drive.body" --write-out '%{http_code}' \
    --config <(printf 'header = "Authorization: Bearer %s"\n' "$drive_access") \
    --request DELETE "$drive_api/files/$1?supportsAllDrives=true" 2>/dev/null)
  case $code in
    204 | 404) return 0 ;;
  esac
  drive_says="DELETE $drive_api/files/$1 answered ${code:-nothing}: $(head -c 200 "$work_dir/drive.body" 2>/dev/null | tr '\n' ' ')"
  return 1
}

# stop_agents: end each test Envoy session, by closing its input, which its agent reads to its end,
# and then by signal if it is still there after 5 s: the step backgrounds a subshell that runs
# unit_command, so the process it knows is a shell whose child is the agent.
# shellcheck disable=SC2329 # join_cleanup calls it, from the EXIT trap.
stop_agents() {
  local name fd deadline
  for name in "${!agent_pid[@]}"; do
    fd=${agent_in[$name]}
    exec {fd}>&-
    deadline=$(($(now_ms) + 5000))
    while kill -0 "${agent_pid[$name]}" 2>/dev/null && (($(now_ms) < deadline)); do
      sleep 0.2
    done
    pkill -P "${agent_pid[$name]}" 2>/dev/null
    kill "${agent_pid[$name]}" 2>/dev/null
    wait "${agent_pid[$name]}" 2>/dev/null
    unset "agent_pid[$name]" "agent_in[$name]"
  done
}

# join_cleanup: on every exit once the step has begun to record, before restore puts the .env and
# the unit back: end the test Envoy sessions; pause capture if it records, which ends the meeting;
# delete each meeting the step recorded and each ordinary session that started during it, which its
# own resumes opened, on the unit and then its Drive folder with the Pi's own identity, unless the
# unit never syncs it (drive_folder_of), naming each. Each part prints its line and the next runs
# whatever happened; it returns 1 if any failed. It uses no fail or unknown, which would end the
# exit.
# shellcheck disable=SC2329 # The EXIT trap calls it.
join_cleanup() {
  local result=0 id folder folder_read never left=() status_json
  stop_agents
  if status_json=$(api_status 2>/dev/null); then
    if jq -e '.paused == false' >/dev/null <<<"$status_json"; then
      if api_post /api/pause >/dev/null; then
        pass "$step: cleanup: capture paused (POST /api/pause), which ends the meeting"
        status_json=$(api_status 2>/dev/null) || status_json=
      else
        printf 'FAIL: %s: cleanup: POST /api/pause failed\n' "$step"
        result=1
      fi
    fi
  else
    printf 'FAIL: %s: cleanup: %s does not answer on %s/api/status\n' "$step" "$unit" "$api"
    result=1
  fi
  # A meeting the step started and never read, as an exit between its resume and its read of
  # /api/status leaves, is the step's too, so the cleanup deletes it on the unit and on Drive like
  # the rest. Every ordinary session the unit did not list before the step began is one the step's
  # resumes started.
  if new_sessions; then
    for id in "${new_ordinary[@]}"; do
      [[ " ${join_sessions[*]} " != *" $id "* ]] || continue
      note "$step: cleanup: recorder session $id started during the step and the step never read it: the step's own meeting, deleted here"
      join_sessions+=("$id")
    done
  else
    printf 'FAIL: %s: cleanup: cannot list the unit'"'"'s sessions (GET /api/sessions), so a meeting the step started may be left on the unit and on Drive; look for it on the page and delete it by hand\n' "$step"
    result=1
  fi
  for id in "${join_sessions[@]}"; do
    drive_folder_of "$id"
    folder_read=$?
    folder=$drive_folder never=$drive_never
    if delete_session "$id"; then
      deleted_sessions=$((deleted_sessions + 1))
      pass "$step: cleanup: deleted recorder session $id on the unit"
    else
      printf 'FAIL: %s: cleanup: %s\n' "$step" "$delete_says"
      result=1
    fi
    if ((folder_read == 1)); then
      printf 'FAIL: %s: cleanup: cannot read recorder session %s (GET /api/sessions/%s), so the step does not know the Drive folder it synced into; look for it on Drive and delete it by hand with the Pi'"'"'s own identity\n' \
        "$step" "$id" "$id"
      result=1
    elif ((folder_read == 2)); then
      printf 'FAIL: %s: cleanup: recorder session %s named no Drive folder within %d s, and the unit holds the Google identity its sync signs in with (%s): the sync may have made one since; look for it on Drive and delete it by hand\n' \
        "$step" "$id" "$drive_folder_wait_s" "$(drive_credentials)"
      result=1
    elif [[ -z $folder && -n $never ]]; then
      note "$step: cleanup: recorder session $id is $never, which the unit never syncs to Drive, so the step deleted no Drive folder"
    elif [[ -z $folder ]]; then
      note "$step: cleanup: the unit holds no Google identity to sync with, and recorder session $id names no Drive folder, so the step deleted none"
    elif drive_delete "$folder"; then
      pass "$step: cleanup: deleted the Drive folder of recorder session $id with the Pi's own Google identity"
    else
      printf 'FAIL: %s: cleanup: the Drive folder of recorder session %s is still there: %s. Delete it by hand with the Pi'"'"'s own identity\n' \
        "$step" "$id" "$drive_says"
      result=1
    fi
  done
  if new_sessions; then
    for id in "${new_ids[@]}" "${new_ordinary[@]}"; do
      if [[ " ${join_sessions[*]} " == *" $id "* ]]; then
        left+=("$id")
      else
        note "$step: cleanup: left session $id on the unit: it started during the step and is none of the meetings the step recorded"
      fi
    done
    if ((${#left[@]} == 0)); then
      pass "$step: cleanup: the unit lists none of the $deleted_sessions meetings the step recorded"
    else
      printf 'FAIL: %s: cleanup: the unit still lists the meetings %s the step recorded; delete each by hand: curl --request DELETE %s/api/sessions/ID\n' \
        "$step" "${left[*]}" "$api"
      result=1
    fi
  else
    printf 'FAIL: %s: cleanup: cannot list the unit'"'"'s sessions (GET /api/sessions), so what the step left is not known\n' "$step"
    result=1
  fi
  return "$result"
}

# join_precondition: before any change, what the step reads: --speech, the clip it plays; for
# agent-join, the unit's pointer interval, which its windows and its bound on a leave are built on;
# the Envoy hub and the voice's own Envoy session, which its agents send to; and every session the
# unit holds already, which the step leaves. Each one missing is a refusal, or UNKNOWN, with nothing
# changed.
join_precondition() {
  local db id interval
  [[ -n $speech ]] || refuse "$step needs --speech, the clip of speech it plays into the loopback"
  # The window after each event and the bound on A's leave are built on the unit's shipped 60 s
  # interval (pointer_interval_s). On a unit set to another one they judge the wrong span, and a
  # shorter one would fail a correct unit, so the step judges the shipped interval only. R3 states
  # its 90 s at that interval ("This holds at the default interval"), so a unit at another one is
  # outside R3, not failing it: its bound is UNKNOWN there, and never a pass. The shipped config
  # sets it (files/ghost-wispr.yaml), so a value the step cannot read is no answer. seal-retry
  # judges no pointer, so the interval is no concern of it.
  if [[ $step == agent-join ]]; then
    interval=$(setting GHOST_WISPR_VOICE_JOIN_POINTER_INTERVAL voice join_pointer_interval 2>/dev/null) || interval=''
    case $interval in
      60s | 1m | 1m0s) ;;
      '') unknown "$step: the step cannot read the unit's pointer interval (voice.join_pointer_interval) from its environment or its config ($config_file), which as shipped sets ${pointer_interval_s}s, so it cannot say which interval its windows and its bound on a leave must be built on: R3's bound of $pointer_window_s s is UNKNOWN on this unit" ;;
      *) unknown "$step: the unit's pointer interval (voice.join_pointer_interval) is $interval; this step's windows and its bound on a leave are built on the shipped ${pointer_interval_s}s, so it judges no other: R3 states its bound of $pointer_window_s s at ${pointer_interval_s}s, and that bound is UNKNOWN on this unit" ;;
    esac
  fi
  envoy_url=$(setting GHOST_WISPR_VOICE_ENVOY_URL voice envoy_url) \
    || refuse 'the unit names no Envoy hub URL, or the config it loads could not be read (voice.envoy_url or GHOST_WISPR_VOICE_ENVOY_URL)'
  envoy_url=${envoy_url%/}
  db=$(service_database) \
    || refuse "$unit is not running for this user, or holds no single database open: run as the ghost-wispr user"
  voice_session=$(app_state "$db" voice_envoy_session_id) || refuse "cannot read app_state in $db"
  [[ $voice_session != missing ]] \
    || refuse "the unit has no Envoy session id (voice_envoy_session_id in $db): it never opened one, so no agent can send it JOIN"
  found_capture=$(jq -r '.capture_state // empty' <<<"$status_json")
  [[ $found_capture == paused || $found_capture == listening ]] \
    || refuse "/api/status reads capture_state ${found_capture:-nothing}, not paused or listening"
  found_pid=$(service show --property=MainPID --value 2>/dev/null)
  env_sum=$(sha256sum <"$env_file") || refuse "cannot read $env_file"
  wall_s
  echo_day=$(date -u -d "@$wall_now" +%F)
  sessions_listed || refuse "cannot list the unit's sessions (GET /api/sessions?date=$echo_day)"
  for id in "${listed_ids[@]}"; do
    known_session[$id]=1
  done
}

# step_agent_join: verification c-join-pi in loopback mode, with no person: the unit restarts with
# its microphone and speaker on the loopback, so that nothing plays in the room, a plain resume
# starts the meeting and --speech is its speech. Two test Envoy sessions join it, read the ranges
# their pointers name, and leave, one with LEAVE and one with the meeting's end; the page lists each
# join and leave; and the step deletes one line's words and reads the meeting again. It prints
# counts and times and never a word, and its exit deletes each meeting it recorded, on the unit and
# on Drive, and restores the .env and the unit.
step_agent_join() {
  local session second before answers spokens deadline last_to_ms name landed gap opened
  local left_pointer told_json told told_wall recorded
  note "$step: mode loopback: the unit's microphone and speaker on the ALSA loopback, speech from --speech, no person"
  # The meeting the step starts, which is no test session: its words reach the page, and its end
  # ends each join. Its exit deletes each meeting the step recorded (join_cleanup), from here on.
  join_started=true
  # The unit restarts on the loopback, and a plain resume opens the capture (start_unit_run). The
  # voice keeps its Envoy session id across the restart (voice_envoy_session_id in app_state), so
  # the agents send to the session read before it.
  start_voice_run "$loopback_mic" "$loopback_speaker"
  # The agents start after the restart and the /ws subscription, so that no process the step starts
  # in the background holds their input open: stop_agents ends each by the end of its input.
  start_agent A
  start_agent B
  wait_capture_state capturing "$step: the meeting"
  speak_now
  wait_meeting
  session=$meeting_id
  pass "$step: the step started recorder session $session with a plain resume (POST /api/resume), which is no test session"

  # A and B join. Neither JOIN is a held result: no sound plays and the voice says nothing.
  answers=$(ws_count voice_answer_ready)
  spokens=$(ws_count voice_spoken)
  send_agent A JOIN
  send_agent B JOIN
  wait_listed A "$session"
  wait_listed B "$session"
  sleep 5
  if (($(ws_count voice_answer_ready) == answers && $(ws_count voice_spoken) == spokens)); then
    pass "$step: the two JOIN messages played no sound: no answer-ready and no spoken event on /ws after them"
  else
    fail "$step: a JOIN became a held result: /ws gave $(($(ws_count voice_answer_ready) - answers)) answer-ready and $(($(ws_count voice_spoken) - spokens)) spoken events after the two JOIN messages"
  fi

  # Each agent's first pointer, within the window after the unit stored the meeting's first line,
  # measured from that line's stored time, and the range it names.
  wait_line "$session" 0 "the meeting's first line"
  for name in A B; do
    if ! pointer_after_line "$name" "$name's first pointer" "the meeting's first line"; then
      window_grew "$session" 0 "$name's first pointer"
      fail "$step: $name got no pointer within $pointer_window_s s after the unit stored the meeting's first line, though the unit then held $line_count lines of recorder session $session"
    fi
    read_pointer "$name" "$name's first pointer" "$session" false
  done

  # A leaves straight after a pointer to it arrives, while --speech plays. The unit sends a joined
  # agent at most one pointer in a round, and its next round that names new lines starts no sooner
  # than one interval after this one started, so when the leave lands nothing is planned for A and
  # nothing is on the wire to it: every message A gets after the leave is one the unit decided after
  # it, and R5 allows none. The step checks that this held, from when A's pointer arrived (as A
  # stamped it, not when the step came to read it) to when the unit recorded the leave. Past half
  # an interval, a round may have planned A before the leave landed and may still send it, which
  # the unit is allowed to do, so the step judges nothing and is UNKNOWN; it never widens the bound
  # to pass.
  # The step's own work stays out of that span: A sends the LEAVE as soon as the step has read its
  # pointer, and the span ends when the unit recorded the leave (left_at, which the page gives), not
  # when the step read the page. Up to A's line that the hub took the LEAVE (told) the span is A's
  # own CLOCK_MONOTONIC, from the pointer's arrival; the rest is the unit's, left_at less the wall
  # time A stamped on that line, since the unit gives left_at on the wall clock alone. A unit that
  # records the leave late shows there. The step judges A's pointer once B's pointer after the leave
  # has come, so that between the page showing the leave and the window after it the step reads
  # only the lines at the leave. Measured to the step's read of the page, with the step's reads of
  # the pointer between the pointer and the LEAVE, the span was 31 to 68 s of the test's clock on a
  # loaded machine, of a fake unit that records a leave at once (accept_voice_test.sh, 2026-12-31).
  # Not reachable here: a pointer the unit planned before the leave and sent after the leave was
  # stored, which the read of the row the unit makes before each send stops. No field the step can
  # read tells such a pointer from one already on the wire at the leave, so no step on the Pi can see
  # that race; the unit's own test does (TestALeaveBeforeTheSendStopsThePointer).
  drain_messages A
  drain_messages B
  count_lines "$session" "the lines before A's pointer before it left"
  before=$line_count
  opened=$(now_ms)
  pointer_in_window A "$opened" "$session" "$before" "A's pointer before it left" 'before its LEAVE'
  landed=$pointer_at
  [[ $landed =~ ^[0-9]+$ ]] \
    || unknown "$step: A's pointer before it left carries no time of its arrival (at_mono_ns), so the step cannot show that its leave landed before the unit's next round: $(agent_says A)"
  left_pointer=$pointer_text
  drain_messages A
  drain_messages B
  send_agent A LEAVE
  wait_left A "$session" 'leave message'
  count_lines "$session" "the lines at A's leave"
  before=$line_count
  opened=$(now_ms)
  told_json=$(jq -c 'select(type == "object" and .step == "told" and .text == "LEAVE")' "${agent_log[A]}" 2>/dev/null | tail -n 1)
  told=$(mono_ms "$told_json")
  told_wall=$(time_ms "$(jq -r '.at // empty' <<<"$told_json" 2>/dev/null)")
  recorded=$(time_ms "$left_at")
  if ! { whole_number "$told" && whole_number "$told_wall" && whole_number "$recorded"; }; then
    unknown "$step: A's LEAVE carries no time the hub took it (at and at_mono_ns of its told line), or the page gives the leave no time the step can read ($left_at), so the step cannot show that the leave landed before the unit's next round: $(agent_says A)"
  fi
  # A leave the unit recorded before A's line was written adds nothing: the span is then shorter
  # than the one up to that line.
  recorded=$((recorded - told_wall))
  ((recorded > 0)) || recorded=0
  gap=$((told - landed + recorded))
  ((gap <= pointer_interval_s * 1000 / 2)) \
    || unknown "$step: the page showed A's leave at $left_at, which the unit recorded $((gap / 1000)) s after A's pointer arrived ($((recorded / 1000)) s of it after the hub took the LEAVE), more than half the unit's $pointer_interval_s s interval, so the unit's next round may have planned a pointer for A before the leave landed, which it may still send: the window after the leave judges nothing"
  note "$step: the page showed A's leave at $left_at, which the unit recorded $((gap / 1000)) s after A's pointer arrived, within half the unit's $pointer_interval_s s interval, so no round had planned A again"
  pointer_in_window B "$opened" "$session" "$before" 'the window after A left' 'after A left'
  window_grew "$session" "$before" 'the window after A left'
  read_pointer B "B's pointer after A left" "$session" false
  pointer_text=$left_pointer
  read_pointer A "A's pointer before it left" "$session" false
  # A is judged to the window's end, not to B's pointer: a unit that ignores the LEAVE may send A
  # its pointer later in the window than B's.
  quiet_window A "$((opened + pointer_window_s * 1000))" "the window after A left" \
    || fail "$step: A got a message after it left, which no left agent gets: it names recorder session $(pointer_field session "$pointer_text") to $(pointer_field to_ms "$pointer_text")"
  pass "$step: in the $pointer_window_s s after A left, the unit stored $((line_count - before)) lines, B got its pointer for them and A got nothing"
  # B's rounds go on while A is judged to the window's end, so the window leaves B's rounds at any
  # phase. Its pointers in the rest of the window are read here, and the pause waits for a fresh one,
  # as it did when it followed B's pointer straight away: between the step's last read and the pause
  # then stands --speech alone, and the count before B's last pointer below is that of the pause.
  read_live_pointers B "$session" 'the window after A left'
  count_lines "$session" 'the lines before the pause'
  before=$line_count
  opened=$(now_ms)
  pointer_in_window B "$opened" "$session" "$before" 'the window before the pause' 'before the pause'
  read_pointer B "B's pointer before the pause" "$session" false

  # The step pauses, which ends the meeting: B's last pointer ends at the stored time of the
  # meeting's newest line, says the join is over, and is the last one. The pause is no bound of it:
  # the unit takes the meeting's end before it saves the recording and before the flushes already
  # running finish (session.Manager.endSession), so a line of the meeting can be stored after the
  # pause, and the last pointer's range is unbounded above to name it
  # (internal/voice/joined_agents.go, lastRange), there being no later round to.
  keep_speaking
  join_pause
  wait_paused 'the pause'
  opened=$(now_ms)
  wait_last_pointer B "$opened" "$session" \
    || fail "$step: B got no last pointer within $pointer_window_s s of the pause that ended recorder session $session"
  read_pointer B "B's last pointer" "$session" true
  last_to_ms=$pointer_to_ms
  # Each of the two reads below asks where the meeting's lines stand against a time the pointer
  # named, so the replacement of those times must not have run first.
  if refined_already "$session" "B's last pointer"; then
    unknown "$step: B's last pointer ends at $last_to_ms, and the lines and the times of recorder session $session have already been replaced (refinement_status completed): the times it named are gone, so the step cannot say whether it ended at the meeting's newest line"
  fi
  lines_since "$session" "$last_to_ms" "B's last pointer"
  ((line_count == 0)) \
    || fail "$step: B's last pointer ends at $last_to_ms, and recorder session $session stored $line_count lines after it (GET /api/sessions/$session/segments?since=$last_to_ms): a last pointer names each line of its meeting, and no round follows to name one it left out"
  lines_since "$session" "$((last_to_ms - 1))" "B's last pointer"
  ((line_count > 0)) \
    || fail "$step: B's last pointer ends at $last_to_ms, which is the stored time of no line of recorder session $session (GET /api/sessions/$session/segments?since=$((last_to_ms - 1)) gives none): a last pointer ends at its meeting's newest line, never at a reading of a clock"
  pass "$step: B's last pointer ends at $last_to_ms, the stored time of the newest line of recorder session $session, which stored none after it"
  wait_left B "$session" 'meeting ended'
  # The page has B's leave with the meeting, so its join owes it nothing more; the window below
  # judges the next meeting alone, and not a send of the last pointer repeated while the page was
  # being written.
  drain_messages B

  # The step records again: B left with the meeting before, so the next meeting's lines give it no
  # pointer, and no pointer follows its last one.
  join_resume
  wait_capture_state capturing "$step: the next meeting"
  speak_now
  wait_meeting
  second=$meeting_id
  pass "$step: the step started recorder session $second with a plain resume, the meeting after the one that ended"
  count_lines "$second" 'the next meeting'
  before=$line_count
  deadline=$(($(now_ms) + pointer_window_s * 1000))
  quiet_window B "$deadline" 'the window in the next meeting' \
    || fail "$step: B got a pointer after its last one, in the meeting it never joined: it names recorder session $(pointer_field session "$pointer_text") to $(pointer_field to_ms "$pointer_text")"
  window_grew "$second" "$before" 'the window in the next meeting'
  pass "$step: in the $pointer_window_s s of the next meeting the unit stored $((line_count - before)) lines and B, which left with the meeting before, got no pointer"
  # No comparison of this meeting's stored times with the last pointer's to_ms: a flush of the
  # meeting before can be stored after this meeting's first lines (endSession takes its end before
  # the save and the running flushes), so such a check fails a correct unit. What keeps this
  # meeting's words from B is the recorder session in the address it was given, which read_pointer
  # already held to the meeting B joined.

  # B joins again, and the next line of this meeting gives it a pointer.
  before=$line_count
  send_agent B JOIN
  wait_listed B "$second"
  speak_now
  wait_line "$second" "$before" 'the first line after B joined again'
  if ! pointer_after_line B "B's pointer after it joined again" "the next line of recorder session $second"; then
    fail "$step: B got no pointer within $pointer_window_s s after the unit stored the next line of recorder session $second, though it joined again"
  fi
  read_pointer B "B's pointer after it joined again" "$second" false

  # The step ends the second meeting, so that it can read and delete both.
  join_pause
  wait_paused 'the second pause'
  stop_agents

  # The deletion, once the refinement has replaced the lines and their times: the read before it
  # holds the words, and the read after it holds none.
  wait_refined "$session"
  delete_words "$session"
}

# ---- seal-retry ----

# The hold (seal-hold.sql, beside this file): a trigger in the unit's database that refuses to end
# the open join of the step's test agent, and nothing else, under a fixed name nothing else uses.
# While it stands, the end of the meeting that agent joined cannot seal the meeting's lines, so the
# end's refinement waits for them, which is the wait the step's stop cuts off.
readonly seal_hold_file=${recording_times%/*}/seal-hold.sql
readonly seal_hold_name=accept_voice_seal_retry_hold
# The journal lines the step reads, word for word as the release writes them: the end's wait for
# the sealed lines, the stop that ended it, the start's owed retry and its count of what it
# recovered, the retry, a retry that failed, and the refinement's completion.
# cmd/ghost-wispr/seal_hold_step_test.go reads each of them on a real unit, but the failed retry
# (cmd/ghost-wispr/deletion_restore.go, retryOutcome), which no Go test reads, and checks that
# this file holds each it reads.
readonly seal_wait_line="the session's lines are not sealed for everything that counts them; its refinement waits until they are"
readonly seal_stop_line="batch refinement not started: the stop came while it waited for the session's lines to be sealed"
readonly seal_owed_line='the start owes one automatic retry to a refinement the last stop cut off'
readonly seal_summary_line='the start recovered the refinements the last stop cut off'
readonly seal_retry_line='retrying the refinement a stop cut off'
readonly seal_retry_failed_line='retry refinement failed'
readonly seal_completed_line='batch refinement completed'
# The test agent's Envoy session id, which the hold names.
seal_agent=
# The run marker, beside the unit's database: what each run of this step whose exit has not
# cleaned up yet made, one a line: "agent ID", its test agent, before its first meeting, and
# "session ID STARTED_AT", each recorder session it recorded, as soon as it knows the id. Its exit
# removes the file once its cleanup deleted every meeting it knew of. A run killed before that
# leaves it, whatever it was doing, and the next run deletes those sessions alone, each only while
# it is still that session, and ends those agents' joins (seal_precondition). It never chooses a
# meeting from the roster: a killed run's agent may wait with a join, which binds to the next
# meeting the unit records, and that can be someone's.
seal_marker=
declare -A seal_marked_sessions=()
seal_marked_agents=()
# The journal is read from the second before the step began, across the unit's restarts
# (seal_read_journal).
seal_since=
# What seal_readings counted last for one recorder session, and the start's recovery lines.
seal_w=0 seal_x=0 seal_r=0 seal_rr=0 seal_t=0 seal_f=0 seal_c=0 seal_ordered=false
seal_summary_count=0 seal_summary_owed=none

# seal_db DB ACTION [AGENT]: on the unit's database DB, through Python's sqlite3 (the Pi has no
# sqlite3 command), print: for table, 1 when DB has a joined_agents table and 0 when it has none;
# for count, how many triggers named as the hold it holds; for on, that count after the hold for
# AGENT is put in; for off, that count after the hold is dropped; for leave, how many open joins
# of AGENT in the roster (joined_agents) it ended, as the agent's LEAVE ends one; for retries, each
# session whose automatic refinement retry the unit's start owes and can still take, or took and has
# not ended (refinement_resume pending or attempted, as ClaimRefinementResume reads them), one a
# line: its id, then "owed" or "under way". The API reads such a refinement as failed, and a stop
# exhausts a retry under way, which a person's Retry alone runs again. It fails, saying why on
# stderr, when DB cannot be read or written, or AGENT holds a character the hold's quoted id cannot
# take.
seal_db() {
  python3 - "$1" "$2" "${3:-}" "$seal_hold_file" "$seal_hold_name" <<'EOF'
import datetime
import re
import sqlite3
import sys

db, action, agent, hold_file, name = sys.argv[1:6]
connection = sqlite3.connect(db, timeout=10, isolation_level=None)
if action == "table":
    print(connection.execute("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'joined_agents'").fetchone()[0])
    sys.exit(0)
if action in ("on", "leave") and not re.fullmatch(r"[A-Za-z0-9._:-]+", agent):
    sys.exit("the test agent's id %r holds a character other than letters, digits, '.', '_', ':' and '-'" % agent)
if action == "on":
    with open(hold_file) as f:
        connection.executescript(f.read().replace("@AGENT@", agent))
elif action == "off":
    connection.execute('DROP TRIGGER IF EXISTS "%s"' % name)
elif action == "retries":
    for session_id, resume in connection.execute(
            "SELECT id, refinement_resume FROM sessions WHERE test_session = 0 AND status != 'merged'"
            " AND (refinement_resume = 'attempted' OR (refinement_resume = 'pending'"
            " AND refinement_status IN ('failed', 'no_audio') AND deletion_generation = refinement_resume_generation))"
            " ORDER BY id"):
        print(session_id, "owed" if resume == "pending" else "under way")
    sys.exit(0)
elif action == "leave":
    # What the agent's own LEAVE writes (SQLiteStore.LeaveJoinedAgent): the time, the reason "leave
    # message", and no flight. A join ended so binds to no later meeting (BindJoinedAgent).
    at = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
    ended = connection.execute(
        "UPDATE joined_agents SET left_at = ?, leave_reason = 'leave message', flight = 0, flight_since_ms = 0,"
        " flight_to_ms = 0, flight_lines = 0, flight_ended = 0 WHERE agent = ? AND left_at IS NULL", (at, agent)).rowcount
    print(ended)
    sys.exit(0)
print(connection.execute("SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name = ?", (name,)).fetchone()[0])
EOF
}

# seal_db_says: why the last seal_db failed.
seal_db_says() {
  head -c 300 "$work_dir/seal-db.err" 2>/dev/null | tr '\n' ' '
}

# seal_read_journal: the unit's JSON log records since the step began, of every process of the unit
# in this boot, its own restarts' included (no _PID), one a line in the journal's order, in
# $work_dir/seal-journal. A journal the step cannot read is UNKNOWN: a count of lines it never read
# is no reading.
seal_read_journal() {
  local -a status
  sudo -n journalctl _SYSTEMD_USER_UNIT="$unit" -o cat --boot=0 --since "@$seal_since" 2>"$work_dir/journal.err" \
    | jq -R -c 'fromjson? | select(type == "object")' >"$work_dir/seal-journal" 2>/dev/null
  status=("${PIPESTATUS[@]}")
  ((status[0] == 0)) \
    || unknown "$step: cannot read the unit's journal (sudo -n journalctl _SYSTEMD_USER_UNIT=$unit)$(journal_error)"
  ((status[1] == 0)) || unknown "$step: cannot read the unit's journal records as JSON"
}

# seal_readings SESSION: read the journal (seal_read_journal) and count, for recorder session
# SESSION, the lines the step correlates: seal_w, the end's wait, which names its path (operation
# end_session); seal_x, the stop that ended that wait (operation end_session); seal_r, the start's
# owed retry of a refinement the stop cut off while it was owed and unclaimed (refinement_was
# owed), and seal_rr, of one it cut off while it ran; seal_t, the retries; seal_f, the retries that
# failed; seal_c, the completions, of any path (the end's, operation end_session, or a retry's,
# refine_session). seal_ordered is true when the first wait, stop, owed retry, retry and completion
# come in that order. It also sets seal_summary_count to how many recovery lines, one at each start,
# the journal holds since the step began, and seal_summary_owed to what the last of them counts owed.
seal_readings() {
  local counts
  seal_read_journal
  counts=$(jq -n -r --arg id "$1" --arg wait "$seal_wait_line" --arg stop "$seal_stop_line" \
    --arg owed "$seal_owed_line" --arg retry "$seal_retry_line" --arg failed "$seal_retry_failed_line" \
    --arg completed "$seal_completed_line" --arg summary "$seal_summary_line" '
    [inputs] as $all
    | [range(0; $all | length) as $i | $all[$i]
        | select(.session_id == $id)
        | (if .message == $wait and .operation == "end_session" then "w"
           elif .message == $stop and .operation == "end_session" then "x"
           elif .message == $owed and .refinement_was == "owed" then "r"
           elif .message == $owed and .refinement_was == "running" then "rr"
           elif .message == $retry then "t"
           elif .message == $failed then "f"
           elif .message == $completed then "c"
           else empty end) as $k
        | {k: $k, i: $i}] as $seen
    | [$all[] | select(.message == $summary)] as $summaries
    | def n($k): [$seen[] | select(.k == $k)] | length;
      def at($k): [$seen[] | select(.k == $k) | .i] | min // -1;
      [n("w"), n("x"), n("r"), n("rr"), n("t"), n("f"), n("c"),
       (at("w") >= 0 and at("w") < at("x") and at("x") < at("r") and at("r") < at("t") and at("t") < at("c")),
       ($summaries | length), ($summaries | last | .owed // "none")]
    | map(tostring) | join(" ")' "$work_dir/seal-journal") \
    || unknown "$step: cannot count the journal lines of recorder session $1"
  read -r seal_w seal_x seal_r seal_rr seal_t seal_f seal_c seal_ordered seal_summary_count seal_summary_owed <<<"$counts"
}

# seal_counts: what seal_readings counted last, as the step prints it.
seal_counts() {
  printf 'wait %s (end_session), stop %s, owed retry %s (and %s cut off while running), retry %s, failed retry %s, completed %s' \
    "$seal_w" "$seal_x" "$seal_r" "$seal_rr" "$seal_t" "$seal_f" "$seal_c"
}

# seal_restart WHAT: stop the unit at once (systemctl --user stop, which returns once it has
# stopped), drop the hold while it is stopped and read that the database holds none, start it again
# and wait for /api/status. found_pid becomes its new process, the one the step's exit requires.
# The unit's Envoy session must still be the one the test agent sends to.
seal_restart() {
  local holds session pid status_json
  # The stop is the step's alone: the unit runs as the process the step's last start began (no
  # other restart wrote a recovery line the step would count as its own), and it is paused with no
  # session, so the stop cuts off no meeting someone else began.
  pid=$(service show --property=MainPID --value 2>/dev/null)
  [[ -n $pid && $pid == "$found_pid" ]] \
    || unknown "$step: $1: $unit runs as process ${pid:-none}, not $found_pid, the one the step's last start began: something else restarted it, so the step stops nothing"
  status_json=$(api_status) || unknown "$step: $1: cannot read $api/api/status before the stop, so the step stops nothing"
  jq -e '.paused == true and (.active_session_id // "") == ""' >/dev/null <<<"$status_json" \
    || unknown "$step: $1: $unit is not paused with no active session before the stop (paused $(jq -r '.paused' <<<"$status_json"), session $(jq -r '.active_session_id // "none"' <<<"$status_json")): someone uses it, so the step stops nothing"
  # Marked before the stop: a TERM that comes while systemctl stops the unit runs the exit's trap as
  # soon as the stop returns, before the next line, and that exit must start the unit again. A start
  # of a unit that runs already does nothing.
  seal_unit_stopped=true
  service stop || fail "$step: $1: systemctl --user stop $unit failed"
  holds=$(seal_db "$database" off 2>"$work_dir/seal-db.err") \
    || fail "$step: $1: cannot drop the hold in $database while $unit is stopped: $(seal_db_says)"
  [[ $holds == 0 ]] || fail "$step: $1: $database still holds $holds triggers named $seal_hold_name after the drop"
  seal_hold_placed=false
  service start || fail "$step: $1: systemctl --user start $unit failed"
  seal_unit_stopped=false
  wait_for_status "$restart_seconds" || fail "$step: $1: $unit does not answer $api/api/status within $restart_seconds s of its start"
  found_pid=$(service show --property=MainPID --value 2>/dev/null)
  session=$(app_state "$database" voice_envoy_session_id 2>/dev/null) || session=
  [[ $session == "$voice_session" ]] \
    || unknown "$step: $1: after the restart the unit's Envoy session is ${session:-unreadable}, not $voice_session, the one the test agent sends to"
  pass "$step: $1: stopped $unit, dropped the hold ($database holds none), and started it again as process $found_pid"
  if [[ -n $ws_pid ]]; then
    stop_ws
    subscribe_ws
  fi
}

# seal_wait_recovery WHAT BEFORE SESSION: wait, for at most the event timeout, for the recovery line
# of the start after the stop: the journal holds more than BEFORE of them. Then read SESSION's lines
# (seal_readings). None is UNKNOWN: a release that writes no such line cannot show what its start
# owed, or that it owed nothing, so no run and no control of the step can be judged.
seal_wait_recovery() {
  local deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    seal_readings "$3"
    ((seal_summary_count > $2)) && return 0
    (($(now_ms) < deadline)) \
      || unknown "$step: $1: the start after the stop wrote no recovery line (\"$seal_summary_line\") within $event_timeout s: this release does not log what its start owes, so the step can judge no run"
    sleep 0.5
  done
}

# seal_wait_completed SESSION WHAT MODE: wait, for at most refine_seconds (15 minutes), until
# recorder session SESSION's refinement reads completed (refinement_status in GET
# /api/sessions/SESSION), and then, for at most the event timeout, for its completion line. pending
# and running keep it waiting. In MODE once, where nothing owes a retry, failed or no_audio is a
# FAIL. In MODE retry, failed is what the start's recovery writes over the refinement it owes a
# retry, until the retry claims it (storage.RecoverStaleRefinements), so there only the journal's
# line that the retry failed is a FAIL, and a retry that never ends runs into the 15 minutes.
seal_wait_completed() {
  local deadline=$(($(now_ms) + refine_seconds * 1000)) detail state=
  while :; do
    detail=$(api_get "/api/sessions/$1") || unknown "$step: $2: cannot read recorder session $1"
    state=$(jq -r '.session.refinement_status // empty' <<<"$detail")
    [[ $state == completed ]] && break
    if [[ $3 == retry ]]; then
      seal_readings "$1"
      ((seal_f == 0)) \
        || fail "$step: $2: the retry of recorder session $1's refinement failed (\"$seal_retry_failed_line\"), and its refinement_status reads ${state:-nothing}"
    else
      case $state in
        failed | no_audio) fail "$step: $2: the refinement of recorder session $1 reads $state" ;;
      esac
    fi
    (($(now_ms) < deadline)) \
      || fail "$step: $2: recorder session $1 was not refined within $refine_seconds s (refinement_status ${state:-nothing})"
    sleep 1
  done
  deadline=$(($(now_ms) + event_timeout * 1000))
  while :; do
    seal_readings "$1"
    ((seal_c > 0)) && return 0
    (($(now_ms) < deadline)) \
      || unknown "$step: $2: recorder session $1 reads refinement_status completed, and the journal holds no completion line (\"$seal_completed_line\") for it within $event_timeout s, so the step cannot place the completion among the lines it correlates"
    sleep 0.5
  done
}

# seal_meeting WHAT: capture resumed if it is not capturing (a plain POST /api/resume, so an
# ordinary session), and --speech played into the loopback; the test agent joins the meeting, the
# page lists the join, and the meeting holds two lines or more, so the unit keeps it: a meeting of
# fewer lines than the unit's minimum is discarded, and never refined.
seal_meeting() {
  local status_json
  status_json=$(api_status) || fail "$step: $1: cannot read $api/api/status"
  if ! jq -e '.capture_state == "capturing"' >/dev/null <<<"$status_json"; then
    resume_capture "$step: $1: "
    pass "$step: $1: capture resumed (POST $resume_path, an ordinary session) in $capturing_ms ms"
  fi
  speak_now
  wait_meeting
  # The run marker names the meeting as soon as the step knows its id: a later run deletes it if this
  # one is killed, and only while it is still this session (seal_precondition).
  printf 'session %s %s\n' "$meeting_id" "$(api_get "/api/sessions/$meeting_id" | jq -r '.session.started_at // "-"' 2>/dev/null)" >>"$seal_marker" \
    || fail "$step: $1: cannot write $seal_marker, which names the step's meetings for a later run, if this one is killed"
  send_agent S JOIN
  wait_listed S "$meeting_id"
  speak_now
  wait_line "$meeting_id" 1 "$1: the meeting's second line"
  pass "$step: $1: recorder session $meeting_id, which is no test session, holds $line_count lines from the speech played into the loopback, and test agent S ($seal_agent) joined it"
}

# seal_synced ID WHAT: wait, as the cleanup does (drive_folder_of), for the Drive folder of recorder
# session ID, before the step's next stop: the unit syncs a meeting after its summary, which comes
# after its completion line, and a stop before that sync leaves the folder to a sweep minutes after
# the next start, past the wait of the cleanup that deletes it.
seal_synced() {
  local result=0
  drive_folder_of "$1" || result=$?
  if ((result == 0)) && [[ -n $drive_folder ]]; then
    pass "$step: $2: recorder session $1 names its Drive folder, before the next stop"
  elif ((result == 0)); then
    note "$step: $2: recorder session $1 names no Drive folder, and the unit syncs none for it (${drive_never:-no Google identity})"
  else
    note "$step: $2: recorder session $1 names no Drive folder $( ((result == 1)) && printf 'the step could read' || printf 'within %d s' "$drive_folder_wait_s"); the cleanup reads it again"
  fi
}

# seal_pause WHAT: end the meeting with POST /api/pause, which runs the same hooks as the power
# button, and wait until capture is paused.
seal_pause() {
  api_post /api/pause >/dev/null || fail "$step: $1: POST /api/pause failed"
  wait_paused "$1: the pause"
}

# seal_session_started SESSION: the started_at of recorder session SESSION (GET
# /api/sessions/SESSION), when it is no test session; "gone" when it answers 404, the session
# deleted; nothing when it cannot be read.
seal_session_started() {
  local code
  code=$(curl --silent --max-time 10 --output "$work_dir/seal-session.json" --write-out '%{http_code}' "$api/api/sessions/$1")
  case $code in
    404) printf 'gone\n' ;;
    200) jq -r '.session | select(.test_session != true) | .started_at // empty' "$work_dir/seal-session.json" 2>/dev/null ;;
  esac
}

# seal_precondition: before the step's first change, and after join_precondition: the hold beside
# the driver, under its name; a database with a roster of joined agents, whose join end a hold can
# refuse; a journal the step can read; what an earlier run killed before its exit cleaned up left
# (its run marker, seal_marker); and no hold an earlier run left.
#
# The marker's sessions are that run's meetings: each one the unit still holds, started when that
# run read it and no test session, this run's cleanup deletes with its own, on the unit and on Drive
# (join_cleanup); any other it leaves. The marker's agents only have their open joins ended, so
# that none binds to a later meeting. A hold that run left would refuse that agent's join end in
# every later meeting: the step drops it at once, as the exit does (seal_cleanup), and says so.
# It restarts nothing here: the step's restart onto the loopback, after the wait on the unit's other
# meetings (seal_others_settled), is the start that recovers a meeting the hold kept waiting.
seal_precondition() {
  local holds table kind id started found agent count names=
  if [[ ! -r $seal_hold_file ]] || ! grep -qx "CREATE TRIGGER $seal_hold_name" "$seal_hold_file"; then
    refuse "cannot read $seal_hold_file beside the driver, or it creates no trigger named $seal_hold_name"
  fi
  table=$(seal_db "$database" table 2>"$work_dir/seal-db.err") || refuse "cannot read $database: $(seal_db_says)"
  [[ $table == 1 ]] \
    || unknown "$step: $database has no joined_agents table: this release has no roster of joined agents, so no test agent's join can hold a meeting's refinement"
  seal_marker="${database%/*}/accept-voice-seal-retry.run"
  if [[ -e $seal_marker ]]; then
    while read -r kind id started; do
      case $kind in
        agent) [[ $id =~ ^[A-Za-z0-9._:-]+$ ]] && seal_marked_agents+=("$id") ;;
        session) [[ -n $id ]] && seal_marked_sessions[$id]=${started:--} ;;
      esac
    done <"$seal_marker" || refuse "cannot read $seal_marker"
    join_started=true
    for id in "${!seal_marked_sessions[@]}"; do
      names+=" $id"
    done
    note "$step: $seal_marker: an earlier run of this step was killed before its exit cleaned up; it recorded the recorder sessions${names:- (none)}, and its test agents are ${seal_marked_agents[*]:-none}"
  fi
  holds=$(seal_db "$database" count 2>"$work_dir/seal-db.err") || refuse "cannot read $database: $(seal_db_says)"
  if ((holds > 0)); then
    seal_hold_placed=true
    holds=$(seal_db "$database" off 2>"$work_dir/seal-db.err") \
      || unknown "$step: cannot drop the hold $seal_hold_name an earlier run left in $database: $(seal_db_says)"
    [[ $holds == 0 ]] || unknown "$step: $database still holds $holds triggers named $seal_hold_name after the drop"
    seal_hold_placed=false
    pass "$step: dropped the hold $seal_hold_name, which an earlier run of this step left when it was killed before its exit dropped it; $database holds none"
  else
    note "$step: $database holds no hold ($seal_hold_name) that an earlier run left"
  fi
  for agent in "${seal_marked_agents[@]}"; do
    count=$(seal_db "$database" leave "$agent" 2>"$work_dir/seal-db.err") \
      || unknown "$step: cannot end the open joins of test agent $agent of the earlier run in $database: $(seal_db_says)"
    note "$step: ended $count open joins of test agent $agent of the earlier run, so that none binds to a later meeting"
  done
  for id in "${!seal_marked_sessions[@]}"; do
    found=$(seal_session_started "$id")
    if [[ $found == gone ]]; then
      note "$step: recorder session $id, which the earlier run recorded, is deleted already"
    elif [[ -n $found && $found == "${seal_marked_sessions[$id]}" ]]; then
      join_sessions+=("$id")
      note "$step: recorder session $id is the one the earlier run recorded (started $found): this run deletes it, on the unit and on Drive"
    else
      note "$step: recorder session $id is not the one the earlier run recorded (it reads started ${found:-nothing readable}, a test session or not, where the run read ${seal_marked_sessions[$id]}): the step leaves it"
    fi
  done
  wall_s
  seal_since=$((wall_now - 1))
  seal_read_journal
}

# seal_unmark: at the exit of seal-retry, once its cleanup deleted every meeting it knew of, its own
# and an earlier killed run's: remove the run marker, and print that. It returns 1 if it cannot.
# shellcheck disable=SC2329 # The EXIT trap calls it.
seal_unmark() {
  [[ -n $seal_marker && -e $seal_marker ]] || return 0
  if rm -f -- "$seal_marker"; then
    pass "$step: cleanup: removed $seal_marker: no test agent of this step has a meeting left"
  else
    printf 'FAIL: %s: cleanup: cannot remove %s; remove it by hand\n' "$step" "$seal_marker"
    return 1
  fi
}

# seal_others_settled: wait, for at most refine_seconds, until no meeting the unit lists for the
# day (the step's first day and today) has a refinement its end began pending or running: an
# ordinary session that ended. The step's restarts would cut such a refinement off, and its meeting
# may have spent its automatic retry already. A discarded meeting, a test session and one merged
# into another never refine, and their refinement_status stays pending, so the step waits for none
# of them. An automatic retry the unit's start owes, or took and has not ended, reads failed through
# the API, and a stop would exhaust it: the step reads those from the database (seal_db retries) and
# waits for them too. A session being recorded is someone using the unit: UNKNOWN, and the step
# starts nothing. Still pending or running after refine_seconds is UNKNOWN. It prints how long it waited
# and the ids it waited for, never a word. Every session it lists is one the step did not record
# (known_session), so that the exit's cleanup, which deletes each ordinary session it does not
# know, leaves a meeting someone recorded during the wait.
seal_others_settled() {
  local deadline=$(($(now_ms) + refine_seconds * 1000)) started busy active listing day today waited='' id retries was
  started=$(now_ms)
  while :; do
    busy='' active=''
    wall_s
    today=$(date -u -d "@$wall_now" +%F)
    while IFS= read -r day; do
      listing=$(api_get "/api/sessions?date=$day&include_discarded=true") \
        || unknown "$step: cannot list the unit's sessions (GET /api/sessions?date=$day) to read their refinements"
      jq -e 'type == "array"' >/dev/null 2>&1 <<<"$listing" \
        || unknown "$step: cannot read the refinements of the unit's sessions (GET /api/sessions?date=$day)"
      while IFS= read -r id; do
        known_session[$id]=1
      done < <(jq -r '.[] | .id | strings' <<<"$listing")
      active+=$(jq -r '[.[] | select(.status == "active") | " \(.id)"] | join("")' <<<"$listing")
      busy+=$(jq -r '[.[] | select(.status == "ended" and .test_session != true
        and (.refinement_status == "pending" or .refinement_status == "running")) | " \(.id) (\(.refinement_status))"] | join("")' <<<"$listing")
    done < <(printf '%s\n' "$echo_day" "$today" | sort -u)
    retries=$(seal_db "$database" retries 2>"$work_dir/seal-db.err") \
      || unknown "$step: cannot read from $database which automatic refinement retries the unit owes: $(seal_db_says)"
    while read -r id was; do
      [[ -n $id ]] && busy+=" $id (retry $was)"
    done <<<"$retries"
    for id in "${!seal_marked_sessions[@]}"; do
      for was in pending running 'retry owed' 'retry under way'; do
        busy=${busy// $id ($was)/}
      done
    done
    [[ -z $active ]] \
      || unknown "$step: recorder sessions$active are being recorded: someone uses the unit, so the step starts nothing"
    if [[ -z $busy ]]; then
      if [[ -n $waited ]]; then
        pass "$step: the refinements of the unit's other meetings ($waited) ended after $(($(now_ms) - started)) ms; none is pending or running"
      else
        pass "$step: no meeting the unit lists has a refinement pending or running"
      fi
      return 0
    fi
    [[ -n $waited ]] || note "$step: recorder sessions$busy have a refinement pending or running, which a stop of $unit would cut off; the step waits for them, for at most $refine_seconds s"
    waited=${busy# }
    (($(now_ms) < deadline)) \
      || unknown "$step: recorder sessions$busy still have a refinement pending or running $refine_seconds s on, which the step's restarts would cut off; the step changed nothing"
    sleep 1
  done
}

# seal_cleanup: on every exit of seal-retry, before join_cleanup deletes the step's meetings and
# restore puts the unit back: drop the hold if the step may have put it in, and start the unit again
# if the step's own stop left it stopped (an exit between the stop and the start), so that the
# cleanup reads and deletes through a unit that runs; print each. It returns 1 if either failed. It
# uses no fail or unknown, which would end the exit. restore then puts the .env back and restarts it.
# shellcheck disable=SC2329 # The EXIT trap calls it.
seal_cleanup() {
  local holds result=0
  if [[ $seal_hold_placed == true ]]; then
    if holds=$(seal_db "$database" off 2>"$work_dir/seal-db.err") && [[ $holds == 0 ]]; then
      seal_hold_placed=false
      pass "$step: cleanup: dropped the hold ($seal_hold_name); $database holds none"
    else
      printf 'FAIL: %s: cleanup: the hold %s may still be in %s (%s): the next run of this step drops it at its start, or drop it by hand while %s is stopped\n' \
        "$step" "$seal_hold_name" "$database" "${holds:-$(seal_db_says)}" "$unit"
      result=1
    fi
  fi
  if [[ $seal_unit_stopped == true ]]; then
    if service start && wait_for_status "$restart_seconds"; then
      seal_unit_stopped=false
      pass "$step: cleanup: started $unit again, which the step's stop had left stopped"
    else
      printf 'FAIL: %s: cleanup: cannot start %s again, which the step'"'"'s stop left stopped, or it does not answer %s/api/status within %s s\n' \
        "$step" "$unit" "$api" "$restart_seconds"
      result=1
    fi
  fi
  return "$result"
}

# step_seal_retry: the seal-retry check of the meeting seal (#t-meeting-seal), with no person, on the
# loopback (start_unit_run), its .env put back at the exit (restore). An ordinary end first, whose
# refinement must read as no retry. Then
# --runs meetings, each joined by the test agent, with the hold in before the pause: the end's
# refinement waits for the sealed lines, the step stops the unit as soon as the journal says so,
# drops the hold and starts the unit, and reads the refinement to completed or 15 minutes. It
# correlates the journal's lines by the meeting's id: the wait, which names its path; the stop that
# ended it; the next start's owed retry; one retry; and the completion, in that order. Last, a stop
# after every refinement completed, which must owe none. It prints counts and states, never a word,
# and its exit deletes each meeting it recorded, on the unit and on Drive (join_cleanup).
step_seal_retry() {
  local run what id holds deadline before proven=0 unproven=0 why state ids=() counts
  local -A counted=()
  note "$step: mode loopback: no person; the step restarts $unit on the loopback, plays --speech into it, and starts and ends each meeting with POST /api/resume and POST /api/pause"
  seal_readings ''
  before=$seal_summary_count
  start_unit_run "$loopback_mic" "$loopback_speaker" \
    || unknown "$step: the meeting voice is off ($voice_off_reason), so no test agent can join a meeting"
  found_pid=$(service show --property=MainPID --value 2>/dev/null)
  # The recovery line of the driver's own restart onto the loopback is the baseline of the ones the
  # step's stops make: the step waits for one more than the journal held before that restart.
  seal_wait_recovery 'the restart on the loopback' "$before" ''
  pass "$step: the restart on the loopback wrote its recovery line (it counts $seal_summary_owed owed)"
  # The test agent lives as long as the step may take: for each meeting, its speech and join, the
  # wait, the stop and start, the recovery and the retry, the refinement and the Drive folder.
  agent_wait_s=$(((runs + 2) * (refine_seconds + drive_folder_wait_s + restart_seconds + 6 * event_timeout)))
  ((agent_wait_s >= 3600)) || agent_wait_s=3600
  start_agent S
  seal_agent=${agent_session[S]}
  [[ $seal_agent =~ ^[A-Za-z0-9._:-]+$ ]] \
    || unknown "$step: the test agent's Envoy session id holds a character other than letters, digits, '.', '_', ':' and '-', so the step does not put it in the hold"
  note "$step: the hold refuses the end of the join of test agent $seal_agent, and of no other agent"
  # The run marker names the agent before its first meeting: a run killed from here on leaves it,
  # and the next run ends the agent's open joins.
  printf 'agent %s\n' "$seal_agent" >>"$seal_marker" \
    || fail "$step: cannot write $seal_marker, which names the step's test agent and meetings for a later run, if this one is killed"
  join_started=true

  # The control of the runs: an ordinary end, the agent joined and nothing held, is no retry.
  seal_meeting 'control: an ordinary end'
  id=$meeting_id
  ids+=("$id")
  seal_pause 'control: an ordinary end'
  seal_wait_completed "$id" 'control: an ordinary end' once
  ((seal_w == 0 && seal_x == 0 && seal_r == 0 && seal_rr == 0 && seal_t == 0 && seal_c == 1)) \
    || fail "$step: control: recorder session $id, an ordinary end with nothing held, reads $(seal_counts): an ordinary end must read as no retry"
  pass "$step: control: recorder session $id, an ordinary end with nothing held, reads $(seal_counts), and its refinement_status is completed: no retry"
  seal_synced "$id" 'control: an ordinary end'

  for ((run = 1; run <= runs; run++)); do
    what="run $run of $runs"
    seal_meeting "$what"
    id=$meeting_id
    ids+=("$id")
    seal_hold_placed=true
    holds=$(seal_db "$database" on "$seal_agent" 2>"$work_dir/seal-db.err") \
      || fail "$step: $what: cannot put the hold in $database: $(seal_db_says)"
    [[ $holds == 1 ]] || fail "$step: $what: $database holds $holds triggers named $seal_hold_name once the step put its hold in, want 1"
    pass "$step: $what: the hold is in $database, for test agent $seal_agent alone"
    seal_pause "$what"
    deadline=$(($(now_ms) + event_timeout * 1000))
    while :; do
      seal_readings "$id"
      ((seal_w > 0)) && break
      (($(now_ms) < deadline)) || break
      sleep 0.5
    done
    if ((seal_w > 0)); then
      note "$step: $what: recorder session $id: the wait began (operation end_session); the step stops $unit at once"
    else
      note "$step: $what: recorder session $id: no wait line within $event_timeout s of the pause; the step stops $unit all the same"
    fi
    before=$seal_summary_count
    seal_restart "$what"
    seal_wait_recovery "$what" "$before" "$id"
    ((seal_x == 0 || seal_r + seal_rr > 0)) \
      || fail "$step: $what: the stop cut off the wait of recorder session $id's refinement (stop $seal_x), and the start after it owes it no retry (its recovery line counts $seal_summary_owed owed): the refinement is lost"
    if ((seal_r + seal_rr > 0)); then
      deadline=$(($(now_ms) + event_timeout * 1000))
      while ((seal_t == 0)); do
        (($(now_ms) < deadline)) \
          || fail "$step: $what: the start owes recorder session $id's refinement a retry, and ran none within $event_timeout s"
        sleep 0.5
        seal_readings "$id"
      done
      seal_wait_completed "$id" "$what" retry
    else
      seal_wait_completed "$id" "$what" once
    fi
    ((seal_t <= 1)) \
      || fail "$step: $what: recorder session $id's refinement was retried $seal_t times after one stop, and the start owes it one: $(seal_counts)"
    seal_synced "$id" "$what"
    if ((seal_w >= 1 && seal_x == 1 && seal_r == 1 && seal_rr == 0 && seal_t == 1 && seal_c == 1)) && [[ $seal_ordered == true ]]; then
      proven=$((proven + 1))
      pass "$step: $what: recorder session $id is proven interrupted: $(seal_counts), in that order, and its refinement_status is completed"
      continue
    fi
    unproven=$((unproven + 1))
    if ((seal_x == 0)); then
      why='no line says the stop ended its wait: the stop missed the wait, or this release writes no such line'
    elif ((seal_rr > 0)); then
      why='the stop cut off a refinement that ran, not one that waited'
    else
      why='the lines are not one wait, one stop, one owed retry, one retry and one completion, in that order'
    fi
    printf 'UNKNOWN: %s: %s: recorder session %s is not proven interrupted: %s; %s. Its refinement_status is completed\n' \
      "$step" "$what" "$id" "$(seal_counts)" "$why"
  done

  # The control of the restarts: a stop once every refinement has completed owes none, and the
  # start after it says so in its recovery line. No start of the step owes the ordinary end a retry
  # or retries it, and none owes or retries a run's meeting more than once.
  seal_readings "${ids[0]}"
  [[ "$seal_r $seal_rr $seal_t" == '0 0 0' ]] \
    || fail "$step: control: a start of the step owed recorder session ${ids[0]}, the ordinary end, a retry or retried it, after its refinement completed: $(seal_counts); an ordinary end is owed none"
  for id in "${ids[@]:1}"; do
    seal_readings "$id"
    ((seal_r + seal_rr <= 1 && seal_t <= 1)) \
      || fail "$step: control: the starts of the step owed recorder session $id $((seal_r + seal_rr)) retries, or retried it $seal_t times: $(seal_counts); one stop owes one"
  done
  for id in "${ids[@]}"; do
    seal_readings "$id"
    counted[$id]="$seal_r $seal_rr $seal_t"
  done
  before=$seal_summary_count
  seal_restart 'control: a stop after every refinement completed'
  seal_wait_recovery 'control: a stop after every refinement completed' "$before" "${ids[0]}"
  [[ $seal_summary_owed == 0 ]] \
    || fail "$step: control: the start after a stop that came once every refinement had completed counts $seal_summary_owed refinements owed in its recovery line; a stop after completed owes none"
  for id in "${ids[@]}"; do
    seal_readings "$id"
    counts="$seal_r $seal_rr $seal_t"
    [[ $counts == "${counted[$id]}" ]] \
      || fail "$step: control: the start after a stop that came once every refinement had completed owes recorder session $id a retry or retried it: owed retry, cut off while running and retry read $counts, and read ${counted[$id]} before that stop; a stop after completed owes none"
    state=$(api_get "/api/sessions/$id" | jq -r '.session.refinement_status // empty' 2>/dev/null)
    [[ $state == completed ]] \
      || fail "$step: control: after a stop that came once every refinement had completed, recorder session $id reads refinement_status ${state:-nothing}, not completed"
  done
  pass "$step: control: a stop after every refinement completed owed none: the start after it wrote its recovery line (it counts $seal_summary_owed owed), and no owed retry and no retry for the ${#ids[@]} meetings of the step, each still completed"

  ((proven > 0)) \
    || unknown "$step: 0 of $runs runs proven interrupted: each refinement completed, but in no run does the journal show the stop ending the wait and the next start retrying it once"
  pass "$step: $proven of $runs runs proven interrupted, $unproven UNKNOWN; every refinement completed (refinement_status completed)"
}

# ---- the run ----

# With --unit, the run is on that unit as it runs, and on no other: a unit that is not active is
# UNKNOWN before any change, never the release in its place.
if [[ $attached == true ]]; then
  unit_state=$(service is-active 2>/dev/null)
  [[ $unit_state == active ]] \
    || unknown "$unit is not active (systemctl --user is-active reads ${unit_state:-nothing}); the driver changed nothing. Start it first (docs/pi-setup.md, \"Run a pull request's build\")"
  attach_binary
fi
select_config

# reach and agent-send-state change nothing: each makes its reads, sends what it sends, and exits.
if [[ $changes_unit == false ]]; then
  case $step in
    reach) step_reach ;;
    agent-send-state) step_agent_send_state ;;
  esac
  [[ $step_failed == false ]] || exit 1
  [[ $step_unknown == false ]] || exit 2
  exit 0
fi

# Before any change: refuse unless what the step's exit puts back is the unit as a person left it,
# and, for every step that restarts the unit on the loopback, unless the Pi can run it without
# recording the room. measure-echo records the room, with a person at the Pi, on the unit as it is.
if [[ $restarts_unit == true ]]; then
  for command in aplay arecord cmp; do
    command -v "$command" >/dev/null || refuse "missing required command: $command"
  done
fi
grep -Eq '^Protocols:.* ws( |$)' <<<"$(curl --version)" || refuse 'this curl cannot subscribe to /ws: its Protocols line has no ws'
for clip in "$question" "$follow_up" "$go_ahead" "$second_question" "$phrase" "$speech"; do
  [[ -z $clip || -r $clip ]] || refuse "cannot read $clip"
done
if [[ $restarts_unit == true ]]; then
  grep -q '^card [0-9]*: Loopback ' <<<"$(arecord -l 2>/dev/null)" \
    || refuse 'the ALSA loopback is not loaded: run sudo modprobe snd-aloop (docs/pi-setup.md, "Inject speech for acceptance")'
fi
status_json=$(api_status) || refuse "cannot read $api/api/status"
# not_ready REASON: the unit records, or a meeting is active. agent-join and seal-retry judge nothing
# then and say so as UNKNOWN (loopback mode's contract); every other step refuses. Nothing has
# changed yet.
not_ready() {
  [[ $step != agent-join && $step != seal-retry ]] || unknown "$step: $1; the step changed nothing"
  refuse "$1"
}
jq -e '.paused == true' >/dev/null <<<"$status_json" || not_ready 'the unit is not paused: pause it first, outside a meeting'
jq -e 'has("active_session_id") and (.active_session_id | type == "string")' >/dev/null <<<"$status_json" \
  || refuse '/api/status does not say whether a session is active (no active_session_id)'
active_session=$(jq -r '.active_session_id' <<<"$status_json")
[[ -z $active_session ]] || not_ready "a session is active: $active_session"
[[ -r $env_file ]] || refuse "cannot read $env_file"
# With --unit the step reads the unit's own environment, never the .env: a .env that routes sound to
# the loopback is the release's, and the run never restarts the release on it.
if [[ $attached == false ]] \
  && leftover=$(grep -E '^[[:space:]]*(export[[:space:]]+)?GHOST_WISPR_(MIC|SPEAKER)_DEVICE=.*[Ll]oopback' "$env_file"); then
  refuse "$env_file already routes sound to the loopback ($leftover): an earlier run was not restored; put the Jabra back by hand first"
fi
database=$(service_database) || refuse "$unit is not running for this user, or holds no single database open: run as the ghost-wispr user"
saved_state=$(app_state "$database" capture_paused) || refuse "cannot read the saved capture state in $database"
# 1 is closed, 2 listening: both restart paused (listening comes back closed until the listener runs).
[[ $saved_state == 1 || $saved_state == 2 ]] \
  || refuse "the saved capture state is $saved_state, not 1 or 2: a restart would resume recording, so the run could not end paused"
pass 'precondition: the unit is paused with no active session'
# The steps that run on the unit as it is, with a person at the Pi: each reads what its exit puts
# back, runs, and exits.
if [[ $restarts_unit == false ]]; then
  case $step in
    measure-echo)
      echo_precondition
      step_measure_echo
      ;;
  esac
  [[ $step_failed == false ]] || exit 1
  [[ $step_unknown == false ]] || exit 2
  exit 0
fi
case $step in
  wake-sound | playback-cancel | pause-closes-vendors | ask-agent) confirm_rig ;;
  wake-text) wake_text_precondition ;;
  agent-join) join_precondition ;;
  seal-retry)
    join_precondition
    seal_precondition
    seal_others_settled
    ;;
esac

if [[ $attached == true ]]; then
  # With --unit the run writes no .env: its exit puts capture back through the API alone
  # (restore_attached), and reads that capture, the saved state, the .env and the unit's process are
  # as found here.
  found_capture=$(api_status 2>/dev/null | jq -r '.capture_state // empty' 2>/dev/null)
  [[ $found_capture == paused || $found_capture == listening ]] \
    || refuse "/api/status reads capture_state ${found_capture:-nothing}, not paused or listening"
  # The binary and the environment the driver read (attach_binary) are those of the process that
  # ran then; the unit must still run it.
  attached_unit_unchanged
  found_pid=$unit_process
  env_sum=$(sha256sum <"$env_file") || refuse "cannot read $env_file"
else
  # Private copies: the saved .env holds the unit's secrets.
  secret_dir=$(mktemp -d) || refuse 'cannot make a private directory'
  saved_env="$secret_dir/env"
  if ! cp -p -- "$env_file" "$saved_env" || ! cmp -s -- "$env_file" "$saved_env"; then
    refuse "could not save a copy of $env_file"
  fi
  changed=true
fi

case $step in
  exchange) step_exchange ;;
  late-answer) step_late_answer ;;
  wake-text) step_wake_text ;;
  follow-up) step_follow_up ;;
  ask-agent) step_ask_agent ;;
  write-acts) step_write_acts ;;
  wake-sound) step_wake_sound ;;
  playback-cancel) step_playback_cancel ;;
  pause-closes-vendors) step_pause_closes_vendors ;;
  states) step_states ;;
  listener-cpu) step_listener_cpu ;;
  agent-join) step_agent_join ;;
  seal-retry) step_seal_retry ;;
esac
[[ $step_unknown == false ]] || exit 2
exit 0
