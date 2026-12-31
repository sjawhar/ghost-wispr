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
let micNode = null;
let stream = null; // the microphone
let pinger = 0;
let announcing = false; // the page itself speaks a write's failure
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

// announce says text with the phone's own voice: a write's failure is
// heard even when the voice says nothing (Deepgram's prompt update speaks
// nothing). The microphone stays open, so Sami is heard meanwhile: the
// server is told the text first, so it takes the text's echo for no words
// of his, and his own voice here stops the announcement (level).
function announce(text) {
  if (!("speechSynthesis" in window)) return;
  send({ type: "announce", text });
  const u = new SpeechSynthesisUtterance(text);
  u.onstart = () => (announcing = true);
  u.onend = u.onerror = () => (announcing = false);
  speechSynthesis.speak(u);
}

// announceLoudSince is when a voice here began during an announcement.
let announceLoudSince = 0;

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
  // Sami talks over the page's own announcement: it stops at once.
  if (announcing && v > Math.max(0.05, floor * 5)) {
    if (!announceLoudSince) announceLoudSince = now;
    if (now - announceLoudSince >= 150) {
      speechSynthesis.cancel();
      announcing = false;
      announceLoudSince = 0;
    }
  } else {
    announceLoudSince = 0;
  }
  if (!speaking && !localPause && !announcing) floor = floor * 0.98 + Math.min(v, 0.2) * 0.02;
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
        announce("Maybe not sent, on " + n.title + ". Check it in Dispatch.");
      } else {
        card("bad", "NOT SENT (" + n.kind + "): " + n.title + ": " + n.text);
        chime("error");
        announce("Not sent, on " + n.title + ".");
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
    const sock = connect(node);
    node.port.onmessage = (e) => {
      if (ctx !== audio || ws !== sock) return;
      const m = e.data;
      // What the speaker holds past the worklet is not played yet.
      const behind = Math.round((audio.outputLatency || 0) * SPEAKER_RATE);
      if (m.type === "played") send({ type: "played", gen: m.gen, frames: Math.max(0, m.frames - behind) });
      else if (m.type === "flushed") send({ type: "flushed", gen: m.gen, frames: Math.max(0, m.frames - behind) });
    };
    mic.port.onmessage = (e) => {
      if (ctx !== audio || ws !== sock) return;
      level(e.data.level);
      if (sock.readyState !== 1 || muted) return;
      sock.send(e.data.pcm);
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

// connect opens the call's socket for player, the call's own worklet, and
// returns it. Its handlers do nothing once it is not the current socket.
function connect(node) {
  const sock = new WebSocket(wsUrl);
  ws = sock;
  sock.binaryType = "arraybuffer";
  sock.onopen = () => {
    if (ws !== sock) return;
    // A new call: the player starts from generation 0, as its speaker does.
    node.port.postMessage({ type: "reset" });
    $("state").textContent = "Connecting the voice";
    $("mute").disabled = false;
    clearInterval(pinger);
    pinger = setInterval(() => send({ type: "ping" }), 15000);
  };
  sock.onclose = () => {
    if (ws !== sock) return;
    clearInterval(pinger);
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
