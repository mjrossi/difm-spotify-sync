package syncer

import (
	"context"
	"errors"
	"fmt"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

// RematchStats reports what one Rematch did.
type RematchStats struct {
	Searched     int // items a search actually answered for
	Added        int // reached the auto bar and were added (or would be, dry)
	Recorded     int // reached the auto bar but were already in the playlist
	StillPending int // searched, still below the auto bar
	Improved     int // of those, a better best candidate than before
	Failed       int // could not be searched; left exactly as they were
}

// ErrRematchIncomplete is returned when some items could not be searched.
// They are left untouched and stay pending, so running again retries
// them; the error exists so a one-shot command exits non-zero rather than
// reporting a clean run that skipped part of the queue.
var ErrRematchIncomplete = errors.New("some queued items could not be searched")

// Rematch re-searches pending low_confidence and no_match items. Spotify's
// catalog grows, and a like that had no good match when it was liked may
// have one now; without this nothing ever asks again, because the
// watermark has long since moved past it.
//
// An item whose best candidate now reaches the auto threshold is added
// through AddReviewed, the same write path a human approval takes. Any
// other item has its candidates, best score and reason refreshed in place;
// the re-queue leaves its status alone, so it stays pending.
//
// Skipped items (DJ mixes, episodes) are never searched — they have no
// Spotify analog, and that verdict does not change with the catalog.
//
// This is not a sync pass. It neither reads nor moves the watermark and
// writes no sync_runs row; a rematch that succeeded must not satisfy the
// health rule, which is about whether new likes are being synced.
//
// limit bounds how many items are considered, best-scoring first, since
// each costs at least one search.
func (e *Engine) Rematch(ctx context.Context, limit int, dryRun bool) (RematchStats, error) {
	var stats RematchStats
	items, err := e.Store.ListReview(ctx, e.Account.ID, "pending", limit)
	if err != nil {
		return stats, err
	}

	for _, item := range items {
		if item.Reason == sqlite.ReasonSkipped {
			continue
		}
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		candidates, err := e.Spotify.Search(ctx, item.Artist, item.Title, item.DurationSec, item.ISRC)
		if err != nil {
			// Same split as the pass: a rate limit or a dead grant affects
			// every remaining item, so stop; anything else is this item's
			// problem. Either way the item is left as it was — a failed
			// search is not a verdict, and must not overwrite one.
			if errors.Is(err, spotify.ErrRateLimited) || errors.Is(err, spotify.ErrUnauthorized) {
				return stats, fmt.Errorf("spotify search: %w", err)
			}
			e.Log.Error("spotify search failed", "artist", item.Artist, "title", item.Title, "err", err)
			stats.Failed++
			continue
		}
		stats.Searched++

		best, ok := bestOf(candidates)
		if ok && best.Score >= e.Thresholds.Auto {
			e.Log.Info("rematch",
				"difm", item.Artist+" - "+item.Title,
				"spotify", best.Artist+" - "+best.Title,
				"score", roundTo(best.Score, 3), "dry_run", dryRun)
			if dryRun {
				stats.Added++
				continue
			}
			// A write failure aborts rather than continuing: it is a
			// playlist or database problem, not this item's, and every
			// item after it would hit the same thing.
			added, err := AddReviewed(ctx, e.Spotify, e.Store, e.Account.ID, e.PlaylistID, item, best, e.Log)
			if err != nil {
				return stats, err
			}
			if added {
				stats.Added++
			} else {
				stats.Recorded++
			}
			continue
		}

		stats.StillPending++
		if ok && best.Score > item.BestScore {
			stats.Improved++
		}
		if dryRun {
			continue
		}
		reason := sqlite.ReasonNoMatch
		if ok && best.Score >= e.Thresholds.Review {
			reason = sqlite.ReasonLowConfidence
		}
		refreshed := item
		refreshed.Candidates = topN(candidates, 5)
		refreshed.BestScore = 0
		if ok {
			refreshed.BestScore = best.Score
		}
		refreshed.Reason = reason
		if err := e.Store.Enqueue(ctx, refreshed); err != nil {
			return stats, err
		}
	}

	if stats.Failed > 0 {
		return stats, fmt.Errorf("%w: %d left pending as they were", ErrRematchIncomplete, stats.Failed)
	}
	return stats, nil
}
