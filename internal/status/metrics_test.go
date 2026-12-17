package status_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mjrossi/difm-spotify-sync/internal/status"
	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
)

func getMetrics(t *testing.T, s *sqlite.Store, version string) string {
	t.Helper()
	srv := httptest.NewServer(status.Handler(s, testLabel, testMaxAge, version, "", discardLogger()))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q, want the 0.0.4 exposition format", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(body)
}

// sampleLine is the exposition format's sample syntax, narrowed to what
// this endpoint emits: a name, optional labels, and a float value.
var sampleLine = regexp.MustCompile(`^[a-z_]+(\{[a-z_]+="(?:[^"\\\n]|\\["\\n])*"\})? -?[0-9.e+]+$`)

func checkExposition(t *testing.T, body string) map[string]string {
	t.Helper()
	samples := map[string]string{}
	typed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "# HELP "):
		case strings.HasPrefix(line, "# TYPE "):
			f := strings.Fields(line)
			if len(f) != 4 || f[3] != "gauge" {
				t.Errorf("bad TYPE line %q", line)
				continue
			}
			typed[f[2]] = true
		default:
			if !sampleLine.MatchString(line) {
				t.Errorf("not a valid sample line: %q", line)
				continue
			}
			name := line[:strings.IndexAny(line, "{ ")]
			if !typed[name] {
				t.Errorf("sample %q has no preceding TYPE line", name)
			}
			key := line[:strings.LastIndex(line, " ")]
			samples[key] = line[strings.LastIndex(line, " ")+1:]
		}
	}
	return samples
}

func TestMetricsReportsTheSameStateAsTheReport(t *testing.T) {
	s, account := newStore(t)
	recordRun(t, s, account.ID, 10*time.Minute, false, nil)
	recordFailedRun(t, s, account.ID, time.Minute, sqlite.KindRateLimited, errWithMemberID)

	got := checkExposition(t, getMetrics(t, s, `v1.2.0 "quoted"\path`))

	for key, want := range map[string]string{
		`difmsync_build_info{version="v1.2.0 \"quoted\"\\path"}`: "1",
		"difmsync_healthy":                                    "1",
		"difmsync_authorized":                                 "1",
		"difmsync_consecutive_failures":                       "1",
		`difmsync_last_run_failed{error_kind="rate_limited"}`: "1",
	} {
		if got[key] != want {
			t.Errorf("%s = %q, want %q (all samples: %v)", key, got[key], want, got)
		}
	}
	if _, ok := got["difmsync_last_success_timestamp_seconds"]; !ok {
		t.Error("no last_success timestamp despite a clean run in the window")
	}
	// No backup directory configured: absent, not 0, so time() - x
	// cannot alert on a fresh install for the wrong reason.
	if v, ok := got["difmsync_last_backup_timestamp_seconds"]; ok {
		t.Errorf("last_backup timestamp = %s with no backups; want it absent", v)
	}
}

// The account label is operator text, and nothing read from the
// database may become a label value.
func TestMetricsCarryNoAccountLabel(t *testing.T) {
	s, _ := newStore(t)
	body := getMetrics(t, s, "dev")
	if strings.Contains(body, testLabel) || strings.Contains(body, testPlaylist) {
		t.Errorf("/metrics carries the account label or playlist:\n%s", body)
	}
	checkExposition(t, body)
}

// A clean dry run newer than a failed real pass must not clear the gauge:
// the daemon never dry-runs, so a debugging `just dry-run` would otherwise
// hide the failure the other gauges still report.
func TestMetricsLastRunFailedIgnoresDryRuns(t *testing.T) {
	s, account := newStore(t)
	recordFailedRun(t, s, account.ID, 5*time.Minute, sqlite.KindRateLimited, errWithMemberID)
	recordRun(t, s, account.ID, time.Minute, true, nil)

	got := checkExposition(t, getMetrics(t, s, "v1"))
	if v := got[`difmsync_last_run_failed{error_kind="rate_limited"}`]; v != "1" {
		t.Errorf("last_run_failed{rate_limited} = %q, want 1 behind a newer dry run (all: %v)", v, got)
	}
}
