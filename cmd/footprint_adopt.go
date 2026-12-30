package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/footprintadopt"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// `spawn footprint --adopt` (spawn#1811): tag the legacy name-only rows a
// person has reviewed, so spawn's teardown can manage them. The rules are
// pkg/footprintadopt's; this is the command's checks and its output.

// checkFootprintAdoptFlags refuses the flag combinations --adopt does not
// take: --yes without --adopt, and -o json with it.
func checkFootprintAdoptFlags(adopt, yes bool, output string) error {
	switch {
	case yes && !adopt:
		return errors.New("--yes applies --adopt; without --adopt, 'spawn footprint' writes nothing and needs no --yes")
	case adopt && output == "json":
		return errors.New("--adopt prints its rows as a table; it has no -o json form (run 'spawn footprint -o json' for the report)")
	}
	return nil
}

// createdByARN are the creation times the footprint's listings gave (a
// role's, an instance profile's, a bucket's, a log group's, a schedule's),
// by ARN, for spore-host:created.
func createdByARN(rep footprintReport) map[string]time.Time {
	out := map[string]time.Time{}
	for _, r := range append(append([]aws.ControlPlaneResource{}, rep.ControlPlane...), rep.Global...) {
		if r.ARN != "" && !r.Created.IsZero() {
			out[r.ARN] = r.Created
		}
	}
	return out
}

// adoptFootprint is --adopt over the footprint full, made in account with
// gaps: it refuses an incomplete footprint and spore.host's infra account,
// then runs footprintadopt.Run with taggers, a dry run unless apply, and
// prints what it did. Its error names every row that failed; the rest still
// ran.
func adoptFootprint(ctx context.Context, w io.Writer, full *footprint.Report, gaps []aws.FootprintGap, created map[string]time.Time,
	taggers footprintadopt.ByType, apply bool, now time.Time) error {
	switch {
	case full.Account == "":
		return errors.New("--adopt refused, and nothing was read or tagged: this account could not be identified, so its rows " +
			"cannot be told apart from another account's")
	case full.Account == fs.InfraAccountID:
		return fmt.Errorf("--adopt refused, and nothing was read or tagged: %s is spore.host's infra account, whose resources are "+
			"the live service (all permanent); adopt never runs there", full.Account)
	case len(gaps) > 0:
		var why []string
		for _, g := range gaps {
			why = append(why, g.Warning)
		}
		return fmt.Errorf("--adopt refused, and nothing was read or tagged: the footprint is incomplete (%d listing(s) failed "+
			"where what they list decides a row's class, such as what a CloudFormation stack made), so a row could be "+
			"adopted that a complete footprint keeps. Fix the access or the failure, then run again:\n  %s", len(why), strings.Join(why, "\n  "))
	}
	actions := footprintadopt.Run(ctx, full, taggers, footprintadopt.Options{Apply: apply, Now: now, Created: created})
	renderAdopt(w, actions, apply)
	var failed []error
	for _, a := range actions {
		if a.Outcome == footprintadopt.OutcomeFailed {
			failed = append(failed, fmt.Errorf("%s %s (%s): %w", a.Resource.Type, a.Resource.Name, a.Resource.Region, a.Err))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("footprint --adopt: %d row(s) failed, the rest ran:\n%w", len(failed), errors.Join(failed...))
	}
	return nil
}

// renderAdopt prints adopt's rows: the ones it would adopt (a dry run) or
// adopted, with the tags; the legacy-name rows it skipped, and why; the
// rows that failed; and how many rows were not legacy-name at all. Whether
// anything was written is said first and last.
func renderAdopt(w io.Writer, actions []footprintadopt.Action, apply bool) {
	if apply {
		fmt.Fprintf(w, "spawn footprint --adopt --yes — APPLYING: tagging the rows below, each re-read first\n\n")
	} else {
		fmt.Fprintf(w, "spawn footprint --adopt — DRY RUN: nothing is tagged. Review each row below; --yes writes these tags\n\n")
	}
	var adopt, skipped, failed []footprintadopt.Action
	notLegacy := map[footprint.Ownership]int{}
	for _, a := range actions {
		switch {
		case a.Outcome == footprintadopt.OutcomeWouldAdopt || a.Outcome == footprintadopt.OutcomeAdopted:
			adopt = append(adopt, a)
		case a.Outcome == footprintadopt.OutcomeFailed:
			failed = append(failed, a)
		case a.Resource.Ownership != footprint.OwnershipLegacyName:
			notLegacy[a.Resource.Ownership]++
		default:
			skipped = append(skipped, a)
		}
	}

	verb := "Would adopt"
	if apply {
		verb = "Adopted"
	}
	fmt.Fprintf(w, "%s (%d) — legacy-name residue and litter, tagged %s=spawn from now on\n", verb, len(adopt), "spore-host:managed-by")
	for _, a := range adopt {
		r := a.Resource
		fmt.Fprintf(w, "  %s  %s  %s\n", r.Type, r.Region, r.Name)
		fmt.Fprintf(w, "      arn:  %s\n", r.ARN)
		fmt.Fprintf(w, "      why:  %s\n", a.Reason)
		fmt.Fprintf(w, "      tags: %s\n", formatAdoptTags(a.Tags))
	}
	fmt.Fprintln(w)

	if len(skipped) > 0 {
		fmt.Fprintf(w, "Skipped (%d) — legacy-name rows adopt leaves as they are\n", len(skipped))
		tw := newTableWriter(w)
		fmt.Fprintf(tw, "  TYPE\tREGION\tNAME\tWHY\n")
		for _, a := range skipped {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", a.Resource.Type, a.Resource.Region, a.Resource.Name, a.Reason)
		}
		tw.Flush()
		fmt.Fprintln(w)
	}

	if len(failed) > 0 {
		fmt.Fprintf(w, "Failed (%d) — not tagged; spawn exits non-zero\n", len(failed))
		tw := newTableWriter(w)
		fmt.Fprintf(tw, "  TYPE\tREGION\tNAME\tERROR\n")
		for _, a := range failed {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%v\n", a.Resource.Type, a.Resource.Region, a.Resource.Name, a.Err)
		}
		tw.Flush()
		fmt.Fprintln(w)
	}

	if n := notLegacy[footprint.OwnershipTagged] + notLegacy[footprint.OwnershipForeign]; n > 0 {
		fmt.Fprintf(w, "Not candidates (%d): %d tagged %s=spawn already, %d another tool's (foreign). Only legacy-name rows are adopted.\n\n",
			n, notLegacy[footprint.OwnershipTagged], "spore-host:managed-by", notLegacy[footprint.OwnershipForeign])
	}

	if apply {
		fmt.Fprintf(w, "APPLIED: %d row(s) tagged, %d failed.\n", len(adopt), len(failed))
		return
	}
	fmt.Fprintf(w, "DRY RUN: nothing was written. To tag the %d row(s) under \"Would adopt\", run the same command with --yes.\n", len(adopt))
}

// formatAdoptTags is tags as key=value, sorted.
func formatAdoptTags(t map[string]string) string {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+t[k])
	}
	return strings.Join(parts, " ")
}
