// Speech and model clients for the Inbox voice prototype (INFRA-10431).
//   Speech-to-text: Deepgram nova-3 streaming (DEEPGRAM_ADMIN_KEY). Push-to-talk sends Finalize on
//     release, so the final words arrive about 150 ms later; hands-free uses Deepgram's endpointing.
//   Text-to-speech: ElevenLabs Flash v2.5 streaming, PCM 16 kHz (ELEVENLABS_API_KEY).
//   Language model: the model gateway's OpenAI-compatible chat completions, streamed.
import { spawnSync } from "node:child_process";

export const SAMPLE_RATE = 16000;

// ---------- speech-to-text ----------
export type SttEvent =
  | { kind: "interim"; text: string }
  | { kind: "final"; text: string; speechFinal: boolean; fromFinalize: boolean; startSec: number; endSec: number }
  | { kind: "utteranceEnd"; endSec: number }
  | { kind: "speechStarted" }
  | { kind: "closed"; reason: string };

type DgWord = { start?: number; end?: number };
type DgMessage = {
  type?: string;
  is_final?: boolean;
  speech_final?: boolean;
  from_finalize?: boolean;
  start?: number;
  duration?: number;
  last_word_end?: number;
  channel?: { alternatives?: { transcript?: string; words?: DgWord[] }[] };
};

export class Stt {
  ws: WebSocket;
  ready: Promise<void>;
  constructor(onEvent: (e: SttEvent) => void, keyterms: string[] = []) {
    const key = process.env.DEEPGRAM_ADMIN_KEY?.trim() ?? process.env.DEEPGRAM_API_KEY?.trim();
    if (!key) throw new Error("DEEPGRAM_ADMIN_KEY is not set");
    const q = new URLSearchParams({
      model: "nova-3", encoding: "linear16", sample_rate: String(SAMPLE_RATE), interim_results: "true",
      smart_format: "true", endpointing: process.env.ENDPOINTING_MS ?? "300", utterance_end_ms: "1000",
      vad_events: "true", no_delay: "true",
    });
    for (const k of keyterms) q.append("keyterm", k);
    // Bun's WebSocket takes headers as a second-argument option.
    this.ws = new WebSocket(`wss://api.deepgram.com/v1/listen?${q}`, {
      headers: { Authorization: `Token ${key}` },
    } as unknown as string[]);
    this.ws.binaryType = "arraybuffer";
    const { promise, resolve } = Promise.withResolvers<void>();
    this.ready = promise;
    this.ws.onopen = () => resolve();
    this.ws.onclose = (e) => onEvent({ kind: "closed", reason: `${e.code} ${e.reason}` });
    this.ws.onmessage = (m) => {
      const msg = JSON.parse(String(m.data)) as DgMessage;
      if (msg.type === "SpeechStarted") return onEvent({ kind: "speechStarted" });
      if (msg.type === "UtteranceEnd") return onEvent({ kind: "utteranceEnd", endSec: msg.last_word_end ?? 0 });
      if (msg.type !== "Results") return;
      const alt = msg.channel?.alternatives?.[0];
      const text = alt?.transcript ?? "";
      if (!msg.is_final) {
        if (text) onEvent({ kind: "interim", text });
        return;
      }
      const words = alt?.words ?? [];
      const endSec = words.length ? words[words.length - 1].end ?? 0 : (msg.start ?? 0) + (msg.duration ?? 0);
      const startSec = words.length ? words[0].start ?? msg.start ?? 0 : msg.start ?? 0;
      onEvent({ kind: "final", text, speechFinal: !!msg.speech_final, fromFinalize: !!msg.from_finalize, startSec, endSec });
    };
    // Deepgram closes an idle stream after 10 s; keep it open between turns.
    const keep = setInterval(() => {
      if (this.ws.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify({ type: "KeepAlive" }));
      else if (this.ws.readyState === WebSocket.CLOSED) clearInterval(keep);
    }, 5000);
  }
  // Returns whether Deepgram got the bytes: its word times count only bytes it got.
  send(pcm: ArrayBuffer | Uint8Array): boolean {
    if (this.ws.readyState !== WebSocket.OPEN) return false;
    this.ws.send(pcm);
    return true;
  }
  finalize() {
    if (this.ws.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify({ type: "Finalize" }));
  }
  close() {
    try { this.ws.send(JSON.stringify({ type: "CloseStream" })); } catch {}
    try { this.ws.close(); } catch {}
  }
}

// ---------- text-to-speech ----------
const VOICE = process.env.VOICE_ID ?? "SAz9YHcvj6GT2YYXdXww"; // ElevenLabs "River": relaxed, neutral
const TTS_MODEL = process.env.TTS_MODEL ?? "eleven_flash_v2_5";

// Streams PCM 16 kHz mono chunks for text. Abortable for barge-in.
export async function* tts(text: string, signal?: AbortSignal): AsyncGenerator<Uint8Array> {
  const key = process.env.ELEVENLABS_API_KEY?.trim();
  if (!key) throw new Error("ELEVENLABS_API_KEY is not set");
  const res = await fetch(
    `https://api.elevenlabs.io/v1/text-to-speech/${VOICE}/stream?output_format=pcm_16000`,
    { method: "POST", headers: { "xi-api-key": key, "content-type": "application/json" },
      body: JSON.stringify({ text, model_id: TTS_MODEL }), signal },
  );
  if (!res.ok || !res.body) throw new Error(`ElevenLabs HTTP ${res.status}: ${(await res.text()).slice(0, 200)}`);
  let carry: Uint8Array | null = null; // keep 16-bit samples whole across chunks
  for await (const chunk of res.body as unknown as AsyncIterable<Uint8Array>) {
    let buf = chunk;
    if (carry) { const j = new Uint8Array(carry.length + buf.length); j.set(carry); j.set(buf, carry.length); buf = j; carry = null; }
    if (buf.length % 2) { carry = buf.slice(buf.length - 1); buf = buf.slice(0, buf.length - 1); }
    if (buf.length) yield buf;
  }
}

export async function ttsAll(text: string): Promise<Uint8Array> {
  const parts: Uint8Array[] = [];
  for await (const c of tts(text)) parts.push(c);
  const n = parts.reduce((a, p) => a + p.length, 0);
  const out = new Uint8Array(n);
  let o = 0;
  for (const p of parts) { out.set(p, o); o += p.length; }
  return out;
}

// ---------- language model through the model gateway ----------
const LLM_BASE = (process.env.LLM_BASE_URL ?? "http://api.model-gateway.internal:4000/v1").replace(/\/$/, "");
export const FAST_MODEL = process.env.FAST_MODEL ?? "anthropic/claude-haiku-4-5-20251001";
export const BRIEF_MODEL = process.env.BRIEF_MODEL ?? "anthropic/claude-haiku-5-5";

let cachedToken: { value: string; at: number } | null = null;
function gatewayToken(): string {
  // LLM_TOKEN_CMD prints a bearer for the gateway: /opt/sami/bin/gateway-key in a Legion pod;
  // on a Google VM, the metadata server's identity token for audience model-gateway-gce.
  if (cachedToken && Date.now() - cachedToken.at < 10 * 60_000) return cachedToken.value;
  const cmd = process.env.LLM_TOKEN_CMD ?? "/opt/sami/bin/gateway-key";
  const r = spawnSync("sh", ["-c", cmd], { encoding: "utf8" });
  if (r.status !== 0) throw new Error(`LLM_TOKEN_CMD failed: ${r.stderr.slice(0, 200)}`);
  cachedToken = { value: r.stdout.trim(), at: Date.now() };
  return cachedToken.value;
}

export type Msg = { role: "system" | "user" | "assistant"; content: string };

function bodyFor(model: string, messages: Msg[], maxTokens: number) {
  const body: Record<string, unknown> = { model, stream: true, messages, max_tokens: maxTokens };
  if (model.startsWith("anthropic/")) body.thinking = { type: "disabled" };
  if (/^(openai\/)?gpt-(5|6)/.test(model)) {
    delete body.max_tokens;
    body.max_completion_tokens = maxTokens * 3;
    body.reasoning_effort = "none";
  }
  return body;
}

// Streams text deltas.
export async function* chat(model: string, messages: Msg[], maxTokens = 300, signal?: AbortSignal): AsyncGenerator<string> {
  const body = bodyFor(model, messages, maxTokens);
  const post = () => fetch(`${LLM_BASE}/chat/completions`, {
    method: "POST",
    headers: { authorization: `Bearer ${gatewayToken()}`, "content-type": "application/json" },
    body: JSON.stringify(body),
    signal,
  });
  let res = await post();
  if (res.status === 400 && "reasoning_effort" in body) {
    // Some models (gpt-6.1-sol on 2026-12-30) refuse reasoning_effort=none; send once more without it.
    const err = await res.text();
    if (!/reasoning_effort/.test(err)) throw new Error(`gateway HTTP 400: ${err.slice(0, 300)}`);
    delete body.reasoning_effort;
    res = await post();
  }
  if (!res.ok || !res.body) throw new Error(`gateway HTTP ${res.status}: ${(await res.text()).slice(0, 300)}`);
  const dec = new TextDecoder();
  let buf = "";
  for await (const chunk of res.body as unknown as AsyncIterable<Uint8Array>) {
    buf += dec.decode(chunk, { stream: true });
    let i: number;
    while ((i = buf.indexOf("\n")) >= 0) {
      const line = buf.slice(0, i).trim();
      buf = buf.slice(i + 1);
      if (!line.startsWith("data: ") || line === "data: [DONE]") continue;
      const d = JSON.parse(line.slice(6)) as { choices?: { delta?: { content?: string } }[] };
      const t = d.choices?.[0]?.delta?.content;
      if (t) yield t;
    }
  }
}

export async function chatAll(model: string, messages: Msg[], maxTokens = 300): Promise<string> {
  let s = "";
  for await (const t of chat(model, messages, maxTokens)) s += t;
  return s;
}

// Splits a token stream into speakable pieces: the first at the first clause break after 4 words,
// the rest at sentence ends, so speech starts before the model finishes.
export async function* speakable(tokens: AsyncGenerator<string>): AsyncGenerator<string> {
  let buf = "";
  let first = true;
  for await (const t of tokens) {
    buf += t;
    const re = first ? /^(.{12,}?[,.;:!?])\s/s : /^(.+?[.!?])\s/s;
    let m: RegExpMatchArray | null;
    while ((m = buf.match(re)) && (!first || m[1].trim().split(/\s+/).length >= 4)) {
      yield m[1].trim();
      buf = buf.slice(m[0].length);
      first = false;
    }
  }
  if (buf.trim()) yield buf.trim();
}
