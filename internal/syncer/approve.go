package syncer

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/pkg/match"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

// AddReviewed resolves a review-queue item by adding chosen to the
// playlist, recording it in the ledger, and marking the queue row
// approved — in that order. It reports whether a Spotify write happened;
// false means the track was already in the playlist and was only recorded.
//
// The order is invariant 1 applied to the queue: Spotify write, then
// ledger, then queue status. A crash between any two re-approves rather
// than losing the record of an add. Every path that resolves a queued item
// by adding it goes through here, so the ordering has one implementation
// rather than one per entry point.
//
// The live playlist is read on every call, not passed in. A caller
// resolving several items in a row may resolve two to the same track, and
// a set read once and carried along would post it twice; reading per call
// closes that. A daemon pass writing from another process is only
// narrowed, not closed: it can still land in the gap between this read
// and the add. An add-only sync never removes a duplicate, so the read is
// worth its one request.
func AddReviewed(ctx context.Context, sp *spotify.Client, store *sqlite.Store,
	accountID int64, playlistID string, item sqlite.ReviewItem, chosen match.Scored,
	log *slog.Logger,
) (bool, error) {
	inPlaylist, err := sp.PlaylistTrackIDs(ctx, playlistID)
	if err != nil {
		return false, fmt.Errorf("read playlist before adding: %w", err)
	}
	added := !inPlaylist[chosen.ID]
	if added {
		if err := sp.AddToPlaylist(ctx, playlistID, []string{chosen.ID}); err != nil {
			return false, err
		}
		log.Info("approved and added", "track", chosen.Artist+" - "+chosen.Title)
	} else {
		log.Info("approved; already in playlist", "track", chosen.Artist+" - "+chosen.Title)
	}

	if err := store.RecordSynced(ctx, sqlite.SyncedTrack{
		AccountID:      accountID,
		DifmTrackID:    item.DifmTrackID,
		DifmVoteID:     item.DifmVoteID,
		SpotifyTrackID: chosen.ID,
		PlaylistID:     playlistID,
		Artist:         item.Artist,
		Title:          item.Title,
		MatchScore:     chosen.Score,
		LikedAt:        item.LikedAt,
	}); err != nil {
		return added, err
	}

	// The bool is checked rather than discarded: the caller found the row
	// before calling, so a miss now means it vanished mid-command — worth
	// saying out loud rather than reporting an approval that did nothing.
	found, err := store.ResolveReview(ctx, accountID, item.DifmTrackID, "approved")
	if err != nil {
		return added, err
	}
	if !found {
		where := "was already in the playlist"
		if added {
			where = "was added to the playlist"
		}
		return added, fmt.Errorf("review row for track %d disappeared before it could be approved "+
			"(the track %s and is recorded in the ledger)", item.DifmTrackID, where)
	}
	return added, nil
}
