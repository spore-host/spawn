package cmd

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/footprintadopt"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// stubTagger is an account of IAM roles for adoptFootprint: their tags, the
// writes made, and a write that fails.
type stubTagger struct {
	live    map[string]map[string]string
	wrote   map[string]map[string]string
	failing map[string]error
	reads   int
}

func (s *stubTagger) Read(_ context.Context, r footprint.Resource) (footprintadopt.Live, error) {
	s.reads++
	t, ok := s.live[r.Name]
	if !ok {
		return footprintadopt.Live{Gone: true}, nil
	}
	return footprintadopt.Live{Tags: maps.Clone(t)}, nil
}

func (s *stubTagger) Write(_ context.Context, r footprint.Resource, _ footprintadopt.Live, add map[string]string) error {
	if err := s.failing[r.Name]; err != nil {
		return err
	}
	s.wrote[r.Name] = add
	return nil
}

const adoptAcct = "123456789012"

func adoptRole(name string, t map[string]string, f fs.Facts) footprint.Resource {
	r := footprint.Resource{ARN: "arn:aws:iam::" + adoptAcct + ":role/" + name, Type: fs.TypeRole, Region: fs.RegionGlobal, Name: name, Tags: maps.Clone(t)}
	f.Account = adoptAcct
	fs.Finish(&r, f)
	return r
}

func adoptWorld() (*footprint.Report, *stubTagger) {
	old := map[string]string{"spawn:managed": "true"}
	rep := footprint.NewReport(fs.Tool, adoptAcct, time.Now())
	rep.Resources = []footprint.Resource{
		adoptRole("spawn-instance-old", old, fs.Facts{}),
		adoptRole("spawn-instance-busy", old, fs.Facts{InUse: "attached to a live instance"}),
		adoptRole("spawn-instance-new", map[string]string{tags.ManagedBy: "spawn"}, fs.Facts{}),
		adoptRole("calque-worker", map[string]string{tags.ManagedBy: "calque"}, fs.Facts{}),
		adoptRole("spawn-instance-other", old, fs.Facts{}),
		adoptRole("SpawnSweepCrossAccountRole", old, fs.Facts{}),
	}
	s := &stubTagger{live: map[string]map[string]string{"spawn-instance-old": old, "spawn-instance-other": old},
		wrote: map[string]map[string]string{}, failing: map[string]error{}}
	return rep, s
}

// The dry run says so, loudly, first and last; lists what it would adopt
// with the tags and why, and the rows no tool claims that it skips with why
// (foreign since spawn#1658: a name spawn does not register among them);
// counts the rest; and writes nothing (spawn#1811).
func TestFootprintAdoptDryRunIsLoudAndWritesNothing(t *testing.T) {
	rep, s := adoptWorld()
	var out strings.Builder
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	if err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s}, nil, false, now); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"spawn footprint --adopt — DRY RUN: nothing is tagged",
		"Would adopt (2)",
		"arn:  arn:aws:iam::" + adoptAcct + ":role/spawn-instance-old",
		"why:  spawn's name, no spore-host:managed-by: litter",
		"tags: spore-host:adopted=2026-12-29T12:00:00Z spore-host:created=2026-12-29T12:00:00Z spore-host:managed-by=spawn spore-host:schema=1 spore-host:scope=global",
		"Skipped (2)",
		"spawn-instance-busy",
		"active, in use now",
		"SpawnSweepCrossAccountRole",
		`its name "SpawnSweepCrossAccountRole" is not one spawn registers`,
		"Not candidates (2): 1 tagged spore-host:managed-by=spawn already, 1 another tool's",
		"DRY RUN: nothing was written",
		"--only <arn> for each",
		"--yes without --only is refused",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the dry run's output lacks %q:\n%s", want, got)
		}
	}
	if len(s.wrote) > 0 {
		t.Errorf("a dry run wrote %v", s.wrote)
	}
	if strings.Contains(got, "APPLYING") || strings.Contains(got, "APPLIED") {
		t.Errorf("a dry run reads as applied:\n%s", got)
	}
}

// --yes writes the rows --only names, says so, and a failed write exits
// non-zero naming the row, after the other rows have run.
func TestFootprintAdoptAppliesAndAFailedRowFailsTheCommand(t *testing.T) {
	rep, s := adoptWorld()
	s.failing["spawn-instance-old"] = errors.New("AccessDenied: iam:TagRole")
	var out strings.Builder
	err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s},
		[]string{"spawn-instance-old", "spawn-instance-other"}, true, time.Now())
	if err == nil || !strings.Contains(err.Error(), "spawn-instance-old") || !strings.Contains(err.Error(), "AccessDenied") ||
		!strings.Contains(err.Error(), "1 row(s) failed") {
		t.Fatalf("err %v, want one failed row named", err)
	}
	if s.wrote["spawn-instance-other"][tags.ManagedBy] != "spawn" {
		t.Errorf("the row after the failure was not tagged: %v", s.wrote)
	}
	got := out.String()
	for _, want := range []string{"APPLYING", "Adopted (1)", "Failed (1)", "Not named by --only (4)", "APPLIED: 1 row(s) tagged, 1 failed, 0 skipped at the re-read."} {
		if !strings.Contains(got, want) {
			t.Errorf("the applied output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "DRY RUN") {
		t.Errorf("an applied run reads as a dry run:\n%s", got)
	}
}

// --yes without --only is refused, before anything is read, by the flags and
// by adopt itself; nothing is tagged (spawn#1816 review: the review decides
// each row, and nothing adopts every candidate at once).
func TestFootprintAdoptYesWithoutOnlyRefusesAndWritesNothing(t *testing.T) {
	for _, only := range [][]string{nil, {""}, {" ", ""}} {
		err := checkFootprintAdoptFlags(true, true, only, "table")
		if !errors.Is(err, footprintadopt.ErrApplyNeedsOnly) {
			t.Errorf("--adopt --yes --only %q: %v, want the refusal", only, err)
		}
		rep, s := adoptWorld()
		var out strings.Builder
		err = adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s}, only, true, time.Now())
		if !errors.Is(err, footprintadopt.ErrApplyNeedsOnly) {
			t.Errorf("adopt --yes --only %q: %v, want the refusal", only, err)
		}
		if s.reads > 0 || len(s.wrote) > 0 {
			t.Errorf("--yes --only %q read %d and wrote %v", only, s.reads, s.wrote)
		}
	}
	msg := footprintadopt.ErrApplyNeedsOnly.Error()
	for _, want := range []string{"nothing was read or tagged", "spawn footprint --adopt' (the dry run)", "review each row", "--only <arn>"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not say %q: %s", want, msg)
		}
	}
}

// A dry run with --only lists only the rows it names (an IAM name in any
// case), re-reads only those, and says --yes tags them.
func TestFootprintAdoptDryRunWithOnlyListsOnlyThose(t *testing.T) {
	rep, s := adoptWorld()
	var out strings.Builder
	if err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s},
		[]string{"SPAWN-INSTANCE-OTHER"}, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"DRY RUN: nothing is tagged", "Would adopt (1)", "role/spawn-instance-other", "Not named by --only (5)",
		"To tag the 1 row(s) under \"Would adopt\", run the same command with --yes."} {
		if !strings.Contains(got, want) {
			t.Errorf("the output lacks %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"role/spawn-instance-old", "spawn-instance-busy", "Skipped"} {
		if strings.Contains(got, not) {
			t.Errorf("a row --only does not name is listed (%q):\n%s", not, got)
		}
	}
	if s.reads != 1 || len(s.wrote) > 0 {
		t.Errorf("read %d, wrote %v; want the one named row read and nothing written", s.reads, s.wrote)
	}
}

// An --only value that names no candidate: a dry run lists it as "not a
// candidate: <value> (<why>)", still lists the rows the other values name,
// and exits non-zero; --yes refuses the whole run before any row is read,
// and tags none, the valid ones included.
func TestFootprintAdoptAnOnlyThatIsNoCandidate(t *testing.T) {
	only := []string{"spawn-instance-other", "spawn-instance-busy", "nope", "calque-worker"}
	wants := []string{
		"not a candidate: spawn-instance-busy (AWS::IAM::Role spawn-instance-busy in global: active, in use now",
		"not a candidate: nope (not found",
		"not a candidate: calque-worker (AWS::IAM::Role calque-worker in global: calque's",
	}
	for _, apply := range []bool{false, true} {
		rep, s := adoptWorld()
		var out strings.Builder
		err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s}, only, apply, time.Now())
		if err == nil {
			t.Fatalf("apply %v: exit 0, want non-zero", apply)
		}
		got := out.String()
		for _, want := range wants {
			if !strings.Contains(err.Error(), want) || !strings.Contains(got, "  "+want) {
				t.Errorf("apply %v: the error or output lacks %q:\nerr: %v\n%s", apply, want, err, got)
			}
		}
		if len(s.wrote) > 0 {
			t.Errorf("apply %v: wrote %v", apply, s.wrote)
		}
		if apply {
			if !strings.Contains(err.Error(), "refused, and nothing was read or tagged") || s.reads > 0 || strings.Contains(got, "Adopted") {
				t.Errorf("--yes: err %v, read %d, output:\n%s; want the run refused before any read", err, s.reads, got)
			}
			continue
		}
		for _, want := range []string{"Would adopt (1)", "role/spawn-instance-other", "--yes refuses these --only values"} {
			if !strings.Contains(got, want) {
				t.Errorf("dry run: the output lacks %q:\n%s", want, got)
			}
		}
		if !strings.Contains(err.Error(), "3 --only value(s) not a candidate") {
			t.Errorf("dry run: err %v", err)
		}
	}
}

// A row --only names that the re-read skips (its tags changed) fails the
// command, naming it; the other named rows are still tagged.
func TestFootprintAdoptANamedRowSkippedAtTheReReadFailsTheCommand(t *testing.T) {
	rep, s := adoptWorld()
	s.live["spawn-instance-other"] = map[string]string{"spawn:managed": "true", "Project": "x"}
	var out strings.Builder
	err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s},
		[]string{"spawn-instance-old", "spawn-instance-other"}, true, time.Now())
	if err == nil || !strings.Contains(err.Error(), "spawn-instance-other") || !strings.Contains(err.Error(), "named by --only, not tagged") ||
		!strings.Contains(err.Error(), "1 row(s) named by --only skipped at the re-read") {
		t.Fatalf("err %v, want the skipped named row to fail the command", err)
	}
	if s.wrote["spawn-instance-old"][tags.ManagedBy] != "spawn" || s.wrote["spawn-instance-other"] != nil {
		t.Errorf("wrote %v, want only spawn-instance-old", s.wrote)
	}
	if got := out.String(); !strings.Contains(got, "Skipped (1) — named by --only, but not tagged") {
		t.Errorf("the output does not list the skipped named row:\n%s", got)
	}
}

// --adopt refuses, reading and writing nothing, an incomplete footprint,
// spore.host's infra account and an account it could not identify.
func TestFootprintAdoptRefuses(t *testing.T) {
	for _, c := range []struct {
		what    string
		account string
		gaps    []aws.FootprintGap
		want    string
	}{
		{"an incomplete footprint", adoptAcct, []aws.FootprintGap{{Region: "us-east-1", Warning: "us-east-1: cloudformation stacks: AccessDenied"}},
			"the footprint is incomplete"},
		{"the infra account", fs.InfraAccountID, nil, "infra account"},
		{"no account", "", nil, "could not be identified"},
	} {
		t.Run(c.what, func(t *testing.T) {
			rep, s := adoptWorld()
			rep.Account = c.account
			var out strings.Builder
			for _, apply := range []bool{false, true} {
				err := adoptFootprint(context.Background(), &out, rep, c.gaps, nil, footprintadopt.ByType{fs.TypeRole: s}, []string{"spawn-instance-old"}, apply, time.Now())
				if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "nothing was read or tagged") {
					t.Errorf("apply %v: err %v, want a refusal saying %q", apply, err, c.want)
				}
			}
			if s.reads > 0 || len(s.wrote) > 0 {
				t.Errorf("a refused --adopt read %d and wrote %v", s.reads, s.wrote)
			}
		})
	}
}

// --yes and --only are --adopt's, --adopt has no -o json form, and --yes
// needs --only.
func TestFootprintAdoptFlags(t *testing.T) {
	x := []string{"spawn-instance-old"}
	for _, c := range []struct {
		adopt, yes bool
		only       []string
		output     string
		want       string
	}{
		{false, true, nil, "table", "--yes applies --adopt"},
		{false, true, x, "table", "--yes applies --adopt"},
		{false, false, x, "table", "--only picks the rows --adopt tags"},
		{true, false, nil, "json", "no -o json"},
		{true, true, nil, "table", "--yes tags only the rows named with --only"},
		{true, true, []string{" "}, "table", "--yes tags only the rows named with --only"},
	} {
		if err := checkFootprintAdoptFlags(c.adopt, c.yes, c.only, c.output); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("--adopt=%v --yes=%v --only=%q -o %s: %v, want %q", c.adopt, c.yes, c.only, c.output, err, c.want)
		}
	}
	for _, ok := range []struct {
		adopt, yes bool
		only       []string
	}{{false, false, nil}, {true, false, nil}, {true, false, x}, {true, true, x}} {
		if err := checkFootprintAdoptFlags(ok.adopt, ok.yes, ok.only, "table"); err != nil {
			t.Errorf("--adopt=%v --yes=%v --only=%q: %v", ok.adopt, ok.yes, ok.only, err)
		}
	}
	if footprintCmd.Flags().Lookup("adopt") == nil || footprintCmd.Flags().Lookup("yes") == nil {
		t.Fatal("footprint has no --adopt or --yes")
	}
	// Repeatable, and a comma list.
	if f := footprintCmd.Flags().Lookup("only"); f == nil || f.Value.Type() != "stringSlice" {
		t.Fatalf("footprint --only: %v, want a repeatable comma-list flag", f)
	}
	long := strings.Join(strings.Fields(footprintCmd.Long), " ")
	for _, want := range []string{"DRY RUN", "human-run path", "spore-host:adopted", "spawn#1658", "--yes without --only is refused",
		"no way to adopt every candidate", "not a candidate: <value> (<why>)", "an IAM name without regard to case"} {
		if !strings.Contains(long, want) {
			t.Errorf("footprint help does not say %q", want)
		}
	}
}

// The listings' creation times reach adopt, by ARN.
func TestCreatedByARN(t *testing.T) {
	made := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	got := createdByARN(footprintReport{
		ControlPlane: []aws.ControlPlaneResource{{ARN: "arn:aws:logs:us-east-1:1:log-group:/aws/lambda/spawn-x", Created: made}, {ARN: "arn:x:no-time"}},
		Global:       []aws.ControlPlaneResource{{ARN: "arn:aws:iam::1:role/spawn-x", Created: made}, {Created: made}},
	})
	if len(got) != 2 || !got["arn:aws:iam::1:role/spawn-x"].Equal(made) || !got["arn:aws:logs:us-east-1:1:log-group:/aws/lambda/spawn-x"].Equal(made) {
		t.Errorf("createdByARN = %v", got)
	}
}
