package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
)

// The CLI layer had no tests, and three of its bugs lived precisely
// there: a listener bound where the callback could not reach it, a
// hard-coded callback path that ignored the configured redirect URL, and
// `resync --forget` quietly dropping an explicit `--all`.

func TestCallbackTarget(t *testing.T) {
	tests := []struct {
		name      string
		redirect  string
		bind      string
		wantAddr  string
		wantPath  string
		wantError bool
	}{
		{
			name:     "default loopback redirect",
			redirect: "http://127.0.0.1:8888/callback",
			wantAddr: "127.0.0.1:8888", wantPath: "/callback",
		},
		{
			// The path is the operator's to choose — it has to match what
			// they registered in the Spotify dashboard. Serving /callback
			// regardless meant a 404 and a five-minute hang.
			name:     "a custom path is honored, not hard-coded",
			redirect: "http://127.0.0.1:9999/spotify/cb",
			wantAddr: "127.0.0.1:9999", wantPath: "/spotify/cb",
		},
		{
			// Without this, `docker compose run --service-ports` still
			// fails: a published port forwards to eth0, not loopback.
			name:     "bind override reaches into a container",
			redirect: "http://127.0.0.1:8888/callback",
			bind:     "0.0.0.0",
			wantAddr: "0.0.0.0:8888", wantPath: "/callback",
		},
		{
			name:     "missing port falls back to the documented default",
			redirect: "http://localhost/callback",
			wantAddr: "localhost:8888", wantPath: "/callback",
		},
		{
			// Spotify calls back to "/" for a pathless redirect URI, so
			// serving "/callback" would 404 and hang until the timeout —
			// the exact failure this derivation exists to prevent.
			name:     "a pathless redirect is served at the root",
			redirect: "http://127.0.0.1:8888",
			wantAddr: "127.0.0.1:8888", wantPath: "/",
		},
		{
			name:     "an explicit root path is preserved",
			redirect: "http://127.0.0.1:8888/",
			wantAddr: "127.0.0.1:8888", wantPath: "/",
		},
		{
			name:      "a bind override carrying a port is rejected",
			redirect:  "http://127.0.0.1:8888/callback",
			bind:      "0.0.0.0:9000",
			wantError: true,
		},
		{
			name:      "an https redirect is rejected rather than bound",
			redirect:  "https://127.0.0.1:8888/callback",
			wantError: true,
		},
		{
			name:      "a redirect with no host is rejected",
			redirect:  "/callback",
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := callbackTarget(tc.redirect, tc.bind)
			if tc.wantError {
				if err == nil {
					t.Fatalf("callbackTarget(%q) = %+v, want an error", tc.redirect, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("callbackTarget(%q): %v", tc.redirect, err)
			}
			if got.Addr != tc.wantAddr {
				t.Errorf("Addr = %q, want %q", got.Addr, tc.wantAddr)
			}
			if got.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", got.Path, tc.wantPath)
			}
		})
	}
}

// clearEnv unsets every DIFMSYNC_* variable for the duration of a test.
// Without it these tests inherit the developer's real configuration —
// .env.local exports live credentials — and assertions about
// missing configuration pass or fail depending on whose machine runs
// them.
//
// It unsets rather than blanks: a present-but-empty variable is not the
// same as an absent one (nonEmptyEnv in main.go depends on exactly that
// difference), so setting each to "" would leave tests starting from a
// state no real deployment is in.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, "DIFMSYNC_") {
			continue
		}
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("unsetenv %s: %v", k, err)
		}
		t.Cleanup(func() {
			if err := os.Setenv(k, v); err != nil {
				t.Fatalf("restore %s: %v", k, err)
			}
		})
	}
}

// runCLI drives the real command tree — flag parsing, env fallbacks and
// subcommand wiring included — against a scratch database.
func runCLI(t *testing.T, dbPath string, args ...string) error {
	t.Helper()
	full := append([]string{"difmsync", "--db-path", dbPath}, args...)
	return newApp().Run(context.Background(), full)
}

// seed builds a database with one account, one ledger row and a
// watermark, which is the state every resync scenario starts from.
func seed(t *testing.T) (string, sqlite.Account) {
	t.Helper()
	clearEnv(t)
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cli.db")

	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	account, err := store.EnsureAccount(ctx, "default", "1", "PL1")
	if err != nil {
		t.Fatalf("ensure account: %v", err)
	}
	if err := store.RecordSynced(ctx, sqlite.SyncedTrack{
		AccountID: account.ID, DifmTrackID: 7, SpotifyTrackID: "sp7",
		PlaylistID: "PL1", Artist: "A", Title: "T",
		// Set deliberately: the watermark sits after this, which is the
		// situation --forget has to cope with, and a zero LikedAt would
		// make the rewind assertion below vacuous.
		LikedAt: seededLike,
	}); err != nil {
		t.Fatalf("RecordSynced: %v", err)
	}
	if err := store.SetWatermark(ctx, account.ID, seededMark); err != nil {
		t.Fatalf("SetWatermark: %v", err)
	}
	// Every scenario built on seed models a deployed, already-authorized
	// daemon, so the fixture has to carry a refresh token: an account
	// without one now reports unhealthy for that reason alone, which would
	// mask whatever the test is actually asserting about health.
	if err := store.SetSpotifyRefreshToken(ctx, account.ID, "seed-refresh-token"); err != nil {
		t.Fatalf("SetSpotifyRefreshToken: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return dbPath, account
}

var (
	seededMark = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	seededLike = time.Date(2026, 2, 14, 9, 30, 0, 0, time.UTC)
)

// inspect reopens the database to assert on persisted state.
func inspect(t *testing.T, dbPath string) (sqlite.Account, int64) {
	t.Helper()
	ctx := context.Background()
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = store.Close() }()

	account, err := store.GetAccount(ctx, "default")
	if err != nil {
		t.Fatalf("GetAccount: %v", err)
	}
	n, err := store.CountSynced(ctx, account.ID)
	if err != nil {
		t.Fatalf("CountSynced: %v", err)
	}
	return account, n
}

// CLAUDE.md is explicit that resync must clear *both* suppressors, and
// that clearing only the ledger is a silent no-op because the watermark
// filters at fetch time.
func TestResyncClearsBothSuppressors(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantLedger    int64
		wantMarkClear bool
		// wantMark, when set, asserts the exact resulting watermark.
		// "not zero" is too weak for the rewind case: a watermark left
		// completely untouched satisfies it just as well as a correct
		// rewind does, which is how the no-op shipped in the first place.
		wantMark time.Time
	}{
		{
			name:       "--forget-all clears ledger and watermark",
			args:       []string{"resync", "--forget-all"},
			wantLedger: 0, wantMarkClear: true,
		},
		{
			name:       "--all clears the watermark, ledger untouched",
			args:       []string{"resync", "--all"},
			wantLedger: 1, wantMarkClear: true,
		},
		{
			// CLAUDE.md: resync must clear *both* suppressors. Dropping
			// the ledger row alone is a silent no-op, because the
			// watermark filters at fetch time and has long since moved
			// past the like. Rewound rather than cleared: --all resets
			// all of history, which is not what was asked for.
			name:       "--forget alone rewinds the watermark past the like",
			args:       []string{"resync", "--forget=7"},
			wantLedger: 0, wantMarkClear: false,
			wantMark: seededLike.Add(-time.Second),
		},
		{
			name:       "--forget with --all clears both",
			args:       []string{"resync", "--forget=7", "--all"},
			wantLedger: 0, wantMarkClear: true,
		},
		{
			// Regression: an unmatched --forget returned early and
			// silently dropped the explicit --all alongside it.
			name:       "a missed --forget must not swallow an explicit --all",
			args:       []string{"resync", "--forget=999999", "--all"},
			wantLedger: 1, wantMarkClear: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, _ := seed(t)
			if err := runCLI(t, dbPath, tc.args...); err != nil {
				t.Fatalf("resync: %v", err)
			}

			account, ledger := inspect(t, dbPath)
			if ledger != tc.wantLedger {
				t.Errorf("ledger rows = %d, want %d", ledger, tc.wantLedger)
			}
			if got := account.WatermarkLikedAt.IsZero(); got != tc.wantMarkClear {
				t.Errorf("watermark cleared = %v, want %v (watermark=%s)",
					got, tc.wantMarkClear, account.WatermarkLikedAt)
			}
			if !tc.wantMark.IsZero() && !account.WatermarkLikedAt.Equal(tc.wantMark) {
				t.Errorf("watermark = %s, want %s — the forgotten like must be re-readable",
					account.WatermarkLikedAt, tc.wantMark)
			}
		})
	}
}

// A --forget that matches nothing, with no other instruction, must fail
// rather than report success having changed nothing.
func TestResyncReportsATotalMiss(t *testing.T) {
	dbPath, _ := seed(t)
	err := runCLI(t, dbPath, "resync", "--forget=999999")
	if err == nil {
		t.Fatal("expected an error when no --forget id matched")
	}
	if !strings.Contains(err.Error(), "none of the") {
		t.Errorf("err = %v, want it to name the miss", err)
	}
}

func TestResyncWithNoFlagsIsAnError(t *testing.T) {
	dbPath, _ := seed(t)
	if err := runCLI(t, dbPath, "resync"); err == nil {
		t.Error("expected `resync` with no flags to explain itself")
	}
}

// Approving a track that was never queued must fail rather than exit
// zero having done nothing.
func TestReviewApproveUnknownTrackFails(t *testing.T) {
	dbPath, _ := seed(t)
	err := runCLI(t, dbPath, "review", "--approve=999999",
		"--spotify-client-id=id", "--spotify-client-secret=secret")
	if err == nil {
		t.Fatal("expected an error approving a track that is not queued")
	}
}

// Approval writes to Spotify, so it must say so rather than failing
// later with an opaque credentials error.
func TestReviewApproveRequiresCredentials(t *testing.T) {
	dbPath, _ := seed(t)
	err := runCLI(t, dbPath, "review", "--approve=7")
	if err == nil {
		t.Fatal("expected an error without Spotify credentials")
	}
	if !strings.Contains(err.Error(), "credentials") {
		t.Errorf("err = %v, want it to name the missing credentials", err)
	}
}

// Every required flag must be reported at once; discovering them one
// run at a time is a miserable first-time experience.
func TestSyncNamesEveryMissingFlag(t *testing.T) {
	clearEnv(t)
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	err := runCLI(t, dbPath, "sync")
	if err == nil {
		t.Fatal("expected `sync` to refuse to run unconfigured")
	}
	for _, want := range []string{
		"--api-key", "--member-id", "--playlist-id",
		"--spotify-client-id", "--spotify-client-secret",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

// The database holds the Spotify refresh token, which grants unattended
// playlist write access until revoked.
func TestOpenStoreRestrictsPermissions(t *testing.T) {
	dbPath, _ := seed(t)
	if err := runCLI(t, dbPath, "status"); err != nil {
		t.Fatalf("status: %v", err)
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("db mode = %o, want 600", perm)
	}
}

// TestOpenStoreSuppressesMountDiagnosticForACorruptDatabase: a corrupt
// database is not a permissions problem, and mountDiagnostic's advice
// (check the volume's uid/gid) contradicts sqlite.ErrCorrupt's own
// (restore from a backup). openStore must report only the one that
// applies.
func TestOpenStoreSuppressesMountDiagnosticForACorruptDatabase(t *testing.T) {
	dbPath, _ := seed(t)
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if err := os.Truncate(dbPath, info.Size()/2); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	err = runCLI(t, dbPath, "status")
	if err == nil {
		t.Fatal("status succeeded against a truncated database")
	}
	if !errors.Is(err, sqlite.ErrCorrupt) {
		t.Errorf("error = %q, want errors.Is ErrCorrupt", err)
	}
	if !strings.Contains(err.Error(), "Restoring") {
		t.Errorf("error = %q, want it to name the restore runbook", err)
	}
	if strings.Contains(err.Error(), "volume ownership") || strings.Contains(err.Error(), "this process runs as uid") {
		t.Errorf("error = %q, carries the mount diagnostic alongside ErrCorrupt's own advice", err)
	}
}

// TestCallbackTargetServesTheDerivedPath closes the gap that let the
// pathless-redirect bug ship: TestCallbackTarget checks the derivation,
// but nothing stood the mux up on the derived path and issued a request.
// The bug was never in the arithmetic — it was in what the server would
// actually answer, which only a request can show.
func TestCallbackTargetServesTheDerivedPath(t *testing.T) {
	for _, redirect := range []string{
		"http://127.0.0.1:8888/callback",
		"http://127.0.0.1:8888",
		"http://127.0.0.1:8888/",
		"http://127.0.0.1:8888/oauth/spotify",
	} {
		t.Run(redirect, func(t *testing.T) {
			target, err := callbackTarget(redirect, "")
			if err != nil {
				t.Fatalf("callbackTarget(%q): %v", redirect, err)
			}

			mux := http.NewServeMux()
			mux.HandleFunc(target.Path, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			// Request the path Spotify will actually call back to — the
			// redirect URL's own path, not the one we derived.
			u, err := url.Parse(redirect)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			path := u.Path
			if path == "" {
				path = "/"
			}
			resp, err := srv.Client().Get(srv.URL + path + "?code=abc&state=xyz")
			if err != nil {
				t.Fatalf("callback request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET %s = %d, want 200 — Spotify's callback would 404 and hang",
					path, resp.StatusCode)
			}
		})
	}
}

// serveWhile is what keeps the sync loop observable, so the properties
// that matter are: the listener is up before work starts, a bad address
// fails loudly rather than leaving a silent daemon, and canceling the
// context stops both halves.
func TestServeWhileServesUntilWorkStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "pong")
	})

	// Port 0 lets the OS pick, but then the test needs the real address.
	// Serving on a listener whose address we recover through a handler
	// hit would be circular, so bind explicitly and read it back.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("probe close: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- serveWhile(ctx, addr, mux, discardLogger(), func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return nil
		})
	}()

	<-started
	resp, err := http.Get("http://" + addr + "/ping")
	if err != nil {
		t.Fatalf("GET /ping: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	// Canceling is the SIGTERM path: the work returns, and serveWhile
	// returns with it rather than hanging on the still-listening server.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveWhile returned %v, want nil on a clean stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serveWhile did not return after the context was canceled")
	}
}

// A daemon that syncs fine but answers nothing reads as dead to whatever
// polls it, so an unusable --http-addr must fail at startup rather than
// being logged and shrugged off.
func TestServeWhileRejectsABadAddress(t *testing.T) {
	ranWork := false
	err := serveWhile(context.Background(), "256.256.256.256:99999", http.NewServeMux(),
		discardLogger(), func(context.Context) error {
			ranWork = true
			return nil
		})
	if err == nil {
		t.Fatal("expected an error for an unbindable address")
	}
	if !strings.Contains(err.Error(), "status endpoints") {
		t.Errorf("err = %v, want it to name what failed to bind", err)
	}
	if ranWork {
		t.Error("work started despite the listener failing")
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// The backup is often the only copy of the Spotify refresh token, and
// restoring one means writing it over the live database. Every property
// here is about not producing something that looks restorable and isn't.
func TestBackupRoundTrip(t *testing.T) {
	dbPath, _ := seed(t)
	dest := filepath.Join(t.TempDir(), "nested", "backup.db")

	if err := runCLI(t, dbPath, "backup", "--to", dest); err != nil {
		t.Fatalf("backup: %v", err)
	}

	// It must open, and carry the ledger the source had.
	account, n := inspect(t, dest)
	if account.Label != "default" {
		t.Errorf("account label = %q, want default", account.Label)
	}
	if n != 1 {
		t.Errorf("synced count = %d, want 1", n)
	}

	// It holds the refresh token, so it must not be group- or
	// world-readable.
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("backup mode = %o, want 600", perm)
	}
}

// SQLite refuses to VACUUM INTO an existing path. That refusal is kept
// rather than papered over with a truncate, because the file it would
// overwrite is frequently the only copy of a refresh token.
func TestBackupRefusesAnExistingDestination(t *testing.T) {
	dbPath, _ := seed(t)
	dest := filepath.Join(t.TempDir(), "backup.db")

	if err := runCLI(t, dbPath, "backup", "--to", dest); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	before, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if err := runCLI(t, dbPath, "backup", "--to", dest); err == nil {
		t.Fatal("expected the second backup to refuse an existing destination")
	}

	after, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reread: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the refused backup modified the existing file")
	}
}

// A wrong --db-path yields a database with no account row. Reporting that
// as a successful backup is the failure mode the verification exists to
// prevent, and leaving the file behind is how it gets restored later by
// someone who never saw the error.
func TestBackupRejectsAndRemovesAnAccountlessSnapshot(t *testing.T) {
	clearEnv(t)
	empty := filepath.Join(t.TempDir(), "empty.db")
	dest := filepath.Join(t.TempDir(), "backup.db")

	err := runCLI(t, empty, "backup", "--to", dest)
	if err == nil {
		t.Fatal("expected a backup of an accountless database to fail")
	}
	if !strings.Contains(err.Error(), "account row") {
		t.Errorf("err = %v, want it to name the missing account row", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("the unusable backup was left at %s", dest)
	}
}

// A failed backup must leave nothing at the destination.
//
// VACUUM INTO does not clean up its own partial output, and the nightly
// cron writes into the same volume as the database — so a full volume
// used to leave a truncated file with a plausible dated name, which is
// exactly what a later restore would copy over the live database. The
// staging directory plus rename means only a verified snapshot ever
// appears at dest.
func TestBackupLeavesNothingBehindOnFailure(t *testing.T) {
	clearEnv(t)
	// A database with no account row fails verification, which stands in
	// for any mid-backup failure: the question is what is left at dest.
	empty := filepath.Join(t.TempDir(), "empty.db")
	dir := t.TempDir()
	dest := filepath.Join(dir, "backup.db")

	if err := runCLI(t, empty, "backup", "--to", dest); err == nil {
		t.Fatal("expected the backup to fail")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("destination %s exists after a failed backup", dest)
	}

	// And no staging directory left lying around either.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		t.Errorf("leftover in the destination directory: %s", e.Name())
	}
}

// The snapshot holds the Spotify refresh token, so it must never be
// world-readable — not even briefly. VACUUM INTO creates its output with
// the process umask (0644 by default) and it can only be chmod'd once the
// copy finishes, so the file is staged inside a 0700 directory instead.
func TestBackupIsNeverWorldReadable(t *testing.T) {
	dbPath, _ := seed(t)
	dir := t.TempDir()
	dest := filepath.Join(dir, "backup.db")

	if err := runCLI(t, dbPath, "backup", "--to", dest); err != nil {
		t.Fatalf("backup: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("backup mode = %o, want 600", perm)
	}
	// The staging directory is what closes the window during the copy;
	// assert it is cleaned up rather than left behind at 0700.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "backup.db" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("destination directory holds %v, want just backup.db", names)
	}
}

// TestStatusCheckIsTheHealthcheckContract exercises `status --check`
// through the CLI, with the exact argv compose.yaml's healthcheck runs.
//
// internal/status covers the health rule itself; what nothing covered was
// the wiring between that rule and the command line. The image's
// HEALTHCHECK runs /healthcheck.sh, which execs `status --check` through
// /difmsync, and reads *only* the exit code — so a renamed flag, a
// subcommand that stops returning an
// error, or --max-age losing its env source all ship green here and
// surface as a container that is permanently unhealthy — a failure mode
// with no error message anywhere, because the check never ran.
func TestStatusCheckIsTheHealthcheckContract(t *testing.T) {
	ctx := context.Background()

	// recordRun writes one finished, non-dry run backdated by age.
	recordRun := func(t *testing.T, dbPath string, accountID int64, age time.Duration) {
		t.Helper()
		store, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer func() { _ = store.Close() }()
		at := time.Now().Add(-age)
		store.SetClock(func() time.Time { return at })
		id, err := store.StartRun(ctx, accountID, false)
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if err := store.FinishRun(ctx, id, sqlite.RunStats{Added: 1}); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
	}

	t.Run("fresh clean pass exits zero", func(t *testing.T) {
		dbPath, account := seed(t)
		recordRun(t, dbPath, account.ID, time.Minute)
		if err := runCLI(t, dbPath, "status", "--check"); err != nil {
			t.Errorf("status --check on a fresh pass = %v, want nil", err)
		}
	})

	t.Run("stale pass exits non-zero", func(t *testing.T) {
		dbPath, account := seed(t)
		recordRun(t, dbPath, account.ID, 3*time.Hour)
		err := runCLI(t, dbPath, "status", "--check")
		if err == nil {
			t.Fatal("status --check on a 3h-old pass = nil, want an error")
		}
		// The message is the healthcheck's only output, and it lands in
		// `docker inspect`. An empty or generic one is why an operator
		// ends up reading source to find out what is wrong.
		if !strings.Contains(err.Error(), "last clean pass") {
			t.Errorf("unhealthy reason = %q, want it to name the stale pass", err)
		}
	})

	t.Run("max-age follows DIFMSYNC_INTERVAL when unset", func(t *testing.T) {
		// seed clears DIFMSYNC_* itself, so DIFMSYNC_INTERVAL is set after
		// seeding (matching the --max-age subtest above) rather than
		// before, where seed's own clearEnv would immediately wipe it.
		dbPath, account := seed(t)
		t.Setenv("DIFMSYNC_INTERVAL", "2h")
		recordRun(t, dbPath, account.ID, 5*time.Hour)
		if err := runCLI(t, dbPath, "status", "--check"); err != nil {
			t.Errorf("5h-old pass at a 2h interval = %v, want nil (max-age should be 6h)", err)
		}
		dbPath, account = seed(t)
		t.Setenv("DIFMSYNC_INTERVAL", "2h")
		recordRun(t, dbPath, account.ID, 7*time.Hour)
		if err := runCLI(t, dbPath, "status", "--check"); err == nil {
			t.Error("7h-old pass at a 2h interval = nil, want an error")
		}
	})

	t.Run("before auth exits non-zero", func(t *testing.T) {
		// The pre-auth window is why compose.yaml sets a 30m start_period.
		// A fresh deployment has no account row at all, and the check has
		// to fail rather than panic on the missing row.
		clearEnv(t)
		dbPath := filepath.Join(t.TempDir(), "empty.db")
		if err := runCLI(t, dbPath, "status", "--check"); err == nil {
			t.Error("status --check with no account = nil, want an error")
		}
	})

	t.Run("--max-age reads DIFMSYNC_STATUS_MAX_AGE", func(t *testing.T) {
		// docs/deploy.md tells operators to shrink --max-age to see the
		// unhealthy branch without waiting out a real stall, and the
		// compose healthcheck has no way to pass a flag — it goes through
		// the environment or not at all.
		dbPath, account := seed(t)
		recordRun(t, dbPath, account.ID, 10*time.Minute)
		if err := runCLI(t, dbPath, "status", "--check"); err != nil {
			t.Fatalf("precondition: 10m-old pass should be healthy at the default max-age: %v", err)
		}
		t.Setenv("DIFMSYNC_STATUS_MAX_AGE", "1s")
		if err := runCLI(t, dbPath, "status", "--check"); err == nil {
			t.Error("DIFMSYNC_STATUS_MAX_AGE=1s did not make a 10m-old pass unhealthy")
		}
	})
}

// TestEffectiveMaxAge: unset, the freshness window follows the interval.
// A fixed 45m at a 2h interval is a probe that is red between every pair
// of passes — wrong, not strict — and restart policies ignore health, so
// nothing visibly breaks. Set, the operator's number wins.
func TestEffectiveMaxAge(t *testing.T) {
	clearEnv(t)
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		want time.Duration
	}{
		{"defaults agree", nil, nil, 45 * time.Minute},
		{"unset follows the interval", []string{"--interval", "2h"}, nil, 6 * time.Hour},
		{"flag wins", []string{"--interval", "2h", "--max-age", "1h"}, nil, time.Hour},
		{"env wins", []string{"--interval", "2h"}, map[string]string{"DIFMSYNC_STATUS_MAX_AGE": "90m"}, 90 * time.Minute},
		{"env interval", nil, map[string]string{"DIFMSYNC_INTERVAL": "30m"}, 90 * time.Minute},
		{"empty env derives", []string{"--interval", "2h"}, map[string]string{"DIFMSYNC_STATUS_MAX_AGE": ""}, 6 * time.Hour},
		{"interval below the floor is clamped first", []string{"--interval", "30s"}, nil, 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var got time.Duration
			cmd := &cli.Command{
				Flags:  []cli.Flag{intervalFlag(""), maxAgeFlag("")},
				Action: func(_ context.Context, c *cli.Command) error { got = effectiveMaxAge(c); return nil },
			}
			if err := cmd.Run(context.Background(), append([]string{"x"}, tc.args...)); err != nil {
				t.Fatalf("run: %v", err)
			}
			if got != tc.want {
				t.Errorf("effectiveMaxAge = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestSyncBackupFlagsAreWired proves --backup-dir/--backup-keep exist on
// `sync` with the right identity — the right env var and the right
// default. TestBuildEngineWiresBackups proves the engine is handed what
// they say; the write path itself — one snapshot a day, pruning, the
// dry-run/failed-pass/backup-failure cases — is covered end to end by
// internal/syncer/backup_test.go, which drives RunOnce directly against
// a real store. TestConfigSurfaceIsDocumentedAndConsistent separately
// pins the env var name, the README row and the Dockerfile default
// against this flag's own default.
func TestSyncBackupFlagsAreWired(t *testing.T) {
	app := newApp()
	var sync *cli.Command
	for _, c := range app.Commands {
		if c.Name == "sync" {
			sync = c
		}
	}
	if sync == nil {
		t.Fatal("no sync command registered")
	}

	var dirFlag, keepFlag cli.Flag
	for _, f := range sync.Flags {
		switch f.Names()[0] {
		case "backup-dir":
			dirFlag = f
		case "backup-keep":
			keepFlag = f
		}
	}

	envVars := func(f cli.Flag) []string {
		ev, ok := f.(interface{ GetEnvVars() []string })
		if !ok {
			t.Fatalf("%s does not expose GetEnvVars", f.Names()[0])
		}
		return ev.GetEnvVars()
	}

	if dirFlag == nil {
		t.Fatal("--backup-dir is not defined on `sync`")
	}
	if got := envVars(dirFlag); len(got) != 1 || got[0] != "DIFMSYNC_BACKUP_DIR" {
		t.Errorf("--backup-dir env vars = %v, want [DIFMSYNC_BACKUP_DIR]", got)
	}
	if sf, ok := dirFlag.(*cli.StringFlag); !ok || sf.Value != "" {
		t.Errorf("--backup-dir default = %+v, want empty (disabled off the CLI)", dirFlag)
	}

	if keepFlag == nil {
		t.Fatal("--backup-keep is not defined on `sync`")
	}
	if got := envVars(keepFlag); len(got) != 1 || got[0] != "DIFMSYNC_BACKUP_KEEP" {
		t.Errorf("--backup-keep env vars = %v, want [DIFMSYNC_BACKUP_KEEP]", got)
	}
	if kf, ok := keepFlag.(*cli.IntFlag); !ok || kf.Value != 14 {
		t.Errorf("--backup-keep default = %+v, want 14", keepFlag)
	}
}

// TestBuildEngineWiresBackups drives the real sync command's flag set
// into buildEngine — the action is swapped out only because the real one
// probes Spotify before it gets that far. Backups are the one engine
// field whose absence nothing notices: the daemon runs and syncs, and
// the missing snapshots surface on the day a restore needs one.
func TestBuildEngineWiresBackups(t *testing.T) {
	clearEnv(t)
	for _, tc := range []struct {
		name string
		args []string
		want syncer.Backups
	}{
		{
			"daemon backs up and prunes",
			[]string{"--loop", "--backup-dir", "/b", "--backup-keep", "3"},
			syncer.Backups{Dir: "/b", Keep: 3},
		},
		// A debugging one-shot may take today's snapshot but must not
		// prune the directory down to --backup-keep as a side effect.
		{
			"one-shot never prunes",
			[]string{"--backup-dir", "/b", "--backup-keep", "3"},
			syncer.Backups{Dir: "/b", Keep: 0},
		},
		{
			"no dir, no backups",
			[]string{"--loop"},
			syncer.Backups{Dir: "", Keep: 14},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp()
			var engine *syncer.Engine
			for _, c := range app.Commands {
				if c.Name == "sync" {
					c.Action = func(_ context.Context, c *cli.Command) error {
						engine = buildEngine(c, nil, nil, nil, sqlite.Account{}, nil)
						return nil
					}
				}
			}
			if err := app.Run(context.Background(), append([]string{"difmsync", "sync"}, tc.args...)); err != nil {
				t.Fatalf("run: %v", err)
			}
			if engine == nil {
				t.Fatal("sync action never ran")
			}
			if engine.Backups == nil {
				t.Fatal("engine.Backups = nil; the daemon would never take a snapshot")
			}
			if diff := cmp.Diff(tc.want, *engine.Backups, cmpopts.IgnoreUnexported(syncer.Backups{})); diff != "" {
				t.Errorf("Backups (-want +got):\n%s", diff)
			}
		})
	}
}

// The image logs JSON, and slog's JSON handler writes a time.Duration as
// integer nanoseconds: "interval":7200000000000 for a 2h interval. Every
// duration the daemon logs must read the way the operator configured it.
func TestJSONLogsWriteDurationsReadably(t *testing.T) {
	var buf bytes.Buffer
	log := newLoggerTo(&buf, "json", "info")
	log.Info("starting sync loop", "interval", 2*time.Hour, "first_run_in", 19*time.Minute+14*time.Second)
	log.WithGroup("retry").Info("rate limited", "after", 90*time.Second)

	out := buf.String()
	for _, want := range []string{
		`"interval":"2h0m0s"`,
		`"first_run_in":"19m14s"`,
		`"retry":{"after":"1m30s"}`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log output lacks %s:\n%s", want, out)
		}
	}
}

// runCLIOut is runCLI with stdout captured, for commands whose output is
// the point.
func runCLIOut(t *testing.T, dbPath string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	app := newApp()
	app.Writer = &out
	full := append([]string{"difmsync", "--db-path", dbPath}, args...)
	err := app.Run(context.Background(), full)
	return out.String(), err
}

// The ledger exists to hand an operator the id `resync --forget` takes,
// so the id has to be in the output, and a search that misses has to say
// so rather than print an empty table.
func TestLedgerShowsTheIDResyncNeeds(t *testing.T) {
	dbPath, _ := seed(t)

	out, err := runCLIOut(t, dbPath, "ledger", "--search=t")
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if !strings.Contains(out, "7 ") || !strings.Contains(out, "resync --forget") {
		t.Errorf("ledger output lacks the DI.fm id or the hint:\n%s", out)
	}

	out, err = runCLIOut(t, dbPath, "ledger", "--search=absent")
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if !strings.Contains(out, `no synced track matches "absent"`) {
		t.Errorf("a missed search should say so, got:\n%s", out)
	}

	out, err = runCLIOut(t, dbPath, "ledger", "--json")
	if err != nil {
		t.Fatalf("ledger --json: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("ledger --json is not JSON: %v\n%s", err, out)
	}
	if len(rows) != 1 || rows[0]["difm_track_id"] != float64(7) {
		t.Errorf("ledger --json = %v, want the one seeded row", rows)
	}
	if _, leaked := rows[0]["AccountID"]; leaked {
		t.Error("ledger --json published a store field name")
	}
}

// --spotify and --candidate both name the track to add. Accepting both
// would make one of them silently win.
func TestReviewApproveRefusesSpotifyWithCandidate(t *testing.T) {
	// No database and no credentials: the refusal must come first.
	dbPath := filepath.Join(t.TempDir(), "none.db")
	err := runCLI(t, dbPath, "review", "--approve=7", "--candidate=2",
		"--spotify=spotify:track:5ctOUUs0G3YaX74CP0B75c")
	if err == nil || !strings.Contains(err.Error(), "pass one") {
		t.Fatalf("err = %v, want a refusal naming both flags", err)
	}
}

// A link to something other than a track must fail on its own terms,
// before the database is opened or credentials are checked; neither
// exists here.
func TestReviewApproveRefusesAnAlbumLink(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "none.db")
	err := runCLI(t, dbPath, "review", "--approve=7",
		"--spotify=https://open.spotify.com/album/5ctOUUs0G3YaX74CP0B75c")
	if err == nil || !strings.Contains(err.Error(), "album links") {
		t.Fatalf("err = %v, want it to say an album link is not a track", err)
	}
}

func TestReviewRematchRequiresCredentials(t *testing.T) {
	dbPath, _ := seed(t)
	err := runCLI(t, dbPath, "review", "--rematch")
	if err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("err = %v, want it to name the missing credentials", err)
	}
}

// Every combination the review command would otherwise silently ignore is
// refused before anything is read or written. --approve with --dry-run is
// the one that matters most: it used to add the track for real. Each case
// asserts its own message, since the seeded database queues nothing and a
// bare "it failed" would pass for an unrelated reason.
func TestReviewRefusesFlagsItWouldIgnore(t *testing.T) {
	dbPath, _ := seed(t)
	creds := []string{"--spotify-client-id=id", "--spotify-client-secret=secret"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--approve=7", "--dry-run"}, "--dry-run applies only to --rematch"},
		{[]string{"--reject=7", "--dry-run"}, "--dry-run applies only to --rematch"},
		{[]string{"--rematch", "--approve=7"}, "run --approve or --reject separately"},
		{[]string{"--rematch", "--reject=7"}, "run --approve or --reject separately"},
		{[]string{"--approve=7", "--reject=7"}, "--approve and --reject"},
		{[]string{"--spotify=spotify:track:5ctOUUs0G3YaX74CP0B75c"}, "--spotify chooses the track"},
		{[]string{"--candidate=2"}, "--candidate chooses the track"},
		{[]string{"--approve=0", "--candidate=2"}, "--approve takes a DI.fm track id"},
		{[]string{"--reject=-1"}, "--reject takes a DI.fm track id"},
		{[]string{"--limit=0"}, "--limit must be at least 1"},
		{[]string{"--rematch", "--json"}, "apply to listing the queue"},
		{[]string{"--rematch", "--status=rejected"}, "apply to listing the queue"},
		{[]string{"--approve=7", "--json"}, "apply to listing the queue"},
	} {
		full := append([]string{"review"}, append(tc.args, creds...)...)
		err := runCLI(t, dbPath, full...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("review %v: err = %v, want it to contain %q", tc.args, err, tc.want)
		}
	}
}

// Flag misuse is reported before the database is opened, so a database
// with no account still says what was wrong with the flags.
func TestReviewFlagMisuseIsReportedBeforeTheStore(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "none.db")
	err := runCLI(t, dbPath, "review", "--approve=7", "--dry-run")
	if err == nil || !strings.Contains(err.Error(), "--dry-run applies only to --rematch") {
		t.Errorf("err = %v; want the flag misuse, not an account error", err)
	}
}

func TestLedgerRefusesANonPositiveLimit(t *testing.T) {
	dbPath, _ := seed(t)
	err := runCLI(t, dbPath, "ledger", "--limit=0")
	if err == nil || !strings.Contains(err.Error(), "--limit must be at least 1") {
		t.Errorf("err = %v; want --limit=0 refused rather than reporting an empty ledger", err)
	}
}
