package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/urfave/cli/v3"

	"github.com/mjrossi/difm-spotify-sync/internal/status"
	"github.com/mjrossi/difm-spotify-sync/internal/store/sqlite"
)

func statusCommand() *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "show ledger totals, the review backlog and the last sync runs",
		Flags: []cli.Flag{
			jsonFlag("emit JSON instead of a table"),
			&cli.BoolFlag{
				Name: "check",
				Usage: "exit non-zero unless a clean sync pass finished within --max-age " +
					"(this is the container healthcheck)",
			},
			limitFlag(status.DefaultRunLimit, "how many recent runs to show"),
			intervalFlag("the daemon's interval; --max-age defaults to three times it"),
			maxAgeFlag("how stale the last clean pass may be before --check fails"),
			backupDirFlag("read the newest snapshot's date from this directory for last backup: " +
				"(empty reports none; the image defaults it to /config/backups)"),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			return withStore(ctx, c, func(store *sqlite.Store) error {
				rep, err := status.Build(ctx, store, c.String("account"),
					effectiveMaxAge(c), c.Int("limit"), buildVersion(), c.String("backup-dir"))
				if err != nil {
					return err
				}

				if c.Bool("check") {
					// One line, no report: this runs as the container
					// healthcheck, where the output lands in `docker inspect`
					// and nothing reads more than the first line of it.
					if !rep.Healthy {
						return errors.New(rep.Reason)
					}
					fmt.Println("ok")
					return nil
				}

				if c.Bool("json") {
					enc := json.NewEncoder(os.Stdout)
					enc.SetIndent("", "  ")
					return enc.Encode(rep)
				}

				printStatus(rep, c.String("backup-dir"))
				return nil
			})
		},
	}
}

func printStatus(rep status.Report, backupDir string) {
	fmt.Printf("account:   %s\n", rep.Account)
	fmt.Printf("playlist:  %s\n", rep.Playlist)
	fmt.Printf("synced:    %d track(s)\n", rep.Synced)
	fmt.Printf("pending:   %d item(s) awaiting review", rep.Pending)
	if rep.Skipped > 0 {
		fmt.Printf(" (+%d skipped non-track(s) recorded)", rep.Skipped)
	}
	fmt.Println()
	if rep.Watermark == "" {
		fmt.Printf("watermark: none — next run reads full history\n")
	} else {
		fmt.Printf("watermark: %s\n", rep.Watermark)
	}
	if rep.Healthy {
		fmt.Printf("health:    ok\n")
	} else {
		fmt.Printf("health:    NOT OK — %s\n", rep.Reason)
	}
	fmt.Printf("version:   %s\n", rep.Version)
	fmt.Printf("schema:    %d\n", rep.SchemaVersion)
	switch {
	case rep.LastSuccessAt != "":
		fmt.Printf("last ok:   %s\n", rep.LastSuccessAt)
	case len(rep.Runs) > 0:
		fmt.Printf("last ok:   none in the last %d runs\n", status.HealthScanLimit)
	}
	switch {
	case rep.ConsecutiveFailures == status.HealthScanLimit && rep.LastSuccessAt == "":
		fmt.Printf("failures:  %d+ since the last clean pass\n", status.HealthScanLimit)
	case rep.ConsecutiveFailures > 0:
		fmt.Printf("failures:  %d since the last clean pass\n", rep.ConsecutiveFailures)
	}
	// rep.LastBackupAt alone cannot tell "backups off" from "configured
	// but never succeeded" — both are the empty string, since Report's
	// json:",omitempty" tag drops the field either way and status.json
	// callers already depend on that wire shape. Rather than reshape
	// Report to carry a second "was this configured" bit for a value
	// nothing but this printer reads, the CLI recovers the distinction
	// from the flag it already has: backupDir is exactly what decided
	// whether Backups.run ever had anywhere to write, so only when it is
	// set does silence mean something worth saying. /status.json and
	// /healthz are unaffected — they still only ever have rep to go on.
	switch {
	case backupDir == "":
		// Backups disabled; say nothing, same as before this fix.
	case rep.LastBackupAt != "":
		// "last backup:" is itself 12 characters, one past the 11-char
		// column every label above lines up to, so the single space here
		// is the closest match rather than a break from the pattern.
		fmt.Printf("last backup: %s\n", rep.LastBackupAt)
	default:
		fmt.Printf("last backup: none\n")
	}

	// The runs table is the whole point of the command's usage string,
	// and until now it promised something it never printed. An empty
	// error column on the newest row is the "it worked" signal.
	fmt.Println()
	if len(rep.Runs) == 0 {
		fmt.Println("no sync runs recorded yet")
		return
	}
	fmt.Printf("%-20s  %-5s  %5s  %5s  %5s  %-21s  %s\n",
		"STARTED", "DRY", "ADDED", "QUEUE", "SKIP", "KIND", "ERROR")
	for _, run := range rep.Runs {
		dry := ""
		if run.DryRun {
			dry = "yes"
		}
		started := run.StartedAt
		if len(started) > 19 {
			started = started[:19]
		}
		fmt.Printf("%-20s  %-5s  %5d  %5d  %5d  %-21s  %s\n",
			started, dry, run.Added, run.Queued, run.Skipped, run.ErrorKind, run.Error)
	}
}
