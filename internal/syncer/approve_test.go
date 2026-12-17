package syncer_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
	"github.com/mjrossi/difm-spotify-sync/internal/syncer"
	"github.com/mjrossi/difm-spotify-sync/pkg/match"
)

// queueItem puts one low-confidence item on the review queue and returns
// it as the store reads it back, which is what a caller of AddReviewed
// holds.
func queueItem(t *testing.T, h *harness, trackID int64, candidateID string) (sqlite.ReviewItem, match.Scored) {
	t.Helper()
	ctx := context.Background()
	cand := match.Scored{Candidate: match.Candidate{ID: candidateID, Artist: "Artist", Title: "Title"}, Score: 0.7}
	if err := h.Store.Enqueue(ctx, sqlite.ReviewItem{
		AccountID:   h.Engine.Account.ID,
		DifmTrackID: trackID,
		Artist:      "Artist",
		Title:       "Title",
		Candidates:  []match.Scored{cand},
		BestScore:   cand.Score,
		Reason:      sqlite.ReasonLowConfidence,
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	item, err := h.Store.GetReviewItem(ctx, h.Engine.Account.ID, trackID)
	if err != nil {
		t.Fatalf("get review item: %v", err)
	}
	return item, item.Candidates[0]
}

// assertResolved checks what the queue row says, not merely that it left
// the pending list: a row resolved as "rejected" leaves it too.
func assertResolved(t *testing.T, h *harness, trackID int64) {
	t.Helper()
	got, err := h.Store.GetReviewItem(context.Background(), h.Engine.Account.ID, trackID)
	if err != nil {
		t.Fatalf("get review item: %v", err)
	}
	if got.Status != "approved" {
		t.Errorf("queue status = %q, want approved", got.Status)
	}
}

// assertLedgerRow checks the recorded row carries what was chosen. A row
// with the wrong playlist id defeats the dedupe that keys on it, and a
// count alone would not notice.
func assertLedgerRow(t *testing.T, h *harness, trackID int64, chosen match.Scored) {
	t.Helper()
	db, err := sql.Open("sqlite", h.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()
	var spotifyID, playlistID string
	var score float64
	err = db.QueryRow(`SELECT spotify_track_id, playlist_id, match_score FROM synced_tracks
		WHERE account_id = ? AND difm_track_id = ?`, h.Engine.Account.ID, trackID).Scan(&spotifyID, &playlistID, &score)
	if err != nil {
		t.Fatalf("no ledger row for track %d: %v", trackID, err)
	}
	if spotifyID != chosen.ID || playlistID != h.Engine.PlaylistID || score != chosen.Score {
		t.Errorf("ledger row = (%q, %q, %v); want (%q, %q, %v)",
			spotifyID, playlistID, score, chosen.ID, h.Engine.PlaylistID, chosen.Score)
	}
}

func addReviewed(h *harness, item sqlite.ReviewItem, chosen match.Scored) (bool, error) {
	return syncer.AddReviewed(context.Background(), h.Engine.Spotify, h.Store,
		h.Engine.Account.ID, h.Engine.PlaylistID, item, chosen, h.Engine.Log)
}

func TestAddReviewed_AddsRecordsAndResolves(t *testing.T) {
	h := newHarness(t, nil)
	item, chosen := queueItem(t, h, 7, "sp7")

	added, err := addReviewed(h, item, chosen)
	if err != nil {
		t.Fatalf("AddReviewed: %v", err)
	}
	if !added || len(h.Added) != 1 || h.Added[0] != "spotify:track:sp7" {
		t.Fatalf("added=%v, posted %v; want one add of sp7", added, h.Added)
	}
	if n := h.ledgerCount(t); n != 1 {
		t.Errorf("ledger rows = %d, want 1", n)
	}
	assertLedgerRow(t, h, 7, chosen)
	assertResolved(t, h, 7)
}

// A track already in the playlist is recorded and resolved without a
// second POST — the reconciliation rule every write path follows.
func TestAddReviewed_AlreadyInPlaylistIsRecordedNotReAdded(t *testing.T) {
	h := newHarness(t, nil)
	h.inPlaylist = []string{"sp7"}
	item, chosen := queueItem(t, h, 7, "sp7")

	added, err := addReviewed(h, item, chosen)
	if err != nil {
		t.Fatalf("AddReviewed: %v", err)
	}
	if added || len(h.Added) != 0 {
		t.Fatalf("added=%v, posted %v; want no write", added, h.Added)
	}
	if n := h.ledgerCount(t); n != 1 {
		t.Errorf("ledger rows = %d, want 1", n)
	}
	assertLedgerRow(t, h, 7, chosen)
	assertResolved(t, h, 7)
}

// Invariant 1: a failed Spotify write leaves neither a ledger row nor a
// resolved queue item, so the approval can simply be retried.
func TestAddReviewed_FailedAddLeavesNoLedgerAndItemPending(t *testing.T) {
	h := newHarness(t, nil)
	h.failAdd = true
	item, chosen := queueItem(t, h, 7, "sp7")

	if _, err := addReviewed(h, item, chosen); err == nil {
		t.Fatal("AddReviewed succeeded despite a failed playlist write")
	}
	if n := h.ledgerCount(t); n != 0 {
		t.Errorf("ledger rows = %d after a failed add, want 0", n)
	}
	if p := h.pending(t); len(p) != 1 {
		t.Errorf("pending = %d after a failed add, want the item still pending", len(p))
	}
}

// The ledger precedes the queue status: if recording fails after the
// add, the item stays pending, and re-approving finds the track already
// present and records it rather than adding it twice.
func TestAddReviewed_FailedLedgerWriteLeavesItemPendingAndRetryIsSafe(t *testing.T) {
	h := newHarness(t, nil)
	item, chosen := queueItem(t, h, 7, "sp7")
	h.exec(t, `CREATE TRIGGER fail_ledger BEFORE INSERT ON synced_tracks
		BEGIN SELECT RAISE(ABORT, 'injected'); END`)

	added, err := addReviewed(h, item, chosen)
	if err == nil {
		t.Fatal("AddReviewed succeeded despite a failed ledger write")
	}
	if !added {
		t.Error("added = false after a POST that succeeded; the caller is told nothing reached Spotify")
	}
	if p := h.pending(t); len(p) != 1 {
		t.Fatalf("pending = %d after a failed ledger write, want 1", len(p))
	}

	h.exec(t, `DROP TRIGGER fail_ledger`)
	added, err = addReviewed(h, item, chosen)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if added || len(h.Added) != 1 {
		t.Errorf("retry added=%v, total posts %d; want the retry to record without re-adding", added, len(h.Added))
	}
	if n := h.ledgerCount(t); n != 1 {
		t.Errorf("ledger rows = %d after retry, want 1", n)
	}
	assertLedgerRow(t, h, 7, chosen)
	assertResolved(t, h, 7)
}

// The queue row vanishing between the caller reading it and AddReviewed
// resolving it must be an error, not a reported approval that did
// nothing, and the error must say truthfully whether the track was posted.
func TestAddReviewed_VanishedRowIsAnError(t *testing.T) {
	h := newHarness(t, nil)
	item, chosen := queueItem(t, h, 7, "sp7")
	h.exec(t, `DELETE FROM review_queue WHERE difm_track_id = 7`)

	added, err := addReviewed(h, item, chosen)
	if err == nil {
		t.Fatal("AddReviewed reported success for a row that no longer exists")
	}
	if !added || !strings.Contains(err.Error(), "was added to the playlist") {
		t.Errorf("added=%v err=%v; want the add reported, since it happened", added, err)
	}
	if n := h.ledgerCount(t); n != 1 {
		t.Errorf("ledger = %d, want the add recorded even though the row vanished", n)
	}
}

// The other branch of the vanished-row message: nothing was posted, and
// the error must not claim otherwise.
func TestAddReviewed_VanishedRowAfterNoPostSaysSo(t *testing.T) {
	h := newHarness(t, nil)
	h.inPlaylist = []string{"sp7"}
	item, chosen := queueItem(t, h, 7, "sp7")
	h.exec(t, `DELETE FROM review_queue WHERE difm_track_id = 7`)

	added, err := addReviewed(h, item, chosen)
	if err == nil || added || !strings.Contains(err.Error(), "was already in the playlist") {
		t.Errorf("added=%v err=%v; want no add reported and the message to say so", added, err)
	}
}

// A failed playlist read stops before anything is posted or written.
func TestAddReviewed_FailedPlaylistReadWritesNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.failPlaylistRead = true
	item, chosen := queueItem(t, h, 7, "sp7")

	added, err := addReviewed(h, item, chosen)
	if err == nil || added || len(h.Added) != 0 {
		t.Errorf("added=%v err=%v posted=%v; want an error and nothing posted", added, err, h.Added)
	}
	if n := h.ledgerCount(t); n != 0 {
		t.Errorf("ledger rows = %d, want 0", n)
	}
	if p := h.pending(t); len(p) != 1 {
		t.Errorf("pending = %d, want the item still pending", len(p))
	}
}

// Approve-by-link end to end: the linked track is looked up, scored
// against the queued like, added, recorded with that score, and the
// item resolved. A no_match item — the case --spotify exists for, since
// it has no candidates to pick — is the fixture.
func TestScoreLinkedThenAddReviewed(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	if err := h.Store.Enqueue(ctx, sqlite.ReviewItem{
		AccountID: h.Engine.Account.ID, DifmTrackID: 9,
		Artist: "Dyro", Title: "Hella Dope (Extended Mix)", DurationSec: 180,
		Reason: sqlite.ReasonNoMatch,
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	item, err := h.Store.GetReviewItem(ctx, h.Engine.Account.ID, 9)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	h.tracks["5ctOUUs0G3YaX74CP0B75c"] = spotifyTrack{
		ID: "5ctOUUs0G3YaX74CP0B75c", Artist: "Dyro", Title: "Hella Dope - Extended Mix", Seconds: 180,
	}

	chosen, err := syncer.ScoreLinked(ctx, h.Engine.Spotify, item, "5ctOUUs0G3YaX74CP0B75c")
	if err != nil {
		t.Fatalf("ScoreLinked: %v", err)
	}
	if chosen.Score < 0.85 {
		t.Errorf("the right track scored %.3f; want it above the auto bar", chosen.Score)
	}
	if _, err := addReviewed(h, item, chosen); err != nil {
		t.Fatalf("AddReviewed: %v", err)
	}
	synced, err := h.Store.ListSynced(ctx, h.Engine.Account.ID, "", 10)
	if err != nil || len(synced) != 1 {
		t.Fatalf("ledger = %+v, %v; want one row", synced, err)
	}
	if synced[0].SpotifyTrackID != chosen.ID || synced[0].MatchScore != chosen.Score {
		t.Errorf("ledger row = %+v; want the linked id with its computed score %.3f", synced[0], chosen.Score)
	}
	if p := h.pending(t); len(p) != 0 {
		t.Errorf("still pending: %+v", p)
	}
}

// An id Spotify does not know must fail before anything is written.
func TestScoreLinkedUnknownTrackFails(t *testing.T) {
	h := newHarness(t, nil)
	item, _ := queueItem(t, h, 7, "sp7")
	if _, err := syncer.ScoreLinked(context.Background(), h.Engine.Spotify, item, "0000000000000000000000"); err == nil {
		t.Fatal("ScoreLinked succeeded for a track the API does not have")
	}
}

// A like already in the ledger is refused: approving another track for it
// would post a second recording while the ledger kept the first.
func TestAddReviewed_RefusesAnAlreadySyncedLike(t *testing.T) {
	h := newHarness(t, nil)
	item, chosen := queueItem(t, h, 7, "sp7")
	if err := h.Store.RecordSynced(context.Background(), sqlite.SyncedTrack{
		AccountID: h.Engine.Account.ID, DifmTrackID: 7, SpotifyTrackID: "spOld", PlaylistID: h.Engine.PlaylistID,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := addReviewed(h, item, chosen)
	if !errors.Is(err, syncer.ErrAlreadySynced) || len(h.Added) != 0 {
		t.Errorf("err = %v, posted %v; want ErrAlreadySynced and nothing posted", err, h.Added)
	}
}

func TestAddReviewed_RefusesAnAlreadyApprovedItem(t *testing.T) {
	h := newHarness(t, nil)
	item, chosen := queueItem(t, h, 7, "sp7")
	item.Status = "approved"
	_, err := addReviewed(h, item, chosen)
	if !errors.Is(err, syncer.ErrAlreadyApproved) || len(h.Added) != 0 {
		t.Errorf("err = %v, posted %v; want ErrAlreadyApproved and nothing posted", err, h.Added)
	}
}
