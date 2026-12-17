package spotify_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mjrossi/difm-spotify-sync/pkg/spotify"
)

const anID = "5ctOUUs0G3YaX74CP0B75c"

func TestParseTrackID(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		errHas   string
	}{
		{in: "https://open.spotify.com/track/" + anID + "?si=abc123", want: anID},
		{in: "https://open.spotify.com/intl-de/track/" + anID, want: anID},
		{in: "  https://open.spotify.com/track/" + anID + "/  ", want: anID},
		{in: "spotify:track:" + anID, want: anID},
		{in: anID, want: anID},
		{in: "HTTPS://OPEN.SPOTIFY.COM/track/" + anID, want: anID},
		{in: "open.spotify.com/track/" + anID, want: anID},
		{in: "https://play.spotify.com/track/" + anID, want: anID},
		{in: "https://open.spotify.com/embed/track/" + anID, want: anID},
		{in: "Spotify:Track:" + anID, want: anID},
		{in: "https://open.spotify.com/track/" + anID + "#frag", want: anID},

		{in: "https://open.spotify.com/album/" + anID, errHas: "album links"},
		{in: "https://open.spotify.com/playlist/" + anID, errHas: "playlist links"},
		{in: "spotify:episode:" + anID, errHas: "episode links"},
		{in: "https://example.com/track/" + anID, errHas: "not a Spotify track"},
		{in: "https://open.spotify.com/track/short", errHas: "not a Spotify track"},
		{in: "spotify:track:" + anID + ":extra", errHas: "not a Spotify track"},
		{in: "", errHas: "not a Spotify track"},
		{in: "https://spotify.link/AbCdEf", errHas: "spotify.link short links"},
		{in: "12345", errHas: "not a Spotify track"},
	} {
		got, err := spotify.ParseTrackID(tc.in)
		if tc.errHas != "" {
			if err == nil || !errors.Is(err, spotify.ErrNotATrackLink) || !strings.Contains(err.Error(), tc.errHas) {
				t.Errorf("ParseTrackID(%q) = %q, %v; want an ErrNotATrackLink containing %q", tc.in, got, err, tc.errHas)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseTrackID(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestTrackFetchesByID(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/tracks/"+anID {
			t.Errorf("request = %s %s, want GET /tracks/%s", r.Method, r.URL.Path, anID)
		}
		_, _ = io.WriteString(w, `{"id":"`+anID+`","name":"Hella Dope - Extended Mix","duration_ms":180500,
			"artists":[{"name":"Dyro"}],"external_ids":{"isrc":"NLM5S2000915"}}`)
	}))
	got, err := c.Track(context.Background(), anID)
	if err != nil {
		t.Fatalf("Track: %v", err)
	}
	if got.ID != anID || got.Artist != "Dyro" || got.DurationSec != 180 || got.ISRC != "NLM5S2000915" {
		t.Errorf("Track = %+v", got)
	}
}

// A missing track must be an error rather than a zero candidate, or an
// approval would add an empty id to the playlist.
func TestTrackNotFoundIsAnError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"status":404,"message":"Not found"}}`)
	}))
	if _, err := c.Track(context.Background(), anID); err == nil {
		t.Fatal("Track succeeded on a 404")
	}
}

func TestTrackWithoutAnIDIsAnError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"Untitled"}`)
	}))
	if _, err := c.Track(context.Background(), anID); err == nil {
		t.Fatal("Track accepted a response with no id")
	}
}
