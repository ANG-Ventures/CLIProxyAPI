# contentalias (fork-only)

The content-alias layer is a fork patch: upstream syncs never fix or guard it.

## Performance invariants

`Prepare` does all per-request work (map decode, alias allocation, schema compile,
text encode, edit apply, `json.Valid`) on a private copy of `map.json` read WITHOUT
the store lock: `save` replaces the file by atomic rename, so an unlocked read sees
one whole map. A request that adds nothing to the map (the warm steady state)
returns without taking the lock: the map only grows, so every alias it used stays
valid and the request is ordered at its snapshot. A request that changes the map
takes the `map/lock` flock only to commit: re-read, compare with its snapshot,
`save`. A stale snapshot (another request committed first) redoes the work on the
new map, lock-free, up to 3 times, then once under the lock. `Open` reads without
the flock too. `Session.mu` guards only the lock-wait counter (t_1f4b978a).

Incidents: t_129cf1ac, a quadratic `encodeText` under the old whole-Prepare lock
(3.4-5.6 s holds on a 444 KB prompt, units serialized for over an hour); t_1f4b978a,
the lock itself: 30 concurrent turns on dpx-25 queued to prepare p90 1449 ms vs
261 ms at 5 (lock wait p90 1399 ms).

Budgets, enforced in `go test ./internal/contentalias` (dpx-gates via lab_gate's
`alias_proofs` arm):

- Commit hold (`TestPrepareLockHoldBudget`) on synthetic 50/200/450 KB bodies
  generated in-test (`synthetic_fixture_test.go`: 60 tools, 60 messages, a manifest
  word and a codec literal every 2 KB): the cold Prepare commits once (< 40 ms
  hold), and warm Prepares take no hold.
- Warm Prepares never wait for the lock (`TestWarmPrepareDoesNotWaitForStoreLock`):
  30 complete while another fd holds the flock; a map-changing Prepare still waits.
- 30 goroutines (`TestPrepareP90FlatAt30Goroutines`): Open+Prepare p90 <= 2x the
  p90 of the same work by 30 goroutines with no store and no lock, same run (the
  reference absorbs host cores, SMT and load; a shared lock puts the 30th caller
  ~30 solo latencies back). Measured on ACE-AI: 0.96-1.46x; an in-process mutex
  around Prepare ~2.6x+.
- Concurrent map changes all persist (`TestConcurrentMapChangesAllPersist`).
- N=16 warm callers (`TestPreparePerformanceUnderParallelCallers`): zero holds; the
  best of 7 solo Prepares costs <= 5x the thread CPU of 8 `json.Valid` passes over
  the same body, and spends < 40 ms blocked (wall minus thread CPU minus runqueue
  wait, `/proc/thread-self/schedstat`: sleep, I/O).
- 1x/4x/16x scaling (`TestPrepareScalesLinearly`), each axis alone (system text, tool catalog, message
  history) through Prepare, and text through both decode paths (`RestoreJSON`,
  the SSE `Stream`): 16x/1x <= 64 (linear ~16, quadratic ~256).

Mutation check: `python3 scripts/dpx/contentalias_lockhold_mutants.py` re-introduces
eight members of the class (unanchored encode scan, 50 ms sleep in the commit, a
process-wide mutex around Prepare, `Open` re-taking the flock, quadratic tool walk,
linear symbol-allocation scan, quadratic JSON decode, SSE history rescan) and exits
1 if any stays green. Run it on CI or ACE-AI; fleet hosts deny local `go test`.

## History-only tool names (t_ca4ca1e2, t_63ed650a)

A transcript `tool_use.name` or `tool_reference.tool_name` can name a tool that
is absent from this request's `tools[]`: a tool the model hallucinated and the
caller answered "does not exist", a deferred or tool_search-loaded tool, or a
toolset that changed between turns. The transcript travels with every retry, so
refusing such a request kills the session on every seat.

Contract (option (a), name-only alias): `historyToolAlias` returns the stored
alias when the name is a declared tool. Otherwise it returns
`symbol(binding, "t", name)`, the same deterministic alias the name would get if
it were declared. The alias depends only on the binding and the name, so the
model sees one consistent alias across turns, and a later declaration of that
tool keeps it. The name goes into `Symbols` only. It is not added to `Tools`,
`RequestMap.allowed` or `reverse`, so a response `tool_use` or
`tool_reference` that names it is still refused with `unknown_tool`: the tool
was never offered, and the model cannot call it. Pass-through (option (b)) was
rejected because it would put a raw tool name on the wire.

`history_tool` remains only for shapes no alias can serve: an empty name, and
a name already shaped `dpx_v1_*` (a wire alias echoed back as a plain name).
A refused request leaves the persisted map unchanged. Tests:
`history_unknown_tool_test.go`.

## Tool and property aliases in response prose (t_9d7b44d4)

The model sees tools[] only as aliases, so when it writes a preamble before a
tool call ("I'll call `dpx_v1_t_grain_chalk` with dpx_v1_p_mocha_fjord set to
hello") the visible text carries a tool or property symbol. The strict prose
decode (`decodeToken`, both the SSE `Stream` and `RestoreJSON`) used to accept
only word and literal symbols, so such a turn failed `unknown_prose_symbol` even
though every token in it was in this session's map (dtlr, claude-opus-5-6 on CLI
2.1.290: 4 of 8 tool turns, 2026-12-21). `proseOriginal` now restores a tool
symbol to the caller's tool name and a property symbol to its key. A token shaped
like a symbol that the map does not hold is still refused. A key may be any JSON
string, NUL included: `propertyID` keeps tool, path and key apart, and a
stored original that does not split into those three is refused too. Tests:
`prose_tool_symbol_test.go`, `property_key_nul_test.go`.

The caller then replays the restored text as history, so the way out has the
inverse (`prose_replay.go`), for assistant messages only:

1. Exact replay. The store remembers, per restored text block, where a tool or
   property symbol stood, keyed by a hash of (binding, origin, restored text). A
   matching assistant text gets exactly those symbols back: upstream reads the
   bytes it wrote and the cached prefix holds. A property key is often a common
   word (`text`), so nothing else ever re-encodes one. A block in which upstream
   itself wrote a declared tool name raw is remembered too, so it stays raw.

   The origin tells blocks apart that restore to the same text from different
   symbols (a key two tools declare; a tool name raw in one block and aliased in
   the other). It is the id of the next `tool_use` in the message, or, for a text
   with none after it, a hash of the texts and tool ids of the conversation before
   it. Two blocks with the same text and origin but different symbols (two answers
   to one request, no tool call) are ambiguous: neither mapping is used and rule 2
   applies.
2. No match (another store wrote the turn, the entry was evicted, the client cut
   or edited the text or, for a text with no tool call after it, the conversation
   before it): each whole word run (letters, digits, `_`, `-`) that is a
   tool name in this request's `tools[]` becomes its alias. Property keys go out
   as the caller sent them.

The memory is least-recently-used and bounded (`replayBudget`: 131,072 blocks
plus spans). It is written to `replay.log` beside `map.json`, one line per new
block (key hash, offsets, aliases; no text), and read back when a process first
opens the store, so a restart that keeps the store and binding replays the same
bytes. A unit that mints a new binding when it starts gains nothing from it: its
old blocks have other keys. The log is not part of `map.json`, because a warm
Prepare decodes that file whole and must not commit to it. It takes no store lock
and no fsync, it is rewritten once it holds twice the budget, and one process
writes it at a time; a lost or damaged line only sends that block to rule 2.

Rule 2 stays needed with the log: no record exists for a turn this store never
sent (a session that moved here, an edited or cut text), and an ambiguous block
has two. User, system and tool_result
text is unchanged: a declared tool name there reaches upstream as written, as it
always has. Tests: `prose_replay_test.go`.

## Near-copied tool aliases (t_7bd8c9b9)

The model mis-copies a `dpx_v1_t_<24 hex>` tool alias in about 0.16% of tool
calls (10 of 6,347, 2026-10-25..27; a 2-hex slip, or a tail rewritten as a
word such as `...648c7seed`). A response `tool_use` whose name is alias-shaped
(any name starting with the `dpx_v1_` codec prefix, `aliasShapedToolName`) but
not declared by this request now leaves DPX as
`unknown_tool_N` with input `{}`, on both the SSE `Stream` and `RestoreJSON`.
Before, it was a hard `unknown_tool` that failed the whole turn. The caller
answers with its own unknown-tool error, which lists its tools, and the model
re-calls. There is no nearest-neighbour repair, because a guess could run the
wrong tool.

The marker is a plain tool-name token (no parentheses), because the caller
stores it in history and a non-DPX fallback hop sends that history raw. It has
no `dpx_v1_` token, so the next request aliases it as a history-only name (see
above). It does not refuse with `history_tool`, and it stays non-callable.

The net is the whole `dpx_v1_` namespace, not `strayClassPattern`: a caller can
never declare a `dpx_v1_` tool (`reserved_tool`), so an undeclared one is always
a mangled alias. Narrower shapes missed live slips: `dpx_v1_dpx_v1_t_acorn_brick`
(prefix doubled, 2026-10-29, t_8621d5da) and `dpx_v1_stork_couch_placeholder`
for `dpx_v1_t_stork_couch` (class letter dropped, word tail added, 2026-10-30,
t_388a6308).

A name that is not alias-shaped (for example a raw `Bash`) is still a hard
`unknown_tool`. The model only sees aliases, so a raw name is a different fault
and should stay loud. Tests: `tool_alias_near_copy_test.go`,
`tool_alias_doubled_prefix_test.go`, `tool_alias_codec_prefix_test.go`. Mutation
check: `python3 scripts/dpx/contentalias_tool_marker_mutants.py` (7 mutants).

## Map v3: word-pair tool aliases (t_551a4f33)

Binding `version: v3` spells a tool alias the way v2 spells a property alias:
`dpx_v1_t_<word>_<word>`, two 5-letter words from `aliasWords`
(`toolalias.go`). Any two distinct word-pair aliases are at least 3 edits apart
(Hamming and Levenshtein), proved over all 145^2 = 21,025 aliases by
`TestV3AllWordPairsPairwiseDistance`, so a 1-2 character slip never names
another declared tool and falls to the `unknown_tool_N` marker above. The tail
is a closed word, so there is no open hex run for the model to finish as
English. Property aliases are unchanged from v2. The `dpx_v1_` prefix stays
(codec namespace, `strayClassPattern`, the marker net). v1 and v2 maps still
load with their 24-hex tool aliases; a v2 store does not open under a v3
binding, and the reverse.

Allocation is probe 0 of `toolSymbol(binding, name, k)` unless another tool
holds it, persisted in the map, so an alias never moves within a session. A
history-only name (section above) is allocated the same way and stays
non-callable.

Prompt cache: switching a unit to v3 changes every tool name once, so the first
request per session after the unit restarts misses the cached tool block. A unit
restart already mints a new session (new binding, every alias changes), so v3
adds no miss beyond the restart that deploys it. Steady state, a v3 alias is
20 bytes against 33: the 60-tool synthetic catalog's tool block is 780 bytes
smaller (`TestV3ToolPromptCost`). Roll it per unit with the row's
`alias_version: v3` (claude-dpx `studio/dpx_unit.py`, `ALIAS_VERSIONS`).

Tests: `tool_alias_v3_test.go`; `DPX_LIVE_MAPS=<dir> go test -run
TestV3ToolMinPairwiseDistance ./internal/contentalias` re-prepares every live
tool set under a v3 binding. The package suite runs on v3 by default
(`DPX_TEST_MAP_VERSION=v1|v2` re-runs it on an older version).

## Raw tool names (t_d95416af)

`dpx-content-alias.raw-tool-names: [dtlx]` turns the tool-name and property-key
slots off for the requests of the listed lanes (`Session.RawToolNames`,
`toolnames.go`). Absent or empty, every lane aliases names as described above.
The model then reads the names its prompt uses: with aliases only, Sonnet 5.6
answered "I don't have a tool named `echo_probe`" on dtlr in 5 of 12 turns and
in none on btpr (t_8de31998).

Off for a request means:

- `tools[]`, `tool_choice`, `tool_use`, `tool_reference` and schema keys go out as
  the caller sent them, and come back as the model wrote them. No tool or property
  symbol enters the map. `reserved_tool` still refuses a declared `dpx_v1_*` name.
- System, message and tool_result text, tool and schema `description`/`title`,
  and `tool_use` input values are aliased and restored as before. A manifest word
  inside a tool name or key goes out as written.
- Schemas are not compiled, so a schema the alias layer refuses
  (`unsupported_schema`, `ambiguous_schema`, ...) is served.

The switch can flip under a live map or transcript. The map only keeps its
entries. A `dpx_v1_t_*` name in replayed history goes out as sent instead of
being refused (`history_tool`); if the model copies it, prose passes it through and a call
becomes `unknown_tool_N`, which the caller answers with its tool list. Turning
the switch back on uses the stored aliases again. Each flip misses the prompt
cache once per session, because `tools[]` changes. Tests: `toolnames_test.go`,
`dpx_alias_raw_names_test.go` (the recorded btpr request).
