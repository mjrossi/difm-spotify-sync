package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/pkg/match"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

// ErrAlreadySynced is returned by AddReviewed when the like already has a
// ledger row. Adding another track for it would post a second recording
// while the ledger, keyed on the DI.fm id, silently kept the first; and a
// row synced by a pass may have been deleted from the playlist since,
// which the sync promises never to revert. Use `resync --forget` to
// replace a synced track deliberately.
var ErrAlreadySynced = errors.New("this like is already synced")

// ErrAlreadyApproved is returned by AddReviewed for an item already
// resolved as approved: approving it again would post a second track.
var ErrAlreadyApproved = errors.New("this queued track is already approved")

// AddReviewed resolves a review-queue item by adding chosen to the
// playlist, recording it in the ledger, and marking the queue row
// approved — in that order.
//
// The bool reports whether the add POST succeeded, and it is meaningful
// even when err is non-nil: true with an error means the track reached
// the playlist but was not recorded or resolved, so a retry will find it
// there and record it without posting again. False with a nil error means
// it was already in the playlist and was only recorded. False with an
// error means no POST succeeded — though an add that timed out may still
// have been applied, which the next read will show.
//
// The caller must have read item from the queue (GetReviewItem or a
// listing): the row is expected to exist, and its vanishing mid-call is
// reported as an error.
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
	if item.Status == sqlite.StatusApproved {
		return false, fmt.Errorf("track %d: %w", item.DifmTrackID, ErrAlreadyApproved)
	}
	synced, err := store.IsSynced(ctx, accountID, item.DifmTrackID, playlistID)
	if err != nil {
		return false, err
	}
	if synced {
		return false, fmt.Errorf("track %d: %w; use `difmsync resync --forget=%d` to replace it",
			item.DifmTrackID, ErrAlreadySynced, item.DifmTrackID)
	}

	inPlaylist, err := sp.PlaylistTrackIDs(ctx, playlistID)
	if err != nil {
		return false, fmt.Errorf("read playlist before adding: %w", err)
	}
	added := !inPlaylist[chosen.ID]
	msg := "already in playlist; recording"
	if added {
		if err := sp.AddToPlaylist(ctx, playlistID, []string{chosen.ID}); err != nil {
			return false, fmt.Errorf("add %s to playlist: %w", chosen.ID, err)
		}
		msg = "added to playlist"
	}
	log.Info(msg, "difm_track_id", item.DifmTrackID,
		"spotify_id", chosen.ID, "track", chosen.Artist+" - "+chosen.Title)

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
		// The state an operator most needs to tell apart: whether the
		// track reached the playlist before the ledger write failed.
		if added {
			return added, fmt.Errorf("track %s was added to the playlist but not recorded "+
				"(retrying records it without posting again): %w", chosen.ID, err)
		}
		return added, fmt.Errorf("record track %d in the ledger: %w", item.DifmTrackID, err)
	}

	// The bool is checked rather than discarded: the row existed when the
	// caller read it, so a miss now means it vanished during this call —
	// worth saying out loud rather than reporting an approval that did
	// nothing.
	found, err := store.ResolveReview(ctx, accountID, item.DifmTrackID, sqlite.StatusApproved)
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

// ScoreLinked resolves a track the operator chose by link into the
// candidate AddReviewed takes. It is looked up rather than trusted, so an
// id that resolves to nothing fails here instead of landing in the
// playlist as a dead entry. The operator's choice is final, so the score
// decides nothing; it is computed so the ledger carries an honest number,
// and so the caller can show it — a link pasted from the wrong tab scores
// low, and that is the moment to notice.
func ScoreLinked(ctx context.Context, sp *spotify.Client, item sqlite.ReviewItem, trackID string) (match.Scored, error) {
	cand, err := sp.Track(ctx, trackID)
	if err != nil {
		return match.Scored{}, fmt.Errorf("look up the linked track: %w", err)
	}
	return match.ScoreCandidate(match.Parse(item.Artist, item.Title), item.DurationSec, cand), nil
}
