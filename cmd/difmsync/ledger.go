package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
)

// ledgerCommand lists what the sync has added. Its reason to exist is
// `resync --forget=<id>`, which needs a DI.fm track id that nothing else
// in the CLI shows: the only route was sqlite3, which the image does not
// ship, so an operator had to copy the database out to look one up.
func ledgerCommand() *cli.Command {
	return &cli.Command{
		Name:  "ledger",
		Usage: "list tracks the sync has added, with the DI.fm ids `resync --forget` takes",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "search", Usage: "only rows whose artist or title contains this (case-insensitive)"},
			limitFlag(50, "how many rows to show, newest like first"),
			jsonFlag("emit JSON instead of a table"),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.IsSet("limit") && c.Int("limit") < 1 {
				return errors.New("--limit must be at least 1; leave it out for the default")
			}
			return withStore(ctx, c, func(store *sqlite.Store) error {
				account, err := requireAccount(ctx, c, store)
				if err != nil {
					return err
				}
				rows, err := store.ListSynced(ctx, account.ID, c.String("search"), c.Int("limit"))
				if err != nil {
					return err
				}
				w := c.Root().Writer
				if c.Bool("json") {
					enc := json.NewEncoder(w)
					enc.SetIndent("", "  ")
					return enc.Encode(newLedgerJSON(rows))
				}
				printLedger(w, rows, c.String("search"))
				return nil
			})
		},
	}
}

func printLedger(w io.Writer, rows []sqlite.SyncedTrack, search string) {
	if len(rows) == 0 {
		if search != "" {
			_, _ = fmt.Fprintf(w, "no synced track matches %q\n", search)
		} else {
			_, _ = fmt.Fprintln(w, "the ledger is empty")
		}
		return
	}
	_, _ = fmt.Fprintf(w, "%-10s  %-10s  %-5s  %-22s  %s\n", "DIFM ID", "LIKED", "SCORE", "SPOTIFY ID", "TRACK")
	for _, r := range rows {
		liked := "-"
		if !r.LikedAt.IsZero() {
			liked = r.LikedAt.Format("2006-01-02")
		}
		_, _ = fmt.Fprintf(w, "%-10d  %-10s  %5.3f  %-22s  %s\n",
			r.DifmTrackID, liked, r.MatchScore, r.SpotifyTrackID,
			strings.TrimSpace(r.Artist+" — "+r.Title))
	}
	_, _ = fmt.Fprintf(w, "\n%d row(s). Re-add a deleted one with `difmsync resync --forget=<DIFM ID>`.\n", len(rows))
}

// ledgerRowJSON is the wire format of `ledger --json`, mapped field by
// field for the same reason reviewItemJSON is: a column added to
// synced_tracks must not be able to publish itself. AccountID and
// PlaylistID are left out; the caller chose the account, and the playlist
// is its configured one.
type ledgerRowJSON struct {
	DifmTrackID    int64   `json:"difm_track_id"`
	DifmVoteID     int64   `json:"difm_vote_id"`
	SpotifyTrackID string  `json:"spotify_track_id"`
	Artist         string  `json:"artist"`
	Title          string  `json:"title"`
	MatchScore     float64 `json:"match_score"`
	LikedAt        string  `json:"liked_at,omitempty"`
}

func newLedgerJSON(rows []sqlite.SyncedTrack) []ledgerRowJSON {
	out := make([]ledgerRowJSON, 0, len(rows))
	for _, r := range rows {
		j := ledgerRowJSON{
			DifmTrackID:    r.DifmTrackID,
			DifmVoteID:     r.DifmVoteID,
			SpotifyTrackID: r.SpotifyTrackID,
			Artist:         r.Artist,
			Title:          r.Title,
			MatchScore:     r.MatchScore,
		}
		if !r.LikedAt.IsZero() {
			j.LikedAt = r.LikedAt.UTC().Format(sqlite.TimeFormat)
		}
		out = append(out, j)
	}
	return out
}
