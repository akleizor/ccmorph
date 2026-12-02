package quota

import (
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// PromptCacheMain audits stored usage metadata without making gateway calls.
func PromptCacheMain(args []string, out, errOut io.Writer) int {
	return promptCache(args, out, errOut, time.Now())
}

func promptCache(args []string, out, errOut io.Writer, now time.Time) int {
	flags := flag.NewFlagSet("prompt-cache", flag.ContinueOnError)
	flags.SetOutput(errOut)
	store := flags.String("store", filepath.Join(paths.StateDir(), "usage"), "receipt store directory")
	window := flags.Duration("window", 24*time.Hour, "rolling observation window")
	old := flags.String("expect-old", "", "require receipts from this UTC date to exist and have aged out (YYYY-MM-DD)")
	if err := flags.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return 2
	}
	expectOld := false
	flags.Visit(func(f *flag.Flag) { expectOld = expectOld || f.Name == "expect-old" })
	if flags.NArg() != 0 || *window <= 0 || *store == "" || (expectOld && !paths.IsDayName(*old)) {
		fmt.Fprintln(errOut, "prompt-cache: expected a store directory, a positive window and, if set, a UTC date YYYY-MM-DD")
		return 2
	}
	root := *store
	if slicesContainsDotDot(root) {
		if real, err := filepath.EvalSymlinks(root); err == nil {
			root = real
		}
	}
	uncertain := false
	notes := shim.ReceiptNotes{
		Unreadable: func(path string, err error) {
			fmt.Fprintf(errOut, "prompt-cache: cannot read %q: %v\n", path, err)
			uncertain = true
		},
		Moved: func(path string) {
			fmt.Fprintf(errOut, "prompt-cache: receipt moved while reading %q; retry the audit\n", path)
			uncertain = true
		},
	}
	receipts, err := exportReceipts(root, time.Time{}, notes)
	fmt.Fprintf(out, "Read %d receipt rows\n", len(receipts))
	if err != nil {
		fmt.Fprintf(errOut, "prompt-cache: cannot verify: %s\n", exportPlain(err))
		return 3
	}
	start := now.Add(-*window)
	seen := map[string]bool{}
	var calls []cacheCall
	oldCount, eligible := 0, 0
	oldInside := false
	for _, receipt := range receipts {
		row, ok := readExportRow(receipt.Raw)
		stamp, _ := str(row["timestamp"])
		at, stampErr := time.Parse(time.RFC3339Nano, stamp)
		if !ok || stampErr != nil || at.After(now) {
			fmt.Fprintf(errOut, "prompt-cache: cannot place receipt %q in time\n", receipt.Path)
			uncertain = true
			continue
		}
		id, _ := str(row["response_id"])
		turn, _ := str(row["turn_id"])
		if id != "" {
			key := util.ResponseKey(id, stamp, turn)
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		if *old != "" && at.UTC().Format(paths.DayLayout) == *old {
			oldCount++
			if !at.Before(start) {
				fmt.Fprintf(out, "Receipt %q at %s from %s is still inside the window\n", id, stamp, *old)
				oldInside = true
			}
		}
		if call, ok := readCacheCall(row, at, id); ok {
			calls = append(calls, call)
			if !at.Before(start) {
				eligible++
			}
		}
	}
	if cacheRewrites(out, calls, start) || oldInside {
		return 1
	}
	if *old != "" && oldCount == 0 {
		fmt.Fprintf(out, "Cannot verify: no receipts dated %s (UTC)\n", *old)
		return 3
	}
	if uncertain || eligible == 0 {
		fmt.Fprintln(out, "Cannot verify: incomplete scan or no complete receipt with usable cache lineage and usage in the window")
		return 3
	}
	if *old != "" {
		fmt.Fprintf(out, "All %d receipts dated %s (UTC) are outside the window\n", oldCount, *old)
	}
	fmt.Fprintf(out, "No warm prefix rewrites found in the last %s (%d auditable calls)\n", *window, eligible)
	return 0
}

type cachePrefix struct {
	route, head, digest string
	ttl                 time.Duration
}

type cacheCall struct {
	at                 time.Time
	id, route, profile string
	read, written      float64
	prefixes           []cachePrefix
}

func cacheDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Cache usage can omit a zero bucket, but an invalid numeric bucket is not zero.
func cacheTokens(usage map[string]any, key string) (float64, bool) {
	v, present := usage[key]
	if !present {
		return 0, true
	}
	n, ok := number(v)
	return n, ok && n >= 0
}

func readCacheCall(row map[string]any, at time.Time, id string) (cacheCall, bool) {
	complete, _ := row["complete"].(bool)
	schema, _ := number(row["schema"])
	route, _ := str(row["route_id"])
	head, _ := str(row["head_sha256"])
	lineage, _ := str(row["lineage"])
	usage, _ := row["usage"].(map[string]any)
	written, wrote := cacheTokens(usage, "cache_creation_input_tokens")
	read, reads := cacheTokens(usage, "cache_read_input_tokens")
	if !complete || schema != 1 || id == "" || route == "" || !cacheDigest(head) || !wrote || !reads || (read == 0 && written == 0) {
		return cacheCall{}, false
	}
	profile, _ := str(row["profile"])
	call := cacheCall{at: at, id: id, route: route, profile: profile, read: read, written: written}
	for entry := range strings.SplitSeq(lineage, ",") {
		pos, rest, _ := strings.Cut(entry, ":")
		ttl, digest, _ := strings.Cut(rest, ":")
		if pos == "" || !cacheDigest(digest) {
			continue
		}
		var lifetime time.Duration
		switch ttl {
		case "5m":
			lifetime = 5 * time.Minute
		case "1h":
			lifetime = time.Hour
		default:
			continue
		}
		// Position labels can move with append-only history. The head also
		// binds tool_choice, which the breakpoint digest does not cover.
		call.prefixes = append(call.prefixes, cachePrefix{route, head, digest, lifetime})
	}
	return call, len(call.prefixes) != 0
}

// cacheRewrites compares only distinct, chronologically ordered calls. Equal
// stamps are processed together: they cannot establish which went first.
func cacheRewrites(out io.Writer, calls []cacheCall, start time.Time) bool {
	slices.SortStableFunc(calls, func(a, b cacheCall) int { return a.at.Compare(b.at) })
	warmed := map[cachePrefix]time.Time{}
	failed := false
	for i := 0; i < len(calls); {
		j := i + 1
		for j < len(calls) && calls[j].at.Equal(calls[i].at) {
			j++
		}
		for _, call := range calls[i:j] {
			if call.read != 0 || call.written <= 0 {
				continue
			}
			var prior time.Time
			for _, prefix := range call.prefixes {
				if t, ok := warmed[prefix]; ok && t.After(prior) && call.at.Sub(t) < prefix.ttl {
					prior = t
				}
			}
			if prior.IsZero() {
				continue
			}
			scope := "inside the window"
			switch {
			case call.at.Before(start):
				scope = "before the window"
			case prior.Before(start):
				scope = "prior write before the window"
			default:
				failed = true
			}
			fmt.Fprintf(out, "Warm prefix rewrite (%s): %s response=%q route=%q profile=%q cache_creation_input_tokens=%g (prior write %s)\n",
				scope, call.at.UTC().Format(time.RFC3339Nano), call.id, call.route, call.profile, call.written, prior.UTC().Format(time.RFC3339Nano))
		}
		for _, call := range calls[i:j] {
			if call.written > 0 {
				for _, prefix := range call.prefixes {
					warmed[prefix] = call.at
				}
			}
		}
		i = j
	}
	return failed
}
