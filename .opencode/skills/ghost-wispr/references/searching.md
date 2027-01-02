# Search the past meetings

Find what people said in a meeting that is over.

## Search strategy

Transcripts are spoken language, not written text. People say "we gotta ship this" not "deployment timeline." Search for how things are *said*, not how they'd be *written*. Names, technical terms, and unique phrases are the highest-signal search terms.

### Which search to use

- **Semantic search** (`/api/search/semantic`): Start here for topical or conceptual queries — "what did we discuss about the craft fair" or "the conversation about leasing the van." Finds related concepts even without exact word matches. Accepts a `limit` parameter (default 10).
- **Keyword search** (`/api/search`): Use for specific phrases, names, or technical terms — "Rafferty said something about plywood" or exact quotes. Supports `speaker` and `preset` filtering that semantic search does not.
- **Context window** (`/api/sessions/{id}/context`): After finding a match, expand to get the surrounding conversation (default 5 minutes, configurable via `seconds` param).

### Recommended workflow

1. Try semantic search first for the concept
2. If 501 (no embeddings configured) or empty results, fall back to keyword search
3. Try 2-3 keyword variations — think spoken forms, synonyms, technical jargon, and casual equivalents. If the user describes something conceptually ("keeping a guitar in tune in damp weather"), also try the technical term ("hygrometer"). If they use jargon, also try the plain-English version.
4. Narrow with `date_from`/`date_to` if you know roughly when
5. Narrow with `speaker=NAME` if you know who said it
6. Once you find the session, use the context endpoint to get the full discussion

### Pattern-specific workflow

- **Exact notes / exact quote / named person**: Do **keyword search first**, not just semantic. Search the person's name plus the concept (`Tamsin varnish`, `Rafferty drying rack`, `Odile craft fair`). Before concluding, verify the transcript actually contains the target phrase or recommendation.
- **Verification for exact-notes lookups**: Do not summarize from a plausible session title or fuzzy match alone. Quote the matching transcript line (or refined/canonical transcript snippet) first, then explain it.
- **Named person + exact concept**: Treat speaker filters as optional refinement, not ground truth. Speaker metadata can be missing or wrong. First find the session that matches the **conceptual condition** (`counts as dry` + `still tacky`, `book the wind tunnel`, `leave the reels under load`), then use speaker hints only if they help confirm the source.
- **Day audit / "what decisions happened on DATE"**: Start with `GET /api/sessions?date=YYYY-MM-DD`, then prioritize longer sessions and use search to narrow. This is a bounded review task, not a single-hit lookup.
- **Empty `segments` on session detail**: `GET /api/sessions/{id}` can still be useful even when `segments` is empty. Check `session.refined_transcript` and `session.canonical_transcript` before giving up.

### Common pitfalls

- **Too-specific compounds**: `tension+schedule` matches almost nothing. Start with just `tension` or `stretch`.
- **Written vs. spoken**: People say "gonna" not "going to", "standup" not "daily synchronization meeting."
- **Single words too broad**: `meeting` alone returns everything. Pair with date or speaker filters.
- **Give up too early**: Try at least 3 keyword variations before concluding something isn't there.
- **Only trying one register**: If you're searching for a concept, try both the casual way someone would say it AND the technical term. A conversation about "a guitar going flat in the rain" will match on "hygrometer" — and vice versa.
- **Semantic search returning empty**: This is normal for some topics even when embeddings are configured. It doesn't mean the conversation doesn't exist — just switch to keyword search.
- **Trusting the first plausible hit**: If the prompt asks for exact notes from a specific person, confirm the right speaker or exact phrase is present before summarizing.
- **Over-filtering by speaker**: Speaker names and speaker IDs are not always populated. If a speaker filter removes the strongest conceptual hit, inspect the hit anyway.
- **Relying only on `segments`**: Some sessions have useful canonical/refined transcript text even when segment arrays are empty.

## Requests

### Find a past conversation

```bash
# Step 1: Try semantic search for the concept
curl -s "$GHOST_WISPR_HOST/api/search/semantic?q=discussion+about+leasing+the+delivery+van" | jq

# Step 2: If 501 or poor results, try keyword variations
curl -s "$GHOST_WISPR_HOST/api/search?q=lease" | jq
curl -s "$GHOST_WISPR_HOST/api/search?q=hiring+the+van" | jq
curl -s "$GHOST_WISPR_HOST/api/search?q=renting+a+van" | jq

# Step 3: Narrow by date, preset, or speaker
curl -s "$GHOST_WISPR_HOST/api/search?q=lease&date_from=2025-05-01T00:00:00Z&speaker=Odile" | jq

# Step 4: Get context around the match
curl -s "$GHOST_WISPR_HOST/api/sessions/{id}/context?q=lease&seconds=300" | jq
```

### Find exact notes about a precise rule or condition

```bash
# Start with the precise condition, not just the person's name
curl -s "$GHOST_WISPR_HOST/api/search?q=frame+counts+as+dry+still+tacky" | jq
curl -s "$GHOST_WISPR_HOST/api/search?q=dry+still+tacky" | jq
curl -s "$GHOST_WISPR_HOST/api/search?q=tacky" | jq

# Only then add person-specific refinements if needed
curl -s "$GHOST_WISPR_HOST/api/search?q=Tamsin+dry" | jq

# Verify the strongest conceptual hit directly
curl -s "$GHOST_WISPR_HOST/api/sessions/{id}" | jq '{title: .session.title, refined: .session.refined_transcript, canonical: .session.canonical_transcript}'
```

### Get context around a mention

```bash
# 5 minutes of conversation around a match
curl -s "$GHOST_WISPR_HOST/api/sessions/{id}/context?q=wind+tunnel&seconds=300" | jq
```

### What did a specific person say?

```bash
# Filter search results by speaker name or index
curl -s "$GHOST_WISPR_HOST/api/search?q=kettle&speaker=Rafferty" | jq

# Get one speaker's segments from a session
curl -s "$GHOST_WISPR_HOST/api/sessions/{id}/segments?speaker=Rafferty" | jq
```

### Audit one day for decisions or action items

```bash
# Step 1: List all sessions for the day
curl -s "$GHOST_WISPR_HOST/api/sessions?date=2025-05-19" | jq '[.[] | {id, started_at, ended_at, duration_seconds}]'

# Step 2: Search within the same day for names and decision terms
curl -s "$GHOST_WISPR_HOST/api/search?q=Odile&date_from=2025-05-19T00:00:00Z&date_to=2025-05-20T00:00:00Z" | jq
curl -s "$GHOST_WISPR_HOST/api/search?q=decision&date_from=2025-05-19T00:00:00Z&date_to=2025-05-20T00:00:00Z" | jq

# Step 3: Inspect promising sessions directly
curl -s "$GHOST_WISPR_HOST/api/sessions/{id}" | jq '{title: .session.title, refined: .session.refined_transcript, canonical: .session.canonical_transcript, segment_count: (.segments | length)}'
```
