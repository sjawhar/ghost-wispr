// Inbox voice prototype (INFRA-10431): Sami goes through his Dispatch Inbox by speaking.
// One Bun process: serves the phone page, streams the microphone to Deepgram, picks a fixed verb
// or asks a fast model, speaks through ElevenLabs, and posts a decision only after Sami's spoken
// yes, with an undo window before the post leaves. See the design: dispatch://INFRA-10431/artifact/design-md
//
// Environment (see the runbook in the design):
//   VOICE_PATH_TOKEN    secret path prefix; every route is under /<token>/
//   PORT                default 8787 (127.0.0.1 only; `tailscale serve` publishes it)
//   DISPATCH_TOKEN_ENV  name of the env var holding Sami's approver token; unset = `dispatch` CLI
//   DEEPGRAM_ADMIN_KEY, ELEVENLABS_API_KEY, LLM_BASE_URL, LLM_TOKEN_CMD, FAST_MODEL, BRIEF_MODEL
//   DRY_RUN=1           log the writes instead of sending them
//   UNDO_MS             default 8000: every post waits this long before it leaves; "undo" stops it
//   CONFIRM_MS          default 8000: how long a read-back waits for the yes
//   POST_MODE           "readback" (default): read the post back and send only after a spoken yes;
//                       "at-once": Ghost Wispr's way: say what will be sent and send it after UNDO_MS
//   ALLOWED_LOGINS      comma-separated Tailscale logins let in; default sami@theorem.dev
//   ONLY_ASK            answer only this ask id (tests); STATE_DIR for audit and latency logs
import { mkdirSync, appendFileSync, writeFileSync, readFileSync, existsSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { join } from "node:path";
import type { ServerWebSocket } from "bun";
import * as D from "./dispatch.ts";
import { Stt, type SttEvent, tts, ttsAll, chat, chatAll, speakable, FAST_MODEL, BRIEF_MODEL, type Msg } from "./speech.ts";
import { parse, recommended, claimsPost, type Intent } from "./intent.ts";

const PORT = Number(process.env.PORT ?? 8787);
const TOKEN = process.env.VOICE_PATH_TOKEN ?? "";
if (!TOKEN) throw new Error("VOICE_PATH_TOKEN is not set");
const DRY = process.env.DRY_RUN === "1";
const UNDO_MS = Number(process.env.UNDO_MS ?? 8000);
const CONFIRM_MS = Number(process.env.CONFIRM_MS ?? 8000);
// Margin after the phone's playback ends in which an interim transcript of its own words does not
// count as Sami cutting in (speaker tail, network and Deepgram's delay).
const ECHO_TAIL_MS = Number(process.env.ECHO_TAIL_MS ?? 500);
// Hands-free, words that begin while the phone plays, or up to this long after (the audio path's
// delay: network, phone buffers, speaker to microphone), and match its recent words are its echo.
const ECHO_START_MS = Number(process.env.ECHO_START_MS ?? 300);
const POST_MODE: "readback" | "at-once" = process.env.POST_MODE === "at-once" ? "at-once" : "readback";
const PROMPT = POST_MODE === "readback" ? "Yes?" : "Sending.";
// `tailscale serve` sets Tailscale-User-Login on each request from a tailnet user and removes any
// copy the client sent. A request without an allowed login is refused, so only Sami's devices get
// in (the local test harness sends the header itself).
const ALLOWED = (process.env.ALLOWED_LOGINS ?? "sami@theorem.dev").split(",").map((s) => s.trim().toLowerCase()).filter(Boolean);
const STATE_DIR = process.env.STATE_DIR ?? join(import.meta.dir, "state");
mkdirSync(STATE_DIR, { recursive: true });
const AUDIT = join(STATE_DIR, "audit.jsonl");
const LATENCY = join(STATE_DIR, "latency.jsonl");
const page = readFileSync(join(import.meta.dir, "index.html"), "utf8");

const log = (...a: unknown[]) => console.log(new Date().toISOString(), ...a);
// The latest audited event for each ask ("confirmed", "sent", "undone", "failed"), read back from
// earlier runs, so a spoken reply can be held to what was really posted.
const lastEvent = new Map<string, string>();
if (existsSync(AUDIT)) {
  for (const line of readFileSync(AUDIT, "utf8").split("\n")) {
    if (!line.trim()) continue;
    try {
      const r = JSON.parse(line) as { ask?: unknown; event?: unknown };
      if (typeof r.ask === "string" && typeof r.event === "string") lastEvent.set(r.ask, r.event);
    } catch {
      log("audit: skipped a line that is not JSON");
    }
  }
}
const audit = (rec: Record<string, unknown>) => {
  appendFileSync(AUDIT, JSON.stringify({ at: new Date().toISOString(), ...rec }) + "\n");
  if (typeof rec.ask === "string" && typeof rec.event === "string") lastEvent.set(rec.ask, rec.event);
};

// What the audit holds for an ask, for the follow-up model and for the check on its words.
function postState(ask: D.Ask | null): { posted: boolean; text: string; correction: string } {
  if (!ask) return { posted: false, text: "No ask is open.", correction: "I post nothing myself. What was sent is on the Inbox page." };
  switch (lastEvent.get(ask.id)) {
    case "sent": return { posted: true, text: "Sami's spoken decision on this ask was sent.", correction: "" };
    case "confirmed": return { posted: true, text: "Sami's spoken decision on this ask is queued; it is sent when the undo time ends.", correction: "" };
    default: return { posted: false, text: "Nothing is posted or queued for this ask: Sami has not decided it.", correction: "Nothing is posted for this ask yet. Say an option to decide it." };
  }
}

// ---------- spoken text ----------
function forSpeech(md: string): string {
  return md
    .replace(/```[\s\S]*?```/g, " ")
    .replace(/\[([^\]]+)\]\([^)]+\)/g, "$1")
    .replace(/https?:\/\/\S+/g, "")
    .replace(/dispatch:\/\/\S+/g, "")
    .replace(/[`*_>#|]/g, "")
    .replace(/\s+/g, " ")
    .trim();
}

// ---------- briefs, prepared before Sami reaches each ask ----------
type Brief = {
  key: string; // ask id + edited_at
  subject: string;
  spoken: string;
  recommended: string | null;
  audio: Uint8Array;
  readbacks: Map<string, { text: string; audio: Uint8Array }>;
  context: string;
  ms: number;
};

const BRIEF_SYSTEM = `You brief Sami by voice on one ask from his Dispatch Inbox. Write for the ear: plain short words, no links, no IDs, no markdown, no hashes; say "pull request 26192", "version 28". Output exactly three lines:
SUBJECT: 3 to 6 words naming the thing decided, e.g. "the Google group change".
BRIEF: at most 45 words. Who asks (the team or issue in plain words), what they want him to decide, and for an approval what changed since the version he approved. End with what the asking agent recommends, if it says.
RECOMMENDED: the exact label of the option the asking agent recommends, copied from the option list, or none.`;

function diffText(a: string, b: string): string {
  const dir = join(STATE_DIR, "diff");
  mkdirSync(dir, { recursive: true });
  const pa = join(dir, "a.md"), pb = join(dir, "b.md");
  writeFileSync(pa, a);
  writeFileSync(pb, b);
  const r = spawnSync("diff", ["-u", pa, pb], { encoding: "utf8" });
  return r.stdout.split("\n").slice(2).join("\n");
}

async function contextFor(ask: D.Ask): Promise<string> {
  const opts = ask.options.map((o, i) => `${i + 1}. ${o.label}${o.description ? `: ${o.description}` : ""}`).join("\n");
  const replies = (ask.thread?.replies ?? []).slice(-4).map((r) => `- ${r.author?.kind === "user" ? "Sami" : "agent"}: ${(r.body ?? "").slice(0, 700)}`).join("\n");
  let changes = "";
  const a = ask.approval;
  if (ask.kind === "approval" && a) {
    const docs = (a.documents ?? [a]).map((d) => `${d.name} version ${d.requested_version}`).join(" and ");
    changes = `\nApproval of: ${docs}. Sami last approved ${a.name} version ${a.approved?.version ?? "none"}.`;
    if (a.approved?.version && a.approved.version !== a.requested_version) {
      try {
        const [oldT, newT] = await Promise.all([D.versionText(a.artifact_id, a.approved.version), D.versionText(a.artifact_id, a.requested_version)]);
        changes += `\nDiff of ${a.name} from version ${a.approved.version} to ${a.requested_version}:\n${diffText(oldT, newT).slice(0, 9000)}`;
      } catch (e) {
        changes += `\n(The diff could not be read: ${String(e).slice(0, 120)})`;
      }
    }
  }
  return `Issue ${ask.issue_key}: ${ask.issue.title}\nAsked by: ${ask.author?.origin?.session_title ?? "an agent"}\nKind: ${ask.kind}\nQuestion:\n${ask.question.slice(0, 7000)}\nOptions:\n${opts}${replies ? `\nThread:\n${replies}` : ""}${changes}`;
}

function readbackFor(ask: D.Ask, subject: string, label: string): string {
  if (ask.kind === "approval") {
    if (label === "Request changes") return `Request changes on ${subject}. ${PROMPT}`;
    const docs = (ask.approval?.documents ?? (ask.approval ? [ask.approval] : [])).map((d) => `${d.name.replace(/\.md$/, "")} version ${d.requested_version}`).join(" and ");
    return `Approve ${docs || "it"}, on ${subject}. ${PROMPT}`;
  }
  return `Answer: ${shortLabel(label)}, on ${subject}. ${PROMPT}`;
}

// The read-back names the option by its first clause, at most 10 words; the post sends the full
// label from the record. Some asks' labels run to several sentences.
function shortLabel(label: string): string {
  const first = label.replace(/\(recommended\)/i, "").trim().split(/(?<=[a-z0-9)])[.:;]\s|\s[—–-]\s/i)[0];
  const words = first.split(/\s+/);
  return words.length > 10 ? `${words.slice(0, 10).join(" ")}…` : first;
}

async function makeBrief(ask: D.Ask): Promise<Brief> {
  const t0 = performance.now();
  const context = await contextFor(ask);
  const out = await chatAll(BRIEF_MODEL, [{ role: "system", content: BRIEF_SYSTEM }, { role: "user", content: context }], 260);
  const subject = (out.match(/SUBJECT:\s*(.+)/)?.[1] ?? ask.issue.title).trim().replace(/\.$/, "");
  const briefText = (out.match(/BRIEF:\s*([\s\S]+?)(?:\nRECOMMENDED:|$)/)?.[1] ?? forSpeech(ask.question).slice(0, 300)).trim();
  const recLine = (out.match(/RECOMMENDED:\s*(.+)/)?.[1] ?? "none").trim();
  const rec = recommended(ask, ask.options.find((o) => o.label === recLine)?.label ?? null);
  const labels = ask.options.map((o) => o.label.replace(/\(recommended\)/i, "").trim());
  const optLine = labels.join(" ").split(/\s+/).length <= 14 ? ` Options: ${labels.slice(0, -1).join(", ")}${labels.length > 1 ? ", or " : ""}${labels[labels.length - 1]}.` : ` ${labels.length} options; say "read it all" to hear them.`;
  const spoken = `${briefText}${optLine}`;
  const [audio, ...rb] = await Promise.all([
    ttsAll(spoken),
    ...ask.options.map(async (o) => ({ label: o.label, text: readbackFor(ask, subject, o.label) })),
  ]);
  const readbacks = new Map<string, { text: string; audio: Uint8Array }>();
  await Promise.all(rb.map(async ({ label, text }) => readbacks.set(label, { text, audio: await ttsAll(text) })));
  return { key: ask.id + (ask.edited_at ?? ""), subject, spoken, recommended: rec, audio, readbacks, context, ms: Math.round(performance.now() - t0) };
}

// Short fixed phrases, synthesized once, so a verb's reply plays with no speech request.
const PHRASES = ["Sending.", "Not sent.", "Okay.", "Later.", "What must change?", "That's the whole Inbox.", "Undone."];
const phraseAudio = new Map<string, Uint8Array>();
void Promise.allSettled(PHRASES.map(async (p) => phraseAudio.set(p, await ttsAll(p))));

// ---------- the Inbox and its prefetch ----------
let asks: D.Ask[] = [];
const briefs = new Map<string, Promise<Brief>>();
let lastRefresh = 0;

function brief(ask: D.Ask): Promise<Brief> {
  const key = ask.id + (ask.edited_at ?? "");
  let p = briefs.get(key);
  if (!p) {
    p = makeBrief(ask);
    p.then((b) => log("brief ready", ask.issue_key, ask.id.slice(0, 8), `${b.ms}ms`)).catch((e) => { log("brief failed", ask.id, String(e)); briefs.delete(key); });
    briefs.set(key, p);
  }
  return p;
}

async function refresh() {
  const t0 = performance.now();
  let rows = await D.inbox();
  if (process.env.ONLY_ASK) rows = rows.filter((r) => r.id === process.env.ONLY_ASK);
  asks = rows;
  lastRefresh = Date.now();
  log(`inbox: ${asks.length} asks in ${Math.round(performance.now() - t0)}ms (${D.MODE} mode)`);
}

async function prefetch(from: number, ahead = 3) {
  for (let i = from; i < Math.min(asks.length, from + ahead); i++) brief(asks[i]);
  // the rest in the background, three at a time
  const rest = asks.slice(from + ahead);
  for (let i = 0; i < rest.length; i += 3) await Promise.allSettled(rest.slice(i, i + 3).map(brief));
}

// ---------- one conversation ----------
type Write = { id: number; ask: D.Ask; action: Action; heard: string; confirmHeard: string; timer: Timer; sent: boolean; subject: string };
type Action =
  | { type: "answer"; selected: string[]; text: string | null }
  | { type: "review"; state: "approved" | "changes_requested"; reason: string | null }
  | { type: "decline"; note: string | null };
type Pending = { ask: D.Ask; action: Action; heard: string; readback: string; timer: Timer; subject: string };
type Turn = { n: number; mode: "ptt" | "hands-free"; speechEnd: number; final?: number; intent?: number; firstAudio?: number; kind?: string; text?: string };

class Conversation {
  ws: ServerWebSocket<{ conv?: Conversation }>;
  stt: Stt | null = null;
  // The ask Sami is hearing, bound by its id: a background Inbox refresh replaces the shared list
  // but never changes which ask his words act on. lastPos is its place in the list when bound.
  cur: D.Ask | null = null;
  lastPos = 0;
  // The ask that was current when this turn's speech began; the turn's words act on it.
  turnAsk: D.Ask | null = null;
  // Asks already read to him in this conversation. A refresh can add asks above the current one;
  // past the end of the list, "next" goes to the first ask not yet read.
  heardIds = new Set<string>();
  utter: string[] = [];
  lastEndSec = 0;
  ptt = false;
  pttUpAt = 0;
  waitTimer: Timer | null = null;
  pending: Pending | null = null;
  writes: Write[] = [];
  writeSeq = 0;
  speaking: AbortController | null = null;
  speakChain: Promise<void> = Promise.resolve();
  queued = 0;
  spokenNow = "";
  // When the phone will finish playing what was sent: 16 kHz 16-bit mono is 32 bytes per ms.
  // The server sends audio faster than it plays, so "still sending" is not "still audible".
  playUntil = 0;
  spans: { from: number; to: number }[] = [];
  said: { at: number; text: string }[] = [];
  turnN = 0;
  turn: Turn | null = null;
  history = new Map<string, Msg[]>();
  awaitingReason: D.Ask | null = null;

  constructor(ws: ServerWebSocket<{ conv?: Conversation }>) {
    this.ws = ws;
  }

  send(o: Record<string, unknown>) {
    try { this.ws.send(JSON.stringify(o)); } catch {}
  }

  get ask(): D.Ask | null {
    return this.cur;
  }

  pos(): number {
    const i = this.cur ? asks.findIndex((a) => a.id === this.cur!.id) : -1;
    if (i >= 0) this.lastPos = i;
    return this.lastPos;
  }

  bind(i: number) {
    this.lastPos = Math.max(0, Math.min(i, asks.length));
    this.cur = asks[this.lastPos] ?? null;
  }

  step(d: number) {
    const listed = !!this.cur && asks.some((a) => a.id === this.cur!.id);
    // If the bound ask left the list, the ask now at its old place is the next one.
    this.bind(listed ? this.pos() + d : d > 0 ? this.lastPos : this.lastPos - 1);
    if (d > 0 && !this.cur) {
      const i = asks.findIndex((a) => !this.heardIds.has(a.id));
      if (i >= 0) this.bind(i);
    }
  }

  // Asks still ahead: from the current one to the end, and any not yet read above it.
  left(): number {
    const p = this.cur ? this.pos() : asks.length;
    return asks.filter((a, i) => i >= p || !this.heardIds.has(a.id)).length;
  }

  async start() {
    const keyterms = ["approve", "request changes", "undo", "snooze", "Dispatch"];
    this.stt = new Stt((e) => this.onStt(e), keyterms);
    await this.stt.ready;
    if (!asks.length) await refresh();
    // In the background: the ask he hears stays bound by its id while the list changes.
    else if (Date.now() - lastRefresh > 60_000) void refresh().then(() => prefetch(0, 3)).catch((e) => log("inbox refresh failed", String(e)));
    if (!this.cur) this.bind(0);
    void prefetch(this.pos());
    this.send({ type: "state", text: `${asks.length} asks` });
    await this.say(`${asks.length} asks.`);
    await this.present();
  }

  close() {
    this.stt?.close();
    this.speaking?.abort();
    // Writes Sami confirmed still go out when their undo window ends, even if the page closed.
  }

  // ----- audio in -----
  // Arrival time of each microphone chunk, so a word's end in stream time maps to the wall clock
  // even when the phone's audio arrives late or in bursts.
  arrivals: { byte: number; at: number }[] = [];
  bytesIn = 0;
  mic(pcm: Uint8Array) {
    // Deepgram's word times count from the first byte it got; bytes sent before its stream opened
    // are lost, so they must not move the map from stream time to wall time.
    const at = performance.now();
    if (!this.stt?.send(pcm)) return;
    this.arrivals.push({ byte: this.bytesIn, at });
    if (this.arrivals.length > 6000) this.arrivals.splice(0, 3000);
    this.bytesIn += pcm.byteLength;
  }

  wallOf(streamSec: number): number {
    const byte = streamSec * 32000;
    let lo = 0, hi = this.arrivals.length - 1;
    if (hi < 0) return performance.now();
    while (lo < hi) {
      const mid = (lo + hi + 1) >> 1;
      if (this.arrivals[mid].byte <= byte) lo = mid; else hi = mid - 1;
    }
    const a = this.arrivals[lo];
    return a.at + ((byte - a.byte) / 32000) * 1000;
  }

  pttDown() {
    this.ptt = true;
    this.utter = [];
    this.turnAsk = this.cur;
    this.bargeIn();
  }

  pttUp() {
    this.ptt = false;
    this.pttUpAt = performance.now();
    this.turn = { n: ++this.turnN, mode: "ptt", speechEnd: this.pttUpAt };
    this.stt?.finalize();
    // If Deepgram heard nothing, it sends no finalize result.
    this.waitTimer && clearTimeout(this.waitTimer);
    this.waitTimer = setTimeout(() => this.finishUtterance(), 1500);
  }

  onStt(e: SttEvent) {
    if (e.kind === "closed") { log("stt closed", e.reason); return; }
    if (e.kind === "interim") {
      this.send({ type: "transcript", text: e.text, final: false });
      if (!this.ptt && this.audible() && !this.isEcho(e.text) && e.text.split(/\s+/).length >= 2) this.bargeIn();
      if (this.waitTimer && !this.ptt && !this.pttUpAt) { clearTimeout(this.waitTimer); this.waitTimer = null; }
      return;
    }
    if (e.kind === "speechStarted") return;
    if (e.kind === "utteranceEnd") {
      if (!this.ptt && this.utter.length) this.finishUtterance();
      return;
    }
    // final
    // While the button is held, every word is Sami's; hands-free, words that match what the phone
    // is still playing are its own voice coming back through the microphone.
    const handsFree = !this.ptt && !this.pttUpAt;
    const began = this.wallOf(e.startSec);
    const echo = handsFree && !!e.text && this.playingAt(began) && this.isEcho(e.text);
    if (handsFree && e.text && this.spans.length) {
      const last = this.spans.at(-1)!;
      log(echo ? "echo dropped:" : "heard:", JSON.stringify(e.text), `began ${Math.round(began - last.from)}ms into the last playback of ${Math.round(last.to - last.from)}ms`);
    }
    if (e.text && !echo) {
      if (!this.utter.length && !this.ptt && !this.pttUpAt) this.turnAsk = this.cur;
      this.utter.push(e.text);
      this.lastEndSec = e.endSec;
      this.send({ type: "transcript", text: this.utter.join(" "), final: true });
    }
    if (this.pttUpAt && e.fromFinalize) { this.finishUtterance(); return; }
    if (this.ptt || this.pttUpAt) return;
    if (e.speechFinal && this.utter.length) {
      const text = this.utter.join(" ");
      const intent = parse(text, this.turnAsk ?? this.ask, !!this.pending, null);
      // A fixed verb, or a question that ends like one, is acted on at once; other words wait a
      // moment for more, because a pause inside a sentence also ends Deepgram's speech.
      if (intent.kind !== "question" && intent.kind !== "reply" || /\?\s*$/.test(text)) this.finishUtterance();
      else {
        this.waitTimer && clearTimeout(this.waitTimer);
        this.waitTimer = setTimeout(() => this.finishUtterance(), 700);
      }
    }
  }

  audible(): boolean {
    return performance.now() < this.playUntil + ECHO_TAIL_MS;
  }

  // Whether the phone was playing at wall time t. Spans of playback, from what was sent; a span
  // ends early on barge-in. Speech that began inside one, plus the audio path's delay, can be echo.
  playingAt(t: number): boolean {
    return this.spans.some((s) => t >= s.from && t <= s.to + ECHO_START_MS);
  }

  sendAudio(chunk: Uint8Array) {
    this.ws.send(chunk);
    const now = performance.now();
    const last = this.spans.at(-1);
    if (!last || now > last.to) this.spans.push({ from: now, to: now + chunk.length / 32 });
    else last.to += chunk.length / 32;
    if (this.spans.length > 50) this.spans.shift();
    this.playUntil = Math.max(this.playUntil, now) + chunk.length / 32;
  }

  noteSpoken(text: string) {
    const now = performance.now();
    this.said = this.said.filter((s) => now - s.at < 30_000);
    this.said.push({ at: now, text });
    this.spokenNow = text;
  }

  // Words heard match what it said in the last 30 s.
  isEcho(text: string): boolean {
    const heard = text.toLowerCase().match(/[a-z0-9]+/g) ?? [];
    if (!heard.length) return false;
    const said = new Set(this.said.flatMap((s) => s.text.toLowerCase().match(/[a-z0-9]+/g) ?? []));
    return heard.filter((w) => said.has(w)).length / heard.length >= 0.6;
  }

  finishUtterance() {
    if (this.waitTimer) { clearTimeout(this.waitTimer); this.waitTimer = null; }
    const text = this.utter.join(" ").trim();
    this.utter = [];
    const wasPtt = !!this.pttUpAt;
    this.pttUpAt = 0;
    if (!wasPtt) {
      this.turn = { n: ++this.turnN, mode: "hands-free", speechEnd: this.wallOf(this.lastEndSec) };
    }
    if (!text) { this.turnAsk = null; return; }
    this.turn!.final = performance.now();
    this.turn!.text = text;
    void this.handle(text);
  }

  // ----- audio out -----
  bargeIn() {
    if (this.speaking) {
      this.speaking.abort();
      this.speaking = null;
    }
    this.send({ type: "flush" });
    this.playUntil = 0;
    const last = this.spans.at(-1);
    if (last) last.to = Math.min(last.to, performance.now());
  }

  markFirstAudio() {
    const t = this.turn;
    if (!t || t.firstAudio) return;
    t.firstAudio = performance.now();
    const rec = {
      turn: t.n, mode: t.mode, kind: t.kind, text: t.text,
      speech_end_to_final_ms: t.final ? Math.round(t.final - t.speechEnd) : null,
      final_to_intent_ms: t.intent && t.final ? Math.round(t.intent - t.final) : null,
      intent_to_audio_ms: t.intent ? Math.round(t.firstAudio - t.intent) : null,
      speech_end_to_audio_ms: Math.round(t.firstAudio - t.speechEnd),
    };
    appendFileSync(LATENCY, JSON.stringify({ at: new Date().toISOString(), ...rec }) + "\n");
    this.send({ type: "lat", ...rec });
    log("turn", JSON.stringify(rec));
  }

  // Speaks cached audio or text, in order. Barge-in aborts what is playing and what is queued.
  say(what: string | Uint8Array, caption?: string): Promise<void> {
    if (typeof what === "string" && phraseAudio.has(what)) { caption = what; what = phraseAudio.get(what)!; }
    const ctl = this.speaking ?? new AbortController();
    this.speaking = ctl;
    const job = this.speakChain.then(async () => {
      if (ctl.signal.aborted) return;
      this.noteSpoken(typeof what === "string" ? what : caption ?? "");
      this.send({ type: "say", text: typeof what === "string" ? what : caption ?? "" });
      try {
        if (typeof what !== "string") {
          for (let o = 0; o < what.length && !ctl.signal.aborted; o += 3200) {
            if (o === 0) this.markFirstAudio();
            this.sendAudio(what.subarray(o, o + 3200));
          }
        } else {
          let first = true;
          for await (const chunk of tts(what, ctl.signal)) {
            if (first) { this.markFirstAudio(); first = false; }
            this.sendAudio(chunk);
          }
        }
      } catch (e) {
        if (!ctl.signal.aborted) log("speak failed", String(e));
      }
    });
    this.speakChain = job.catch(() => {});
    this.queued++;
    return job.finally(() => { if (--this.queued === 0 && this.speaking === ctl) this.speaking = null; });
  }

  // ----- the walk through the queue -----
  async present() {
    // Re-read the bound ask by its id, so he hears its latest text; never another ask.
    const fresh = this.cur && asks.find((a) => a.id === this.cur!.id);
    if (fresh) this.cur = fresh;
    const ask = this.ask;
    if (!ask) {
      await this.say("That's the whole Inbox.");
      return;
    }
    this.heardIds.add(ask.id);
    this.send({ type: "card", n: this.pos() + 1, of: asks.length, issue: ask.issue_key, title: ask.issue.title, kind: ask.kind, question: ask.question, options: ask.options.map((o) => o.label), url: `https://dispatch.tail12ec1c.ts.net/issues/${ask.issue_key}/asks/${ask.id}` });
    void prefetch(this.pos() + 1, 2);
    const b = await brief(ask);
    await this.say(b.audio, b.spoken);
  }

  async handle(text: string) {
    this.bargeIn();
    const ask = this.turnAsk ?? this.ask;
    this.turnAsk = null;
    const b = ask ? await brief(ask).catch(() => null) : null;
    let intent: Intent = parse(text, ask, !!this.pending, b?.recommended ?? null);
    if (this.awaitingReason && intent.kind === "question") intent = { kind: "changes", reason: text };
    this.turn!.intent = performance.now();
    this.turn!.kind = intent.kind;
    log("heard", JSON.stringify(text), "->", JSON.stringify(intent));

    if (this.pending && intent.kind !== "confirm") {
      clearTimeout(this.pending.timer);
      this.pending = null;
      if (intent.kind === "cancel") { await this.say("Not sent."); return; }
    }
    switch (intent.kind) {
      case "confirm": return this.confirm(text);
      case "cancel": return void (await this.say("Okay."));
      case "undo": return this.undo();
      case "next": this.awaitingReason = null; this.step(1); return this.present();
      case "later": this.awaitingReason = null; this.step(1); await this.say("Later."); return this.present();
      case "back": this.step(-1); return this.present();
      case "repeat": return b ? void (await this.say(b.audio, b.spoken)) : this.present();
      case "full": return ask ? void (await this.say(forSpeech(ask.question))) : undefined;
      case "count": return void (await this.say(`${this.left()} left, counting this one.`));
      case "stop": this.bargeIn(); return;
      case "choose": return this.propose(ask!, { type: "answer", selected: [intent.label], text: intent.text }, text, b!.readbacks.get(intent.label));
      case "approve": return this.propose(ask!, { type: "review", state: "approved", reason: null }, text, b!.readbacks.get("Approve"));
      case "changes":
        if (!intent.reason) { this.awaitingReason = ask; return void (await this.say("What must change?")); }
        this.awaitingReason = null;
        return this.propose(ask!, { type: "review", state: "changes_requested", reason: intent.reason }, text, undefined, `Request changes on ${b!.subject}: ${intent.reason.split(/\s+/).slice(0, 25).join(" ")}. ${PROMPT}`);
      case "decline": return this.propose(ask!, { type: "decline", note: intent.note }, text, undefined, `Decline ${b!.subject}${intent.note ? `, saying: ${intent.note}` : ""}. ${PROMPT}`);
      case "reply": return this.propose(ask!, { type: "answer", selected: [], text: intent.text }, text, undefined, `Reply on ${b!.subject}: ${intent.text.split(/\s+/).slice(0, 25).join(" ")}${intent.text.split(/\s+/).length > 25 ? ", and more" : ""}. ${PROMPT}`);
      case "which": {
        const opts = (ask?.options ?? []).slice(0, 5).map((o, i) => `${i + 1}: ${shortLabel(o.label)}`);
        return void (await this.say(opts.length ? `Which one? ${opts.join(". ")}. Say its words or its number.` : "There is nothing to choose here. Say reply, then your words."));
      }
      case "question": return this.followUp(ask, b, text);
    }
  }

  async propose(ask: D.Ask, action: Action, heard: string, cached?: { text: string; audio: Uint8Array }, readback?: string) {
    const b = await brief(ask);
    const text = cached?.text ?? readback ?? "Send that?";
    const timer = setTimeout(() => {
      if (this.pending?.ask.id === ask.id) { this.pending = null; void this.say("Not sent."); }
    }, CONFIRM_MS + 4000);
    this.pending = { ask, action, heard, readback: text, timer, subject: b.subject };
    await this.say(cached?.audio ?? text, text);
    // Ghost Wispr's way: no yes asked; the post is held UNDO_MS like any other, so undo still works.
    if (POST_MODE === "at-once") await this.confirm("(post at once: no yes asked)");
  }

  async confirm(confirmHeard: string) {
    const p = this.pending!;
    clearTimeout(p.timer);
    this.pending = null;
    const w: Write = { id: ++this.writeSeq, ask: p.ask, action: p.action, heard: p.heard, confirmHeard, sent: false, subject: p.subject,
      timer: setTimeout(() => void this.execute(w), UNDO_MS) };
    this.writes.push(w);
    audit({ event: "confirmed", ask: p.ask.id, issue: p.ask.issue_key, action: p.action, heard: p.heard, readback: p.readback, confirm_heard: confirmHeard, post_mode: POST_MODE, undo_ms: UNDO_MS, dry_run: DRY });
    this.send({ type: "queued", id: w.id, subject: p.subject, undo_ms: UNDO_MS });
    // Move on at once; the post leaves when the undo window ends.
    if (this.cur?.id === p.ask.id) this.step(1);
    if (POST_MODE === "readback") await this.say("Sending.");
    await this.present();
  }

  async undo() {
    const w = [...this.writes].reverse().find((x) => !x.sent);
    if (!w) return void (await this.say("Nothing to undo. What was sent is on the Inbox page."));
    clearTimeout(w.timer);
    this.writes = this.writes.filter((x) => x !== w);
    audit({ event: "undone", ask: w.ask.id, issue: w.ask.issue_key, action: w.action });
    const i = asks.findIndex((a) => a.id === w.ask.id);
    this.cur = w.ask;
    if (i >= 0) this.lastPos = i;
    this.send({ type: "undone", id: w.id });
    await this.say(`Undone. Back to ${w.subject}.`);
    await this.present();
  }

  async execute(w: Write) {
    w.sent = true;
    const mark = `(Sami, by voice: "${w.heard.replace(/"/g, "'")}")`;
    let result: unknown;
    try {
      if (DRY) {
        result = { dry_run: true };
      } else if (w.action.type === "answer") {
        const text = w.action.text ? `${w.action.text}\n\n${mark}` : mark;
        result = await D.answer(w.ask, w.action.selected, text, process.env.ACTOR_SESSION ? { kind: "session", id: process.env.ACTOR_SESSION } : undefined);
      } else if (w.action.type === "review") {
        result = await D.review(w.ask, w.action.state, w.action.reason ? `${w.action.reason}\n\n${mark}` : `Approved by voice. ${mark}`);
      } else {
        result = await D.decline(w.ask, w.action.note ? `${w.action.note}\n\n${mark}` : mark);
      }
      audit({ event: "sent", ask: w.ask.id, issue: w.ask.issue_key, action: w.action, dry_run: DRY, result: JSON.stringify(result).slice(0, 400) });
      this.send({ type: "sent", id: w.id, subject: w.subject });
      const i = asks.findIndex((a) => a.id === w.ask.id);
      if (i >= 0 && asks[i].id !== this.cur?.id) {
        asks.splice(i, 1);
        if (i < this.lastPos) this.lastPos--;
      }
    } catch (e) {
      audit({ event: "failed", ask: w.ask.id, issue: w.ask.issue_key, action: w.action, error: String(e).slice(0, 400) });
      this.send({ type: "failed", id: w.id, subject: w.subject, error: String(e).slice(0, 200) });
      await this.say(`The answer on ${w.subject} did not go through. ${/EDITED|MOVED/.test(String(e)) ? "The ask changed since I read it." : "It is on the page."}`);
    }
  }

  async followUp(ask: D.Ask | null, b: Brief | null, question: string) {
    const ctx = b?.context ?? (ask ? await contextFor(ask) : `Sami has ${asks.length} open asks.`);
    const key = ask?.id ?? "";
    const hist = this.history.get(key) ?? [];
    const state = postState(ask);
    const sys = `You are Sami's Inbox voice assistant. Answer his question about this ask in at most 40 spoken words, from the context only: plain words, no links, no IDs, no markdown. If the context does not say, say so and offer to read the full text.\n\nYou cannot post, approve, answer, choose or decline anything. Never say that anything was approved, sent, posted, answered, chosen or declined in this conversation, and never say that you will do it: he decides only by saying an option out loud, and the app, not you, acts on it.\nWhat is posted for this ask now: ${state.text}\n\nContext:\n${ctx}`;
    const labels = ask?.options.flatMap((o) => [o.label, shortLabel(o.label)]) ?? [];
    const msgs: Msg[] = [{ role: "system", content: sys }, ...hist.slice(-6), { role: "user", content: question }];
    let answerText = "";
    const ctl = new AbortController();
    const llm = new AbortController();
    this.speaking = ctl;
    try {
      // Each piece starts its speech as soon as its words exist; pieces play in order.
      const pieces: Promise<Uint8Array[]>[] = [];
      const played = (async () => {
        let prev = "";
        for await (let piece of speakable(chat(FAST_MODEL, msgs, 160, AbortSignal.any([ctl.signal, llm.signal])))) {
          // The model must never say a decision was posted when the audit holds none: say what
          // is true instead, and stop the rest of its reply.
          const claim = !state.posted && claimsPost(`${prev} ${piece}`, labels);
          if (claim) { log("follow-up claimed a post the audit does not hold; replaced:", JSON.stringify(piece)); piece = state.correction; }
          prev = piece;
          answerText += (answerText ? " " : "") + piece;
          this.noteSpoken(piece);
          this.spokenNow = answerText;
          pieces.push((async () => { const out: Uint8Array[] = []; for await (const c of tts(piece, ctl.signal)) out.push(c); return out; })());
          if (claim) { llm.abort(); break; }
        }
      })();
      // play pieces as they finish, in order
      let i = 0;
      const playNext = async (): Promise<void> => {
        while (!ctl.signal.aborted) {
          if (i < pieces.length) {
            const chunks = await pieces[i++];
            if (ctl.signal.aborted) return;
            if (chunks.length) this.markFirstAudio();
            for (const c of chunks) this.sendAudio(c);
            continue;
          }
          const done = await Promise.race([played.then(() => true), new Promise<boolean>((r) => setTimeout(() => r(false), 15))]);
          if (done && i >= pieces.length) return;
        }
      };
      await playNext();
      await played;
    } catch (e) {
      if (!ctl.signal.aborted) { log("follow-up failed", String(e)); await this.say("I could not answer that."); }
    }
    if (this.speaking === ctl) this.speaking = null;
    this.send({ type: "say", text: answerText });
    this.history.set(key, [...hist, { role: "user", content: question }, { role: "assistant", content: answerText }]);
  }
}

// ---------- server ----------
// Lengths of the prepared read-backs (16 kHz 16-bit: 32 bytes per ms), so the read-back's cost
// per post can be read across the whole Inbox.
async function stats(): Promise<Response> {
  const done = (await Promise.allSettled([...briefs.values()])).flatMap((r) => (r.status === "fulfilled" ? [r.value] : []));
  const readbacks = done.flatMap((b) => [...b.readbacks.values()].map((r) => ({ text: r.text, ms: Math.round(r.audio.length / 32) })));
  const phrases = Object.fromEntries([...phraseAudio].map(([p, a]) => [p, Math.round(a.length / 32)]));
  return Response.json({ asks: asks.length, briefs: briefs.size, dry_run: DRY, mode: D.MODE, token: D.TOKEN_FORM, post_mode: POST_MODE, phrases, readbacks });
}
await refresh().catch((e) => log("first inbox read failed", String(e)));
void prefetch(0, 3);
// New asks get their briefs before Sami reaches them.
setInterval(() => refresh().then(() => prefetch(0, 3)).catch((e) => log("inbox refresh failed", String(e))), 120_000);

Bun.serve<{ conv?: Conversation }, never>({
  hostname: "127.0.0.1",
  port: PORT,
  fetch(req, server) {
    const u = new URL(req.url);
    if (!u.pathname.startsWith(`/${TOKEN}/`)) return new Response("not found", { status: 404 });
    const rest = u.pathname.slice(TOKEN.length + 2);
    const who = (req.headers.get("tailscale-user-login") ?? "").trim().toLowerCase();
    if (!ALLOWED.includes(who)) {
      log("refused", rest || "page", "login:", who || "(none)");
      return new Response("forbidden", { status: 403 });
    }
    if (rest === "ws") return server.upgrade(req, { data: {} }) ? undefined : new Response("upgrade failed", { status: 400 });
    if (rest === "stats") return stats();
    return new Response(page, { headers: { "content-type": "text/html; charset=utf-8", "cache-control": "no-store" } });
  },
  websocket: {
    open(ws) { log("page connected"); },
    message(ws, msg) {
      if (typeof msg !== "string") return ws.data.conv?.mic(msg as unknown as Uint8Array);
      const m = JSON.parse(msg) as { type: string; down?: boolean };
      if (m.type === "start" && !ws.data.conv) { ws.data.conv = new Conversation(ws); void ws.data.conv.start().catch((e) => log("start failed", String(e))); }
      else if (m.type === "ptt") m.down ? ws.data.conv?.pttDown() : ws.data.conv?.pttUp();
      else if (m.type === "undo") void ws.data.conv?.undo();
    },
    close(ws) { ws.data.conv?.close(); log("page closed"); },
  },
});
log(`inbox voice on 127.0.0.1:${PORT}/<token>/ (${D.MODE} mode${D.MODE === "token" ? `, token as ${D.TOKEN_FORM}` : ""}, posts: ${POST_MODE}, logins: ${ALLOWED.join(" ")}${DRY ? ", dry run" : ""})`);
