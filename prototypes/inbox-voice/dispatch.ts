// Dispatch client for the Inbox voice prototype (INFRA-10431).
// Two modes:
//   token: DISPATCH_TOKEN_ENV names an environment variable that holds a bearer token with the
//          person and approve scopes (on sami-devbox: Sami's approver token from the broker).
//   cli:   shells out to `dispatch api`, using the calling session's own credential (pod tests).
// Every write carries expected_edited_at or a version guard, so an ask that changed after the
// brief is refused by Dispatch instead of answered blind.
import { spawn } from "node:child_process";

export type Option = { id: string; label: string; description?: string | null };
export type Approval = {
  artifact_id: string;
  name: string;
  version: number;
  requested_version: number;
  approved?: { version: number } | null;
  documents?: { artifact_id: string; name: string; version: number; requested_version: number }[];
};
export type Ask = {
  id: string;
  issue_key: string;
  kind: "question" | "approval";
  question: string;
  options: Option[];
  edited_at: string | null;
  waiting_on: string;
  waiting_on_person?: string | null;
  issue: { key: string; title: string };
  author?: { origin?: { session_title?: string } };
  approval?: Approval;
  thread?: { replies?: { author?: { kind: string; id: string }; body?: string; created_at?: string }[] };
  resolved_priority?: number | null;
};

const BASE = (process.env.DISPATCH_URL ?? "https://dispatch.tail12ec1c.ts.net").replace(/\/$/, "");
const TOKEN_ENV = process.env.DISPATCH_TOKEN_ENV ?? "";
export const MODE: "token" | "cli" = TOKEN_ENV && process.env[TOKEN_ENV] ? "token" : "cli";
// A key behind the broker's airlock reaches the program as a placeholder; the broker's proxy
// (HTTPS_PROXY, which Bun's fetch honors) swaps in the real token on the calls its rules allow.
export const TOKEN_FORM: "value" | "placeholder" | "none" =
  MODE !== "token" ? "none" : process.env[TOKEN_ENV]!.trim().startsWith("agent-secrets-placeholder-") ? "placeholder" : "value";
if (TOKEN_FORM === "placeholder" && !process.env.HTTPS_PROXY && !process.env.https_proxy) {
  console.error("dispatch: the token is a broker placeholder but HTTPS_PROXY is unset, so Dispatch will refuse it");
}
let readsViaCli = false;

function runCli(args: string[], body?: string): Promise<{ code: number; out: string; err: string }> {
  const { promise, resolve } = Promise.withResolvers<{ code: number; out: string; err: string }>();
  const p = spawn("dispatch", args, { stdio: ["pipe", "pipe", "pipe"] });
  let out = "", err = "";
  p.stdout.on("data", (d) => (out += d));
  p.stderr.on("data", (d) => (err += d));
  p.on("close", (code) => resolve({ code: code ?? 1, out, err }));
  if (body !== undefined) p.stdin.end(body);
  else p.stdin.end();
  return promise;
}

function parseJSON(text: string): unknown {
  const i = Math.min(...["{", "["].map((c) => text.indexOf(c)).filter((x) => x >= 0));
  return JSON.parse(text.slice(i));
}

// Dispatch JSON is trusted to match the route it came from; callers type the result.
export async function api<T = unknown>(method: string, path: string, body?: unknown): Promise<T> {
  if (MODE === "token" && !(method === "GET" && readsViaCli)) {
    const res = await fetch(BASE + path, {
      method,
      headers: {
        authorization: `Bearer ${process.env[TOKEN_ENV]!.trim()}`,
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await res.text();
    if (res.ok) return (text ? JSON.parse(text) : null) as T;
    // A proxy that allows only the write routes refuses reads; read with the box's own `dispatch`.
    if (method !== "GET") throw new Error(`Dispatch ${method} ${path}: HTTP ${res.status}: ${text.slice(0, 300)}`);
    console.error(`dispatch: token read refused (HTTP ${res.status}: ${text.slice(0, 160)}); reading with the dispatch command from now on, writing with the token`);
    readsViaCli = true;
  }
  const args = ["api", "--path", path];
  if (method !== "GET") args.push("--method", method, "--body-file", "-");
  const r = await runCli(args, body === undefined ? undefined : JSON.stringify(body));
  if (r.code !== 0) throw new Error(`dispatch api ${method} ${path}: ${(r.out + r.err).trim().slice(0, 300)}`);
  return parseJSON(r.out) as T;
}

export async function inbox(): Promise<Ask[]> {
  const rows = await api<Ask[]>("GET", "/api/v1/inbox?assignee=me");
  return rows.filter((r) => r.waiting_on === "human");
}

export async function readAsk(id: string): Promise<Ask> {
  return api<Ask>("GET", `/api/v1/asks/${id}`);
}

export async function versionText(artifactId: string, version: number): Promise<string> {
  const v = await api<{ markdown?: string; content?: string } | null>("GET", `/api/v1/artifacts/${artifactId}/versions/${version}`);
  return v?.markdown ?? v?.content ?? "";
}

// A question ask: selected option labels and/or the person's words.
export async function answer(ask: Ask, selected: string[], text: string | null, actor?: unknown) {
  const body: Record<string, unknown> = { selected, text, expected_edited_at: ask.edited_at };
  if (actor) body.actor = actor;
  if (MODE === "cli") {
    // `dispatch api` sends writes that have a named command through that command's checks.
    const args = ["answer", "--ask", ask.id, "--edited-at", ask.edited_at ?? "null"];
    for (const s of selected) args.push("--option", s);
    if (text) args.push("--text-file", "-");
    const r = await runCli(args, text ?? undefined);
    if (r.code !== 0) throw new Error(`dispatch answer: ${(r.out + r.err).trim().slice(0, 300)}`);
    return { ok: true, cli: r.out.trim().slice(0, 300) };
  }
  return api("POST", `/api/v1/asks/${ask.id}/answer`, body);
}

// An approval ask: a review of the exact version the brief described. Dispatch answers the ask and
// reviews every document it names; a moved version is 409 REVIEW_VERSION_MOVED and writes nothing.
export async function review(ask: Ask, state: "approved" | "changes_requested", reason: string | null) {
  const a = ask.approval!;
  const body: Record<string, unknown> = { state };
  if (reason) body.reason = reason;
  return api("POST", `/api/v1/artifacts/${a.artifact_id}/versions/${a.requested_version}/reviews`, body);
}

export async function decline(ask: Ask, note: string | null) {
  return api("POST", `/api/v1/asks/${ask.id}/decline`, note ? { note } : {});
}
