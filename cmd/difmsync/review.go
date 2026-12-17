package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
	"github.com/mjrossi/difm-spotify-sync/pkg/match"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

func reviewCommand() *cli.Command {
	return &cli.Command{
		Name:  "review",
		Usage: "list or resolve queued tracks that did not auto-add",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "status", Value: sqlite.StatusPending, Usage: "pending|approved|rejected"},
			limitFlag(50, "how many queue items to show"),
			&cli.IntFlag{Name: "approve", Usage: "approve a DI.fm track id: add its candidate to the playlist"},
			&cli.IntFlag{Name: "candidate", Value: 1, Usage: "which candidate to approve, 1-based (see --approve)"},
			&cli.StringFlag{
				Name:  "spotify",
				Usage: "with --approve: add this track instead of a candidate (share link, spotify:track: URI or id)",
			},
			&cli.IntFlag{Name: "reject", Usage: "mark a DI.fm track id rejected"},
			&cli.BoolFlag{
				Name:  "rematch",
				Usage: "search Spotify again for pending items, oldest first; add those that now clear --auto-threshold (all, unless --limit)",
			},
			&cli.BoolFlag{Name: "dry-run", Usage: "with --rematch: report what would change, write nothing"},
			jsonFlag("emit JSON instead of a table"),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			// Before the store is opened: flag misuse is reported as flag
			// misuse, not as whatever the database says first.
			if err := checkReviewFlags(c); err != nil {
				return err
			}
			return withStore(ctx, c, func(store *sqlite.Store) error {
				w := c.Root().Writer
				account, err := requireAccount(ctx, c, store)
				if err != nil {
					return err
				}
				if c.Bool("rematch") {
					return rematchReview(ctx, c, store, account)
				}
				if id := c.Int("approve"); id != 0 {
					return approveReview(ctx, c, store, account, int64(id))
				}
				if id := c.Int("reject"); id != 0 {
					ok, err := store.ResolveReview(ctx, account.ID, int64(id), sqlite.StatusRejected)
					if err != nil {
						return err
					}
					if !ok {
						return fmt.Errorf("no queued track with DI.fm id %d", id)
					}
					fmt.Fprintf(w, "rejected %d\n", id)
					return nil
				}

				items, err := store.ListReview(ctx, account.ID, c.String("status"), c.Int("limit"))
				if err != nil {
					return err
				}
				if c.Bool("json") {
					enc := json.NewEncoder(w)
					enc.SetIndent("", "  ")
					return enc.Encode(newReviewItemsJSON(items))
				}
				if len(items) == 0 {
					fmt.Fprintln(w, "review queue is empty")
					return nil
				}
				for _, it := range items {
					fmt.Fprintf(w, "\n[%d] %s — %s\n", it.DifmTrackID, it.Artist, it.Title)
					fmt.Fprintf(w, "    reason=%s best=%.3f duration=%ds\n", it.Reason, it.BestScore, it.DurationSec)
					for i, cand := range it.Candidates {
						fmt.Fprintf(w, "      %d. %.3f  %s — %s  (%ds)  %s\n",
							i+1, cand.Score, cand.Artist, cand.Title, cand.DurationSec, cand.Why)
					}
					if len(it.Candidates) == 0 && it.Reason != sqlite.ReasonSkipped {
						fmt.Fprintf(w, "      no candidates; if it is on Spotify: --approve=%d --spotify=<link>\n", it.DifmTrackID)
					}
					if it.DetailsURL != "" {
						fmt.Fprintf(w, "    %s\n", it.DetailsURL)
					}
				}
				fmt.Fprintf(w, "\n%d item(s). Resolve with --approve=<id> or --reject=<id>.\n", len(items))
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
	// checkReviewFlags has already refused a link that does not parse, so
	// this cannot fail here.
	var linkedID string
	if c.IsSet("spotify") {
		linkedID, _ = spotify.ParseTrackID(c.String("spotify"))
	}

	item, err := store.GetReviewItem(ctx, account.ID, trackID)
	if err != nil {
		return fmt.Errorf("no queued track with DI.fm id %d: %w", trackID, err)
	}

	var chosen match.Scored
	if linkedID == "" {
		if len(item.Candidates) == 0 {
			return fmt.Errorf("track %d has no candidates to approve (reason=%s); "+
				"find it on Spotify and pass its link with --spotify", trackID, item.Reason)
		}
		n := c.Int("candidate")
		if n < 1 || n > len(item.Candidates) {
			return fmt.Errorf("--candidate=%d out of range; track %d has %d candidate(s)",
				n, trackID, len(item.Candidates))
		}
		chosen = item.Candidates[n-1]
	}

	w := c.Root().Writer
	log := newLogger(c)
	sp, err := reviewSpotifyClient(ctx, c, store, account)
	if err != nil {
		return err
	}

	if linkedID != "" {
		if chosen, err = syncer.ScoreLinked(ctx, sp, item, linkedID); err != nil {
			return err
		}
		fmt.Fprintf(w, "linked track %s — %s scores %.3f against %s — %s\n",
			chosen.Artist, chosen.Title, chosen.Score, item.Artist, item.Title)
	}

	// syncer.AddReviewed owns the playlist, ledger, queue-status ordering.
	if _, err := syncer.AddReviewed(ctx, sp, store, account.ID, account.SpotifyPlaylistID,
		item, chosen, log); err != nil {
		return err
	}
	fmt.Fprintf(w, "approved %d -> %s — %s\n", trackID, chosen.Artist, chosen.Title)
	return nil
}

// reviewSpotifyClient builds a Spotify client for a one-shot review
// command, persisting a rotated refresh token. checkReviewFlags has
// already required the credentials.
func reviewSpotifyClient(ctx context.Context, c *cli.Command, store *sqlite.Store,
	account sqlite.Account,
) (*spotify.Client, error) {
	auth := spotify.NewAuthenticator(c.String("spotify-client-id"),
		c.String("spotify-client-secret"), c.String("spotify-redirect-url"))
	return auth.Client(ctx, account.SpotifyRefreshToken, func(tok string) error {
		return store.SetSpotifyRefreshToken(ctx, account.ID, tok)
	})
}

// rematchReview re-searches the pending queue. See syncer.Engine.Rematch
// for what it does and, as importantly, what it leaves alone.
func rematchReview(ctx context.Context, c *cli.Command, store *sqlite.Store, account sqlite.Account) error {
	w := c.Root().Writer
	log := newLogger(c)
	sp, err := reviewSpotifyClient(ctx, c, store, account)
	if err != nil {
		return err
	}

	// Only what Rematch uses. buildEngine would also read the sync
	// command's backup flags, which this command does not have and a
	// rematch never touches.
	engine := &syncer.Engine{
		Spotify:    sp,
		Store:      store,
		Account:    account,
		PlaylistID: account.SpotifyPlaylistID,
		Thresholds: syncer.Thresholds{
			Auto:   c.Float("auto-threshold"),
			Review: c.Float("review-threshold"),
		},
		Log: log,
	}
	dry := c.Bool("dry-run")
	// --limit defaults to 50 for listing; for a rematch the default is the
	// whole queue, since the point is to reach the oldest misses.
	limit := 0
	if c.IsSet("limit") {
		limit = c.Int("limit")
	}
	stats, err := engine.Rematch(ctx, limit, dry)

	verb := "added"
	if dry {
		// A dry run reads no playlist, so it cannot tell an add from a
		// track that is already there.
		verb = "would add or record"
	}
	fmt.Fprintf(w, "%d re-searched, %d %s, %d still pending (%d with a better candidate than before)",
		stats.Searched, stats.Added, verb, stats.StillPending, stats.Improved)
	if stats.Recorded > 0 {
		fmt.Fprintf(w, ", %d recorded (already in the playlist)", stats.Recorded)
	}
	if stats.Resolved > 0 {
		fmt.Fprintf(w, ", %d resolved by someone else meanwhile", stats.Resolved)
	}
	if stats.Failed > 0 {
		fmt.Fprintf(w, ", %d could not be searched", stats.Failed)
	}
	if stats.NotReached > 0 {
		fmt.Fprintf(w, ", %d not reached (raise --limit)", stats.NotReached)
	}
	fmt.Fprintln(w)
	return err
}

// checkReviewFlags refuses combinations that would otherwise be silently
// ignored. The costly one is --dry-run with --approve: a preview flag that
// does nothing on the path that writes adds a track for real, and an
// add-only sync never removes it.
func checkReviewFlags(c *cli.Command) error {
	approve, reject, rematch := c.IsSet("approve"), c.IsSet("reject"), c.Bool("rematch")
	resolving := approve || reject
	switch {
	case approve && c.Int("approve") <= 0:
		return errors.New("--approve takes a DI.fm track id, which is positive")
	case reject && c.Int("reject") <= 0:
		return errors.New("--reject takes a DI.fm track id, which is positive")
	case c.IsSet("limit") && c.Int("limit") < 1:
		return errors.New("--limit must be at least 1; leave it out for the default")
	case rematch && resolving:
		return errors.New("--rematch works through the whole queue; run --approve or --reject separately")
	case approve && reject:
		return errors.New("--approve and --reject both resolve a track; pass one")
	case c.IsSet("dry-run") && !rematch:
		return errors.New("--dry-run applies only to --rematch; --approve and --reject always write")
	case c.IsSet("spotify") && !approve:
		return errors.New("--spotify chooses the track for --approve; pass --approve=<id> with it")
	case c.IsSet("candidate") && !approve:
		return errors.New("--candidate chooses the track for --approve; pass --approve=<id> with it")
	case (rematch || resolving) && (c.IsSet("json") || c.IsSet("status")):
		return errors.New("--json and --status apply to listing the queue, not to --rematch, --approve or --reject")
	case c.IsSet("spotify") && c.IsSet("candidate"):
		return errors.New("--spotify and --candidate both choose the track to add; pass one")
	}
	// Parsed here, with the other flag checks, so a mistyped link fails on
	// its own terms before the database is opened or a token refreshed.
	if c.IsSet("spotify") {
		if _, err := spotify.ParseTrackID(c.String("spotify")); err != nil {
			return fmt.Errorf("--spotify: %w", err)
		}
	}
	// The modes that reach Spotify need its credentials; said now rather
	// than after the queue has been read.
	if approve || rematch {
		why := "approving adds to Spotify"
		if rematch {
			why = "rematching searches Spotify"
		}
		if err := requireFlags(c, "spotify-client-id", "spotify-client-secret"); err != nil {
			return fmt.Errorf("%s, so credentials are needed: %w", why, err)
		}
	}
	return nil
}
