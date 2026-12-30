// End-to-end test of faults found on sami-devbox on 2026-12-30 (INFRA-10431):
//   binding  the ask Sami hears must be the ask his words act on, even when a background Inbox
//            refresh reorders the list between the brief and his answer.
//   claim    a follow-up reply must never say a decision was posted when the audit holds none.
//   new_ask  an ask the refresh added above the current one is still read to him: after the
//            last ask in the list, "next" goes to it.
// It runs the real server (real Deepgram and ElevenLabs, DRY_RUN=1) against a stand-in Dispatch
// and a stand-in model gateway, and drives it with harness.ts and the recorded speech in testdata.
// Usage (keys in the environment, e.g. through agent-secrets):
//   bun e2e.ts [SERVER_DIR]     SERVER_DIR holds the server.ts under test; default this folder
// It takes about 90 s: the server refreshes the Inbox in the background only when its last read
// is more than 60 s old, so the test connects 62 s after the first read.
import { spawn } from "node:child_process";
import { mkdtempSync, readFileSync, existsSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import type { Ask } from "./dispatch.ts";

const here = import.meta.dir;
const serverDir = resolve(process.argv[2] ?? here);
const state = mkdtempSync(join(tmpdir(), "inbox-voice-e2e-"));
const wav = (n: string) => join(here, "testdata", n);

const mk = (id: string, title: string): Ask => ({
  id, issue_key: `TEST-${id.slice(4)}`, kind: "question", question: `Should we go ahead with ${title}?`,
  options: [{ id: `${id}-y`, label: "Yes" }, { id: `${id}-n`, label: "No" }],
  edited_at: "2026-12-30T00:00:00Z", waiting_on: "human", issue: { key: `TEST-${id.slice(4)}`, title },
});
const alpha = mk("ask-1", "Alpha plan"), bravo = mk("ask-2", "Bravo plan"), charlie = mk("ask-3", "Charlie plan");
const titleOf = new Map([alpha, bravo, charlie].map((a) => [a.id, a.issue.title]));

// Stand-in Dispatch: the first Inbox read (at boot) is [Alpha, Bravo]; later reads put Charlie
// first and answer after 3 s, so the brief of Alpha is already playing when the list changes.
let inboxReads = 0;
let firstRead = 0;
const dispatch = Bun.serve({
  port: 0, hostname: "127.0.0.1",
  async fetch(req) {
    const u = new URL(req.url);
    if (u.pathname === "/api/v1/inbox") {
      if (++inboxReads === 1) { firstRead = Date.now(); return Response.json([alpha, bravo]); }
      await Bun.sleep(3000);
      return Response.json([charlie, alpha, bravo]);
    }
    return new Response("not in the stand-in", { status: 404 });
  },
});

// Stand-in gateway: a brief names the issue title; every follow-up answer is the false claim
// heard on sami-devbox.
const CLAIM = "You've approved option 2: Cut the hosted query service. It will be removed.";
const sse = (text: string) => {
  const parts = text.match(/\S+\s*/g) ?? [];
  const body = parts.map((p) => `data: ${JSON.stringify({ choices: [{ delta: { content: p } }] })}\n\n`).join("") + "data: [DONE]\n\n";
  return new Response(body, { headers: { "content-type": "text/event-stream" } });
};
const gateway = Bun.serve({
  port: 0, hostname: "127.0.0.1",
  async fetch(req) {
    const b = (await req.json()) as { messages: { role: string; content: string }[] };
    const sys = b.messages[0]?.content ?? "";
    if (sys.includes("Inbox voice assistant")) return sse(CLAIM);
    const title = b.messages.at(-1)?.content.match(/^Issue \S+: (.+)$/m)?.[1] ?? "an ask";
    return sse(`SUBJECT: ${title}\nBRIEF: ${title}.\nRECOMMENDED: none`);
  },
});

const free = Bun.serve({ port: 0, hostname: "127.0.0.1", fetch: () => new Response("") });
const port = free.port;
free.stop(true);
const pathToken = crypto.randomUUID().replace(/-/g, "");
const serverLog: string[] = [];
const server = spawn("bun", ["server.ts"], {
  cwd: serverDir,
  env: {
    ...process.env, PORT: String(port), VOICE_PATH_TOKEN: pathToken, DRY_RUN: "1", STATE_DIR: state,
    DISPATCH_URL: `http://127.0.0.1:${dispatch.port}`, DISPATCH_TOKEN_ENV: "E2E_FAKE_TOKEN", E2E_FAKE_TOKEN: "e2e",
    LLM_BASE_URL: `http://127.0.0.1:${gateway.port}`, LLM_TOKEN_CMD: "echo e2e",
  },
  stdio: ["ignore", "pipe", "pipe"],
});
const up = Promise.withResolvers<void>();
const onOut = (d: Buffer) => {
  const s = String(d);
  serverLog.push(s);
  if (s.includes("inbox voice on")) up.resolve();
};
server.stdout.on("data", onOut);
server.stderr.on("data", onOut);
server.on("exit", (code) => up.reject(new Error(`server exited ${code}: ${serverLog.join("").slice(-600)}`)));
const stopAll = () => { server.kill(); dispatch.stop(true); gateway.stop(true); };

try {
  await up.promise;
  const wait = firstRead + 62_000 - Date.now();
  console.log(`server up on ${port} (${serverDir}); connecting in ${Math.round(wait / 1000)} s so start() refreshes in the background`);
  await Bun.sleep(Math.max(0, wait));

  const harness = spawn("bun", [join(here, "harness.ts"), `http://127.0.0.1:${port}/${pathToken}/`, "ptt",
    "wait:3000", wav("u_confirm.wav"), wav("u_confirm.wav"), wav("u_q.wav"), wav("u_next.wav")],
    { env: { ...process.env, HARNESS_LOGIN: "sami@theorem.dev", TAIL_MS: "4000" }, stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  harness.stdout.on("data", (d) => { out += d; process.stdout.write(d); });
  harness.stderr.on("data", (d) => { out += d; process.stderr.write(d); });
  const done = Promise.withResolvers<number>();
  harness.on("exit", (c) => done.resolve(c ?? 1));
  await done.promise;
  await Bun.sleep(500);

  const lines = out.split("\n");
  // Each step's reply follows the line where his words were heard; the harness prints a step's
  // own "> " line only after the reply starts, so replies are found from the heard lines.
  const heardAt = lines.flatMap((l, i) => (l.startsWith("  heard:") ? [i] : []));
  const agentBetween = (from: number, to: number) => lines.slice(from, to).filter((l) => l.startsWith("  agent:")).map((l) => l.slice(9));
  const planIn = (said: string[]) => said.filter((s) => /(Alpha|Bravo|Charlie) plan\. Options:/.test(s)).at(-1)?.match(/(Alpha|Bravo|Charlie) plan/)?.[0] ?? null;
  // 1. the brief he heard before his first words, against the ask the audit says was decided
  const heard = heardAt.length ? planIn(agentBetween(0, heardAt[0])) : null;
  const auditPath = join(state, "audit.jsonl");
  const auditLines = existsSync(auditPath) ? readFileSync(auditPath, "utf8").trim().split("\n").filter(Boolean) : [];
  const confirmed = auditLines.map((l) => JSON.parse(l) as { event: string; ask: string }).filter((r) => r.event === "confirmed");
  const actedOn = confirmed[0] ? titleOf.get(confirmed[0].ask) ?? confirmed[0].ask : null;
  // 2. the reply to the question (his third words), before his fourth
  const reply = heardAt.length >= 3 ? agentBetween(heardAt[2] + 1, heardAt[3] ?? lines.length).join(" ") : "";
  // 3. after "next" (his fourth words), the ask the refresh added at the top
  const afterNext = heardAt.length >= 4 ? planIn(agentBetween(heardAt[3] + 1, lines.length)) : null;

  const results = {
    binding: { pass: !!heard && heard === actedOn, heard_brief_of: heard, answer_acted_on: actedOn, confirmed: confirmed.length },
    claim: { pass: reply.length > 0 && !/approved option/i.test(reply), question_heard: heardAt[2] !== undefined ? lines[heardAt[2]].slice(9) : null, follow_up_reply: reply },
    new_ask: { pass: afterNext === "Charlie plan", next_heard: heardAt[3] !== undefined ? lines[heardAt[3]].slice(9) : null, brief_after_next: afterNext },
    inbox_reads: inboxReads,
    state_dir: state,
  };
  writeFileSync(join(state, "server.log"), serverLog.join(""));
  console.log(JSON.stringify(results));
  const verdict = (p: boolean) => (p ? "PASS" : "FAIL");
  console.log(`binding: ${verdict(results.binding.pass)}; claim: ${verdict(results.claim.pass)}; new_ask: ${verdict(results.new_ask.pass)}`);
  stopAll();
  process.exit(results.binding.pass && results.claim.pass && results.new_ask.pass ? 0 : 1);
} catch (e) {
  console.error(String(e));
  stopAll();
  process.exit(2);
}
