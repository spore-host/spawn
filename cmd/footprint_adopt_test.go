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
	}
	s := &stubTagger{live: map[string]map[string]string{"spawn-instance-old": old, "spawn-instance-other": old},
		wrote: map[string]map[string]string{}, failing: map[string]error{}}
	return rep, s
}

// The dry run says so, loudly, first and last; lists what it would adopt
// with the tags and why, and the legacy-name rows it skips with why; counts
// the rest; and writes nothing (spawn#1811).
func TestFootprintAdoptDryRunIsLoudAndWritesNothing(t *testing.T) {
	rep, s := adoptWorld()
	var out strings.Builder
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	if err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s}, false, now); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"spawn footprint --adopt — DRY RUN: nothing is tagged",
		"Would adopt (2)",
		"arn:  arn:aws:iam::" + adoptAcct + ":role/spawn-instance-old",
		"why:  legacy-name litter",
		"tags: spore-host:adopted=2026-12-29T12:00:00Z spore-host:created=2026-12-29T12:00:00Z spore-host:managed-by=spawn spore-host:schema=1 spore-host:scope=global",
		"Skipped (1)",
		"spawn-instance-busy",
		"active, in use now",
		"Not candidates (2): 1 tagged spore-host:managed-by=spawn already, 1 another tool's (foreign)",
		"DRY RUN: nothing was written",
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

// --yes writes, says so, and a failed write exits non-zero naming the row,
// after the other rows have run.
func TestFootprintAdoptAppliesAndAFailedRowFailsTheCommand(t *testing.T) {
	rep, s := adoptWorld()
	s.failing["spawn-instance-old"] = errors.New("AccessDenied: iam:TagRole")
	var out strings.Builder
	err := adoptFootprint(context.Background(), &out, rep, []aws.FootprintGap{}, nil, footprintadopt.ByType{fs.TypeRole: s}, true, time.Now())
	if err == nil || !strings.Contains(err.Error(), "spawn-instance-old") || !strings.Contains(err.Error(), "AccessDenied") ||
		!strings.Contains(err.Error(), "1 row(s) failed") {
		t.Fatalf("err %v, want one failed row named", err)
	}
	if s.wrote["spawn-instance-other"][tags.ManagedBy] != "spawn" {
		t.Errorf("the row after the failure was not tagged: %v", s.wrote)
	}
	got := out.String()
	for _, want := range []string{"APPLYING", "Adopted (1)", "Failed (1)", "APPLIED: 1 row(s) tagged, 1 failed."} {
		if !strings.Contains(got, want) {
			t.Errorf("the applied output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "DRY RUN") {
		t.Errorf("an applied run reads as a dry run:\n%s", got)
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
				err := adoptFootprint(context.Background(), &out, rep, c.gaps, nil, footprintadopt.ByType{fs.TypeRole: s}, apply, time.Now())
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

// --yes is --adopt's, and --adopt has no -o json form.
func TestFootprintAdoptFlags(t *testing.T) {
	if err := checkFootprintAdoptFlags(false, true, "table"); err == nil || !strings.Contains(err.Error(), "--yes applies --adopt") {
		t.Errorf("--yes without --adopt: %v", err)
	}
	if err := checkFootprintAdoptFlags(true, false, "json"); err == nil || !strings.Contains(err.Error(), "no -o json") {
		t.Errorf("--adopt -o json: %v", err)
	}
	for _, ok := range [][2]bool{{false, false}, {true, false}, {true, true}} {
		if err := checkFootprintAdoptFlags(ok[0], ok[1], "table"); err != nil {
			t.Errorf("--adopt=%v --yes=%v: %v", ok[0], ok[1], err)
		}
	}
	if footprintCmd.Flags().Lookup("adopt") == nil || footprintCmd.Flags().Lookup("yes") == nil {
		t.Fatal("footprint has no --adopt or --yes")
	}
	long := strings.Join(strings.Fields(footprintCmd.Long), " ")
	for _, want := range []string{"DRY RUN", "human-run path", "spore-host:adopted", "spawn#1658"} {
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
