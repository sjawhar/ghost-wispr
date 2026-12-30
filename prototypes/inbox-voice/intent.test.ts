// bun test prototypes/inbox-voice/intent.test.ts
import { expect, test } from "bun:test";
import { claimsPost } from "./intent.ts";

const labels = ["Cut the hosted query service", "Keep it one more quarter", "Yes", "No"];

test("a reply that says a decision was made or posted is a claim", () => {
  for (const s of [
    // the reply heard on sami-devbox at 17:4x Z on 2026-12-30, when nothing was queued
    "You've approved option 2: Cut the hosted query service.",
    "You have chosen to cut the hosted query service.",
    "I've sent your answer.",
    "I'll approve it now.",
    "I'm sending that.",
    "Your answer was posted.",
    "Option 2 has been selected.",
    "It's been sent.",
    "Approved.",
    "Done, sent.",
    "You approved option 1.",
    "You've approved.",
    "Got it, I've gone ahead and approved it.",
  ]) expect([s, claimsPost(s, labels)]).toEqual([s, true]);
});

test("facts from the record, questions and refusals are not claims", () => {
  for (const s of [
    "You approved version 17 last week; this asks for version 18.",
    "You've approved version 16 before.",
    "Kim approved the spec in the thread.",
    "Nothing has been posted for this ask.",
    "I can't post anything. Say an option to decide it.",
    "You haven't approved it yet.",
    "If you choose option 2, the hosted query service goes away.",
    "The agent recommends option 2, cutting the hosted query service.",
    "It asks whether to cut the hosted query service or keep it one more quarter.",
    "I'd pick option 2, but it is your call.",
    "Your answer is not sent until you say yes.",
  ]) expect([s, claimsPost(s, labels)]).toEqual([s, false]);
});
