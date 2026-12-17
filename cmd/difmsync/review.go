package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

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
