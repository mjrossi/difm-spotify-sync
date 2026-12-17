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
	Resolved     int // resolved by someone else mid-run; left alone
	Synced       int // already in the ledger (a pass synced the like); resolved, nothing posted
	NotReached   int // beyond an explicit limit; untouched this run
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
// limit bounds how many items are considered, oldest first, since each
// costs at least one search; zero or less means all of them. Items beyond
// it are counted in NotReached so a truncated run says so.
func (e *Engine) Rematch(ctx context.Context, limit int, dryRun bool) (RematchStats, error) {
	var stats RematchStats
	// Counted before listing, so a pass enqueuing in between can only make
	// the list longer than the count, which clamps to zero, never shorter.
	// And only under an explicit limit: without one there is nothing to
	// raise, and a concurrent enqueue is not something this run skipped.
	var total int64
	if limit > 0 {
		n, err := e.Store.CountActionableReview(ctx, e.Account.ID)
		if err != nil {
			return stats, err
		}
		total = n
	}
	items, err := e.Store.ListRematchable(ctx, e.Account.ID, limit)
	if err != nil {
		return stats, err
	}
	if limit > 0 {
		stats.NotReached = max(int(total)-len(items), 0)
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		// A pending row whose like is already in the ledger was synced by
		// a pass after it was queued — after a `resync --forget`, say,
		// re-read the like. Its track may since have been deleted from the
		// playlist, and re-adding it would revert that deletion, so it is
		// resolved without searching or posting.
		synced, err := e.Store.IsSynced(ctx, e.Account.ID, item.DifmTrackID, e.PlaylistID)
		if err != nil {
			return stats, err
		}
		if synced {
			stats.Synced++
			if !dryRun {
				if _, err := e.Store.ResolveReview(ctx, e.Account.ID, item.DifmTrackID, "approved"); err != nil {
					return stats, err
				}
			}
			continue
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
			// Re-read just before writing. The list was read at the start
			// and a run can take minutes; a `review --reject` from another
			// shell in that window is a human decision, and an automatic
			// add must not overwrite it. This narrows the window to the
			// add itself rather than closing it.
			current, err := e.Store.GetReviewItem(ctx, e.Account.ID, item.DifmTrackID)
			if err != nil {
				return stats, err
			}
			if current.Status != "pending" {
				e.Log.Info("resolved elsewhere during rematch; leaving it",
					"track", item.Artist+" - "+item.Title, "status", current.Status)
				stats.Resolved++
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
		// Refresh only when the new search is at least as good. Search
		// results are noisy and market-dependent; replacing candidates a
		// human may be about to pick with a worse set loses information
		// and renumbers --candidate under someone who listed the queue.
		var newBest float64
		if ok {
			newBest = best.Score
		}
		// Equal counts as not better: a refresh at the same score can still
		// reorder candidates, which is the renumbering this rule avoids.
		if newBest <= item.BestScore {
			continue
		}
		stats.Improved++
		if dryRun {
			continue
		}
		reason := sqlite.ReasonNoMatch
		if ok && best.Score >= e.Thresholds.Review {
			reason = sqlite.ReasonLowConfidence
		}
		refreshed := item
		refreshed.Candidates = topN(candidates, 5)
		refreshed.BestScore = newBest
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
