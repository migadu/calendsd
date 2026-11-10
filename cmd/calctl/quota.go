package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
)

// handleQuota dispatches the quota subcommands: what a user stores against
// their limit, the overrides of that limit for a user or a domain, and the
// largest users. The limits themselves are [limits] in the config file;
// these commands only read usage and write quota_overrides rows, which the
// server picks up within a minute.
func handleQuota(ctx context.Context, args []string) {
	if len(args) == 0 {
		fatalf("Usage: calctl quota <show|set|unset|top> [options]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "show":
		quotaShow(ctx, rest)
	case "set":
		quotaSet(ctx, rest)
	case "unset":
		quotaUnset(ctx, rest)
	case "top":
		quotaTop(ctx, rest)
	default:
		fatalf("Unknown quota subcommand: %s (want show, set, unset, or top)", sub)
	}
}

func quotaStore(ctx context.Context, dsnOverride string) *storage.Quota {
	return &storage.Quota{DB: openAdminQueries(ctx, dsnOverride).DB}
}

// quotaLimits are the limits the config file gives, the built-in defaults
// where it is silent. A limit set only by a flag on the calendsd command
// line is not visible from here; `quota show` then reports the file's.
func quotaLimits() quota.Limits {
	limits := globalConfig.FileLimits()
	if err := limits.Validate(); err != nil {
		fatalf("%v", err)
	}
	return limits
}

func quotaShow(ctx context.Context, args []string) {
	username, rest := takeQuotaUser("show", args)
	flags := flag.NewFlagSet("quota show", flag.ExitOnError)
	jsonOutput := flags.Bool("json", false, "Output as JSON")
	dsnOverride := dbFlag(flags)
	flags.Parse(rest)

	limits := quotaLimits()
	report, err := quotaStore(ctx, *dsnOverride).Report(ctx, limits, "principals/"+username)
	if err != nil {
		fatalf("Failed to read the quota of %s: %v", username, err)
	}
	if *jsonOutput {
		printJSON(report)
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "principal\t%s\n", report.Principal)
	fmt.Fprintf(w, "used\t%d bytes (%s) in %d objects\n", report.UsedBytes, quota.FormatBytes(report.UsedBytes), report.Objects)
	if report.Unlimited {
		fmt.Fprintf(w, "limit\tunlimited (%s)\n", report.LimitSource)
	} else {
		fmt.Fprintf(w, "limit\t%d bytes (%s) (%s)\n", report.LimitBytes, quota.FormatBytes(report.LimitBytes), report.LimitSource)
		fmt.Fprintf(w, "available\t%d bytes (%s)\n", report.AvailableBytes, quota.FormatBytes(report.AvailableBytes))
	}
	fmt.Fprintf(w, "calendars\t%d%s\n", report.Calendars, ofLimit(limits.MaxCalendars))
	fmt.Fprintf(w, "address books\t%d%s\n", report.AddressBooks, ofLimit(limits.MaxAddressBooks))
	w.Flush()
}

// ofLimit renders " of N" for a count that has a limit.
func ofLimit(max int) string {
	if max <= 0 {
		return ""
	}
	return fmt.Sprintf(" of %d", max)
}

// quotaTarget resolves what set and unset act on: the user named on the
// command line, or the domain given with --domain. The callers have made
// sure it is exactly one. label names it in a message.
func quotaTarget(username, domain string) (scope, name, label string) {
	if domain != "" {
		return storage.QuotaScopeDomain, domain, "every user of " + strings.ToLower(domain)
	}
	return storage.QuotaScopeUser, "principals/" + username, username
}

func quotaSet(ctx context.Context, args []string) {
	flags := flag.NewFlagSet("quota set", flag.ExitOnError)
	domain := flags.String("domain", "", "Set the limit of every user of this email domain instead of one user's")
	dsnOverride := dbFlag(flags)
	positional := parseInterleaved(flags, args)

	// <user> <size>, or with --domain just <size>.
	username, size := "", ""
	switch {
	case *domain != "" && len(positional) == 1:
		size = positional[0]
	case *domain == "" && len(positional) == 2:
		username, size = positional[0], positional[1]
	default:
		fatalf("Usage: calctl quota set <user> <size> | calctl quota set --domain <domain> <size>\n" +
			"A size is a byte count or a number with a K, M or G suffix; 0 means unlimited.")
	}
	maxBytes, err := quota.ParseSize(size)
	if err != nil {
		fatalf("%v", err)
	}
	scope, name, label := quotaTarget(username, *domain)
	if err := quotaStore(ctx, *dsnOverride).SetOverride(ctx, scope, name, maxBytes); err != nil {
		fatalf("Failed to set the quota: %v", err)
	}
	if maxBytes == 0 {
		fmt.Printf("Quota of %s set to unlimited. Running servers apply it within a minute.\n", label)
		return
	}
	fmt.Printf("Quota of %s set to %d bytes (%s). Running servers apply it within a minute.\n",
		label, maxBytes, quota.FormatBytes(maxBytes))
}

func quotaUnset(ctx context.Context, args []string) {
	flags := flag.NewFlagSet("quota unset", flag.ExitOnError)
	domain := flags.String("domain", "", "Remove the override of this email domain instead of one user's")
	dsnOverride := dbFlag(flags)
	positional := parseInterleaved(flags, args)

	username := ""
	switch {
	case *domain != "" && len(positional) == 0:
	case *domain == "" && len(positional) == 1:
		username = positional[0]
	default:
		fatalf("Usage: calctl quota unset <user> | calctl quota unset --domain <domain>")
	}
	scope, name, label := quotaTarget(username, *domain)
	removed, err := quotaStore(ctx, *dsnOverride).UnsetOverride(ctx, scope, name)
	if err != nil {
		fatalf("Failed to unset the quota: %v", err)
	}
	if !removed {
		fatalf("There is no quota override for %s.", label)
	}
	fmt.Printf("Quota override for %s removed. Running servers apply it within a minute.\n", label)
}

func quotaTop(ctx context.Context, args []string) {
	flags := flag.NewFlagSet("quota top", flag.ExitOnError)
	n := flags.Int("n", 20, "How many users to list")
	jsonOutput := flags.Bool("json", false, "Output as JSON")
	dsnOverride := dbFlag(flags)
	flags.Parse(args)
	if *n < 1 {
		fatalf("-n must be at least 1.")
	}

	users, err := quotaStore(ctx, *dsnOverride).Top(ctx, *n)
	if err != nil {
		fatalf("Failed to list the largest users: %v", err)
	}
	if *jsonOutput {
		if users == nil {
			users = []storage.QuotaUser{}
		}
		printJSON(users)
		return
	}
	if len(users) == 0 {
		fmt.Println("(no user stores anything)")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "PRINCIPAL\tBYTES\tSIZE\tOBJECTS")
	for _, u := range users {
		fmt.Fprintf(w, "%s\t%d\t%s\t%d\n", u.Principal, u.Bytes, quota.FormatBytes(u.Bytes), u.Objects)
	}
	w.Flush()
}

// takeQuotaUser is takeUsername for the quota subcommands, which name the
// user the same way: first, right after the subcommand.
func takeQuotaUser(sub string, args []string) (string, []string) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fatalf("Usage: calctl quota %s <user> [options]", sub)
	}
	return args[0], args[1:]
}

// parseInterleaved parses args with flags and returns the positional
// arguments, wherever they stand among the flags. Flag parsing stops at the
// first positional, which is right for the commands that take one name
// first, but `quota set` takes two positionals, or a --domain and one:
// `quota set alice 200M --db ...` and `quota set --domain example.org 1G
// --db ...` both have to be read.
func parseInterleaved(flags *flag.FlagSet, args []string) (positional []string) {
	for {
		// The FlagSets here exit on a bad flag, so the error is not ours.
		_ = flags.Parse(args)
		rest := flags.Args()
		if len(rest) == 0 {
			return positional
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}
