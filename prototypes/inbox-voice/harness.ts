// Headless test client for the Inbox voice prototype (INFRA-10431). It plays recorded utterances
// into the same WebSocket the phone page uses and measures, on the client side, the time from the
// end of each utterance's audio to the first reply audio. It prints the server's own per-stage
// numbers beside it.
// Usage: bun harness.ts URL ptt|hands-free step.wav [step.wav ...]
//   URL is http://127.0.0.1:8787/<token>/ ; a step "wait:N" waits N ms of quiet before the next.
import { readFileSync } from "node:fs";

const [url, mode, ...steps] = process.argv.slice(2);
const wsUrl = url.replace(/^http/, "ws").replace(/\/?$/, "/") + "ws";
const ws = new WebSocket(wsUrl);
ws.binaryType = "arraybuffer";

let lastAudio = 0;
let firstAfter: number | null = null;
let waitingSince = 0;
const results: { step: string; client_ms: number | null; server?: unknown }[] = [];
let lastLat: unknown = null;

ws.onmessage = (e) => {
  if (typeof e.data !== "string") {
    const now = performance.now();
    if (waitingSince && firstAfter === null) firstAfter = now - waitingSince;
    lastAudio = now;
    return;
  }
  const m = JSON.parse(e.data);
  if (m.type === "lat") lastLat = m;
  if (m.type === "say" && m.text) console.log("  agent:", m.text.slice(0, 160));
  if (m.type === "transcript" && m.final) console.log("  heard:", m.text);
  if (["queued", "sent", "failed", "undone"].includes(m.type)) console.log("  write:", JSON.stringify(m));
};

const sleep = (ms: number) => Bun.sleep(ms);
async function quiet(ms: number, max = 60000) {
  const t0 = performance.now();
  while (performance.now() - t0 < max) {
    if (lastAudio && performance.now() - lastAudio > ms) return;
    await sleep(20);
  }
}

function pcmOf(path: string): Uint8Array {
  const b = readFileSync(path);
  // 44-byte RIFF header from Python's wave module; cut trailing quiet so "end of audio" is the end
  // of speech (last 20 ms frame peaking above -30 dBFS).
  const s = new Int16Array(b.buffer.slice(b.byteOffset + 44, b.byteOffset + b.length - ((b.length - 44) % 2)));
  let end = 0;
  for (let i = 0; i < s.length; i += 320) {
    let peak = 0;
    for (let j = i; j < Math.min(i + 320, s.length); j++) peak = Math.max(peak, Math.abs(s[j]));
    if (peak > 1000) end = Math.min(i + 320, s.length);
  }
  return new Uint8Array(s.buffer, 0, end * 2);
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

async function utter(path: string) {
  const pcm = pcmOf(path);
  if (mode === "ptt") ws.send(JSON.stringify({ type: "ptt", down: true }));
  sending = true;
  for (let o = 0; o < pcm.length; o += 640) {
    ws.send(pcm.subarray(o, Math.min(o + 640, pcm.length)));
    await sleep(20);
  }
  sending = false;
  firstAfter = null;
  lastLat = null;
  waitingSince = performance.now();
  if (mode === "ptt") ws.send(JSON.stringify({ type: "ptt", down: false }));
  const t0 = performance.now();
  while (firstAfter === null && performance.now() - t0 < 15000) await sleep(5);
  await sleep(50);
  results.push({ step: path, client_ms: firstAfter === null ? null : Math.round(firstAfter), server: lastLat });
  console.log(`> ${path}: end of audio -> first reply audio ${firstAfter === null ? "none" : Math.round(firstAfter) + " ms"} (client)`, lastLat ? `server ${JSON.stringify(lastLat)}` : "");
  waitingSince = 0;
}

await new Promise((r) => (ws.onopen = r));
ws.send(JSON.stringify({ type: "start" }));
const tStart = performance.now();
while (!lastAudio && performance.now() - tStart < 60000) await sleep(10);
console.log(`> start: first audio ${Math.round(performance.now() - tStart)} ms after start`);
await quiet(1200);
for (const s of steps) {
  if (s.startsWith("wait:")) { await sleep(Number(s.slice(5))); continue; }
  await utter(s);
  await quiet(900);
}
await sleep(Number(process.env.TAIL_MS ?? 1000));
console.log(JSON.stringify(results));
process.exit(0);
