package spotify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/mjrossi/difm-spotify-sync/pkg/match"
)

// ErrNotATrackLink is returned by ParseTrackID for input that names
// something other than a track, or nothing recognizable at all.
var ErrNotATrackLink = errors.New("not a Spotify track link, URI or id")

// trackID is the shape of a Spotify track id: 22 characters of base62.
var trackID = regexp.MustCompile(`^[0-9A-Za-z]{22}$`)

// ParseTrackID extracts a track id from what an operator is likely to
// paste: a share link (https://open.spotify.com/track/ID?si=..., with or
// without a scheme, a locale segment such as /intl-de/, or /embed/; the
// older play.spotify.com host too), a spotify:track:ID URI, or a bare id.
// An album, playlist or episode link is refused by name, so the error says
// what was pasted rather than only that it was wrong. A spotify.link short
// link is refused with a pointer, since resolving it means following a
// redirect to a host this package does not otherwise talk to.
func ParseTrackID(s string) (string, error) {
	s = strings.TrimSpace(s)

	var kind, id string
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "open.spotify.com/") || strings.HasPrefix(lower, "play.spotify.com/") {
		s = "https://" + s
		lower = "https://" + lower
	}

	switch {
	case strings.Contains(lower, "spotify.link/"):
		return "", fmt.Errorf("%w: spotify.link short links are not resolved; "+
			"open it in a browser and paste the open.spotify.com address it lands on", ErrNotATrackLink)

	case strings.HasPrefix(lower, "spotify:"):
		parts := strings.Split(s, ":")
		if len(parts) != 3 {
			return "", fmt.Errorf("%w: %q", ErrNotATrackLink, s)
		}
		kind, id = strings.ToLower(parts[1]), parts[2]

	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil || (!strings.EqualFold(u.Host, "open.spotify.com") && !strings.EqualFold(u.Host, "play.spotify.com")) {
			return "", fmt.Errorf("%w: %q", ErrNotATrackLink, s)
		}
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segs) > 0 && strings.HasPrefix(segs[0], "intl-") {
			segs = segs[1:]
		}
		if len(segs) > 0 && segs[0] == "embed" {
			segs = segs[1:]
		}
		if len(segs) != 2 {
			return "", fmt.Errorf("%w: %q", ErrNotATrackLink, s)
		}
		kind, id = segs[0], segs[1]

	default:
		kind, id = "track", s
	}

	if kind != "track" {
		return "", fmt.Errorf("%w: %s links name no single track", ErrNotATrackLink, kind)
	}
	if !trackID.MatchString(id) {
		return "", fmt.Errorf("%w: %q", ErrNotATrackLink, s)
	}
	return id, nil
}

// Track fetches one track by id.
func (c *Client) Track(ctx context.Context, id string) (match.Candidate, error) {
	endpoint := fmt.Sprintf("%s/tracks/%s", c.base, url.PathEscape(id))
	var t trackObject
	if err := c.do(ctx, http.MethodGet, endpoint, nil, &t); err != nil {
		return match.Candidate{}, fmt.Errorf("spotify: get track %s: %w", id, err)
	}
	// A 200 without an id would otherwise become a candidate with an empty
	// ID, which an approval would then post to the playlist.
	if t.ID == "" {
		return match.Candidate{}, fmt.Errorf("spotify: get track %s: response carried no track id", id)
	}
	return t.toCandidate(), nil
}
