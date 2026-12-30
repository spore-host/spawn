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
	"github.com/spore-host/spawn/pkg/sporetags"
)

// `spawn footprint --adopt` (spawn#1811): tag the rows only spawn's name or
// the old spawn:managed tag matched (foreign since spawn#1658) that a person
// has reviewed, so spawn's teardown can manage them. The rules are
// pkg/footprintadopt's; this is the command's checks and its output.

// checkFootprintAdoptFlags refuses, before anything is read, the flag
// combinations --adopt does not take: --yes or --only without --adopt, -o
// json with it, and --yes without --only (there is no way to adopt every
// candidate at once: the review decides each row).
func checkFootprintAdoptFlags(adopt, yes bool, only []string, output string) error {
	switch {
	case yes && !adopt:
		return errors.New("--yes applies --adopt; without --adopt, 'spawn footprint' writes nothing and needs no --yes")
	case len(only) > 0 && !adopt:
		return errors.New("--only picks the rows --adopt tags; without --adopt, 'spawn footprint' tags nothing")
	case adopt && output == "json":
		return errors.New("--adopt prints its rows as a table; it has no -o json form (run 'spawn footprint -o json' for the report)")
	case yes && len(footprintadopt.ParseOnly(only)) == 0:
		return footprintadopt.ErrApplyNeedsOnly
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
// then runs footprintadopt.Run with taggers over the rows only names, a dry
// run unless apply, and prints what it did. apply without only, or with an
// only value that names no candidate, is refused before anything is read.
// Its error names every row that failed, every only value that is no
// candidate, and every named row the re-read skipped; the rest still ran.
func adoptFootprint(ctx context.Context, w io.Writer, full *footprint.Report, gaps []aws.FootprintGap, created map[string]time.Time,
	taggers footprintadopt.ByType, only []string, apply bool, now time.Time) error {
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
	only = footprintadopt.ParseOnly(only)
	res, err := footprintadopt.Run(ctx, full, taggers, footprintadopt.Options{Apply: apply, Only: only, Now: now, Created: created})
	// Run returns a Result value, never a nil pointer; its refusal of an
	// --only value that names no candidate still lists them.
	notCandidates := res.NotCandidates
	if err != nil {
		if len(notCandidates) > 0 {
			renderNotCandidates(w, notCandidates)
			return fmt.Errorf("%w:\n%w", err, notCandidateErrs(notCandidates))
		}
		return err
	}
	renderAdopt(w, res, apply, len(only) > 0)

	var errs []error
	var counts []string
	var failed, skipped int
	for _, a := range res.Actions {
		r := a.Resource
		switch {
		case a.Outcome == footprintadopt.OutcomeFailed:
			failed++
			errs = append(errs, fmt.Errorf("%s %s (%s): %w", r.Type, r.Name, r.Region, a.Err))
		case a.Outcome == footprintadopt.OutcomeSkipped && len(only) > 0:
			// Named by --only, so a candidate as listed: the re-read
			// skipped it, and it was not tagged.
			skipped++
			errs = append(errs, fmt.Errorf("%s %s (%s): named by --only, not tagged: %s", r.Type, r.Name, r.Region, a.Reason))
		}
	}
	if failed > 0 {
		counts = append(counts, fmt.Sprintf("%d row(s) failed", failed))
	}
	if n := len(res.NotCandidates); n > 0 {
		counts = append(counts, fmt.Sprintf("%d --only value(s) not a candidate", n))
		errs = append(errs, notCandidateErrs(res.NotCandidates))
	}
	if skipped > 0 {
		counts = append(counts, fmt.Sprintf("%d row(s) named by --only skipped at the re-read", skipped))
	}
	if len(errs) > 0 {
		return fmt.Errorf("footprint --adopt: %s; the rest ran:\n%w", strings.Join(counts, ", "), errors.Join(errs...))
	}
	return nil
}

// notCandidateErrs is each --only value that names no candidate, and why.
func notCandidateErrs(ncs []footprintadopt.NotCandidate) error {
	errs := make([]error, 0, len(ncs))
	for _, nc := range ncs {
		errs = append(errs, fmt.Errorf("not a candidate: %s (%s)", nc.Value, nc.Reason))
	}
	return errors.Join(errs...)
}

// renderNotCandidates prints the --only values that name no candidate.
func renderNotCandidates(w io.Writer, ncs []footprintadopt.NotCandidate) {
	fmt.Fprintf(w, "--only names no candidate (%d) — spawn exits non-zero\n", len(ncs))
	for _, nc := range ncs {
		fmt.Fprintf(w, "  not a candidate: %s (%s)\n", nc.Value, nc.Reason)
	}
	fmt.Fprintln(w)
}

// renderAdopt prints adopt's rows: the ones it would adopt (a dry run) or
// adopted, with the tags; the --only values that name no candidate; the rows
// it skipped that neither spawn nor another tool claims, and why; the rows
// that failed; and how many rows were spawn's already, another tool's, or
// (with --only) not named. Whether anything was written is said first and
// last.
func renderAdopt(w io.Writer, res footprintadopt.Result, apply, only bool) {
	if apply {
		fmt.Fprintf(w, "spawn footprint --adopt --yes — APPLYING: tagging the rows named by --only, each re-read first\n\n")
	} else {
		fmt.Fprintf(w, "spawn footprint --adopt — DRY RUN: nothing is tagged. Review each row below; --yes tags only the rows named with --only\n\n")
	}
	var adopt, skipped, failed []footprintadopt.Action
	spawns, others, notNamed := 0, 0, 0
	for _, a := range res.Actions {
		switch {
		case a.Outcome == footprintadopt.OutcomeWouldAdopt || a.Outcome == footprintadopt.OutcomeAdopted:
			adopt = append(adopt, a)
		case a.Outcome == footprintadopt.OutcomeFailed:
			failed = append(failed, a)
		case a.Outcome == footprintadopt.OutcomeNotSelected:
			notNamed++
		case a.Resource.Ownership == footprint.OwnershipTagged:
			spawns++
		case claimedByOtherTool(a.Resource):
			others++
		default:
			skipped = append(skipped, a)
		}
	}

	verb := "Would adopt"
	if apply {
		verb = "Adopted"
	}
	fmt.Fprintf(w, "%s (%d) — residue and litter with spawn's name but not its tag, tagged %s=spawn from now on\n", verb, len(adopt), "spore-host:managed-by")
	for _, a := range adopt {
		r := a.Resource
		fmt.Fprintf(w, "  %s  %s  %s\n", r.Type, r.Region, r.Name)
		fmt.Fprintf(w, "      arn:  %s\n", r.ARN)
		fmt.Fprintf(w, "      why:  %s\n", a.Reason)
		fmt.Fprintf(w, "      tags: %s\n", formatAdoptTags(a.Tags))
	}
	fmt.Fprintln(w)

	if len(res.NotCandidates) > 0 {
		renderNotCandidates(w, res.NotCandidates)
	}

	if len(skipped) > 0 {
		head := "rows no tool claims that adopt leaves as they are (not spawn's: only spore-host:managed-by=spawn makes a resource spawn's)"
		if only {
			head = "named by --only, but not tagged; spawn exits non-zero"
		}
		fmt.Fprintf(w, "Skipped (%d) — %s\n", len(skipped), head)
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

	if n := spawns + others; n > 0 {
		fmt.Fprintf(w, "Not candidates (%d): %d tagged %s=spawn already, %d another tool's. Only rows no tool claims are adopted.\n\n",
			n, spawns, "spore-host:managed-by", others)
	}
	if notNamed > 0 {
		fmt.Fprintf(w, "Not named by --only (%d): not re-read, and not tagged.\n\n", notNamed)
	}

	switch {
	case apply:
		fmt.Fprintf(w, "APPLIED: %d row(s) tagged, %d failed, %d skipped at the re-read.\n", len(adopt), len(failed), len(skipped))
	case len(res.NotCandidates) > 0:
		fmt.Fprintf(w, "DRY RUN: nothing was written. --yes refuses these --only values until each names a row under \"Would adopt\".\n")
	case only:
		fmt.Fprintf(w, "DRY RUN: nothing was written. To tag the %d row(s) under \"Would adopt\", run the same command with --yes.\n", len(adopt))
	default:
		fmt.Fprintf(w, "DRY RUN: nothing was written. Review each row under \"Would adopt\"; to tag the ones to adopt, run the same command "+
			"with --only <arn> for each (repeat it, or give a comma list) and --yes. --yes without --only is refused.\n")
	}
}

// claimedByOtherTool reports whether a footprint row is another tool's: its
// tags name one (sporetags.ClaimedByOther: spore-host:managed-by, or a legacy
// lagotto:managed or calque:managed=true), or its name is one of another
// tool's (footprintspawn.ForeignByName). renderAdopt counts these rather
// than listing them.
func claimedByOtherTool(r footprint.Resource) bool {
	if _, _, ok := sporetags.ClaimedByOther(r.Tags); ok {
		return true
	}
	_, ok := fs.ForeignByName(r.Name)
	return ok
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
