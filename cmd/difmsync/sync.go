package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/status"
	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
	"github.com/mjrossi/difm-spotify-sync/pkg/difm"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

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
		"routes", "/healthz /status.json /metrics")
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
