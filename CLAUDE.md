# difm-spotify-sync — project conventions

This file is the contract for how code in this repo is written. Read it
before making non-trivial changes.

Conventions here follow the maintainer's `urbanist-atlas` project; where
this repo is silent, that one is the reference.

## What this is

A Go service that mirrors DI.fm liked tracks into a Spotify playlist.
Single module. Runs as one container, typically on a homelab host on an
internal network.

It is a **public, self-hostable project**: strangers pull the published
image and run it against their own Spotify app and their own DI.fm
account. There is no hosted service and nothing multi-tenant. What that
changes about the code is mostly about failure messages — the operator
is someone with no context, reading a log for the first time, and every
diagnostic here is written for them rather than for the maintainer.

## Tooling: mise

Runtimes and project tools are managed by [mise](https://mise.jdx.dev).
`mise install` at the repo root provisions everything pinned in
`mise.toml`: Go, sqlc, goose, just, golangci-lint.

Three layers, split by *audience* rather than by environment. Getting
this wrong is what produced the `.env.defaults`/`.env.<env>` tangle that
was removed, so the boundary is stated as a rule:

- **`mise.toml [env]`** — a **checkout's** environment. Committed,
  non-secret. A variable earns a place here only by (1) differing from
  the binary's own flag default, making it a deliberate development
  preference, or (2) being read from the environment by a **non-Go
  tool** — `goose` and `sqlite3` cannot see a Go flag default, so
  `DIFMSYNC_DB_PATH` must be exported for `just db` to open the same
  database `difmsync` writes.

  Restating a flag default earns neither. `DIFMSYNC_INTERVAL` and
  `DIFMSYNC_NETWORK` both sat here set to exactly the default, which
  buys nothing and gives the value a second home nothing keeps in sync.
  `TestMiseEnvEarnsItsPlace` enforces both jobs, detecting (2) by
  grepping the justfile rather than from a list, so it stays true as
  recipes change.

- **`.env.local`** — **credentials**, and nothing else. Gitignored.
  `mise.toml` loads it via `_.file` and `compose.yaml` loads it as its
  only `env_file`, so the host tooling and the container share one copy
  rather than two that drift. `TestMiseEnvHoldsNoCredentials` fails if a
  secret appears in committed `mise.toml`, or if that `_.file` line
  disappears. See `.env.local.example`.

- **`Dockerfile` `ENV`** — the **image's** environment. The container
  reads neither file above, because `docker run` has no checkout. Same
  earning rule: only values that differ from the binary's default.

- **`mise.local.toml`** — optional fourth, gitignored, for
  machine-specific *non-secret* overrides. Not a credential store: a
  secret parked here reaches the host tooling and never reaches the
  container, which is the half-working state that takes longest to
  diagnose.

There are no `MISE_ENV` overlays. `mise.development.toml` and
`mise.ci.toml` existed and neither could be observed: every `just` run
recipe passed `--log-format=text` explicitly, overriding the only
setting the dev overlay had, and CI runs `just check`, which reads no
`DIFMSYNC_*` at all. Two files that look like configuration and are not
cost more than they save.

One asymmetry worth knowing, because it looks like a bug: in
`compose.yaml`, `env_file:` is applied *inside* the container, while
`${VAR}` interpolation is resolved by Compose *on the host* — from the
shell or a file named exactly `.env`, never from an `env_file`. Since
`environment:` also wins over `env_file:`, a `PUID` set in `.env.local`
is read in and then silently overwritten. Export it or edit
`compose.yaml`.

Note the scope of that last one. `.env.local` belongs to a **checkout**.
The published image is configured by environment variables alone, with
its non-secret defaults in the `Dockerfile`'s `ENV` block — that is what
makes `docker run` with five `-e` flags a whole deployment, and it is why
there is no longer a `.env.defaults`/`.env.<env>` layering to mirror the
mise files. Do not reintroduce a config file the operator has to copy.

Add tooling by editing `mise.toml` rather than telling contributors to
`brew install` things.

Dependabot proposes bumps for `go.mod`, Actions and the `Dockerfile` base
images, but **cannot see `mise.toml`**, so those pins only move when
someone looks. `just outdated` is that look: it lists this project's
mise pins and direct Go modules with newer releases. A Go bump touches
four places — `mise.toml`, `go.mod`, the `Dockerfile` builder image and
`.golangci.yml`'s `run.go` — and `TestGoVersionPinsAgree` checks the
first three. One pin neither Dependabot nor `just outdated` sees is the
`govulncheck@` version in `.github/workflows/govulncheck.yml`, a
`go run` argument rather than a module or a mise tool; check it by hand
(`go list -m -versions golang.org/x/vuln`) when bumping the rest.

## Go conventions

- **Standard library first.** Pull a dependency only when stdlib genuinely
  can't do it, and **ask the maintainer before adding one**. Current set:
  - `github.com/urfave/cli/v3` — CLI / config
  - `golang.org/x/oauth2` — OAuth2 token refresh
  - `modernc.org/sqlite` — pure-Go SQLite driver (no CGO)
  - `github.com/pressly/goose/v3` — migrations
  - `github.com/google/go-cmp/cmp` — diff-friendly test assertions
- **Logging:** `log/slog` (stdlib). JSON in prod, text in dev.
- **Errors:** stdlib `errors` + `fmt.Errorf("...: %w", err)`. No third-party
  errors libraries. Sentinel errors where callers must branch
  (`difm.ErrUnauthorized`).
- **Config:** urfave/cli flags with `DIFMSYNC_*` env-var fallbacks. No viper.
- **Layout:** `cmd/` binaries, `pkg/` importable library, `internal/`
  non-exported.
- **SQL:** hand-written queries in `internal/store/sqlite/queries/`,
  bindings generated by sqlc (`just gen`). Never hand-edit
  `internal/store/sqlite/gen/`. Schema changes are goose migrations in
  `migrations-sqlite/`, embedded via `//go:embed`.

  **Keep the query files ASCII-only.** A non-ASCII character anywhere
  in a `.sql` file under `queries/` (an em dash in a comment is enough)
  shifts the byte offsets sqlc edits at, so its rewrite of `sqlc.arg()`
  into a numbered parameter lands a few bytes off. Reproduced on both
  sqlc 1.28 and 1.31. So far it has always produced a loud "edited query
  syntax is invalid" at `just gen`, but a shifted edit that happens to
  parse would generate wrong SQL silently. Queries that use only bare `?`
  are never rewritten, which is why the files carried em dashes for
  months without harm: the first `sqlc.arg` query after one is what
  broke. `TestQueriesAreASCII` enforces this. (Go code and Markdown are
  unaffected; write prose there as usual.)

  **Also keep quote characters out of comments in those files.** This
  is the rule as first written, after an August 2026 incident with
  `SQL logic error: incomplete input` at runtime that was blamed on an
  apostrophe in a comment. That trigger has never been reproduced: at
  the sqlc 1.31 bump, an apostrophe after `-- name:`, inside a query
  body, or beside a final `''` literal generated correctly on both 1.28
  and 1.31, and an apostrophe beside `sqlc.arg` in an ASCII-only file
  did too. The non-ASCII offset bug above is the more likely cause. The
  quote rule stays because it costs nothing, and
  `TestQueriesHaveNoQuotesInComments` enforces it; on its first run it
  found three comments already breaking it.

  sqlc's SQLite grammar also rejects `LIKE ? ESCAPE '\'`, so a
  substring search uses `instr(lower(col), lower(?)) > 0`, which needs
  no escaping (see `ListSyncedTracks`).
- **Style:** golangci-lint v2 (`.golangci.yml`) is the single lint + format
  gate. `just lint` checks, `just fmt` applies. Note `misspell` is set to
  US English.
- **Module path:** `github.com/mjrossi/difm-spotify-sync`.

The design is **library-first**: `pkg/difm` and `pkg/match` are useful
independently of this binary and must not import `internal/`.

## The Spotify API

The client in `pkg/spotify` is hand-rolled on `net/http`. This is
deliberate: `zmb3/spotify` (the established Go wrapper) last shipped
2024-11-11 and hardcodes `POST /playlists/{id}/tracks`, which Spotify's
**February 2026 API migration deprecated**. That path now returns a bare
`403 Forbidden` with an empty body for Development Mode apps, so the
library cannot perform this project's central write at all.

Migration facts worth remembering, since the 403 gives no clue:
- `POST /playlists/{id}/tracks` → **`POST /playlists/{id}/items`**
- `DELETE` body key `tracks` → **`items`**
- Read responses: `items[].track` → **`items[].item`**

`TestAddToPlaylistUsesItemsEndpoint` pins the path so a regression fails
in CI rather than in production.

`GET /tracks/{id}` (single track, `Client.Track`) was checked live against
a Development Mode app at that point, 2026-12-17, and still answers,
ISRC included. `review --approve --spotify=<link>` depends on it and
fails rather than adding an unverified id if it stops.

Two further rules the client enforces, because the engine depends on
being able to branch on them:

- **429 and 401/403 are typed** (`spotify.ErrRateLimited`, carrying
  `Retry-After`, and `spotify.ErrUnauthorized`). A rate limit read as an
  empty search result becomes a permanent wrong verdict for every track
  it touched. `pkg/difm` mirrors both.
- **ISRC is checked first.** DI.fm supplies one for many tracks and it
  identifies the exact recording, so it settles the match outright
  instead of going through fuzzy scoring — which is where the wrong edit
  gets picked.

## The DI.fm API

Private, undocumented, unversioned, and restricted before. Treat
[`docs/difm-api.md`](docs/difm-api.md) as the only record of it, and keep
it current when behaviour changes.

Consequences for code:
- Decode defensively. Unknown fields ignored, absent fields zero, a
  malformed record skipped rather than failing the batch.

  Skipping it is only half the rule, and the two halves are easy to
  mistake for a contradiction with invariant 2 below. A skipped record is
  a like that reached no durable state anywhere, so the client returns
  `difm.ErrDropped` alongside the records it *did* read: the batch
  survives, and the pass is still marked unclean so the watermark holds.
  The cost is that a persistently unreadable record stalls the watermark
  and is re-read every pass. That is deliberate — a loud stall in
  `sync_runs.error` is recoverable and a silent skip is not.

  Termination during pagination keys on the **raw record count**, never
  on how many usable tracks a page produced. A page whose records are all
  downvotes or all malformed yields nothing and is not the end of the
  list; conflating the two truncated the history and reported success.
- `per_page` is ignored by the server; paginate by short page only, and
  terminate on the raw record count rather than the usable-track count.
- Votes arrive newest-first. The pagination short-circuit depends on it;
  see the Ordering section of `docs/difm-api.md` for why a change there
  fails silently.
- Never automate against `www.di.fm` — it is Cloudflare-fronted and will
  403. `api.audioaddict.com` is the only supported host.

## Sync semantics

One-way, add-only. Spotify deletions are not reverted; DI.fm un-likes are
not propagated. Full mirroring is explicitly out of scope for v0.1.

Three invariants that the code depends on, in order:

1. **Spotify write, then ledger, then watermark.** A crash between any two
   must cause a redundant re-read, never a silent skip. Never reorder these.
   The ledger write and the watermark share one transaction, so the
   watermark can never land ahead of the ledger.
2. **The watermark advances only after a fully clean pass.** A partial
   failure must leave it where it was.

   "Partial failure" means *any* error the pass swallowed to keep going —
   not only one that aborted it. A failed search, a failed review-queue
   write, and a record `pkg/difm` could not decode all count. The engine
   tracks this explicitly (`passClean`) rather than inferring it from
   control flow, because the failure mode is silent: the watermark filters
   at fetch time, so advancing past a like that was never durably recorded
   means nothing ever re-reads it, and `resync` cannot recover it either.

   A pass that swallowed anything returns `syncer.ErrPassIncomplete`, so a
   one-shot `difmsync sync` exits non-zero. `Loop` logs it and carries on —
   the watermark held, so the next tick re-reads whatever was missed.

   Two pass outcomes change what `Loop` does next, and both are decided
   by the pass error rather than by control flow. A rate limit from
   either API carries `Retry-After`, and `nextDelay` (`loop.go`)
   schedules the next tick from it, clamped to `[1m, 24h]`, instead of
   the interval — before that the hint was parsed and never read, and at
   a long interval one 429 cost hours. `spotify.ErrGrantRevoked` makes
   `Loop` *return*: the engine cannot fix a dead grant, so it hands the
   decision to `cmd/difmsync`, which clears the token and re-enters the
   consent wait (see Operator surface). `ErrGrantRevoked` narrows
   `ErrUnauthorized` to exactly `invalid_grant` from the token endpoint —
   `invalid_client` and a bodiless 4xx stay plain `ErrUnauthorized` —
   because it is the one error that authorizes deleting a stored
   credential; anything looser would let a wrong client secret or a
   transient upstream error erase a token that was never actually dead.

   `Loop` logs exactly one `pass finished` line per pass, at Info, with
   the counts, `clean` and `next_run` — and, on failure, the same `kind`
   `classify` writes to `sync_runs.error_kind` — so an idle interval
   costs one log line rather than the silence-or-noise choice between
   nothing and every step. `RunOnce`'s own `fetched likes` and `sync
   complete` lines stay Info only when they carry information — a
   nonzero count — and drop to Debug otherwise, since `Loop` already
   says the pass happened.

   Every failed pass also records a **kind** (`sync_runs.error_kind`), set
   once by `classify` in the engine's `FinishRun` defer — never by the
   store, which must not import the API packages, and not at individual
   return sites, where one branch forgets. The one exception is
   `KindIncomplete`, which the two sites that end an unclean pass set
   themselves, because by the time the defer runs `stats.Err` is the
   first swallowed error rather than `ErrPassIncomplete`. The kind is an
   enum the code chose; it is the only thing about a failure the status
   endpoints may say.

   Correspondingly, a transport failure is never recorded as a *verdict*.
   "We could not ask Spotify" must not be stored as `no_match`.
3. **Dedupe is reconciled, not assumed.** Each pass reads live playlist
   contents in addition to the ledger, so the two disagreeing (restored DB,
   `resync --forget-all`, manual add) cannot duplicate.

`resync` is the recovery escape hatch and must clear *both* suppressors —
ledger row and watermark. Clearing only the ledger is a silent no-op,
because the watermark filters at fetch time.

`--forget=<id>` therefore rewinds the watermark to just before that like,
rather than leaving it alone or clearing it outright: leaving it makes the
command do nothing, and clearing it resets all of history, which is a much
larger instruction than the operator gave.

`sync_runs` is pruned after each clean pass, to `RunsRetention` (90 days),
never below `KeepRuns` (`internal/syncer/loop.go`) — a floor asserted equal
to `status.HealthScanLimit` by `TestKeepRunsIsTheHealthScanWindow`, so
housekeeping can never delete a row the health rule is about to read. It is
not a flag: a retention period is not a knob a self-hoster needs, and every
flag is a README row and a Dockerfile line the config-drift test then
polices. The prune runs in `RunOnce` (`engine.go`) as part of
`housekeep`, *after* the pass proper (`pass`) has returned — so after the
ledger transaction commits (`TestRunOnce_PruneRunsOnlyAfterTheLedgerCommits`
pins that) and after `pass`'s deferred `FinishRun` has closed the run's own
row. It is guarded by `err == nil && !dryRun`, which is exactly a clean,
real pass (`pass` returns nil for one only from its last line), and by
`ctx.Err() == nil`, so it never runs on a failed or dry pass, and a
shutdown landing right after the commit skips it rather than logging a
misleading warning. A prune
failure is logged at Warn and never marks the pass incomplete: it is not a
like reaching or missing durable state, so invariant 2 does not apply to it.
`PruneRuns` also leaves every unfinished row alone regardless of age — one
per hard crash, kept rather than guessed at.

The daemon's own scheduled backup (`internal/syncer/backup.go`, wired as
`Engine.Backups`) is the other half of `housekeep`, under the same guard,
and runs before the prune rather than after, so a restore from that day's
snapshot still carries the rows the prune is about to delete
(`TestRunOnce_BackupPrecedesPruneRuns`). Running it after `FinishRun`
rather than inside the pass is what keeps the snapshot free of an open
run: taken mid-pass, every snapshot carried its own row unfinished, and
each restore brought back a phantom in-flight run that `PruneRuns` would
keep forever (`TestRunOnce_SnapshotCarriesItsOwnRunFinished`). A failed
snapshot attempt is logged at Warn and does not mark the pass incomplete, for the same reason a failed run-prune does not: it is
not a like reaching or missing durable state, so invariant 2 does not
apply to it. The daily gate has two parts and neither is durable: a
snapshot is skipped once `difmsync-<today>.db` already exists on disk
(survives a restart), and an *attempt* — landed or failed — is recorded
only in an in-memory `lastAttempt` field on `*Backups` (does not survive
one). That split is deliberate: a permanent failure (an unwritable
directory) should warn once a day rather than once a pass, but should not
need surviving a restart to be retried, since the cause may have been
transient and cleared in the meantime.

## Testing

- `pkg/match` is where matching quality is proven. Any weight or
  threshold change must keep both directions passing: wrong edits stay
  below the auto bar, and genuine matches stay above it.
- `pkg/match/fuzz_test.go` fuzzes `Normalize`, `Parse` and `Score`: no
  panic, `Normalize` is idempotent, and a score lies in `[0, 1]`. The
  seed corpus runs as ordinary test cases in `just check`; `just fuzz`
  spends real wall-clock time exploring beyond it and is not part of the
  gate. A crasher it finds is committed under `pkg/match/testdata/fuzz/`
  as a permanent seed alongside the fix, not deleted once green — that
  corpus is what caught `artistSplit` treating a separator word as a
  match anywhere in a name rather than only between two names, which
  parsed `X Ambassadors` down to `ambassadors` and collapsed `X & Beta`
  to `beta`, auto-matching a different artist's track at full confidence.
  The fix — a separator word must have whitespace on both sides to
  count as one — is pinned by named cases in `match_test.go`
  (`TestParse`), not only by the fuzz property that found it; a property
  general enough to catch the bug is not specific enough to prevent a
  regression from reading as intentional.
- The DI.fm client tests run against a recorded fixture
  (`pkg/difm/testdata/`), never the live API.
- `just check` (lint + workflow lint + race tests + codegen, go.mod and
  config drift) is the gate before pushing.

  **`lint-workflows` runs `actionlint` over `.github/workflows/`**, and it
  is there because a broken workflow is the worst-shaped CI failure
  available: Actions rejects the whole *file* rather than the offending
  key, so no step runs, nothing is logged, and the only feedback is
  "this run likely failed because of a workflow file issue". Nothing else
  in the gate parses YAML, so this was invisible locally — deleting a
  `MISE_ENV` entry once left an `env:` key with only a comment under it
  and cost a red push to discover. It also pins action refs and checks
  `${{ }}` expressions, both verified against deliberate breaks. The config-drift check is
  `TestConfigSurfaceIsDocumentedAndConsistent`, a Go test rather than a
  shell recipe: it walks the real command tree, so it compares default
  *values* against the README table and the Dockerfile `ENV` block, not
  just variable names. Each of its four assertions has a verified
  negative control — a name-only check passed while exactly the drift it
  existed to catch walked through.
- The container's own behaviour is gated in CI rather than by hand, and
  the assertions are chosen for failures that are **silent in
  production**: that the database ends up owned by `PUID` rather than
  root, that a root-run healthcheck leaves nothing root-owned behind,
  that a root-owned restored database is repaired rather than
  crash-looping, that a root-owned backup directory (seeded to make the
  fixture non-vacuous, the way the healthcheck negative control is) is
  likewise repaired rather than leaving the daemon's own daily snapshot
  silently broken, that difmsync is pid 1 and exits 0 on SIGTERM, and
  that the arm64 image runs at all. Add to that list when a new startup
  behaviour can fail quietly.

  They live in `.github/workflows/container-tests.yml`, which `ci.yml`
  and `release.yml` both call. Both, because a tag can point at any
  commit: a gate that runs only on main lets a regression reach `latest`,
  which is the tag unattended deployments pull.

  The healthcheck assertion carries a **negative control** — the same
  check run without the privilege drop, asserted to leave a root-owned
  database. Without it the test passed either way, because against a
  cleanly-closed database root creates no new file and SQLite removes the
  sidecars on close. Any assertion here whose fixture is the steady state
  needs the same treatment; the interesting states are the unpopulated
  and the interrupted ones.

## Deployment

One container plus one volume at `/config`, published multi-arch to GHCR.
`docs/deploy.md` is the runbook. The constraints that are easy to get
wrong:

- The sync interval is an **internal ticker**, not cron. Nothing external
  triggers a pass, so a container that is stopped, unhealthy, or
  crash-looping simply stops syncing — silently, unless something is
  watching. That is what `difmsync status --check` and `/healthz` are
  for; see the Operator surface section below.

- **The image starts as root and drops privileges**, which is a trade
  rather than an oversight. It was distroless and non-root; that could
  not honour `PUID`/`PGID`, because applying them needs a shell and a
  chown before dropping. The failure that costs more in practice is the
  one PUID/PGID fixes: a bind mount whose ownership does not match a
  fixed uid, which SQLite reports as `unable to open database file` and
  `restart: unless-stopped` turns into a silent crash loop.

  `docker/entrypoint.sh` keeps the root window as small as it can and
  ends it with `exec su-exec`, so difmsync is still pid 1 and receives
  SIGTERM directly. Anything added there runs as root — keep it to
  ownership and environment.

- **Anything run by `docker exec` runs as root**, including the
  healthcheck, so `docker/difmsync` is the documented way in and
  `/app/difmsync` is internal. The wrapper drops to `PUID:PGID`;
  `docker/healthcheck.sh` goes through it rather than repeating the drop.
  A root process that creates a file under `/config` leaves it
  root-owned, and the directory chown re-runs only when `/config`
  *itself* has the wrong owner, which in steady state it does not — so a
  file some other root process created is not fixed by that chown alone.
  `backup` run as `/app/difmsync` (or the host-cron recipe the runbook
  used to document) is the case that used to last: it created
  `/config/backups` root-owned, and every snapshot in it, with nothing to
  repair it short of a manual `chown`. It no longer lasts — see the fifth
  repaired path below — but `/difmsync` still avoids creating the
  root-owned window in the first place, which is why it stays the
  documented way in.

  So: any new exec-based entry point goes through `/difmsync`, and any
  doc that tells an operator to exec names `/difmsync`. A path documented
  as `/app/difmsync` is the bug, even when the command works the day it
  is written.

- **The entrypoint repairs the database, not just its directory.** The
  conditional chown covers `/config`; the database, its `-wal`/`-shm`
  sidecars and its parent directory are repaired by name, derived from
  `DIFMSYNC_DB_PATH`. That is what makes the documented restore work at
  all: `docker cp` lands the file root-owned `0600` inside a correctly-
  owned `/config`, which the conditional chown skips. It also covers a
  `DIFMSYNC_DB_PATH` pointed outside `/config` entirely. The fifth named
  path is `DIFMSYNC_BACKUP_DIR` itself (`/config/backups` by default),
  repaired directory-level only rather than by walking its contents —
  unlinking a root-owned file only needs the directory's write bit, so a
  bare chown of the directory is enough to let the daemon's own daily
  snapshot and its prune both write again, without a recursive pass over
  a year of accumulated snapshots. Five named paths rather than a
  recursive walk, so it stays cheap with a year of backups in `/config`.

- **The privilege drop needs a narrow, proven capability set.**
  `docker/entrypoint.sh` runs as root only long enough to chown and drop;
  what it does in that window is `chown` (by path, never recursively
  except the top-level `/config` fallback) and `su-exec`'s switch to
  `PUID:PGID`. `compose.yaml` and the README's `docker run` snippet grant
  exactly `CHOWN` (the repair itself), `DAC_OVERRIDE` (`chown -R` has to
  read into a directory it does not yet own to recurse into it —
  enumerating is gated separately from the chown syscall itself, which
  `CAP_CHOWN` alone covers), `SETUID` and `SETGID` (`su-exec`'s drop to
  `PUID`/`PGID`), under `cap_drop: ALL` and `no-new-privileges:true`.
  `FOWNER` was tried and left out: it gates `chmod`/`utimes`/`unlink` on
  paths the caller does not own, and the entrypoint only ever stats and
  chowns, so dropping it and repeating every scenario in
  `container-tests.yml` still repaired ownership correctly. Each of the
  four granted capabilities is proven load-bearing by its own negative
  control in `container-tests.yml` — dropping just that one capability
  fails a specific step in a specific way, not a generic permission
  error, so the set is not guesswork that happens to work today.

- **`sqlite.Open` refuses a database SQLite cannot read.** Two different
  paths reach `ErrCorrupt`, and both matter because they catch different
  damage: connecting classifies the driver's own codes 11
  (`SQLITE_CORRUPT`) and 26 (`SQLITE_NOTADB`), which is where a truncated
  or non-SQLite file fails — before any pragma runs, because SQLite
  validates the page header at connect time — and `PRAGMA quick_check`,
  on its own budget after that, catches in-place corruption that leaves
  the header intact. Both return `ErrCorrupt` with the same one-line
  restore pointer, so `cmd/difmsync` suppresses its usual
  volume-ownership hint for it — a corrupt file is not a permissions
  problem, and handing an operator two contradictory next steps for one
  failure is worse than handing them one. The healthcheck opens the
  database the same way, so a corrupt file fails `status --check` (and
  `/healthz`) too, not just the next query that happens to touch it.

- **The image declares its own `HEALTHCHECK`.** It lived only in
  `compose.yaml`, which left the `docker run` deployment the README leads
  with unmonitored — and since nothing external triggers a pass, an
  unhealthy container is the only signal that syncing stopped. The
  `start-period` is 30m because the first pass cannot succeed until a
  human gives consent.

- **`difmsync auth` is the one step that cannot run headless**, and it
  must write to the same database the deployment mounts. Three routes
  reach it and they are not interchangeable in what they require:
  the daemon's own consent server (needs the port reachable by a
  browser), `difmsync auth` (binds a loopback listener, so `http` only),
  and `difmsync auth --manual` (binds nothing, so the redirect URI has
  only to be registered). Spotify rejects a non-loopback redirect URI
  over plain HTTP, which is the whole reason the third exists.

## Operator surface

The daemon serves exactly three HTTP endpoints on `--http-addr`: `GET
/healthz`, `GET /status.json` and `GET /metrics`. All are **read-only**.
That is a rule, not a description of current scope — they are exposed on the LAN without
authentication, and the only thing making that defensible is that they
cannot change anything and carry no secrets. Anything that writes to
Spotify or the database stays in the CLI, where `review --approve` keeps
the ordering it depends on.

`/metrics` (`internal/status/metrics.go`) joined under that rule rather
than as an exception to it. It renders the same `Report` the other two
do, so it cannot compute health a third way, and it is held to a
stricter version of the no-interpolation rule below: **no free text
from the database becomes a label value.** The two labels it has are
the build version and an error kind, which is read from the database
but published only when `Known()` accepts it as one of the store's own
enum values; the account label, reason text and run error never appear. Values that are unknown, such as a last
success or backup timestamp, are omitted rather than reported as 0, so
an alert on `time() - x` cannot fire on a fresh install. Everything is a
gauge read from the database rather than an in-process counter, so a
restart does not reset what it reports. It is hand-written rather than
built on a client library: the format is a few lines of text, and a
dependency for output alone fails the stdlib-first rule.
`TestEndpointsCarryNoSecretsFromAFailedRun` and
`TestStatusJSONDropsAnUnknownKind` iterate over all three paths.

The consent server on `--auth-http-addr` is the one exception, and it is
built as an exception rather than as a widening of the rule. It writes a
refresh token, so it does not join the status server; it gets its own
port, published to loopback by `compose.yaml`, and four properties that
keep the exception narrow.

The loopback half is a property of the deployment, not of the code: inside
a container the listener must bind `0.0.0.0`, so whatever fronts the
published port decides the real audience — and with `tailscale serve` in
front, that is every peer on the tailnet, not one host. The nonce is the
only guard that survives that, which is why it is the first of the four
rather than a convenience.

- It exists **only while there is no refresh token**, and shuts down the
  moment one is stored; it comes back only if the grant is later revoked
  and the token cleared (below). A *failed* consent
  deliberately leaves it up: a denied grant or a mistyped state has to be
  retryable by clicking the URL again, not by restarting the container.
  `done` fires only after `Complete` returns nil, so the narrowing is the
  same condition, not a second one.

  "One is stored" means stored by *anything*, not by this listener.
  `awaitConsent` polls the store alongside its own `done` channel,
  because the listener is not the only way consent can happen — `auth
  --manual` in a sidecar and a restored database both write the same
  token. Watching only its own callback left the daemon waiting forever
  on a URL nobody was going to open, with the account row already
  authorized, which is what made it hard to see.

  The converse also holds: when the token endpoint rejects the refresh
  token (`spotify.ErrGrantRevoked`, and only that — an API 403 is not
  it), `syncRunner` (`runloop.go`) clears the stored token and re-enters
  the same wait. The daemon heals the way it bootstraps, through the same
  `consentFlow`, with no new code path. Clearing first is what keeps this
  sentence literal.

  The clear is a **compare-and-clear on the token the engine held**
  (`ClearSpotifyRefreshTokenIf`), not an unconditional one. The engine
  keeps its token in memory for its whole life, while `review
  --approve`, a one-shot `sync` or `auth --manual` in another process
  may store a newer one; a rejection of the engine's copy is no verdict
  on that. "Held" means the engine's *current* token — the one it was
  built from, updated on every rotation it persists — because comparing
  against the built-from copy instead would never match after a
  rotation and leave a genuinely revoked token uncleared. A mismatch
  sends the runner round again with the stored token, whose engine
  probes the token endpoint at once; if that one is dead too, the next
  rejection clears it. `TestSyncRunnerRetriesATokenReplacedWhileTheEngineRan`
  and `TestSyncRunnerClearsATokenTheEngineRotatedItself` pin the two
  directions.
- Starting a flow requires a **nonce** generated when the wait begins
  and emitted once, to the log — one per consent wait, valid until that
  consent completes, rather than one per attempt. A daemon whose grant is
  revoked mid-life re-enters the wait and gets a fresh one. Reaching the
  port is not sufficient. Without this, anyone who could reach it could
  complete consent with their own Spotify account and bind the sync to a
  stranger's playlist — the endpoint is unauthenticated by necessity,
  since the operator has no session yet.
- The callback is guarded by the OAuth `state` parameter rather than the
  nonce, because Spotify redirects a browser to it and will not carry an
  extra parameter. That is the standard protection and the same one
  `difmsync auth` relies on.
- The exchange and the token write live in `consentFlow` (`consent.go`),
  shared with `difmsync auth` and `difmsync auth --manual`. Three entry
  points with the same security obligations and different transports is
  exactly how a state check gets skipped on one path while every test
  exercises the others. A fourth must go through `Complete` too.

  `--manual` is the one that has no transport at all: the operator pastes
  the redirect URL back. It refuses a bare authorization code rather than
  synthesizing a `state` to make the paste work, because that would
  delete the CSRF guard on precisely the path where nothing else is
  checking.

Serving consent from the status server, or leaving the listener up after
consent, would each turn a bounded exception back into a general one.

The consent server does return raw error text to the browser, which the
status endpoints below are forbidden from doing. That is not an oversight
and not a precedent: it is reachable only past the state check, so an
unauthenticated caller sees a fixed string and nothing else, and the
operator reading it is by definition the person who started the flow.
The status endpoints have neither property — they answer anyone on the
LAN, unprompted.

Two consequences for code:

- `internal/status` is the single implementation of the health rule,
  shared by `status`, `status --check` and `/healthz`. Health computed in
  two places drifts, and it always drifts the same direction: the probe
  keeps reporting green after the thing it probes has stopped.
- The report is assembled field by field from typed store accessors,
  never by serializing a store struct. `accounts` carries the Spotify
  refresh token on the same row as the label and the watermark;
  structural exclusion is what keeps it out of the JSON, and
  `TestReportCarriesNoSecrets` is what keeps that true.

  This covers the **whole payload**, not just the accounts row. `Runs`
  was briefly `[]sqlite.SyncRun`, and serving that store struct published
  `sync_runs.error` — which carried the DI.fm member id, because
  `*url.Error` embeds the request URL and the member id is a path segment
  of every `track_votes` request. `status.Run` exists to keep the
  exclusion structural; a column added to `sync_runs` must not be able to
  publish itself.

- **Recorded error text never reaches the endpoints.** It is assembled
  from whatever failed and reviewed by nobody, so both channels that can
  carry it are closed: `status.Run.Error` is `json:"-"` (the CLI table
  still prints it), and `describe()` names the failing run without
  interpolating its text, because `Reason` is written verbatim as plain
  text by `/healthz` on the 503 path. Fixing one channel and not the
  other leaves the id served to whatever polls the probe.
  `TestEndpointsCarryNoSecretsFromAFailedRun` covers both; a fixture with
  a *clean* run passes either way, which is how this got out.

  `pkg/difm` scrubs the member id at the source as well
  (`scrubMemberID`), so the two defenses are independent.

- `Report` also carries `version`, `last_success_at` and
  `consecutive_failures`, none of which cost a second query:
  `health()` returns the accepted row alongside its verdict, so
  `last_success_at` is that row's own `finished_at` rather than a
  fetch that could disagree with what decided the verdict, and
  `consecutive_failures` walks the same fixed window, capped at
  `HealthScanLimit` (20 means "at least 20").

  `schema_version` is `Store.SchemaVersion`: a direct `SELECT
  MAX(version_id)` on goose's table, deliberately not goose's
  `Provider.GetDBVersion`, which runs `ensureVersionTable` first and so
  creates the table on a database that lacks one. The endpoints answer
  from whatever database they are handed, so the read path must not be
  able to write; `TestSchemaVersionDoesNotCreateTheVersionTable` caught
  exactly that when the Provider was tried.

  What the endpoints *may* say is the kind: `describe()` switches on
  `sync_runs.error_kind` first. A kind is an enum the engine chose from
  its own sentinels, so naming it is not interpolation. A new reason
  string may name a kind; it may not include `Error`. The exclusion is
  enforced at both ends: `FinishRun` refuses to write a kind the store
  does not define, and `newRun` publishes one only if `Known()` accepts
  it — because the endpoints answer from whatever database they are
  handed, restored or hand-edited included, and a guard in a different
  process is not a guard. `TestStatusJSONDropsAnUnknownKind` is the
  negative control.

The health rule itself: the newest `sync_runs` row that finished,
recorded no error, and was **not** a dry run must be within
`--max-age`, **and must be within the last `HealthScanLimit` (20) rows**.
The dry-run clause is load-bearing — the deployed loop never dry-runs, so
without it a stale `just dry-run` from a debugging session keeps the probe
green over a daemon that has not completed a real pass in days.

`--max-age` unset is 3 × the floored interval — `MinInterval`, the same
floor `Loop` applies — rather than a second number to keep in sync with
it. `effectiveMaxAge` (`cmd/difmsync/main.go`) decides this once, and
both the daemon's `status.Handler` and `status --check`'s `status.Build`
call through it, so the two cannot compute from different intervals and
disagree. The declared default stays `45m` in the flag and the README
table regardless — `TestConfigSurfaceIsDocumentedAndConsistent` compares
those two, and the `Dockerfile` sets no override — and an empty `DIFMSYNC_STATUS_MAX_AGE=` counts as
unset (`nonEmptyEnv`). urfave/cli up to 3.13 treated the variable
existing at all, even empty, as the flag being set; 3.15 no longer does,
and the wrapper stays as a guard that does not depend on that.

The row-count clause is a real part of the rule, not an implementation
detail, so it is stated here rather than left to be discovered. At one
row per interval it is never the binding constraint — `HealthScanLimit`
rows at interval *i* span ~20*i*, past the 3*i* `--max-age` derives to
for every *i* — but rows are not always one per interval: a
`Retry-After` shorter than the interval, or repeated restarts, can stack
twenty failed rows in far less than 3*i* and evict the clean row behind
them from the window. That verdict is arguably the better one, which is
why the window stays; what is not acceptable is the two disagreeing
silently.

The scan window is deliberately decoupled from the caller's display
limit, and fixed in **both** directions. `health()` looks for the newest
*qualifying* row, so letting a caller asking for a short list also
narrow the search made `/healthz` disagree with `status --check` for the
duration of every pass — the engine opens a `sync_runs` row when a pass
starts, so at a limit of 1 the only visible row was the in-flight one.
Widening was the same bug the other way: a large `--limit` let
`status --limit 50` see further back than `/healthz` did and disagree
about the verdict. `Build` scans the fixed window, decides, and
truncates afterwards regardless of what the caller asked to see;
`TestHealthIgnoresRunLimit` pins the narrowing case and
`TestScanWindowIsFixedInBothDirections` the widening one.

## Credentials

`DIFMSYNC_API_KEY` is a long-lived DI.fm token with no visible rotation
path, and it is inlined in DI.fm's authenticated page HTML — so treat it
as a shared-fate secret. It never goes in the repo, in logs, or in
`docs/`. No DI.fm password is needed at any point.
