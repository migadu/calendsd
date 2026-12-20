package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/migadu/calendsd/internal/schema"
)

// handleSchema runs the schema migrations embedded in this binary
// (internal/schema/migrations) that the database has not had yet. The deploy
// runs it before restarting the server, so a release that changes the schema
// never starts against a database without the change.
func handleSchema(ctx context.Context, args []string) {
	if len(args) > 0 && args[0] == "refresh-occurrences" {
		handleRefreshOccurrences(ctx, args[1:])
		return
	}
	if len(args) == 0 || args[0] != "apply" {
		fatalf("Usage: calctl schema apply [--db DSN] [--timeout DUR] [--lock-timeout DUR]\n" +
			"       calctl schema refresh-occurrences [--dry-run] [--db DSN] [--batch N] [--json]")
	}
	flags := flag.NewFlagSet("schema apply", flag.ExitOnError)
	dsnOverride := dbFlag(flags)
	timeout := flags.Duration("timeout", 2*time.Minute, "Give up on the whole run after this long")
	lockTimeout := flags.Duration("lock-timeout", 5*time.Second, "Fail instead of waiting longer than this for any one table lock, which would block writes meanwhile (0 = wait)")
	flags.Parse(args[1:])

	q := openAdminQueries(ctx, *dsnOverride)
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	applied, err := schema.Apply(ctx, q.DB, *lockTimeout)
	for _, m := range applied {
		fmt.Printf("applied %04d_%s\n", m.Version, m.Name)
	}
	if err != nil {
		fatalf("Applying the schema failed, the failed migration changed nothing: %v", err)
	}
	if err := q.SchemaPresent(ctx); err != nil {
		fatalf("Schema applied, but a table is still missing: %v", err)
	}
	fmt.Printf("calendsd schema is up to date (version %d).\n", schema.Latest())
}

// handleRefreshOccurrences recomputes the stored occurrence bounds the
// time-range prefilter relies on, for objects stored before a fix to how
// they are computed (storage.AdminQueries.RefreshOccurrences). Safe to run
// on a live server and to repeat.
func handleRefreshOccurrences(ctx context.Context, args []string) {
	flags := flag.NewFlagSet("schema refresh-occurrences", flag.ExitOnError)
	dsnOverride := dbFlag(flags)
	dryRun := flags.Bool("dry-run", false, "Only count the objects whose bounds are stale")
	batch := flags.Int("batch", 500, "Objects read per query")
	jsonOutput := flags.Bool("json", false, "Output as JSON")
	flags.Parse(args)

	q := openAdminQueries(ctx, *dsnOverride)
	res, err := q.RefreshOccurrences(ctx, *dryRun, *batch)
	if *jsonOutput {
		printJSON(res)
	} else {
		verb := "updated"
		if *dryRun {
			verb = "would update"
		}
		n := res.Updated
		if *dryRun {
			n = res.Stale
		}
		fmt.Printf("Scanned %d calendar objects: %d with stale occurrence bounds, %s %d.\n", res.Scanned, res.Stale, verb, n)
		if res.Unparseable > 0 {
			fmt.Printf("%d objects do not parse and were left as they are (see calctl doctor).\n", res.Unparseable)
		}
	}
	if err != nil {
		fatalf("Refreshing occurrence bounds failed after %d objects: %v", res.Scanned, err)
	}
}
