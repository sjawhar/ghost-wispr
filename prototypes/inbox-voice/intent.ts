// Fixed verbs for the Inbox voice prototype (INFRA-10431). The words Sami says pick a verb and,
// for a decision, an option of the current ask. Keys (ask ids, labels, versions) always come from
// the Dispatch record, never from what was heard.
import type { Ask } from "./dispatch.ts";

export type Intent =
  | { kind: "confirm" }
  | { kind: "cancel" }
  | { kind: "undo" }
  | { kind: "next" }
  | { kind: "back" }
  | { kind: "repeat" }
  | { kind: "full" }
  | { kind: "count" }
  | { kind: "stop" }
  | { kind: "later" }
  | { kind: "choose"; label: string; text: string | null }
  | { kind: "approve" }
  | { kind: "changes"; reason: string | null }
  | { kind: "decline"; note: string | null }
  | { kind: "reply"; text: string }
  | { kind: "which" }
  | { kind: "question"; text: string };

export function norm(s: string): string {
  return s.toLowerCase().replace(/[’']/g, "").replace(/[^a-z0-9 ]+/g, " ").replace(/\s+/g, " ").trim();
}

const YES_WORDS = ["yes", "yeah", "yep", "yup", "yes please", "confirm", "confirmed", "send", "send it",
  "do it", "go", "go ahead", "correct", "right", "thats right", "yes send it", "yes send", "affirmative", "sure"];
const YES: Record<string, true> = Object.fromEntries(YES_WORDS.map((w) => [w, true]));
const NO: Record<string, true> = Object.fromEntries(["no", "nope", "cancel", "dont", "do not", "stop", "wait", "no cancel", "never mind", "nevermind"].map((w) => [w, true]));
const ORD: Record<string, number> = { one: 0, first: 0, "1": 0, two: 1, second: 1, "2": 1, to: 1, too: 1,
  three: 2, third: 2, "3": 2, four: 3, fourth: 3, "4": 3, five: 4, fifth: 4, "5": 4 };

function cleanLabel(l: string) {
  return norm(l.replace(/\(recommended\)/i, ""));
}

export function recommended(ask: Ask, hinted?: string | null): string | null {
  const r = ask.options.find((o) => /\(recommended\)/i.test(o.label));
  if (r) return r.label;
  if (hinted && ask.options.some((o) => o.label === hinted)) return hinted;
  return null;
}

// Parses one finished utterance. `confirming` is true while a read-back waits for a yes.
export function parse(raw: string, ask: Ask | null, confirming: boolean, hinted: string | null): Intent {
  const t = norm(raw);
  if (!t) return { kind: "cancel" };
  if (confirming) {
    if (YES[t]) return { kind: "confirm" };
    if (NO[t]) return { kind: "cancel" };
  }
  if (/^(undo|take it back|undo that|cancel that|unsend)$/.test(t)) return { kind: "undo" };
  if (/^(next|skip|skip it|next one|move on|pass)$/.test(t)) return { kind: "next" };
  if (/^(back|go back|previous|previous one|last one)$/.test(t)) return { kind: "back" };
  if (/^(repeat|again|say that again|what|sorry|come again|repeat that)$/.test(t)) return { kind: "repeat" };
  if (/^(read it all|read the whole thing|read all of it|full text|read it|read the question|details)$/.test(t)) return { kind: "full" };
  if (/^(how many|how many left|how many are left|count)$/.test(t)) return { kind: "count" };
  if (/^(stop|pause|be quiet|quiet|hold on)$/.test(t)) return { kind: "stop" };
  if (/^(later|snooze|snooze it|come back to it|come back to this|not now)$/.test(t)) return { kind: "later" };
  if (!ask) return { kind: "question", text: raw };

  let m: RegExpMatchArray | null;
  if ((m = t.match(/^decline(?: it)?(?: (?:because|saying|with) (.+))?$/))) return { kind: "decline", note: m[1] ? raw.replace(/^.*?(because|saying|with)\s+/i, "") : null };
  if ((m = t.match(/^(?:reply|answer|tell them|respond|say)\b (.+)$/))) return { kind: "reply", text: raw.replace(/^\s*(reply|answer|tell them|respond|say)[,:]?\s*/i, "") };

  if (ask.kind === "approval") {
    if (/^(approve|approved|approve it|yes|yes approve|ship it|lgtm|looks good|approve both|yes approve it)$/.test(t)) return { kind: "approve" };
    if ((m = t.match(/^(?:request changes|changes|reject|no)\b(.*)$/))) {
      const reason = raw.replace(/^\s*(request changes|changes|reject|no)[,.:]?\s*(because\s+)?/i, "").trim();
      return { kind: "changes", reason: reason || null };
    }
    return { kind: "question", text: raw };
  }

  // Question asks: an option by its label, by its place, or the recommendation.
  if (/^(go with (the|your|its) recommendation|recommended|the recommended one|do what it recommends|take the recommendation)$/.test(t)) {
    const r = recommended(ask, hinted);
    if (r) return { kind: "choose", label: r, text: null };
  }
  if ((m = t.match(/^(?:option|number|choice) (\w+)$|^(?:the )?(\w+) (?:one|option)$/))) {
    const i = ORD[m[1] ?? m[2]];
    if (i !== undefined && ask.options[i]) return { kind: "choose", label: ask.options[i].label, text: null };
  }
  // Exact label, or a label followed by more words (the words become the answer's text).
  const labels = ask.options.map((o) => ({ label: o.label, n: cleanLabel(o.label) })).sort((a, b) => b.n.length - a.n.length);
  for (const { label, n } of labels) {
    if (!n) continue;
    if (t === n) return { kind: "choose", label, text: null };
    if (t.startsWith(n + " ") && t.split(" ").length - n.split(" ").length >= 3) return { kind: "choose", label, text: raw };
  }
  // A bare yes picks the option that means yes, else the recommendation.
  if (YES[t]) {
    const y = ask.options.find((o) => /^(yes|approve|approved|done|grant|granted|send|merge it|open)\b/i.test(o.label));
    if (y) return { kind: "choose", label: y.label, text: null };
    const r = recommended(ask, hinted);
    if (r) return { kind: "choose", label: r, text: null };
  }
  if (/^(no|nope)$/.test(t)) {
    const n = ask.options.find((o) => /^(no|do not|dont|hold|wait|not now|neither|cant)\b/i.test(o.label));
    if (n) return { kind: "choose", label: n.label, text: null };
  }
  // A bare yes or no that maps to no option: ask which, without the model.
  if (YES[t] || /^(no|nope)$/.test(t)) return { kind: "which" };
  return { kind: "question", text: raw };
}

// Whether a spoken reply says a decision was made or posted, or that the assistant will make it:
// "You've approved option 2", "I've sent your answer", "Your answer was posted", "I'll approve it",
// "Approved.". A fact from the record in the simple past ("You approved version 17 last week") or
// with a version ("You've approved version 16 before") is not such a claim. `labels` are the ask's
// option labels as read back.
const DONE = "(?:approved|sent|posted|answered|declined|chosen|chose|selected|submitted|confirmed|picked|recorded|rejected|accepted|queued|requested changes)";
const ACT = "(?:approv(?:e|ed|es|ing)|send(?:s|ing)?|sent|post(?:s|ed|ing)?|answer(?:s|ed|ing)?|declin(?:e|ed|es|ing)|choos(?:e|es|ing)|chose|chosen|select(?:s|ed|ing)?|submit(?:s|ted|ting)?|confirm(?:s|ed|ing)?|pick(?:s|ed|ing)?|record(?:s|ed|ing)?|reject(?:s|ed|ing)?|accept(?:s|ed|ing)?|queue(?:s|d)?|queuing)";
const ADV = "(?:(?:just|now|already|successfully|gone ahead and|go ahead and|went ahead and) )*";

export function claimsPost(text: string, labels: string[] = []): boolean {
  const t = norm(text);
  if (!t) return false;
  const esc = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const named = labels.map(cleanLabel).filter((l) => l.length >= 2).map(esc);
  // The decision itself: an option, his answer, a label. "it"/"that" only after a perfect tense.
  const decision = ["option \\w+", "(?:your|the|his|samis) (?:answer|choice|decision|reply|approval|vote|review|response|selection)", ...named];
  const STRONG = `(?:${decision.join("|")})`;
  const ANY = `(?:${[...decision, "it", "that", "this", "them"].join("|")})`;
  return [
    // the assistant acting: "I've approved it", "I'll send that", "I'm sending", "we've posted"
    new RegExp(`\\b(?:i|ive|i have|ill|i will|im|i am|we|weve|we have|well|we will)\\s+${ADV}${ACT}\\b`),
    // his decision as done, in the perfect: "you've approved option 2", "you have chosen it", "you've approved."
    new RegExp(`\\b(?:youve|you have)\\s+${ADV}${DONE}\\b(?:.*\\b${ANY}\\b|\\s*$)`),
    // the same in the simple past, naming the decision: "you approved option 2"
    new RegExp(`\\byou\\s+${ADV}${DONE}\\s+(?:\\w+\\s+){0,2}${STRONG}\\b`),
    // as a passive: "your answer was posted", "option 2 has been selected", "it's been sent"
    new RegExp(`\\b${STRONG}\\s+(?:has|have|is|are|was|were)\\s+(?:been\\s+)?${ADV}${DONE}\\b`),
    new RegExp(`\\b(?:it|that|this|its|thats)\\s+(?:has been|have been|is now|been|now)\\s+${ADV}${DONE}\\b`),
    // a bare verdict: "Approved.", "Done, sent."
    /^(?:(?:done|okay|ok|got it)\s+)?(?:approved|sent|posted|answered|declined|submitted|done)$/,
  ].some((r) => r.test(t));
}
