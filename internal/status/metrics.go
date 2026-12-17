package status

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
)

// writeMetrics renders a Report in the Prometheus text exposition format
// (version 0.0.4), by hand: the format is a few lines of text, and a
// client library would be the project's first dependency added for
// output rather than capability.
//
// Every value comes from the Report, so /metrics cannot compute health
// differently from /healthz and `status --check`. Every label value is
// one this code chose — the build version and an error kind that Known()
// accepts — never a string read from the database: the account label,
// the reason text and the run error all stay out, which is what keeps
// this endpoint inside the same read-only, no-secrets rule as the other
// two.
//
// Everything is a gauge. Counters would need in-process state that
// resets on restart and disagrees with the database; these are all
// readings of the database, which already survives one.
func writeMetrics(w io.Writer, rep Report) error {
	m := &metricWriter{w: w}

	m.gauge("difmsync_build_info", "Build of the answering binary; always 1.",
		`{version="`+labelValue(rep.Version)+`"}`, 1)
	m.gauge("difmsync_healthy", "1 when the health rule passes, as /healthz reports it.", "", boolGauge(rep.Healthy))
	m.gauge("difmsync_authorized", "1 once Spotify consent has been given.", "", boolGauge(rep.Authorized))
	m.gauge("difmsync_synced_tracks", "Tracks recorded in the ledger as added to the playlist.", "", float64(rep.Synced))
	m.gauge("difmsync_review_pending", "Queued tracks awaiting a human decision.", "", float64(rep.Pending))
	m.gauge("difmsync_review_skipped", "DJ mixes and episodes recorded as skipped.", "", float64(rep.Skipped))
	m.gauge("difmsync_consecutive_failures",
		fmt.Sprintf("Failed real passes since the last clean one; %d means at least %d.", HealthScanLimit, HealthScanLimit),
		"", float64(rep.ConsecutiveFailures))
	m.gauge("difmsync_schema_version", "Newest database migration applied.", "", float64(rep.SchemaVersion))

	// Timestamps are omitted rather than reported as 0 when unknown: a 0
	// reads as "1970", and an alert on time() - x would fire on a fresh
	// install for the wrong reason. Absence is what absent() is for.
	if ts, err := time.Parse(sqlite.TimeFormat, rep.LastSuccessAt); err == nil {
		m.gauge("difmsync_last_success_timestamp_seconds",
			"When the newest clean, non-dry pass the health rule accepted finished.", "", unixSeconds(ts))
	}
	if ts, err := time.Parse(time.DateOnly, rep.LastBackupAt); err == nil {
		m.gauge("difmsync_last_backup_timestamp_seconds",
			"UTC midnight of the newest scheduled snapshot date.", "", unixSeconds(ts))
	}

	// The newest finished real run. In-flight rows are skipped so a pass
	// in progress does not read as a failure, and dry runs for the reason
	// the health rule skips them: a clean `just dry-run` must not clear
	// the gauge while the daemon's real passes are failing. The kind label
	// is only ever one Known() accepted; newRun already blanked any other.
	for _, r := range rep.Runs {
		if r.FinishedAt == "" || r.DryRun {
			continue
		}
		kind := r.ErrorKind
		if !r.Failed {
			kind = ""
		} else if kind == "" {
			kind = "unknown"
		}
		m.gauge("difmsync_last_run_failed", "1 when the newest finished real (not dry) pass recorded an error, labeled by its kind.",
			`{error_kind="`+labelValue(kind)+`"}`, boolGauge(r.Failed))
		break
	}
	return m.err
}

type metricWriter struct {
	w   io.Writer
	err error
}

func (m *metricWriter) gauge(name, help, labels string, v float64) {
	if m.err != nil {
		return
	}
	_, m.err = fmt.Fprintf(m.w, "# HELP %s %s\n# TYPE %s gauge\n%s%s %g\n", name, help, name, name, labels, v)
}

// labelValue escapes a label value exactly as the exposition format
// specifies: backslash, double quote and line feed, and nothing else.
// Go's %q is not a substitute; it emits escapes such as \t and \u that
// Prometheus does not accept.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func labelValue(s string) string { return labelEscaper.Replace(s) }

func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func unixSeconds(t time.Time) float64 {
	return float64(t.UnixMilli()) / 1000
}
