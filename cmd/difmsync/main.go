// Command difmsync mirrors DI.fm liked tracks into a Spotify playlist.
//
// Subcommands:
//
//	auth    one-time Spotify OAuth consent; stores the refresh token
//	sync    one pass (--dry-run) or a continuous loop (--loop)
//	review  inspect and resolve the review queue
//	status  recent sync runs and ledger totals; --check is the healthcheck
//	backup  consistent snapshot of the database
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/status"
	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
	"github.com/mjrossi/difm-spotify-sync/pkg/difm"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

const defaultAccountLabel = "default"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	// Signal-aware root context: SIGINT/SIGTERM cancel mid-pass, which
	// the engine treats as a clean stop with the watermark unadvanced.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return newApp().Run(ctx, os.Args)
}

// version is stamped at build time with
// -ldflags="-X main.version=<tag>"; the release workflow passes the git
// tag and the Dockerfile forwards it as a build arg.
//
// It is deliberately not a constant. An operator filing a bug report is
// a stranger running a published image, and "which version" is the first
// question every such report has to answer — so an unstamped build must
// still say something useful rather than a hardcoded number that is
// wrong for every build that is not a release.
var version = ""

// buildVersion resolves what this binary calls itself, preferring the
// stamped tag and falling back to whatever the toolchain recorded.
//
// The fallback matters because three kinds of build reach an operator
// and only one is stamped: the released image, a `go install` from the
// module path, and a local `go build` from a checkout. The build info
// covers the other two — an install records the real version, and a
// build from a checkout records a pseudo-version carrying the commit
// and a +dirty marker, which is exactly what a contributor's bug report
// needs.
//
// Reading Settings["vcs.revision"] separately would be dead code: the
// toolchain folds that revision into Main.Version itself, and a build
// with no VCS info (`-buildvcs=false`) has neither. So "(devel)" and the
// empty string both mean nothing was recorded, and both land on "dev".
func buildVersion() string {
	if version != "" {
		return version
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	return "dev"
}

// buildEngine assembles a sync engine from the sync command's flags and
// clients already built from them. It is split out of the command so a
// test can check what the engine is actually given — backups above all,
// whose absence nothing else notices: the daemon runs and syncs, and the
// operator discovers there are no snapshots on the day one is needed.
func buildEngine(c *cli.Command, store *sqlite.Store, dfm *difm.Client, sp *spotify.Client,
	account sqlite.Account, log *slog.Logger,
) *syncer.Engine {
	return &syncer.Engine{
		DiFM:       dfm,
		Spotify:    sp,
		Store:      store,
		Account:    account,
		PlaylistID: account.SpotifyPlaylistID,
		Thresholds: syncer.Thresholds{
			Auto:   c.Float("auto-threshold"),
			Review: c.Float("review-threshold"),
		},
		Log:     log,
		Backups: backupsFrom(c),
	}
}

// backupsFrom reads the daily-snapshot settings off the sync command.
//
// A one-shot `sync` (a `docker compose run` debugging invocation, most
// often) still takes today's snapshot — that write is harmless even
// there: same database, idempotent by day. Pruning the backup directory
// down to --backup-keep as a side effect of a debugging one-shot is not
// harmless, so Keep is zero without --loop; the daemon is the only path
// that prunes.
func backupsFrom(c *cli.Command) *syncer.Backups {
	b := &syncer.Backups{Dir: c.String("backup-dir")}
	if c.Bool("loop") {
		b.Keep = c.Int("backup-keep")
	}
	return b
}

// newApp builds the command tree. Separated from run so tests can drive
// the real flag parsing, env-var fallbacks and subcommand wiring rather
// than reaching past them.
func newApp() *cli.Command {
	cmd := &cli.Command{
		Name:    "difmsync",
		Usage:   "sync DI.fm liked tracks into a Spotify playlist",
		Version: buildVersion(),
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name: "db-path", Usage: "SQLite database path",
				Value: "./tmp/difmsync.db", Sources: cli.EnvVars("DIFMSYNC_DB_PATH"),
			},
			&cli.StringFlag{
				Name: "log-format", Usage: "log output format: json|text",
				Value: "json", Sources: cli.EnvVars("DIFMSYNC_LOG_FORMAT"),
			},
			&cli.StringFlag{
				Name: "log-level", Usage: "log level: debug|info|warn|error",
				Value: "info", Sources: cli.EnvVars("DIFMSYNC_LOG_LEVEL"),
			},
			&cli.StringFlag{
				Name: "account", Usage: "account label (multi-account seam)",
				Value: defaultAccountLabel, Sources: cli.EnvVars("DIFMSYNC_ACCOUNT"),
			},
			&cli.StringFlag{
				Name: "api-key", Usage: "DI.fm API key (see docs/difm-api.md)",
				Sources: cli.EnvVars("DIFMSYNC_API_KEY"),
			},
			&cli.StringFlag{
				Name: "member-id", Usage: "DI.fm numeric member id",
				Sources: cli.EnvVars("DIFMSYNC_MEMBER_ID"),
			},
			&cli.StringFlag{
				Name: "network", Usage: "AudioAddict network slug: di|radiotunes|jazzradio|rockradio|classicalradio|zenradio",
				Value: difm.DefaultNetwork, Sources: cli.EnvVars("DIFMSYNC_NETWORK"),
			},
			&cli.StringFlag{
				Name: "playlist-id", Usage: "target Spotify playlist id",
				Sources: cli.EnvVars("DIFMSYNC_PLAYLIST_ID"),
			},
			&cli.StringFlag{
				Name: "spotify-client-id", Sources: cli.EnvVars("DIFMSYNC_SPOTIFY_CLIENT_ID"),
			},
			&cli.StringFlag{
				Name: "spotify-client-secret", Sources: cli.EnvVars("DIFMSYNC_SPOTIFY_CLIENT_SECRET"),
			},
			&cli.StringFlag{
				Name: "spotify-redirect-url", Value: "http://127.0.0.1:8888/callback",
				Sources: cli.EnvVars("DIFMSYNC_SPOTIFY_REDIRECT_URL"),
			},
			&cli.StringFlag{
				Name: "auth-bind",
				Usage: "host the `auth` listener binds to, overriding the redirect URL's host " +
					"(set to 0.0.0.0 in a container, where a published port forwards to eth0, not loopback)",
				Sources: cli.EnvVars("DIFMSYNC_AUTH_BIND"),
			},
			&cli.FloatFlag{
				Name: "auto-threshold", Usage: "score at or above which a match is added unasked",
				Value: 0.85, Sources: cli.EnvVars("DIFMSYNC_AUTO_THRESHOLD"),
			},
			&cli.FloatFlag{
				Name: "review-threshold", Usage: "score at or above which a match is queued for review",
				Value: 0.60, Sources: cli.EnvVars("DIFMSYNC_REVIEW_THRESHOLD"),
			},
		},
		Commands: []*cli.Command{
			syncCommand(),
			authCommand(),
			reviewCommand(),
			resyncCommand(),
			statusCommand(),
			backupCommand(),
		},
	}
	return cmd
}

func newLogger(c *cli.Command) *slog.Logger {
	return newLoggerTo(os.Stderr, c.String("log-format"), c.String("log-level"))
}

// newLoggerTo is newLogger with its inputs spelled out, so a test can
// read what the handler actually writes.
func newLoggerTo(w io.Writer, format, levelName string) *slog.Logger {
	var (
		level slog.Level
		bad   string
	)
	if err := level.UnmarshalText([]byte(levelName)); err != nil {
		bad = levelName
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: readableDuration}

	var log *slog.Logger
	if strings.EqualFold(format, "text") {
		log = slog.New(slog.NewTextHandler(w, opts))
	} else {
		log = slog.New(slog.NewJSONHandler(w, opts))
	}
	if bad != "" {
		// A typo'd DIFMSYNC_LOG_LEVEL that silently becomes "info" is the
		// kind of thing discovered while hunting for missing debug output.
		log.Warn("unrecognized log level; using info", "requested", bad)
	}
	return log
}

// readableDuration writes a time.Duration as Go's own "2h0m0s" rather
// than the integer nanoseconds slog's JSON handler emits by default. The
// JSON format is what the image logs in, and an operator reading
// "interval":7200000000000 for the first time has to stop and count
// digits. The text handler already formats durations this way, so this
// only changes JSON output.
func readableDuration(_ []string, a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindDuration {
		a.Value = slog.StringValue(a.Value.Duration().String())
	}
	return a
}

// mountDiagnostic turns SQLite's "unable to open database file (14)" —
// which names neither the path nor the reason — into something an
// operator can act on.
//
// This is the first thing a container deployment hits when the config
// volume is owned by root and the process is not. docker/entrypoint.sh
// covers the cases it can: it chowns CONFIG_DIR when the top level is
// wrong, and repairs the database and its sidecars by name. What it
// cannot cover is a bind mount whose interior disagrees with PUID/PGID
// in some other way — pointing /config at a NAS export or a snapshotted
// dataset mounts it with the ownership it already has. This message is
// what turns that into a five-second fix instead of a crash loop under
// `restart: unless-stopped`. See docs/deploy.md.
func mountDiagnostic(path string) string {
	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Sprintf("\n  (could not stat %s: %v)", dir, err)
	}
	var owner string
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		owner = fmt.Sprintf(", owned by uid %d gid %d", st.Uid, st.Gid)
	}
	return fmt.Sprintf("\n  %s has mode %s%s; this process runs as uid %d gid %d."+
		"\n  If those disagree, the mounted volume is not writable by the service —"+
		"\n  see the volume ownership section of docs/deploy.md.",
		dir, fi.Mode().Perm(), owner, os.Getuid(), os.Getgid())
}

// openStore opens the database, creating the parent directory if needed,
// and applies migrations. Every subcommand starts here.
func openStore(ctx context.Context, c *cli.Command) (*sqlite.Store, error) {
	path := c.String("db-path")
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create db directory %s: %w", dir, err)
		}
	}
	// The database holds the Spotify refresh token, which grants
	// unattended playlist write access until it is revoked, and the
	// driver would otherwise create the file at the process umask —
	// typically 0644. Created here, before Open, so the file never
	// exists world-readable at all; chmod after the fact leaves a window,
	// however brief, and the token is the one asset worth closing it for.
	// A path carrying a driver query string is passed through untouched:
	// pre-creating it would make a file literally named "x.db?_txlock=...".
	if path != ":memory:" && !strings.Contains(path, "?") {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create %s: %w%s", path, err, mountDiagnostic(path))
		}
		_ = f.Close()
		// Existing databases predate this and are still 0644.
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("restrict permissions on %s: %w", path, err)
		}
	}

	store, err := sqlite.Open(path)
	if err != nil {
		// A corrupt database is not a permissions problem, and its own
		// error already names the restore path — appending the mount
		// diagnostic would hand the operator two contradictory next
		// steps for one failure.
		if errors.Is(err, sqlite.ErrCorrupt) {
			return nil, err
		}
		return nil, fmt.Errorf("%w%s", err, mountDiagnostic(path))
	}
	store.SetLogger(newLogger(c))

	if err := store.Migrate(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func requireFlags(c *cli.Command, names ...string) error {
	var missing []string
	for _, n := range names {
		if strings.TrimSpace(c.String(n)) == "" {
			missing = append(missing, "--"+n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required configuration: %s", strings.Join(missing, ", "))
	}
	return nil
}

// withStore opens the database, runs fn against it, and closes it.
//
// Only the open and close are shared. Loading the account deliberately is
// not: `sync` and `auth` call EnsureAccount, which creates the row, and the
// rest call requireAccount, which demands one. Folding that in would blur a
// distinction the two exist to keep — see requireAccount below.
func withStore(ctx context.Context, c *cli.Command, fn func(*sqlite.Store) error) error {
	store, err := openStore(ctx, c)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	return fn(store)
}

// requireAccount loads the configured account, turning the store's bare
// "no rows" into the one thing the operator can act on.
//
// Every subcommand that reads an existing account needs this same
// translation: `auth` is what creates the row, and until it has run there
// is nothing to read. sync and auth deliberately do not go through here —
// they call EnsureAccount, which creates the row rather than requiring it.
func requireAccount(ctx context.Context, c *cli.Command, store *sqlite.Store) (sqlite.Account, error) {
	account, err := store.GetAccount(ctx, c.String("account"))
	if err != nil {
		return sqlite.Account{}, fmt.Errorf("no account %q yet — run `difmsync auth` first: %w",
			c.String("account"), err)
	}
	return account, nil
}

// nonEmptyEnv is cli.EnvVars with one difference: a variable that is
// present but empty counts as absent. urfave/cli up to 3.13 marked a flag
// set the moment the variable existed, even when the value was "" and the
// parse was skipped, so DIFMSYNC_STATUS_MAX_AGE= in a compose file or
// .env.local silently pinned max-age to the declared 45m instead of
// deriving it. 3.15 skips an empty source itself; this stays as a guard
// that does not depend on the library version, since a regression there
// would be silent, and the empty-env test pins the behavior either way.
type nonEmptyEnv string

func (e nonEmptyEnv) Lookup() (string, bool) {
	v, ok := os.LookupEnv(string(e))
	return v, ok && strings.TrimSpace(v) != ""
}
func (e nonEmptyEnv) IsFromEnv() bool  { return true }
func (e nonEmptyEnv) Key() string      { return string(e) }
func (e nonEmptyEnv) String() string   { return fmt.Sprintf("environment variable %q", string(e)) }
func (e nonEmptyEnv) GoString() string { return fmt.Sprintf("nonEmptyEnv(%q)", string(e)) }

// Flags defined on more than one subcommand, built here rather than written
// out per command. --max-age was two literals with the same env source, which
// is the shape of drift TestConfigSurfaceIsDocumentedAndConsistent now also
// guards against; these constructors are what make that guard trivially true
// rather than merely checked.
func maxAgeFlag(usage string) cli.Flag {
	return &cli.DurationFlag{
		Name: "max-age", Value: 45 * time.Minute,
		Usage:       usage,
		DefaultText: "3 × --interval; 45m at the default 15m",
		Sources:     cli.NewValueSourceChain(nonEmptyEnv("DIFMSYNC_STATUS_MAX_AGE")),
	}
}

// intervalFlag is shared by sync and status. status needs it only to
// derive max-age (see effectiveMaxAge); one definition keeps the two
// defaults from drifting, which the config-drift test also asserts.
func intervalFlag(usage string) cli.Flag {
	return &cli.DurationFlag{
		Name: "interval", Value: 15 * time.Minute,
		Usage:   usage,
		Sources: cli.EnvVars("DIFMSYNC_INTERVAL"),
	}
}

// effectiveMaxAge returns the freshness window the health rule uses.
// Unset, it follows the interval: a probe that is red between every
// pair of passes at a long interval is wrong, not strict, and restart
// policies ignore health, so the mistake is silent. Set, it is the
// operator's number. The declared default stays 45m, which is 3 × the
// default interval — so the README, the Dockerfile and the config-drift
// test are untouched and an unchanged deployment sees no difference.
// The interval is clamped to syncer.MinInterval first, the same floor
// Loop applies, so an unreasonably small --interval doesn't also produce
// an unreasonably small derived max-age.
func effectiveMaxAge(c *cli.Command) time.Duration {
	if c.IsSet("max-age") {
		return c.Duration("max-age")
	}
	return 3 * max(c.Duration("interval"), syncer.MinInterval)
}

func jsonFlag(usage string) cli.Flag {
	return &cli.BoolFlag{Name: "json", Usage: usage}
}

func limitFlag(value int, usage string) cli.Flag {
	return &cli.IntFlag{Name: "limit", Value: value, Usage: usage}
}

// backupDirFlag is shared by sync and status, the same way maxAgeFlag is.
// sync takes snapshots there; status (and /status.json, /healthz) only
// reads the directory listing to report the newest one's date. One
// definition keeps the two defaults from drifting, which
// TestConfigSurfaceIsDocumentedAndConsistent also asserts.
func backupDirFlag(usage string) cli.Flag {
	return &cli.StringFlag{
		Name:    "backup-dir",
		Usage:   usage,
		Sources: cli.EnvVars("DIFMSYNC_BACKUP_DIR"),
	}
}

func syncCommand() *cli.Command {
	return &cli.Command{
		Name:  "sync",
		Usage: "run a sync pass",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "dry-run",
				Usage: "score everything and report, but write nothing to Spotify",
			},
			&cli.BoolFlag{
				Name:  "loop",
				Usage: "run continuously on --interval instead of exiting after one pass",
			},
			intervalFlag("how often the loop runs a pass"),
			&cli.StringFlag{
				Name: "http-addr",
				Usage: "serve the read-only /healthz and /status.json endpoints on this " +
					"address (empty disables them; only applies with --loop)",
				Sources: cli.EnvVars("DIFMSYNC_HTTP_ADDR"),
			},
			&cli.StringFlag{
				Name: "auth-http-addr",
				Usage: "serve the one-time Spotify consent flow on this address while there " +
					"is no refresh token, instead of exiting (empty keeps the old behavior; " +
					"only applies with --loop)",
				Sources: cli.EnvVars("DIFMSYNC_AUTH_HTTP_ADDR"),
			},
			maxAgeFlag("how stale the last clean pass may be before /healthz reports unhealthy"),
			backupDirFlag("take one verified snapshot per day into this directory after a clean pass " +
				"(empty disables; the image defaults it to /config/backups)"),
			&cli.IntFlag{
				Name: "backup-keep", Value: 14,
				Usage:   "how many daily snapshots to keep; 0 keeps every one",
				Sources: cli.EnvVars("DIFMSYNC_BACKUP_KEEP"),
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if err := requireFlags(c, "api-key", "member-id", "playlist-id",
				"spotify-client-id", "spotify-client-secret"); err != nil {
				return err
			}
			log := newLogger(c)

			return withStore(ctx, c, func(store *sqlite.Store) error {
				account, err := store.EnsureAccount(ctx, c.String("account"),
					c.String("member-id"), c.String("playlist-id"))
				if err != nil {
					return err
				}

				auth := spotify.NewAuthenticator(c.String("spotify-client-id"),
					c.String("spotify-client-secret"), c.String("spotify-redirect-url"))

				difmClient := difm.New(c.String("api-key"), c.String("member-id"))
				difmClient.Network = c.String("network")
				difmClient.Logf = func(format string, args ...any) {
					log.Warn(fmt.Sprintf(format, args...))
				}

				// Engine construction is behind a closure rather than inline
				// because the daemon may have to wait for consent before a
				// Spotify client can exist at all. Both callers below reach it
				// with a refresh token already in hand, so nothing downstream
				// has to reason about a half-authenticated engine.
				//
				// rotated, when non-nil, is told each rotated refresh token
				// once it is persisted, so the caller knows which token the
				// engine is presenting; see syncRunner.loop.
				newEngine := func(ctx context.Context, account sqlite.Account, rotated func(string)) (*syncer.Engine, error) {
					// Persist a rotated refresh token as Spotify issues it. Held
					// only in memory, a rotation survives until the next restart
					// and then leaves the daemon presenting a dead token — with
					// the interactive consent step as the only way back.
					sp, err := auth.Client(ctx, account.SpotifyRefreshToken, func(tok string) error {
						log.Info("spotify rotated the refresh token; persisting")
						if err := store.SetSpotifyRefreshToken(ctx, account.ID, tok); err != nil {
							return err
						}
						if rotated != nil {
							rotated(tok)
						}
						return nil
					})
					if err != nil {
						return nil, err
					}

					// Name the playlist in the log before writing to it, so a
					// misconfigured id is obvious rather than silently wrong.
					if name, err := sp.PlaylistName(ctx, account.SpotifyPlaylistID); err != nil {
						// A dead grant is not a wrong playlist id — the probe
						// already asked the token endpoint, and it said no.
						// Returning it typed rather than logging and carrying
						// on lets syncRunner clear the token and re-enter
						// consent right now, instead of after a jittered
						// failing pass discovers the same thing on its own.
						// The one-shot path exits with this same typed
						// error, which is what it wants too.
						if errors.Is(err, spotify.ErrGrantRevoked) {
							return nil, err
						}
						// Logged, not swallowed: this is the loudest early signal
						// that the deployment is pointed at the wrong playlist, or
						// that the grant lost its scopes. Discarding it defeats
						// the entire point of the check.
						log.Warn("could not read target playlist",
							"id", account.SpotifyPlaylistID, "err", err)
					} else {
						log.Info("target playlist", "id", account.SpotifyPlaylistID, "name", name)
					}

					return buildEngine(c, store, difmClient, sp, account, log), nil
				}

				if !c.Bool("loop") {
					// The endpoints only exist for the lifetime of the process,
					// so serving them for one pass would mean a listener that
					// disappears before anything could poll it. Saying so beats
					// ignoring the flag: a compose file with --http-addr and no
					// --loop otherwise looks configured and answers nothing.
					if c.String("http-addr") != "" {
						log.Warn("--http-addr is ignored without --loop; the status endpoints "+
							"are served only by the sync loop",
							"addr", c.String("http-addr"))
					}
					// The same warning for the same reason, and it matters
					// more here: the image's ENV block sets this for every
					// container, so `docker compose run connector sync`
					// inherits a consent server it will never start and
					// fails with ErrNoCredentials instead.
					if c.String("auth-http-addr") != "" {
						log.Warn("--auth-http-addr is ignored without --loop; the consent flow "+
							"is served only by the sync loop (use `difmsync auth` for a one-shot)",
							"addr", c.String("auth-http-addr"))
					}
					engine, err := newEngine(ctx, account, nil)
					if err != nil {
						return err
					}
					_, err = engine.RunOnce(ctx, c.Bool("dry-run"))
					return err
				}

				// The one step that cannot run headless, handled in-process.
				//
				// Returning ErrNoCredentials from await is what made a
				// missing token a crash loop rather than a prompt: the
				// process exits, `restart: unless-stopped` starts it again,
				// and the operator sees the same line forever with nothing
				// to act on. With --auth-http-addr set the daemon instead
				// serves the consent flow and waits, so the whole
				// deployment is `up -d` plus one click.
				//
				// Unset, the old behavior is preserved exactly, which is
				// what a workstation running `difmsync sync --loop` wants:
				// fail loudly and tell the operator to run `difmsync auth`.
				runner := syncRunner{
					store: store,
					label: c.String("account"),
					log:   log,
					await: func(ctx context.Context, account sqlite.Account) error {
						authAddr := c.String("auth-http-addr")
						if authAddr == "" {
							return fmt.Errorf("%w; set --auth-http-addr for the daemon to serve consent itself",
								spotify.ErrNoCredentials)
						}
						flow, err := newConsentFlow(auth, store, account.ID)
						if err != nil {
							return err
						}
						return awaitConsent(ctx, authAddr, c.String("spotify-redirect-url"), flow, log)
					},
					loop: func(ctx context.Context, account sqlite.Account) (string, error) {
						// The token this engine presents: the stored one it
						// is built from, until Spotify rotates it. Guarded
						// because the token source calls back from whichever
						// goroutine needed a fresh access token.
						var mu sync.Mutex
						held := account.SpotifyRefreshToken
						heldNow := func() string {
							mu.Lock()
							defer mu.Unlock()
							return held
						}
						engine, err := newEngine(ctx, account, func(tok string) {
							mu.Lock()
							defer mu.Unlock()
							held = tok
						})
						if err != nil {
							return heldNow(), err
						}
						err = engine.Loop(ctx, c.Duration("interval"), c.Bool("dry-run"))
						return heldNow(), err
					},
				}
				loop := runner.run
				addr := c.String("http-addr")
				if addr == "" {
					return loop(ctx)
				}
				return serveWhile(ctx, addr,
					status.Handler(store, c.String("account"), effectiveMaxAge(c), buildVersion(),
						c.String("backup-dir"), log),
					log, loop)
			})
		},
	}
}

// workDrainTimeout bounds how long serveWhile waits for the sync loop to
// stop after the status server has died. Sized to let the pass in flight
// finish its Spotify write and close its sync_runs row; past that, the
// restart policy is a better answer than waiting.
const workDrainTimeout = 30 * time.Second

// serveWhile runs the read-only status endpoints for as long as work is
// running, and returns whichever of the two finishes first.
//
// Deliberately hand-rolled rather than reaching for errgroup:
// golang.org/x/sync is an indirect dependency today, and promoting it to
// a direct one for a WaitGroup with an error slot is not a trade this
// project makes (see CLAUDE.md on adding dependencies).
//
// The ordering matters. The listener is opened before work starts, so a
// bad --http-addr fails immediately and loudly instead of leaving a
// daemon that syncs fine but silently answers nothing — which reads as a
// dead service to whatever is polling it.
func serveWhile(
	ctx context.Context,
	addr string,
	h http.Handler,
	log *slog.Logger,
	work func(context.Context) error,
) error {
	srv, err := serveHTTP(ctx, addr, "the status endpoints", h)
	if err != nil {
		return err
	}
	log.Info("status endpoints listening", "addr", srv.Addr.String(),
		"routes", "/healthz /status.json")
	defer srv.stop(log)

	// Cancelable so the server-died path can stop the sync loop rather
	// than abandon it. Without this, returning below unwinds into the
	// caller's `defer store.Close()` while a pass is still running, and
	// the database closes underneath an in-flight FinishRun — which turns
	// the last line of the log an operator is reading into a spurious
	// "sql: database is closed" on top of the real failure.
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()

	workErr := make(chan error, 1)
	go func() { workErr <- work(workCtx) }()

	select {
	case err := <-srv.Err:
		// The server died on its own. The sync loop may still be fine,
		// but it is now unobservable — and an unobservable daemon is the
		// exact failure this endpoint exists to prevent. Surface it and
		// let the restart policy start a whole one.
		//
		// Wind the loop down first. Engine.Loop returns on cancellation
		// once the pass in flight finishes, so this waits for a clean
		// stopping point rather than cutting one short. The timeout keeps
		// a wedged pass from holding the process open forever; the
		// restart policy is the backstop for that case.
		stopWork()
		select {
		case werr := <-workErr:
			// The server error is what gets returned, so this is the only
			// place a loop failure in the same window would surface.
			if werr != nil && !errors.Is(werr, context.Canceled) {
				log.Warn("sync loop stopped with an error while the status server was failing",
					"err", werr)
			}
		case <-time.After(workDrainTimeout):
			log.Warn("sync loop did not stop within the drain timeout",
				"timeout", workDrainTimeout)
		}
		if err != nil {
			return fmt.Errorf("status server: %w", err)
		}
		return nil
	case err := <-workErr:
		return err
	}
}

func reviewCommand() *cli.Command {
	return &cli.Command{
		Name:  "review",
		Usage: "list or resolve queued tracks that did not auto-add",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "status", Value: "pending", Usage: "pending|approved|rejected"},
			limitFlag(50, "how many queue items to show"),
			&cli.IntFlag{Name: "approve", Usage: "approve a DI.fm track id: add its candidate to the playlist"},
			&cli.IntFlag{Name: "candidate", Value: 1, Usage: "which candidate to approve, 1-based (see --approve)"},
			&cli.IntFlag{Name: "reject", Usage: "mark a DI.fm track id rejected"},
			jsonFlag("emit JSON instead of a table"),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			return withStore(ctx, c, func(store *sqlite.Store) error {
				account, err := requireAccount(ctx, c, store)
				if err != nil {
					return err
				}

				if id := c.Int("approve"); id != 0 {
					return approveReview(ctx, c, store, account, int64(id))
				}
				if id := c.Int("reject"); id != 0 {
					ok, err := store.ResolveReview(ctx, account.ID, int64(id), "rejected")
					if err != nil {
						return err
					}
					if !ok {
						return fmt.Errorf("no queued track with DI.fm id %d", id)
					}
					fmt.Printf("rejected %d\n", id)
					return nil
				}

				items, err := store.ListReview(ctx, account.ID, c.String("status"), c.Int("limit"))
				if err != nil {
					return err
				}
				if c.Bool("json") {
					enc := json.NewEncoder(os.Stdout)
					enc.SetIndent("", "  ")
					return enc.Encode(newReviewItemsJSON(items))
				}
				if len(items) == 0 {
					fmt.Println("review queue is empty")
					return nil
				}
				for _, it := range items {
					fmt.Printf("\n[%d] %s — %s\n", it.DifmTrackID, it.Artist, it.Title)
					fmt.Printf("    reason=%s best=%.3f duration=%ds\n", it.Reason, it.BestScore, it.DurationSec)
					for i, cand := range it.Candidates {
						fmt.Printf("      %d. %.3f  %s — %s  (%ds)  %s\n",
							i+1, cand.Score, cand.Artist, cand.Title, cand.DurationSec, cand.Why)
					}
					if it.DetailsURL != "" {
						fmt.Printf("    %s\n", it.DetailsURL)
					}
				}
				fmt.Printf("\n%d item(s). Resolve with --approve=<id> or --reject=<id>.\n", len(items))
				return nil
			})
		},
	}
}

// approveReview adds a queued item's chosen candidate to the playlist,
// records it in the ledger, and marks the queue row approved.
//
// Approval used to flip the status column and stop there, which was a
// permanent no-op: the watermark has long since moved past the like, so
// nothing would ever revisit it and the track never reached Spotify.
func approveReview(ctx context.Context, c *cli.Command, store *sqlite.Store,
	account sqlite.Account, trackID int64,
) error {
	if err := requireFlags(c, "spotify-client-id", "spotify-client-secret"); err != nil {
		return fmt.Errorf("approving adds to Spotify, so credentials are needed: %w", err)
	}

	item, err := store.GetReviewItem(ctx, account.ID, trackID)
	if err != nil {
		return fmt.Errorf("no queued track with DI.fm id %d: %w", trackID, err)
	}
	if len(item.Candidates) == 0 {
		return fmt.Errorf("track %d has no candidates to approve (reason=%s); "+
			"nothing on Spotify was matched to it", trackID, item.Reason)
	}

	n := c.Int("candidate")
	if n < 1 || n > len(item.Candidates) {
		return fmt.Errorf("--candidate=%d out of range; track %d has %d candidate(s)",
			n, trackID, len(item.Candidates))
	}
	chosen := item.Candidates[n-1]

	log := newLogger(c)
	auth := spotify.NewAuthenticator(c.String("spotify-client-id"),
		c.String("spotify-client-secret"), c.String("spotify-redirect-url"))
	sp, err := auth.Client(ctx, account.SpotifyRefreshToken, func(tok string) error {
		return store.SetSpotifyRefreshToken(ctx, account.ID, tok)
	})
	if err != nil {
		return err
	}

	// Same reconciliation rule as a sync pass: check the live playlist
	// before writing, so approving something already present records it
	// rather than duplicating it.
	inPlaylist, err := sp.PlaylistTrackIDs(ctx, account.SpotifyPlaylistID)
	if err != nil {
		return fmt.Errorf("read playlist before approving: %w", err)
	}
	if !inPlaylist[chosen.ID] {
		if err := sp.AddToPlaylist(ctx, account.SpotifyPlaylistID, []string{chosen.ID}); err != nil {
			return err
		}
		log.Info("approved and added", "track", chosen.Artist+" - "+chosen.Title)
	} else {
		log.Info("approved; already in playlist", "track", chosen.Artist+" - "+chosen.Title)
	}

	// Ledger before queue status, matching the sync pass's ordering: a
	// crash here re-approves rather than losing the record of the add.
	if err := store.RecordSynced(ctx, sqlite.SyncedTrack{
		AccountID:      account.ID,
		DifmTrackID:    item.DifmTrackID,
		DifmVoteID:     item.DifmVoteID,
		SpotifyTrackID: chosen.ID,
		PlaylistID:     account.SpotifyPlaylistID,
		Artist:         item.Artist,
		Title:          item.Title,
		MatchScore:     chosen.Score,
		LikedAt:        item.LikedAt,
	}); err != nil {
		return err
	}
	// The bool is checked rather than discarded: this is the one caller
	// the return value was added for. Reaching here means GetReviewItem
	// found the row, so a miss now means it vanished mid-command — worth
	// saying out loud rather than reporting an approval that did nothing.
	found, err := store.ResolveReview(ctx, account.ID, trackID, "approved")
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("review row for track %d disappeared before it could be approved "+
			"(the track was added to the playlist and recorded in the ledger)", trackID)
	}
	fmt.Printf("approved %d -> %s — %s\n", trackID, chosen.Artist, chosen.Title)
	return nil
}

func statusCommand() *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "show ledger totals, the review backlog and the last sync runs",
		Flags: []cli.Flag{
			jsonFlag("emit JSON instead of a table"),
			&cli.BoolFlag{
				Name: "check",
				Usage: "exit non-zero unless a clean sync pass finished within --max-age " +
					"(this is the container healthcheck)",
			},
			limitFlag(status.DefaultRunLimit, "how many recent runs to show"),
			intervalFlag("the daemon's interval; --max-age defaults to three times it"),
			maxAgeFlag("how stale the last clean pass may be before --check fails"),
			backupDirFlag("read the newest snapshot's date from this directory for last backup: " +
				"(empty reports none; the image defaults it to /config/backups)"),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			return withStore(ctx, c, func(store *sqlite.Store) error {
				rep, err := status.Build(ctx, store, c.String("account"),
					effectiveMaxAge(c), c.Int("limit"), buildVersion(), c.String("backup-dir"))
				if err != nil {
					return err
				}

				if c.Bool("check") {
					// One line, no report: this runs as the container
					// healthcheck, where the output lands in `docker inspect`
					// and nothing reads more than the first line of it.
					if !rep.Healthy {
						return errors.New(rep.Reason)
					}
					fmt.Println("ok")
					return nil
				}

				if c.Bool("json") {
					enc := json.NewEncoder(os.Stdout)
					enc.SetIndent("", "  ")
					return enc.Encode(rep)
				}

				printStatus(rep, c.String("backup-dir"))
				return nil
			})
		},
	}
}

func printStatus(rep status.Report, backupDir string) {
	fmt.Printf("account:   %s\n", rep.Account)
	fmt.Printf("playlist:  %s\n", rep.Playlist)
	fmt.Printf("synced:    %d track(s)\n", rep.Synced)
	fmt.Printf("pending:   %d item(s) awaiting review", rep.Pending)
	if rep.Skipped > 0 {
		fmt.Printf(" (+%d skipped non-track(s) recorded)", rep.Skipped)
	}
	fmt.Println()
	if rep.Watermark == "" {
		fmt.Printf("watermark: none — next run reads full history\n")
	} else {
		fmt.Printf("watermark: %s\n", rep.Watermark)
	}
	if rep.Healthy {
		fmt.Printf("health:    ok\n")
	} else {
		fmt.Printf("health:    NOT OK — %s\n", rep.Reason)
	}
	fmt.Printf("version:   %s\n", rep.Version)
	fmt.Printf("schema:    %d\n", rep.SchemaVersion)
	switch {
	case rep.LastSuccessAt != "":
		fmt.Printf("last ok:   %s\n", rep.LastSuccessAt)
	case len(rep.Runs) > 0:
		fmt.Printf("last ok:   none in the last %d runs\n", status.HealthScanLimit)
	}
	switch {
	case rep.ConsecutiveFailures == status.HealthScanLimit && rep.LastSuccessAt == "":
		fmt.Printf("failures:  %d+ since the last clean pass\n", status.HealthScanLimit)
	case rep.ConsecutiveFailures > 0:
		fmt.Printf("failures:  %d since the last clean pass\n", rep.ConsecutiveFailures)
	}
	// rep.LastBackupAt alone cannot tell "backups off" from "configured
	// but never succeeded" — both are the empty string, since Report's
	// json:",omitempty" tag drops the field either way and status.json
	// callers already depend on that wire shape. Rather than reshape
	// Report to carry a second "was this configured" bit for a value
	// nothing but this printer reads, the CLI recovers the distinction
	// from the flag it already has: backupDir is exactly what decided
	// whether Backups.run ever had anywhere to write, so only when it is
	// set does silence mean something worth saying. /status.json and
	// /healthz are unaffected — they still only ever have rep to go on.
	switch {
	case backupDir == "":
		// Backups disabled; say nothing, same as before this fix.
	case rep.LastBackupAt != "":
		// "last backup:" is itself 12 characters, one past the 11-char
		// column every label above lines up to, so the single space here
		// is the closest match rather than a break from the pattern.
		fmt.Printf("last backup: %s\n", rep.LastBackupAt)
	default:
		fmt.Printf("last backup: none\n")
	}

	// The runs table is the whole point of the command's usage string,
	// and until now it promised something it never printed. An empty
	// error column on the newest row is the "it worked" signal.
	fmt.Println()
	if len(rep.Runs) == 0 {
		fmt.Println("no sync runs recorded yet")
		return
	}
	fmt.Printf("%-20s  %-5s  %5s  %5s  %5s  %-21s  %s\n",
		"STARTED", "DRY", "ADDED", "QUEUE", "SKIP", "KIND", "ERROR")
	for _, run := range rep.Runs {
		dry := ""
		if run.DryRun {
			dry = "yes"
		}
		started := run.StartedAt
		if len(started) > 19 {
			started = started[:19]
		}
		fmt.Printf("%-20s  %-5s  %5d  %5d  %5d  %-21s  %s\n",
			started, dry, run.Added, run.Queued, run.Skipped, run.ErrorKind, run.Error)
	}
}
