# Usage sidecar, billing export, and native usage hook

Detailed design reference extracted from [docs/ARCHITECTURE.md](../ARCHITECTURE.md).

### The usage sidecar: one metadata row per response id

The adapter hands the selected route to the shim in
`CCMORPH_MODEL_ROUTE` (it needs the spec anyway to prepare a newly picked
model). A shim holding that spec writes one metadata-only row for every
`/v1/messages` response it relays, at

```
${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/<YYYY-MM-DD>/<sha256(response_id)>.json
${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/<YYYY-MM-DD>.jsonl
${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/<YYYY-MM-DD>.jsonl.idx
```

Live rows use the day folder; a closed UTC day older than yesterday is compacted
into JSONL, one byte-identical row per line in original filename order. Its
hash-bound `.idx` keeps each original filename and modification time, so spill
names and incremental spend cursors survive. During replacement it also keeps
one `previous` index; a reader uses the generation matching the JSONL digest,
so a process killed between the two renames still has a readable archive. Every reader merges the archive
with any recreated day folder; a later file replaces its archived filename only
when it carries the same response and turn. A conflicting identity keeps both
rows, the archived one under a spill-style name. A multiline receipt, which
readers count but one archive line cannot hold, stays in its folder. A row no
reader counts (zero bytes, truncated, not one JSON object) is moved to
`ccmorph/usage-dropped/<day>/<mtime_ns>-<name>` with one stderr line, so the
day can close and its bytes stay as the record. A failed verification leaves
the source files untouched.
Compaction uses the existing store lock, writes atomically, and re-reads
and verifies the full content, row count and response/turn identities before
removing any source file. Multiply-linked receipts remain in their folder,
preserving inode identity. A quota call compacts at most one closed
day, held to a statusline's budget: a day folder over 2000 entries or 2 MiB of
receipts, or an archive and index over 2 MiB, is left whole after reading at
most that much, and no step starts after half a second.
`ccmorph-core usage-compact` drains the backlog and those larger days. A report refuses a busy
store with a plain error rather than printing a partial total. No daemon is added.
Every store read opens a receipt or archive without waiting on the open and
refuses anything but a regular file, so a FIFO or device left under a
receipt's name is named, never waited on. A receipt still there that a run
cannot read is skipped and named by quota, the report and the export alike,
and each still totals every other receipt, so the three agree: the report
goes on; quota carries that total beside its reason and fails the run; the
export writes nothing over the export already there and fails the run. A
receipt gone between listing and read is the store's own relocation, which
all three skip. A response held under both a flat name and a day folder's
counts once in every reader, by the day folder's copy.

The row is initially written in the day folder of the row's own UTC stamp, so a response id quoted in a Claude
Code transcript joins to what that turn
cost by computing that filename directly. The day folders are an index a
time-window read uses: it opens only the folders its window touches — a row
never sits in a folder before its stamp's day — plus any rows a pre-shard
build still holds flat at the top level.
If a gateway recycles an id, the
earlier row is never overwritten: when that file already holds a row with a
different `turn_id` (or one that cannot be parsed), the later turn is written
to `<sha256(response_id)>.<16-hex spill key>.json` instead, and a consumer that
needs every turn for an id reads the day folders, archives and flat store,
matching the `response_id` field. The spill key hashes `response_id.turn_id`.
If that name too holds another turn's row, the later turn takes the first free
spill keyed by `response_id.turn_id.N`, N = 1–3; a write only takes a name that
is free or already holds its own turn's row — the claim is a hardlink where the
filesystem has them and an exclusive create where it does not, atomic either
way — so a turn whose every name is taken loses its own row rather than destroy
one **[test]**.
Rewrites of the same record (the usage updates and `message_stop`) share its
`turn_id` and keep their file. `turn_id` is a random per-turn token, not the
`timestamp`, because separate turns can carry the same microsecond timestamp
and a timestamp was therefore not a usable ownership key. Rows written before
`turn_id` existed carry no token and stay readable:

```
{schema: 1, response_id, turn_id, route_id, profile, requested_model, task, session?, parent?, attempt,
 served_model, retries, masked?, response_model, timestamp, usage, complete}
```

`masked` is present only when secret masking replaced something: the number of distinct
values masked in that request, by kind (`{"API_KEY":1,"PASSWORD":2}`). Each request
carries the whole history, so it counts what that request kept back, not new finds
**[test]**.

`task` and `attempt` are the task tags below (`null`, `1` when a launch set none).
`session` is Claude Code's own session id, from the `x-claude-code-session-id` request
header (the usage hook reads `sessionId` from the transcript line), written only when it
matches the task tag's shape (`[A-Za-z0-9._-]{1,64}`) and is not the request's own
key (`x-api-key` or bearer token), and absent otherwise **[test]**. It is an opaque
grouping key, never a credential. `parent` is the launching session's id, subject to
the same validation and key exclusion, and is absent when unavailable or invalid.
`retries` is how many times the shim re-sent the request before the response this row
describes: up to two transport retries under `--retry-transport`, otherwise the single
unexpected-EOF replay, so `0` when it re-sent nothing **[test]**.

`usage` carries whitelisted numeric buckets only — `input_tokens`,
`output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens`, the nested
`cache_creation` split, and the gateway's own billed `cost` when it reports one as a
number `>= 0` below the shim's `costLimit` (the largest amount a float still holds to
the cent, `2 ** 53 / 100`). `cost` is that billed amount and nothing else: no conversion
and no list price ever enters it. When the upstream bills outside the response (a provider reached directly, such as
DeepSeek's own API) the shim writes its computed amount as `estimated_cost` instead, in the
same US dollars: the four token
classes times the per-million price models.dev lists for the served model under the provider
whose `api` host is the route's upstream host (a class with no listed price is charged at the
input price; context tiers are not applied, so `estimated_cost` is a list price and an
under-estimate on a prompt past a tier). An upstream models.dev does not know gets no
`estimated_cost`. The shim never writes `estimated_cost` from an upstream's response and
never writes `cost` itself, so a reader that sums billed spend never adds an estimate.
The usage hook below writes rows in the same schema and with the same rule: its
rows carry `estimated_cost` at a list price and never `cost`, because a
subscription or long-lived token bills nothing per token.
The host's slice of `api.json` is cached in `prices-<host>.json` beside the receipts and
refreshed after a day. A billed cost is never replaced, and rows written before this existed
are not recomputed; rows written by builds that carried #34 before `estimated_cost` existed
hold that computed amount in `cost`, and nothing marks them as estimates. A string (`service_tier`), an unknown key or
a bool never enters the file, and neither does a prompt, a header or a credential
**[test]**; session identifiers are limited to `session` and `parent` above. `route_id` is a domain-separated digest
of the profile and the adapter's route identity; that identity is itself a
digest of `upstream + key`, so it, the key, its hash, the rendered config path
and the token are never written anywhere in the row.

**Task tags.** A launch through the adapter may carry `CCMORPH_TASK` (opaque
id, `[A-Za-z0-9._-]{1,64}`) and `CCMORPH_ATTEMPT` (digits). The launcher's
`CLAUDE_CODE_SESSION_ID` supplies `x-ccmorph-parent`; the child does not inherit it.
The launcher turns the
well-formed ones into Claude Code's `ANTHROPIC_CUSTOM_HEADERS` (`x-ccmorph-task`,
`-attempt`) and clears the variables so the session's children never inherit
them; a direct (no-adapter) launch carries none. Because the generated settings
strip every key the launch sets itself (the process environment must win), the
one diagnostics interpreter that answers the launch's other settings-layer
questions also brings back the user's own `env.ANTHROPIC_CUSTOM_HEADERS`, and
the launcher sends their lines in front of the tags, so a tagged launch no
longer drops a header such as a tenant id. After verifying the key the shim tags
the row and drops the internal headers before the upstream. **Task tags never
change the requested model**: the caller picks the model once per task with `--model`,
because a gateway rewrite would also override subagents.
`requested_model` is the exact client ID, `served_model` is the ID sent upstream after
resolution, and `response_model` is the ID reported to the client.

**Explicit profile model map.** An apikey profile may declare a JSON object such as
`model_map={"claude-sonnet-5-5":"gpt-6.1-sol"}` in its `.conf`. The adapter carries only
that profile's map into its native or translator shim. `/v1/messages` and
`/v1/messages/count_tokens` apply one exact lookup before preparing or sending the
model, and its key is the **wire** model ID: the id with the `[1m]` window marker
stripped, which is what the gateway is asked for. In `cli/ops/adapter_start.go`,
`spawnAdapterProcess` strips the marker with `modelid.TrimWindowMarker` before
passing the model to the adapter. A native client's `claude-sonnet-5-5[1m]`
picker row reaches the wire as `claude-sonnet-5-5` because Claude Code normalizes it,
so the launch, preparation and the request all resolve one key. The marker is
ccmorph's own tag, never part of a model id, so a key carrying it names nothing:
reading the profile refuses one with a plain error — at launch, and in the
`ccmorph _env` the adapter reads the map through — instead of running a map that
decides nothing **[test]**. Mapped targets are final: no family substitution or
recursive mapping. Responses keep the requested picker identity, while the usage row
records the gateway target separately. Missing maps and unknown keys retain the
existing resolution behaviour, including the no-downgrade rule for messages.
Unmapped token-count requests keep the pre-map pass-through: no
catalogue lookup, no compatibility preparation, and the next hop authenticates
them, while the per-launch inbound token check remains unconditional. The
opt-in device-id swap and tool-reference repair apply to them as to any count
post; only the model work is skipped.
The map applies to any matching request on that profile, including subagents; it
does not install a default map. Existing RC `tier.*` pins
run earlier in the proxy, so a map sees the pinned ID when a host has one.
Outcomes are appended with `ccmorph-core shim outcome <task>
accepted|rejected|escalated|parked` to `<state>/ccmorph/outcomes.jsonl`
(`{task, outcome, timestamp}`), joined to rows by task.

**Ownership.** The shim owns the write, ccmorph owns the format and retention.
Compaction changes storage only; no retention pruning deletes rows or days.
The consumer — Helm, or anything joining response ids — reads the live rows and
closed-day archives, with their index metadata, and nothing else. Nothing reads them back into a launch, they never
travel to a remote host, and they sit under the XDG *state* root rather than the
profile root because they are derived state: deleting the directory loses no
configuration, no profile and no credential, and the state root keeps containing
only what a launch needs.

**Lifecycle.** An SSE row is written at `message_start`, before the turn can
finish, rewritten on each usage update (`message_delta`) and once more at
`message_stop` — the only event that sets `complete: true`. Writes are atomic
(tmp + rename) at `0600`, so a crash, a truncated stream or a client disconnect
leaves the last known partial row rather than a half-written one, and a sidecar
that cannot write leaves the relayed response byte-identical. A non-stream JSON
message is one complete row.

**Limits.** The response id is the join key; `session` is an optional extra, absent from
rows written before it existed and whenever the client sent no usable session id. A response
whose id never reaches the client cannot be attributed: the shim's own
unexpected-EOF retry consumes an upstream 500 whose body carries no id, so that
call produces no row at all. Capture is off unless the adapter passed the route
spec, so a hand-launched shim writes nothing. Every session that runs through
`ccmorph-core adapter` carries the shim — it is the stable request shim, served inside the adapter's own process (one helper per gateway session; only a translator route adds the `ccmorph-core translator` child, and one tether per adapter watches every child it spawns), interposed
with `--preserve-tool-ids` where the upstream does not recycle ids. A profile
with a `sub`, `token` or `provider` type writes them through its own usage hook
instead (below); `usage_route=direct` and an `apikey` profile on Anthropic's own
host are the paths with no row, and a Remote Control session's traffic is
already recorded by the add-on adapter that relays it, so the hook leaves those
rows alone. Coverage is per launched session, not per profile.

### What the gateway billed: the export and the report

A monitor reading transcripts cannot price gateway-routed traffic itself: the gateway serves
a model the client did not ask for and bills its own price, so the model a transcript names
is not the model that answered and a list price is not what was paid. The receipts above are
the record of what each turn cost, and two readers in this repo answer from them: the export
and the report. A third reader this section described from the first release — a private
usage-summary over a sqlite index — never shipped; #69 took the description out, and the
suite now fails if the document names a `scripts/` path the repo does not ship.

**The export.** `ccmorph-core usage-export` (`quota/export.go`) turns the receipts into a ccusage config dir, so the
ledger is ccusage and not a report tool of our own. It lives in `share/`, the one tree
every delivery path copies, so a Homebrew or one-liner install has it too, not only a
checkout (#261); `share/usage-export` is a short sh script that finds `libexec/ccmorph-core` beside it and execs the verb, and a checkout's `scripts/usage-export` only forwards to it. Run it as `share/usage-export --output ROOT [--since YYYYMMDD]`;
`--source` defaults to the state root's `usage/`, every `*.json` in it is parsed — the day
folders at or after the range's first day beside the flat rows, every folder when no range
is given — and it writes one project per profile, named with the profile alone so a
label cut to its head at a narrow terminal still names the profile (#383) — an unsafe
character in a profile name is replaced, a row with no profile lands in `unknown`, and
each folder carries a marker file that says whose it is, so a folder the exporter does
not own is never reconciled and never written into — a destination such a folder
already holds fails the whole export before anything is written, naming the folder,
exactly like a malformed receipt **[test]** — one `YYYY-MM-DD.jsonl` per local-time day,
and a `ccusage.json` that prices a billed or estimated cost as is and leaves every other
turn to ccusage's own list prices. It runs no Python, starts no service, and reads no
transcript and no credential. It reads the store through `shim.ReadUsageReceipts`, the reader the report and quota use, keys a response with `wire.ResponseKey` and prices it with quota's `priceOf`, so a turn is one turn, and billed, estimated or unpriced the same way, in all three. The export is stricter than quota on one point: a complete receipt it cannot place fails the whole export, where quota skips it. Each receipt's own `timestamp` decides
its day and its range, never the file's mtime **[test]**, and the exported stamp is UTC
milliseconds with a `Z`, the one spelling ccusage reads **[test]**. A turn the gateway
billed exports that billed `cost` (`costSource: gateway`); a turn the shim priced itself
exports its `estimated_cost` (`costSource: estimate`); a turn with neither exports unpriced
(`costSource: list`) and ccusage prices it **[test]**. A mapped row — the served id
differing from the requested one past one trailing `[1m]` either side — groups under the
served model, and every recorded identity stays in the row's `ccmorph` metadata **[test]**.
A damaged price — in `cost` or `estimated_cost`, with no good one beside it (a good estimate beside a damaged `cost` is used, as quota uses it) — a number no writer could have stored
(too large for a float, at or above the shim's own `costLimit`, negative, or not a
number at all), counts `unpriced` and exports nothing — never a corrupt number, never
fatal **[test]** — while a malformed receipt (another schema, an impossible
token count, a profile that is not a name) fails the whole export before it replaces
anything, naming the receipt **[test]**. Each run is a snapshot of its range: a day no
usable receipt supports any more is removed, earlier days and every file the exporter does
not own stay — a `ccmorph-<profile>` folder an export before #383 wrote is still ours,
so a full rerun clears its days — two overlapping runs never undo each other's days, and
the receipts themselves are never touched **[test]**. A receipt the listing named and the store
moved before its read — compaction relocating it — is skipped and
counted in the summary, never fatal, while one still there that cannot be read fails the
run **[test]**. The run ends with a summary for the person who
ran it, not a machine's JSON line: where the files went, every count by a name — the
three priced kinds, gateway, estimate and list, add up to the whole — money at cents,
and the exact ccusage command for that output folder, both paths shell-quoted so a
folder with spaces in its name does not break it **[test]**. A `--since` that is not
eight digits YYYYMMDD — dashes, an unpadded field, an empty value — is answered with
that format and an example, never a parse error **[test]**, and the help page keeps its
authored lines — the ccusage command on its own line, ready to copy — with every option
described **[test]**.

**The report.** `ccmorph-core shim report [--days N]` is the spend window over
the same receipts plus the outcome log, one day by default and wider with `--days`
**[test]**. It reads the outcome log first, then the day folders its rows need, beside
any rows still flat at the top level — a row never sits in a folder before its stamp's
UTC day — and each row's own `timestamp` still decides the window **[test]**. A report
with no task verdict in its window opens only its window's day folders; one with a
verdict reads every folder, because a task's earlier usage has no bound. After its rows
are read it compacts any closed day folders, which moves rows into their archive and
never changes the totals **[test]**. It prints the total spend (the gateway's billed costs
only), unknown spend rows
(no cost, not estimated), estimated spend (a models.dev list price, never billed), and
spend by served model, where the model is `served_model` else `response_model` with one
trailing `[1m]` stripped and a row carrying neither is `(unknown)` **[test]**. Under
`tasks with outcomes` it prints the accepted count, the cost per accepted task —
whole-task, so a task's usage before the window counts, and `n/a` the moment any accepted task's
spend is unknown — and the first-pass and escalated shares **[test]**. A billed cost that
is not a finite non-negative number under the shim's bound is unknown spend, never a total
and never fatal **[test]**, and only `*.json` names are read, so the writer's own in-flight
`tmp*` name is never a second copy of a row **[test]**. The report prints aggregates only —
no task name, no path, no state directory **[test]** — a model label carrying a newline or
an escape cannot forge a line of it **[test]**, and the daily publish runs exactly
`report --days 1` and sends its stdout on **[test]**.

### The usage hook: subscription, long-lived token and provider

Pointing a `sub` or `token` launch at a loopback `ANTHROPIC_BASE_URL` loses two
things the session is entitled to. Claude Code 2.1.318 refuses Remote Control
outright under it ("ANTHROPIC_BASE_URL is set and does not point at
api.anthropic.com"; `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL` "does not apply
to Remote Control"), and a non-Anthropic base URL stops the first-party
defaults (the native 1M window, server-managed settings). A process-wide proxy
would keep those but change what every other process in the session reaches: a
Bash command, a hook or an MCP server using a TLS stack that does not trust a
per-launch CA fails its handshake, a nested `ccmorph run` would inherit the proxy
and attribute its rows to the outer profile, and a background job outlives
the launcher holding a dead address.

So the usage hook changes no network path. (With the router on, a native launch is separately put behind the per-run agent proxy; see [the subagent router](../ARCHITECTURE.md#6b-subagent-router).) Claude Code already records
what each response spent in the session transcript, and its `Stop` hook is
handed that transcript's path. The settings composed for the session carry one
extra owned entry in `hooks.Stop`:

```
<libexec>/ccmorph-core usage-row --profile NAME --pricing anthropic|any
```

It runs at the end of every turn with the hook JSON (`transcript_path`,
`session_id`) on stdin. The hook reads the assistant entries after its cursor —
a per-transcript offset under `usage-cursors/` in the state root, so two
sessions never share one — and writes one schema-1 row per response, keyed as
any other row: `response_id` from `message.id`, `served_model` from
`message.model`, `timestamp` from the entry, and `turn_id` the digest of
`message.id` and `requestId`. That token makes the write idempotent: the same
response always owns the same row, so reading a transcript again replaces the
row instead of spilling a duplicate, and a line still being written waits for
its newline. Claude Code writes one transcript line per content block of a
response — a thinking block, a text block and a tool_use block are three lines
with one `message.id`, one `requestId` and the same usage — so the hook folds a
response's lines into its one row, keeping the per-key maximum of their usage
objects, including lines a later pass reads; a response is never counted twice
**[test]**. `requested_model` is null — the transcript names only the model
that answered — and `complete` is true, because an entry exists only once its
response finished.
The line's content, headers and credential are not read and never stored
**[test]**. If a row for that response id already exists from another ccmorph
writer — a Remote Control session and a launch nested inside one run the
traffic through an adapter that records it — the hook leaves that row alone, so
one turn still writes one row **[test]**. Inside a Remote Control edge (`CCMORPH_EDGE_ROUTE_ENV` set) the hook writes
nothing at all: the adapter translates usage, so the id check alone cannot see
the twin **[test]**.

Rows from these launches carry `estimated_cost`, never `cost`: a subscription or
long-lived token bills nothing per token, so there is no billed amount to
record. The price comes from models.dev by provider id (`anthropic` for sub and
token, any provider for a bridge, its vendor's own entry first), because
models.dev gives a first-party vendor no `api` host for the host-keyed book to
find. The launcher refreshes that slice in the background at start; the hook
prices from the cached slice and never waits on the network, so a model with no
cached price keeps its tokens and carries no estimate. `route_id` is a digest of
the profile and the `transcript` source, and the row holds no header, body,
token or cookie **[test]**.

Non-failures: the hook swallows every error and exits 0, so a missing or
unreadable transcript can never fail a turn. The ways a launch declines are an
`apikey` profile, no profile, and the profile's `usage_route=direct`; all three
compose no hook, and `settings-compose` strips the owned Stop entry first, so a
direct launch also removes one an earlier launch installed. A user's own Stop
hooks are kept, and the owned entry is never folded into the profile layer
**[test]**.

What is not covered: rows appear when a turn ends, not while it streams; a
session killed mid-turn records nothing for that turn; and an entry with no
`message.id` or no usage object writes no row. Nothing else in the session —
Remote Control, a nested launch, a Bash command, an MCP server, a background
job — sees any difference from a plain `claude`.

