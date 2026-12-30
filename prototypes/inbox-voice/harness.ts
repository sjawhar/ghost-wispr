// Headless test client for the Inbox voice prototype (INFRA-10431). It plays recorded utterances
// into the same WebSocket the phone page uses and measures, on the client side, the time from the
// end of each utterance's audio to the first reply audio. It prints the server's own per-stage
// numbers beside it.
// Usage: bun harness.ts URL ptt|hands-free step [step ...]
//   URL is http://127.0.0.1:8787/<token>/
//   A step is one of:
//     file.wav        say this after the agent's reply has finished playing (push-to-talk: hold
//                     the button around it)
//     now:file.wav    say this as soon as the reply has arrived, cutting in on it
//     wait:N          wait N ms
//     echo            play the agent's last reply back into the microphone at once, as a phone
//                     speaker heard by its own microphone would (no echo cancelling)
//     echo:tail=N     the same, with only the last N ms of speech of that reply
// HARNESS_LOGIN sets the Tailscale-User-Login header (default sami@theorem.dev); TAIL_MS the wait at
// the end. The last line is JSON: one result per step, with the writes queued during that step.
import { readFileSync } from "node:fs";

const [url, mode, ...steps] = process.argv.slice(2);
const wsUrl = url.replace(/^http/, "ws").replace(/\/?$/, "/") + "ws";
const ws = new WebSocket(wsUrl, { headers: { "Tailscale-User-Login": process.env.HARNESS_LOGIN ?? "sami@theorem.dev" } });
ws.binaryType = "arraybuffer";

let lastAudio = 0;
let playEnd = 0; // when a phone would finish playing what has arrived (32 bytes per ms)
let firstAfter: number | null = null;
let waitingSince = 0;
let reply: Uint8Array[] = []; // audio of the reply to the last step
let queued = 0;
let segs: { text: string; bytes: number }[] = []; // what the agent said after the last step, and how long
const results: { step: string; client_ms: number | null; queued: number; said?: { text: string; ms: number }[]; server?: unknown }[] = [];
let lastLat: unknown = null;

ws.onmessage = (e) => {
  if (typeof e.data !== "string") {
    const now = performance.now();
    if (waitingSince && firstAfter === null) firstAfter = now - waitingSince;
    const chunk = new Uint8Array(e.data as ArrayBuffer);
    if (waitingSince) { reply.push(chunk); if (segs.length) segs[segs.length - 1].bytes += chunk.length; }
    lastAudio = now;
    playEnd = Math.max(playEnd, now) + chunk.length / 32;
    return;
  }
  const m = JSON.parse(e.data);
  if (m.type === "flush") playEnd = performance.now();
  if (m.type === "say" && m.text) { console.log("  agent:", m.text.slice(0, 160)); if (waitingSince) segs.push({ text: m.text, bytes: 0 }); }
  if (m.type === "transcript" && m.final) console.log("  heard:", m.text);
  if (m.type === "queued") queued++;
  if (["queued", "sent", "failed", "undone"].includes(m.type)) console.log("  write:", JSON.stringify(m));
};
ws.onclose = (e) => { console.log(`> closed: ${e.code} ${e.reason}`); };

const sleep = (ms: number) => Bun.sleep(ms);
// Waits until nothing has arrived for `ms` and, unless `arrivalsOnly`, until a phone would have
// finished playing it and `ms` more have passed.
async function quiet(ms: number, arrivalsOnly = false, max = 60000) {
  const t0 = performance.now();
  while (performance.now() - t0 < max) {
    const now = performance.now();
    if (lastAudio && now - lastAudio > ms && (arrivalsOnly || now > playEnd + ms)) return;
    await sleep(20);
  }
}

// Cuts trailing quiet so "end of audio" is the end of speech (last 20 ms frame peaking above
// -30 dBFS); keeps only the last `tailMs` of speech when given.
function speechOf(s: Int16Array, tailMs?: number): Uint8Array {
  let end = 0;
  for (let i = 0; i < s.length; i += 320) {
    let peak = 0;
    for (let j = i; j < Math.min(i + 320, s.length); j++) peak = Math.max(peak, Math.abs(s[j]));
    if (peak > 1000) end = Math.min(i + 320, s.length);
  }
  const start = tailMs ? Math.max(0, end - tailMs * 16) : 0;
  return new Uint8Array(s.buffer, s.byteOffset + start * 2, (end - start) * 2);
}

function pcmOf(path: string): Uint8Array {
  const b = readFileSync(path);
  // 44-byte RIFF header from Python's wave module.
  return speechOf(new Int16Array(b.buffer.slice(b.byteOffset + 44, b.byteOffset + b.length - ((b.length - 44) % 2))));
}

const silence = new Uint8Array(640);
const streaming = mode === "hands-free";
let sending = false;
// Hands-free: stream silence between utterances, as the page does.
(async () => {
  while (true) {
    if (streaming && ws.readyState === 1 && !sending) ws.send(silence);
    await sleep(20);
  }
})();

async function play(pcm: Uint8Array, ptt: boolean) {
  if (ptt) ws.send(JSON.stringify({ type: "ptt", down: true }));
  sending = true;
  for (let o = 0; o < pcm.length; o += 640) {
    ws.send(pcm.subarray(o, Math.min(o + 640, pcm.length)));
    await sleep(20);
  }
  sending = false;
  if (ptt) ws.send(JSON.stringify({ type: "ptt", down: false }));
}

async function utter(path: string) {
  const pcm = pcmOf(path);
  const q0 = queued;
  firstAfter = null;
  lastLat = null;
  reply = [];
  segs = [];
  const pttMode = mode === "ptt";
  if (pttMode) ws.send(JSON.stringify({ type: "ptt", down: true }));
  sending = true;
  for (let o = 0; o < pcm.length; o += 640) {
    ws.send(pcm.subarray(o, Math.min(o + 640, pcm.length)));
    await sleep(20);
  }
  sending = false;
  waitingSince = performance.now();
  if (pttMode) ws.send(JSON.stringify({ type: "ptt", down: false }));
  const t0 = performance.now();
  while (firstAfter === null && performance.now() - t0 < 15000) await sleep(5);
  await sleep(50);
  results.push({ step: path, client_ms: firstAfter === null ? null : Math.round(firstAfter), queued: queued - q0, server: lastLat });
  console.log(`> ${path}: end of audio -> first reply audio ${firstAfter === null ? "none" : Math.round(firstAfter) + " ms"} (client)`, lastLat ? `server ${JSON.stringify(lastLat)}` : "");
}

async function echo(step: string) {
  const tail = Number(step.match(/tail=(\d+)/)?.[1] ?? 0) || undefined;
  const all = new Uint8Array(reply.reduce((n, c) => n + c.length, 0));
  let o = 0;
  for (const c of reply) { all.set(c, o); o += c.length; }
  const pcm = speechOf(new Int16Array(all.buffer, 0, Math.floor(all.length / 2)), tail);
  const q0 = queued;
  const playingFor = Math.max(0, Math.round(playEnd - performance.now()));
  waitingSince = 0;
  console.log(`> ${step}: replaying ${Math.round(pcm.length / 32)} ms of the agent's reply while the phone still plays ${playingFor} ms of it`);
  await play(pcm, false);
  await sleep(2500);
  results.push({ step, client_ms: null, queued: queued - q0 });
  console.log(`> ${step}: writes queued during the echo: ${queued - q0}`);
}

await new Promise((r) => (ws.onopen = r));
ws.send(JSON.stringify({ type: "start" }));
const tStart = performance.now();
while (!lastAudio && performance.now() - tStart < 60000) await sleep(10);
console.log(`> start: first audio ${Math.round(performance.now() - tStart)} ms after start`);
await quiet(1200);
for (let i = 0; i < steps.length; i++) {
  const s = steps[i];
  if (s.startsWith("wait:")) { await sleep(Number(s.slice(5))); continue; }
  if (s.startsWith("echo")) { await echo(s); await quiet(900); continue; }
  await utter(s.replace(/^now:/, ""));
  // Before an echo step, or a step marked now: (Sami cutting in), wait only for the reply to
  // arrive, not for it to finish playing.
  if (steps[i + 1]?.startsWith("echo") || steps[i + 1]?.startsWith("now:")) await quiet(300, true);
  else await quiet(900);
  const r = results.at(-1);
  if (r && r.step === s) r.said = segs.map((g) => ({ text: g.text.slice(0, 60), ms: Math.round(g.bytes / 32) }));
}
await sleep(Number(process.env.TAIL_MS ?? 1000));
console.log(JSON.stringify(results));
process.exit(0);
