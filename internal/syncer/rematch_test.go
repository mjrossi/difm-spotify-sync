package syncer_test

import (
	"context"
	"errors"
	"testing"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

// queuedByAPass runs a real pass while Spotify has nothing, so every like
// lands on the queue the way it does in production, and returns the
// harness ready for the catalog to "grow".
func queuedByAPass(t *testing.T, likes ...like) *harness {
	t.Helper()
	h := newHarness(t, likes)
	if _, err := h.Engine.RunOnce(context.Background(), false); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := len(h.pending(t)); got != len(likes) {
		t.Fatalf("pending after the pass = %d, want %d", got, len(likes))
	}
	return h
}

func TestRematch_AddsWhatNowMatches(t *testing.T) {
	h := queuedByAPass(t, aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb))
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}
	watermark := h.reload(t).WatermarkLikedAt
	runs := len(mustRuns(t, h))

	stats, err := h.Engine.Rematch(context.Background(), 100, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if stats.Searched != 1 || stats.Added != 1 || stats.StillPending != 0 {
		t.Errorf("stats = %+v, want 1 searched and added", stats)
	}
	if len(h.Added) != 1 || h.Added[0] != "spotify:track:sp1" {
		t.Errorf("posted %v, want sp1", h.Added)
	}
	if n := h.ledgerCount(t); n != 1 {
		t.Errorf("ledger = %d, want 1", n)
	}
	if p := h.pending(t); len(p) != 0 {
		t.Errorf("still pending: %+v", p)
	}
	// Not a pass: the watermark and sync_runs are untouched, so a rematch
	// cannot make the health rule green.
	if got := h.reload(t).WatermarkLikedAt; !got.Equal(watermark) {
		t.Errorf("watermark moved from %v to %v", watermark, got)
	}
	if got := len(mustRuns(t, h)); got != runs {
		t.Errorf("sync_runs rows = %d, want %d unchanged", got, runs)
	}
}

func TestRematch_RefreshesWhatStillDoesNotMatch(t *testing.T) {
	h := queuedByAPass(t, aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb))
	// The original where the remix was liked: plausible, so queued for a
	// human, but below the auto bar.
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp-orig", Artist: "DJ Rax", Title: "Air Race (Original Mix)", Seconds: 475},
	}

	stats, err := h.Engine.Rematch(context.Background(), 100, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if stats.Added != 0 || stats.StillPending != 1 || stats.Improved != 1 {
		t.Errorf("stats = %+v, want 1 still pending and improved", stats)
	}
	if len(h.Added) != 0 {
		t.Errorf("posted %v; below the bar must not add", h.Added)
	}
	p := h.pending(t)
	if len(p) != 1 || p[0].Reason != sqlite.ReasonLowConfidence || len(p[0].Candidates) != 1 {
		t.Fatalf("pending = %+v; want one low_confidence item carrying the new candidate", p)
	}
}

// A rate limit stops the run, and nothing it reached is changed: a failed
// search is not a verdict.
func TestRematch_RateLimitAbortsAndChangesNothing(t *testing.T) {
	h := queuedByAPass(t, aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb))
	h.rateLimitSearch = true

	_, err := h.Engine.Rematch(context.Background(), 100, false)
	if !errors.Is(err, spotify.ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	p := h.pending(t)
	if len(p) != 1 || p[0].Reason != sqlite.ReasonNoMatch {
		t.Errorf("pending = %+v; want the item untouched", p)
	}
}

// One unsearchable item is counted and left alone, the rest proceed, and
// the run reports itself incomplete so a one-shot command exits non-zero.
func TestRematch_OneFailedSearchIsIncompleteNotFatal(t *testing.T) {
	h := queuedByAPass(t,
		aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb),
		aLike(2, "Broken", "Unsearchable", 300, mar),
	)
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}
	h.failSearch["Unsearchable"] = true

	stats, err := h.Engine.Rematch(context.Background(), 100, false)
	if !errors.Is(err, syncer.ErrRematchIncomplete) {
		t.Fatalf("err = %v, want ErrRematchIncomplete", err)
	}
	if stats.Added != 1 || stats.Failed != 1 {
		t.Errorf("stats = %+v, want 1 added and 1 failed", stats)
	}
	p := h.pending(t)
	if len(p) != 1 || p[0].DifmTrackID != 2 || p[0].Reason != sqlite.ReasonNoMatch {
		t.Errorf("pending = %+v; want only the unsearchable item, untouched", p)
	}
}

func TestRematch_NeverSearchesSkippedItems(t *testing.T) {
	mix := aLike(1, "Some DJ", "Live Mix", 3600, feb)
	mix.Mix = true
	h := queuedByAPass(t, mix)
	before := h.SearchCount

	stats, err := h.Engine.Rematch(context.Background(), 100, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if h.SearchCount != before || stats.Searched != 0 {
		t.Errorf("searched %d time(s) for a skipped mix; want none", h.SearchCount-before)
	}
}

func TestRematch_DryRunWritesNothing(t *testing.T) {
	h := queuedByAPass(t,
		aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb),
		aLike(2, "Elements Of Life", "Live Your Life For Today", 555, mar),
	)
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}
	h.searchResult["Live Your Life"] = []spotifyTrack{
		{ID: "sp-wrong", Artist: "Someone Else Entirely", Title: "Live Your Life For Today", Seconds: 553},
	}

	stats, err := h.Engine.Rematch(context.Background(), 100, true)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if stats.Added != 1 || stats.StillPending != 1 {
		t.Errorf("stats = %+v, want it to report 1 would-add and 1 still pending", stats)
	}
	if len(h.Added) != 0 || h.ledgerCount(t) != 0 {
		t.Errorf("dry run wrote: posted %v, ledger %d", h.Added, h.ledgerCount(t))
	}
	for _, it := range h.pending(t) {
		if it.Reason != sqlite.ReasonNoMatch || len(it.Candidates) != 0 {
			t.Errorf("dry run refreshed item %d: %+v", it.DifmTrackID, it)
		}
	}
}

// Two likes of one recording, both queued: the second must find the first
// add in the playlist rather than post it again.
func TestRematch_TwoItemsOneTrackAddsOnce(t *testing.T) {
	h := queuedByAPass(t,
		aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb),
		aLike(2, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, mar),
	)
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}

	stats, err := h.Engine.Rematch(context.Background(), 100, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if len(h.Added) != 1 {
		t.Errorf("posted %v; one recording must be added once", h.Added)
	}
	if stats.Added != 1 || stats.Recorded != 1 {
		t.Errorf("stats = %+v, want 1 added and 1 recorded as already present", stats)
	}
	if n := h.ledgerCount(t); n != 2 {
		t.Errorf("ledger = %d, want both likes recorded", n)
	}
}

func mustRuns(t *testing.T, h *harness) []sqlite.SyncRun {
	t.Helper()
	runs, err := h.Store.ListRuns(context.Background(), h.Engine.Account.ID, 100)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	return runs
}

// The work list excludes skipped rows before the limit and runs oldest
// first, so a no_match item (score zero, which sorted last by score) is
// reached even when newer, higher-scoring and skipped rows exist; and a
// truncated run says how much it did not reach.
func TestRematch_LimitReachesOldNoMatchAndReportsTheRest(t *testing.T) {
	mix := aLike(3, "Some DJ", "Live Mix", 3600, mar)
	mix.Mix = true
	h := queuedByAPass(t,
		aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb),
		aLike(2, "Elements Of Life", "Live Your Life For Today", 555, mar),
		mix,
	)
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}

	stats, err := h.Engine.Rematch(context.Background(), 1, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if stats.Added != 1 || stats.NotReached != 1 {
		t.Errorf("stats = %+v; want the oldest item added and 1 not reached (skipped rows not counted)", stats)
	}
}

// A worse search result must not replace the candidates already queued.
func TestRematch_WorseResultDoesNotDegradeTheRow(t *testing.T) {
	h := newHarness(t, []like{aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb)})
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp-orig", Artist: "DJ Rax", Title: "Air Race (Original Mix)", Seconds: 475},
	}
	if _, err := h.Engine.RunOnce(context.Background(), false); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	before := h.pending(t)
	if len(before) != 1 || before[0].Reason != sqlite.ReasonLowConfidence {
		t.Fatalf("setup: pending = %+v, want one low_confidence item", before)
	}

	delete(h.searchResult, "Air Race") // the search now finds nothing
	if _, err := h.Engine.Rematch(context.Background(), 0, false); err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	after := h.pending(t)
	if len(after) != 1 || after[0].Reason != sqlite.ReasonLowConfidence ||
		len(after[0].Candidates) != 1 || after[0].Candidates[0].ID != "sp-orig" {
		t.Errorf("pending = %+v; want the original candidate kept", after)
	}
}

// A human rejecting an item while the run is in progress wins over the
// automatic add.
func TestRematch_RespectsARejectMadeDuringTheRun(t *testing.T) {
	h := queuedByAPass(t, aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb))
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}
	h.beforeSearch = func() {
		if _, err := h.Store.ResolveReview(context.Background(), h.Engine.Account.ID, 1, "rejected"); err != nil {
			t.Errorf("reject: %v", err)
		}
	}

	stats, err := h.Engine.Rematch(context.Background(), 0, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if stats.Resolved != 1 || stats.Added != 0 || len(h.Added) != 0 {
		t.Errorf("stats = %+v, posted %v; want the rejected item left alone", stats, h.Added)
	}
	got, err := h.Store.GetReviewItem(context.Background(), h.Engine.Account.ID, 1)
	if err != nil || got.Status != "rejected" {
		t.Errorf("status = %q, %v; want rejected to stand", got.Status, err)
	}
}

// The deleted-track scenario an AI-code review reproduced: a like queued,
// then synced by a later pass after a watermark rewind (its queue row left
// pending), then deleted from the playlist by the operator. Rematch must
// resolve that row without putting the track back.
func TestRematch_DoesNotRevertADeletionAfterResync(t *testing.T) {
	ctx := context.Background()
	h := queuedByAPass(t, aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb))
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}
	if err := h.Store.ForgetAllTracks(ctx, h.Engine.Account.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.ClearWatermark(ctx, h.Engine.Account.ID); err != nil {
		t.Fatal(err)
	}
	h.Engine.Account = h.reload(t)
	if _, err := h.Engine.RunOnce(ctx, false); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(h.Added) != 1 || len(h.pending(t)) != 1 {
		t.Fatalf("setup: posted %v, pending %d; want the pass to sync it and leave the row pending",
			h.Added, len(h.pending(t)))
	}
	h.inPlaylist = nil // the operator deletes it

	stats, err := h.Engine.Rematch(ctx, 0, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if len(h.Added) != 1 || stats.Added != 0 || stats.Synced != 1 {
		t.Errorf("stats = %+v, posted %v; want it resolved as synced and nothing re-posted", stats, h.Added)
	}
	if p := h.pending(t); len(p) != 0 {
		t.Errorf("still pending: %+v", p)
	}
}

// Equal is not better: a same-score result must not rewrite the row or
// count as an improvement.
func TestRematch_EqualScoreDoesNotRefresh(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, []like{aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb)})
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp-orig", Artist: "DJ Rax", Title: "Air Race (Original Mix)", Seconds: 475},
	}
	if _, err := h.Engine.RunOnce(ctx, false); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// The same score, from a different candidate listed first.
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp-orig2", Artist: "DJ Rax", Title: "Air Race (Original Mix)", Seconds: 475},
		{ID: "sp-orig", Artist: "DJ Rax", Title: "Air Race (Original Mix)", Seconds: 475},
	}
	stats, err := h.Engine.Rematch(ctx, 0, false)
	if err != nil {
		t.Fatalf("Rematch: %v", err)
	}
	if stats.Improved != 0 {
		t.Errorf("Improved = %d at an equal score, want 0", stats.Improved)
	}
	p := h.pending(t)
	if len(p) != 1 || len(p[0].Candidates) != 1 || p[0].Candidates[0].ID != "sp-orig" {
		t.Errorf("pending = %+v; want the queued candidates untouched", p)
	}
}

// Without a limit there is nothing to raise, so nothing is "not reached".
func TestRematch_NoLimitReportsNothingNotReached(t *testing.T) {
	h := queuedByAPass(t,
		aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb),
		aLike(2, "Elements Of Life", "Live Your Life For Today", 555, mar),
	)
	stats, err := h.Engine.Rematch(context.Background(), 0, false)
	if err != nil || stats.NotReached != 0 {
		t.Errorf("stats = %+v, err %v; want NotReached 0 with no limit", stats, err)
	}
}

// A ledger write that fails after the POST landed still counts the add:
// the track is in the playlist, and a summary saying 0 added would send
// the operator looking for something that happened.
func TestRematch_CountsAnAddWhoseLedgerWriteFailed(t *testing.T) {
	h := queuedByAPass(t, aLike(1, "DJ Rax", "Air Race (Spiritchaser Remix)", 480, feb))
	h.searchResult["Air Race"] = []spotifyTrack{
		{ID: "sp1", Artist: "DJ Rax", Title: "Air Race - Spiritchaser Remix", Seconds: 480},
	}
	h.exec(t, `CREATE TRIGGER fail_ledger BEFORE INSERT ON synced_tracks
		BEGIN SELECT RAISE(ABORT, 'injected'); END`)

	stats, err := h.Engine.Rematch(context.Background(), 0, false)
	if err == nil {
		t.Fatal("Rematch succeeded despite a failed ledger write")
	}
	if len(h.Added) != 1 || stats.Added != 1 || stats.Recorded != 0 {
		t.Errorf("stats = %+v, posted %v; want the landed POST counted as added", stats, h.Added)
	}
}
