package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

type stubResidueMarker struct {
	r       lifecycle.Residue
	ok      bool
	getErr  error
	clrErr  error
	cleared int
}

func (s *stubResidueMarker) GetResidue(context.Context, tags.Tool) (lifecycle.Residue, bool, error) {
	return s.r, s.ok, s.getErr
}

func (s *stubResidueMarker) ClearResidueIfUnchanged(context.Context, lifecycle.Residue) error {
	s.cleared++
	return s.clrErr
}

// `spawn reaper teardown` clears spawn's residue marker (spore-host/libs#118)
// once it has removed the residue the marker names: only after a teardown
// that removed everything, never when it left the schedule group, and with
// a note, not a failure, when the clear fails.
func TestReaperTeardownClearsTheResidueMarker(t *testing.T) {
	const acct, region = "111122223333", "us-west-2"
	res := lifecycle.Residue{Tool: tags.ToolSpawn, Token: "t", Resources: []string{
		reaperdeploy.TeardownInvokeRoleARN(acct), reaperdeploy.TeardownScheduleGroupARN(region, acct)}}
	saved := reaperTeardownResidue
	t.Cleanup(func() { reaperTeardownResidue = saved })
	ctx := context.Background()
	removed := []string{"function spawn-ttl-reaper-selfscan", "schedule group " + reaperdeploy.TeardownScheduleGroup}

	for _, c := range []struct {
		name     string
		stub     *stubResidueMarker
		buildErr error
		teardown bool // the teardown removed everything
		removed  []string
		cleared  int
		wantLine string
		wantNote string
	}{
		{"cleared after a full teardown", &stubResidueMarker{r: res, ok: true}, nil, true, removed, 1, "residue marker residue#spawn", ""},
		{"no marker", &stubResidueMarker{}, nil, true, removed, 0, "", ""},
		{"a teardown that failed", &stubResidueMarker{r: res, ok: true}, nil, false, removed, 0, "", ""},
		{"the group left", &stubResidueMarker{r: res, ok: true}, nil, true,
			[]string{"left schedule group " + reaperdeploy.TeardownScheduleGroup + ", if any (no Scheduler client)"}, 0, "", ""},
		{"the read fails", &stubResidueMarker{getErr: errors.New("AccessDenied")}, nil, true, removed, 0, "", "Not reading spawn's residue marker"},
		{"no client", nil, errors.New("no credentials"), true, removed, 0, "", "Not reading spawn's residue marker"},
		{"the clear fails", &stubResidueMarker{r: res, ok: true, clrErr: errors.New("AccessDenied")}, nil, true, removed, 1, "", "Could not clear spawn's residue marker"},
	} {
		t.Run(c.name, func(t *testing.T) {
			reaperTeardownResidue = func(context.Context) (reaperdeploy.ResidueMarker, error) {
				if c.buildErr != nil {
					return nil, c.buildErr
				}
				return c.stub, nil
			}
			var out bytes.Buffer
			m, ok := readResidueMarker(ctx, &out)
			got := clearResidueMarker(ctx, &out, m, ok && c.teardown, slices.Clone(c.removed), acct, region)
			if c.stub != nil && c.stub.cleared != c.cleared {
				t.Errorf("%d clear(s), want %d", c.stub.cleared, c.cleared)
			}
			if c.wantLine != "" && !slices.Contains(got, c.wantLine) {
				t.Errorf("teardown list %q lacks %q", got, c.wantLine)
			}
			if c.wantLine == "" && len(got) != len(c.removed) {
				t.Errorf("teardown list %q, want it unchanged", got)
			}
			if c.wantNote != "" && !strings.Contains(out.String(), c.wantNote) {
				t.Errorf("output %q lacks %q", out.String(), c.wantNote)
			}
			if c.wantNote == "" && out.Len() > 0 {
				t.Errorf("unexpected output %q", out.String())
			}
		})
	}
}
