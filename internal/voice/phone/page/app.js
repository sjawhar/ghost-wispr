// The phone page: the microphone to the server, the server's audio to the
// speaker, and what the call does on screen.
"use strict";

const base = location.pathname.replace(/[^/]*$/, "");
const wsUrl = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + base + "ws";
const $ = (id) => document.getElementById(id);

let ws = null;
let ctx = null;
let player = null;
let micNode = null;
let stream = null; // the microphone
let pinger = 0;
let router = 0; // the poll of the audio route (route)
let muted = false;
let speaking = false; // the voice speaks (server state)
let localPause = false;
let loudSince = 0;
let quietSince = 0;
let floor = 0.01; // the room's level while the voice is quiet
let lastFlushAt = 0;

const send = (o) => ws && ws.readyState === 1 && ws.send(JSON.stringify(o));

// setPause pauses or resumes playback here, and tells the server, so it
// does not wait on a paused page to take the voice's next words.
function setPause(on) {
  if (localPause === on) return;
  localPause = on;
  if (player) player.port.postMessage({ type: "pause", on });
  send({ type: "pause", on });
}

function line(cls, text) {
  const d = document.createElement("div");
  d.className = "line " + cls;
  d.textContent = text;
  const log = $("log");
  log.prepend(d);
  while (log.childElementCount > 200) log.lastElementChild.remove();
  return d;
}

let saidLine = null;
let saidSpeech = -1;
function said(text, speech) {
  if (!saidLine || speech !== saidSpeech) {
    saidLine = line("said", "");
    saidSpeech = speech;
  }
  saidLine.textContent += text;
}

function card(cls, text) {
  const d = document.createElement("div");
  d.className = "card " + cls;
  d.textContent = text;
  $("cards").prepend(d);
  while ($("cards").childElementCount > 6) $("cards").lastElementChild.remove();
}

function chime(kind) {
  if (!ctx) return;
  const t = ctx.currentTime;
  const notes = kind === "error" ? [440, 330] : [660, 880];
  notes.forEach((f, i) => {
    const o = ctx.createOscillator();
    const g = ctx.createGain();
    o.frequency.value = f;
    g.gain.setValueAtTime(0.0001, t + i * 0.12);
    g.gain.exponentialRampToValueAtTime(0.15, t + i * 0.12 + 0.02);
    g.gain.exponentialRampToValueAtTime(0.0001, t + i * 0.12 + 0.11);
    o.connect(g).connect(ctx.destination);
    o.start(t + i * 0.12);
    o.stop(t + i * 0.12 + 0.12);
  });
}

function showQueue(rows) {
  const q = $("queue");
  q.textContent = "";
  for (const r of rows || []) {
    const d = document.createElement("div");
    d.className = "row " + r.state;
    const s = document.createElement("span");
    let what = r.state;
    if (r.state === "queued") {
      what = "queued (sends in " + Math.ceil(r.left_ms / 1000) + " s)";
    } else if (r.state === "proposed") {
      what = r.waits === "yes" ? "waiting for your yes" : "waiting until you hear it";
    }
    s.textContent = what + ": " + r.summary + " on " + r.title;
    d.append(s);
    if (r.state === "queued" || r.state === "proposed") {
      const b = document.createElement("button");
      b.textContent = "Undo";
      b.onclick = () => send({ type: "undo", act: r.act });
      d.append(b);
    }
    q.append(d);
  }
}

// The local pause: while the voice plays, a voice louder than the room for
// 150 ms pauses playback at once; 1.5 s of quiet with no flush resumes it.
function level(v) {
  const now = performance.now();
  if (!speaking && !localPause) floor = floor * 0.98 + Math.min(v, 0.2) * 0.02;
  if (!$("pause").checked || !speaking) {
    loudSince = 0;
    return;
  }
  const loud = v > Math.max(0.03, floor * 4);
  if (loud) {
    quietSince = 0;
    if (!loudSince) loudSince = now;
    if (!localPause && now - loudSince >= 150) {
      setPause(true);
      $("state").textContent = "Paused for you";
    }
  } else {
    loudSince = 0;
    if (localPause) {
      if (!quietSince) quietSince = now;
      if (now - quietSince >= 1500 && lastFlushAt < quietSince) {
        setPause(false);
        $("state").textContent = "Speaking";
      }
    }
  }
}

function onMessage(m) {
  switch (m.type) {
    case "flush":
      lastFlushAt = performance.now();
      // The flush ends the worklet's pause; the server ended its own.
      localPause = false;
      player.port.postMessage({ type: "flush", gen: m.gen });
      break;
    case "ready":
      $("state").textContent = "Listening (" + m.engine + ")";
      break;
    case "heard":
      line("heard", "You: " + m.text);
      break;
    case "said":
      said(m.text, m.speech);
      break;
    case "state":
      speaking = !!m.speaking;
      if (!speaking) setPause(false);
      $("state").textContent = speaking ? "Speaking" : muted ? "Muted" : "Listening";
      break;
    case "call":
      line("call", "Looking up: " + m.name);
      break;
    case "result":
      if (m.status !== "ok") line("call bad", m.name + ": " + m.status);
      break;
    case "note": {
      // The server says each write's outcome itself, through the call's
      // audio (its outcome line): the page shows the card and plays the
      // chime, and speaks nothing.
      const n = m.note;
      if (n.kind === "sent") {
        card("ok", "Sent: " + n.text + " on " + n.title);
        chime("ok");
      } else if (n.kind === "agent_reply") {
        card("reply", n.title + " replied: " + n.text);
        chime("ok");
      } else if (n.kind === "unknown") {
        card("bad", "MAYBE SENT: " + n.title + ": " + n.text);
        chime("error");
      } else {
        card("bad", "NOT SENT (" + n.kind + "): " + n.title + ": " + n.text);
        chime("error");
      }
      // A failure's note is kept and sent again until the page says it
      // showed it.
      if (n.id) send({ type: "ack", id: n.id });
      break;
    }
    case "queue":
      showQueue(m.queue);
      break;
    case "warning":
      card("bad", m.text);
      chime("error");
      break;
    case "error":
      card("bad", "Error: " + m.text);
      break;
    case "closed":
      card("bad", "The voice closed" + (m.text ? ": " + m.text : "."));
      break;
  }
}

// start opens the microphone, the audio and the socket. A reconnect starts
// all three again: the new call's speaker counts from generation 0, and the
// microphone is off while no call is.
async function start() {
  $("go").disabled = true;
  try {
    stream = await navigator.mediaDevices.getUserMedia({
      audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
    // Each handler keeps its own audio context and socket, and does
    // nothing once they are not the current ones: a stopped call's worklet
    // never reports into the next call's socket.
    const audio = new AudioContext({ latencyHint: "interactive" });
    ctx = audio;
    await audio.audioWorklet.addModule(base + "worklet.js");
    if (ctx !== audio) {
      $("go").disabled = false; // stopped meanwhile
      return;
    }
    const mic = new AudioWorkletNode(audio, "mic");
    audio.createMediaStreamSource(stream).connect(mic);
    const node = new AudioWorkletNode(audio, "player", { outputChannelCount: [1] });
    node.connect(audio.destination);
    player = node;
    micNode = mic;
    const sock = connect(node, audio, stream.getAudioTracks()[0]);
    node.port.onmessage = (e) => {
      if (ctx !== audio || ws !== sock) return;
      const m = e.data;
      // A report's frames are the raw count the worklet rendered, which
      // paces the server; now is when it made the report and at when the
      // last frame counted is audible, on the context clock the
      // microphone's stamps share; idle the time of its generation the
      // output played nothing of what it was sent (worklet.js).
      if (m.type === "played") send({ type: "played", gen: m.gen, frames: m.frames, now: m.now, at: m.at, idle: m.idle });
      else if (m.type === "flushed") send({ type: "flushed", gen: m.gen, frames: m.frames });
    };
    mic.port.onmessage = (e) => {
      if (ctx !== audio || ws !== sock) return;
      level(e.data.level);
      if (sock.readyState !== 1 || !sock.stamped || muted) return;
      // Each message is the context time of its first sample, a
      // little-endian float64, then its PCM16 (mic_format).
      const pcm = new Uint8Array(e.data.pcm);
      const msg = new Uint8Array(8 + pcm.length);
      new DataView(msg.buffer).setFloat64(0, e.data.at, true);
      msg.set(pcm, 8);
      sock.send(msg.buffer);
    };
    try {
      await navigator.wakeLock.request("screen");
    } catch {}
  } catch (err) {
    card("bad", "Could not start: " + err.message);
    stop();
    $("go").disabled = false;
  }
}

document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "visible" && ctx) ctx.resume();
});

// stop ends the microphone and the audio. The worklets' handlers are let
// go, so no message of theirs comes after.
function stop() {
  if (player) player.port.onmessage = null;
  if (micNode) micNode.port.onmessage = null;
  if (stream) stream.getTracks().forEach((t) => t.stop());
  if (ctx) ctx.close();
  stream = ctx = player = micNode = null;
  localPause = speaking = false;
}

// latency tells the server, in seconds, the microphone's input latency
// (track's) and the audio context's output and base latencies, which set
// the time Sami's yes must begin after a proposal's end; null for one the
// browser does not give. The player adds the output and base latencies to
// its play reports' stamps (worklet.js). Only a change is sent again.
function latency(sock, audio, track) {
  const num = (v) => (typeof v === "number" && Number.isFinite(v) ? v : null);
  const settings = track && track.getSettings ? track.getSettings() : {};
  const m = { type: "latency", input: num(settings.latency), output: num(audio.outputLatency), base: num(audio.baseLatency) };
  if (ctx === audio && player) player.port.postMessage({ type: "latency", base: m.base, output: m.output });
  const text = JSON.stringify(m);
  if (text === sock.latency || sock.readyState !== 1) return;
  sock.latency = text;
  sock.send(text);
}

// routeNow is the part of the page's audio route it can read at once: the
// microphone's device, group and label, the output's device, the
// microphone's processing, whether its track is live (and the context
// running), the sample rates, and the latencies.
function routeNow(audio, track) {
  const num = (v) => (typeof v === "number" && Number.isFinite(v) ? v : null);
  const flag = (v) => (typeof v === "boolean" ? v : null);
  const settings = track && track.getSettings ? track.getSettings() : {};
  return {
    input_id: settings.deviceId || "",
    input_group: settings.groupId || "",
    input_label: track ? track.label : "",
    output_id: typeof audio.sinkId === "string" ? audio.sinkId : "",
    echo_cancellation: flag(settings.echoCancellation),
    noise_suppression: flag(settings.noiseSuppression),
    auto_gain_control: flag(settings.autoGainControl),
    live: !!track && track.readyState === "live" && !track.muted && audio.state === "running",
    sample_rate: num(audio.sampleRate),
    track_rate: num(settings.sampleRate),
    input: num(settings.latency),
    base: num(audio.baseLatency),
    output: num(audio.outputLatency),
  };
}

// route tells the server the page's audio route: what routeNow reads, and
// the output's label, which needs a lookup. The server times a yes by it,
// and a change of it drops a proposal that waits for Sami's answer (Sol's
// ninth review, finding 4), so the page sends it at the start and again on
// each change it can see, and only then. While the lookup waits, the page
// goes on sending its play reports and its microphone audio, which the
// server would take under the old route: so on each event that can change
// the route (changing), and on each change of the devices, processing,
// liveness or rates that routeNow reads, the page first says at once that
// the route is changing, before the lookup, and the server drops the
// pending proposal and takes no new route until the full route comes
// (Sol's tenth review, finding 14). A change of the latencies alone is
// sent at once by latency, and the server judges it. Only the newest
// lookup sends its route, and after a route_changing the next route is
// always sent.
async function route(sock, audio, track, changing) {
  const seq = (sock.routeSeq = (sock.routeSeq || 0) + 1);
  const now = routeNow(audio, track);
  const key = JSON.stringify({ ...now, input: null, base: null, output: null });
  if (sock.readyState === 1 && (changing || (sock.routeKey !== undefined && key !== sock.routeKey))) {
    sock.send(JSON.stringify({ type: "route_changing" }));
    sock.route = null;
  }
  sock.routeKey = key;
  let outputLabel = "";
  try {
    const devices = await navigator.mediaDevices.enumerateDevices();
    const out = devices.find((d) => d.kind === "audiooutput" && d.deviceId === (now.output_id || "default"));
    if (out) outputLabel = out.label;
  } catch {}
  if (seq !== sock.routeSeq || ctx !== audio || ws !== sock || sock.readyState !== 1) return;
  // The player takes the new route's latencies at once, before the route
  // goes: its play reports' stamps add them, and a sink that changed would
  // otherwise be timed by the old ones until the next poll (Sol's eleventh
  // review, finding 16).
  latency(sock, audio, track);
  const r = { ...now, output_label: outputLabel };
  const full = JSON.stringify(r);
  if (full === sock.route) return;
  sock.route = full;
  sock.send(JSON.stringify({ type: "route", route: r }));
}

// connect opens the call's socket for player, the call's own worklet, with
// the microphone's track running into audio, and returns it. Its handlers
// do nothing once it is not the current socket.
function connect(node, audio, track) {
  const sock = new WebSocket(wsUrl);
  ws = sock;
  sock.binaryType = "arraybuffer";
  // Each change the page can see of its audio route is sent (route); the
  // track's settings and the latencies are read again each second, as no
  // event tells of their change.
  const changed = () => {
    if (ws === sock) route(sock, audio, track, true);
  };
  sock.onopen = () => {
    if (ws !== sock) return;
    // A new call: the player starts from generation 0, as its speaker does.
    node.port.postMessage({ type: "reset" });
    // Each microphone message from now on begins with its stamp.
    sock.send(JSON.stringify({ type: "mic_format", stamped: true }));
    sock.stamped = true;
    latency(sock, audio, track);
    route(sock, audio, track);
    navigator.mediaDevices.addEventListener("devicechange", changed);
    audio.addEventListener("sinkchange", changed);
    audio.addEventListener("statechange", changed);
    if (track) ["mute", "unmute", "ended"].forEach((k) => track.addEventListener(k, changed));
    $("state").textContent = "Connecting the voice";
    $("mute").disabled = false;
    clearInterval(pinger);
    pinger = setInterval(() => send({ type: "ping" }), 15000);
    clearInterval(router);
    router = setInterval(() => {
      if (ws !== sock) return;
      latency(sock, audio, track);
      route(sock, audio, track);
    }, 1000);
  };
  sock.onclose = () => {
    if (ws !== sock) return;
    clearInterval(pinger);
    clearInterval(router);
    navigator.mediaDevices.removeEventListener("devicechange", changed);
    stop();
    $("state").textContent = "Disconnected";
    $("mute").disabled = true;
    $("go").disabled = false;
    $("go").textContent = "Reconnect";
    $("go").onclick = start;
  };
  sock.onmessage = (e) => {
    if (ws !== sock) return;
    if (typeof e.data !== "string") {
      if (player === node) node.port.postMessage({ type: "pcm", data: e.data }, [e.data]);
      return;
    }
    onMessage(JSON.parse(e.data));
  };
  return sock;
}

$("go").onclick = start;
$("mute").onclick = () => {
  muted = !muted;
  $("mute").textContent = muted ? "Unmute" : "Mute";
  send({ type: "mute", on: muted });
  $("state").textContent = muted ? "Muted" : "Listening";
};
