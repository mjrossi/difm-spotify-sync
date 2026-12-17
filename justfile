# difm-spotify-sync — common dev commands.
# Run `just` (no args) to list recipes, organized by group.
#
# `just` itself is pinned in mise.toml (`aqua:casey/just`); a single
# `mise install` at the repo root provisions it alongside go, sqlc,
# goose, and golangci-lint.

set shell := ["bash", "-cu"]

# Recipes call tools through `mise exec --` rather than bare names, so a
# contributor who ran `mise install` but has not shell-activated mise
# still gets the pinned versions — and the DIFMSYNC_* defaults from
# mise.toml's [env], which the run recipes depend on.
#
# That holds for a Go tool, which reads the variable itself. It does not
# hold for the three recipes below that need $DIFMSYNC_DB_PATH in the
# *shell*: this shell expands the recipe line before mise exec runs, so a
# bare "$DIFMSYNC_DB_PATH" is unbound there — with `-u`, a hard error —
# on a machine without mise activated. They wrap the command in `bash -cu`
# so the expansion happens inside mise's environment instead. Do not
# unwrap them, and do not paper over it with a `:-` default either: that
# is a second copy of a value mise.toml already owns.

# ── default ───────────────────────────────────────────

[private]
default:
    @just --list --unsorted

# ── build & verify ────────────────────────────────────

# format Go code (gofumpt + goimports, configured in .golangci.yml)
[group('build')]
fmt:
    mise exec -- golangci-lint fmt

# `just` uses only the LAST comment line as a recipe's description, so
# this one carries an attribute instead of a multi-line comment.
[doc('golangci-lint v2 — the single lint + format gate')]
[group('build')]
lint:
    mise exec -- golangci-lint run

# A broken workflow fails before any step runs, and Actions rejects the
# whole file rather than the offending key — so the run reports "likely
# failed because of a workflow file issue" and produces no logs to read.
# That is the worst shape a CI failure can take, and it is the one thing
# the rest of this gate cannot see: nothing else here parses YAML.
[group('build')]
[doc('validate .github/workflows against the Actions schema')]
lint-workflows:
    mise exec -- actionlint

# go test ./... with race detector, no cache (matches CI)
[group('build')]
test:
    mise exec -- go test ./... -race -count=1

# fuzz the matcher for a bounded time; seeds already run under `test`
[group('build')]
fuzz TIME="20s":
    #!/usr/bin/env bash
    set -euo pipefail
    for f in FuzzNormalize FuzzParse FuzzScore; do
        mise exec -- go test ./pkg/match -run '^$' -fuzz "^${f}\$" -fuzztime "{{TIME}}"
    done

# regenerate sqlc bindings from migrations-sqlite/ + queries/
[group('build')]
gen:
    mise exec -- sqlc generate

# fail if generated code is stale relative to the schema and queries
[group('build')]
gen-check: gen
    git diff --exit-code -- internal/store/sqlite/gen

# the full CI gate — run locally before pushing
[group('build')]
check: lint lint-workflows test gen-check tidy-check

# Mirrors gen-check: regenerate, then fail if the tree moved. `tidy` on its
# own enforced nothing — it just ran the command — so the actual gate lived
# inline in ci.yml, where a contributor running `just check` never saw it. A
# stale go.sum breaks the container build rather than the Go build, which is
# the kind of failure that should not wait for CI to find.
[group('build')]
[doc('fail if go.mod or go.sum is stale')]
tidy-check:
    mise exec -- go mod tidy
    git diff --exit-code -- go.mod go.sum

# Dependabot covers go.mod, Actions and the Dockerfile base images, but
# cannot see mise.toml, so the tool pins there fell a minor version or
# more behind each without anything proposing a bump. This is the manual
# check for those, plus direct Go modules for a single view.
[group('build')]
[doc('list mise tool pins and direct Go modules with newer versions')]
outdated:
    mise outdated --bump --no-global
    mise exec -- go list -m -u -f '{{{{if and (not .Indirect) .Update}}{{{{.Path}} {{{{.Version}} -> {{{{.Update.Version}}{{{{end}}' all

# ── run ───────────────────────────────────────────────

# one sync pass, writing nothing — the intended first run
[group('run')]
dry-run:
    mise exec -- go run ./cmd/difmsync sync --dry-run

# one sync pass, writing to the configured playlist
[group('run')]
sync:
    mise exec -- go run ./cmd/difmsync sync

# run continuously on DIFMSYNC_INTERVAL
[group('run')]
loop:
    mise exec -- go run ./cmd/difmsync sync --loop

# one-time Spotify OAuth consent
[group('run')]
auth:
    mise exec -- go run ./cmd/difmsync auth

# Paste-the-URL consent. Nothing listens, so the redirect URI only has to
# be registered with Spotify, not reachable — which is what makes this the
# fallback when the browser is not on the machine running the sync.
[group('run')]
[doc('one-time Spotify consent without a callback listener')]
auth-manual:
    mise exec -- go run ./cmd/difmsync auth --manual

# list the review queue
[group('run')]
review:
    mise exec -- go run ./cmd/difmsync review

# ledger totals and watermark
[group('run')]
status:
    mise exec -- go run ./cmd/difmsync status

# ── ops ───────────────────────────────────────────────

# Migrations are applied by the binary at boot through goose's library,
# not this CLI — but the CLI is the way to inspect what actually ran on a
# database, which is the first question when a deploy misbehaves.
[group('ops')]
[doc('show which migrations have been applied to the local database')]
migrate-status:
    @mise exec -- bash -cu 'goose -dir migrations-sqlite sqlite3 "$DIFMSYNC_DB_PATH" status'

[group('ops')]
[doc('list synced tracks with their DI.fm ids (needed by resync-track)')]
ledger *ARGS:
    mise exec -- go run ./cmd/difmsync ledger {{ARGS}}

# Clears the track's ledger row AND rewinds the watermark. Both suppress a
# re-add, and clearing only the ledger is a silent no-op — the watermark
# filters at fetch time, so the like is never retrieved. `--forget` does
# both on its own; `--all` is deliberately NOT passed, because it would
# clear the watermark instead of rewinding it and re-read all of history.
# Find ids with `just ledger`, then `just sync` to actually re-add.
# Example: just resync-track 3057639
[group('ops')]
[doc('re-add ONE track you deleted from Spotify (takes a DI.fm track id)')]
resync-track ID:
    mise exec -- go run ./cmd/difmsync resync --forget={{ID}}

# Nothing already synced is forgotten, so this adds nothing that is already
# in the playlist. Useful after changing matching thresholds, or to pick up
# likes that predate the current watermark.
[group('ops')]
[doc('clear the watermark so the next sync re-reads the full like history')]
resync-all:
    mise exec -- go run ./cmd/difmsync resync --all

# For recovering from a restored or lost database. Safe: each pass reconciles
# against the playlist's live contents before adding, so tracks already there
# are recorded rather than duplicated.
[group('ops')]
[doc('drop the whole ledger and rebuild it from the playlist on next sync')]
resync-rebuild:
    mise exec -- go run ./cmd/difmsync resync --forget-all

# `difmsync backup` rather than `sqlite3 .backup`: it is the same
# VACUUM INTO under the hood, but it also runs inside the container,
# which ships no sqlite3. One code path for the local database and the
# deployed one beats two that can drift.
[group('ops')]
[doc('take a consistent backup of the database (holds the Spotify refresh token)')]
backup DEST="":
    #!/usr/bin/env bash
    set -euo pipefail
    # Timestamped by default. A fixed name worked exactly once: the command
    # refuses to overwrite an existing snapshot (it may be the only copy of
    # a refresh token), so a constant default turned every run after the
    # first into an error.
    dest='{{DEST}}'
    [ -n "$dest" ] || dest="./tmp/difmsync-backup-$(date +%Y%m%d-%H%M%S).db"
    mise exec -- go run ./cmd/difmsync backup --to "$dest"

# open the local SQLite database
[group('ops')]
db:
    mise exec -- bash -cu 'sqlite3 "$DIFMSYNC_DB_PATH"'

# The CHANGELOG section for one version, as the GitHub release's notes.
# release.yml calls this, so what a release will say can be previewed
# locally. Fails if the section is missing or empty: a release whose notes
# are GitHub's PR list says nothing an operator can act on.
[group('build')]
[doc('print the CHANGELOG section for VERSION (e.g. 1.2.0); fails if absent')]
release-notes VERSION:
    #!/usr/bin/env bash
    set -euo pipefail
    notes=$(awk -v v="{{VERSION}}" 'index($0, "## [" v "]") == 1 {f=1; next} /^## \[/ {f=0} /^\[[^]]+\]: / {f=0} f' CHANGELOG.md)
    if [ -z "$(tr -d '[:space:]' <<<"$notes")" ]; then
        echo "no CHANGELOG.md section for {{VERSION}}" >&2
        exit 1
    fi
    printf '%s\n' "$notes"
