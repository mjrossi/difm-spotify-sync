// Command difmsync mirrors DI.fm liked tracks into a Spotify playlist.
//
// Subcommands:
//
//	auth    one-time Spotify OAuth consent; stores the refresh token
//	sync    one pass (--dry-run) or a continuous loop (--loop)
//	review  inspect and resolve the review queue
//	ledger  what the sync has added, with the ids resync --forget takes
//	status  recent sync runs and ledger totals; --check is the healthcheck
//	backup  consistent snapshot of the database
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
	"github.com/mjrossi/difm-spotify-sync/pkg/difm"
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
			ledgerCommand(),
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
