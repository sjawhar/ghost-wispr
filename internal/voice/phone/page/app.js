// The phone page: the microphone to the server, the server's audio to the
// speaker, and what the call does on screen.
"use strict";

const SPEAKER_RATE = 24000;
const base = location.pathname.replace(/[^/]*$/, "");
const wsUrl = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + base + "ws";
const $ = (id) => document.getElementById(id);

let ws = null;
let ctx = null;
let player = null;
let muted = false;
let speaking = false; // the voice speaks (server state)
let localPause = false;
let loudSince = 0;
let quietSince = 0;
let floor = 0.01; // the room's level while the voice is quiet
let lastFlushAt = 0;

const send = (o) => ws && ws.readyState === 1 && ws.send(JSON.stringify(o));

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
    const left = r.state === "queued" ? " (sends in " + Math.ceil(r.left_ms / 1000) + " s)" : "";
    s.textContent = r.state + left + ": " + r.summary + " on " + r.title;
    d.append(s);
    if (r.state === "queued") {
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
      localPause = true;
      player.port.postMessage({ type: "pause", on: true });
      $("state").textContent = "Paused for you";
    }
  } else {
    loudSince = 0;
    if (localPause) {
      if (!quietSince) quietSince = now;
      if (now - quietSince >= 1500 && lastFlushAt < quietSince) {
        localPause = false;
        player.port.postMessage({ type: "pause", on: false });
        $("state").textContent = "Speaking";
      }
    }
  }
}

function onMessage(m) {
  switch (m.type) {
    case "flush":
      lastFlushAt = performance.now();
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
      if (!speaking && localPause) {
        localPause = false;
        player.port.postMessage({ type: "pause", on: false });
      }
      $("state").textContent = speaking ? "Speaking" : muted ? "Muted" : "Listening";
      break;
    case "call":
      line("call", "Looking up: " + m.name);
      break;
    case "result":
      if (m.status !== "ok") line("call bad", m.name + ": " + m.status);
      break;
    case "note": {
      const n = m.note;
      if (n.kind === "sent") {
        card("ok", "Sent: " + n.text + " on " + n.title);
        chime("ok");
      } else if (n.kind === "agent_reply") {
        card("reply", n.title + " replied: " + n.text);
        chime("ok");
      } else {
        card("bad", "NOT SENT (" + n.kind + "): " + n.title + ": " + n.text);
        chime("error");
      }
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

async function start() {
  $("go").disabled = true;
  try {
    const stream = await navigator.mediaDevices.getUserMedia({
      audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
    ctx = new AudioContext({ latencyHint: "interactive" });
    await ctx.audioWorklet.addModule(base + "worklet.js");
    const mic = new AudioWorkletNode(ctx, "mic");
    ctx.createMediaStreamSource(stream).connect(mic);
    player = new AudioWorkletNode(ctx, "player", { outputChannelCount: [1] });
    player.connect(ctx.destination);
    player.port.onmessage = (e) => {
      const m = e.data;
      // What the speaker holds past the worklet is not played yet.
      const behind = Math.round((ctx.outputLatency || 0) * SPEAKER_RATE);
      if (m.type === "played") send({ type: "played", gen: m.gen, frames: Math.max(0, m.frames - behind) });
      else if (m.type === "flushed") send({ type: "flushed", gen: m.gen, frames: Math.max(0, m.frames - behind) });
    };
    mic.port.onmessage = (e) => {
      level(e.data.level);
      if (ws && ws.readyState === 1 && !muted) ws.send(e.data.pcm);
    };
    connect();
    try {
      await navigator.wakeLock.request("screen");
    } catch {}
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible") ctx.resume();
    });
  } catch (err) {
    card("bad", "Could not start: " + err.message);
    $("go").disabled = false;
  }
}

function connect() {
  ws = new WebSocket(wsUrl);
  ws.binaryType = "arraybuffer";
  ws.onopen = () => {
    $("state").textContent = "Connecting the voice";
    $("mute").disabled = false;
  };
  ws.onclose = () => {
    $("state").textContent = "Disconnected";
    $("mute").disabled = true;
    $("go").disabled = false;
    $("go").textContent = "Reconnect";
    $("go").onclick = () => {
      $("go").disabled = true;
      connect();
    };
  };
  ws.onmessage = (e) => {
    if (typeof e.data !== "string") {
      player.port.postMessage({ type: "pcm", data: e.data }, [e.data]);
      return;
    }
    onMessage(JSON.parse(e.data));
  };
}

$("go").onclick = start;
$("mute").onclick = () => {
  muted = !muted;
  $("mute").textContent = muted ? "Unmute" : "Mute";
  send({ type: "mute", on: muted });
  $("state").textContent = muted ? "Muted" : "Listening";
};
