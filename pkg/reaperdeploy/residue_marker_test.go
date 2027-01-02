package reaperdeploy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
)

const rmAcct = "111122223333"

type fakeMarker struct {
	r       lifecycle.Residue
	ok      bool
	getErr  error
	clrErr  error
	cleared []lifecycle.Residue
}

func (f *fakeMarker) GetResidue(context.Context, tags.Tool) (lifecycle.Residue, bool, error) {
	return f.r, f.ok, f.getErr
}

func (f *fakeMarker) ClearResidueIfUnchanged(_ context.Context, r lifecycle.Residue) error {
	f.cleared = append(f.cleared, r)
	return f.clrErr
}

func marker(resources ...string) lifecycle.Residue {
	return lifecycle.Residue{Tool: tags.ToolSpawn, Token: "t1", Resources: resources}
}

// A teardown in a region removes the invoke role and that region's group,
// so it clears a marker naming only those; not one that also names another
// region's group (spore-host/libs#118).
func TestResidueRemovedBy(t *testing.T) {
	role, east, west := TeardownInvokeRoleARN(rmAcct), TeardownScheduleGroupARN("us-east-1", rmAcct), TeardownScheduleGroupARN("us-west-2", rmAcct)
	for _, c := range []struct {
		name string
		r    lifecycle.Residue
		ok   bool
		left string
	}{
		{"role and this region's group", marker(role, west), true, ""},
		{"no resources named", marker(), true, ""},
		{"another region's group too", marker(role, east, west), false, east},
		{"another account's role", marker(TeardownInvokeRoleARN("999988887777"), west), false, TeardownInvokeRoleARN("999988887777")},
	} {
		ok, left := ResidueRemovedBy(c.r, rmAcct, "us-west-2")
		if ok != c.ok || left != c.left {
			t.Errorf("%s: (%v, %q), want (%v, %q)", c.name, ok, left, c.ok, c.left)
		}
	}
}

func TestClearResidueAfterTeardown(t *testing.T) {
	role, west := TeardownInvokeRoleARN(rmAcct), TeardownScheduleGroupARN("us-west-2", rmAcct)
	ctx := context.Background()

	f := &fakeMarker{}
	line, err := ClearResidueAfterTeardown(ctx, f, marker(role, west), rmAcct, "us-west-2")
	if err != nil || line != "residue marker residue#spawn" || len(f.cleared) != 1 || f.cleared[0].Token != "t1" {
		t.Errorf("cleared: %q, %v, %+v", line, err, f.cleared)
	}

	f = &fakeMarker{}
	line, err = ClearResidueAfterTeardown(ctx, f, marker(role, west, TeardownScheduleGroupARN("eu-west-1", rmAcct)), rmAcct, "us-west-2")
	if err != nil || !strings.HasPrefix(line, "kept residue marker residue#spawn: it also names arn:aws:scheduler:eu-west-1:") || len(f.cleared) != 0 {
		t.Errorf("another region's residue: %q, %v, cleared %d", line, err, len(f.cleared))
	}

	f = &fakeMarker{clrErr: lifecycle.ErrChanged}
	line, err = ClearResidueAfterTeardown(ctx, f, marker(role, west), rmAcct, "us-west-2")
	if err != nil || !strings.Contains(line, "written again during the teardown") {
		t.Errorf("a marker written again: %q, %v", line, err)
	}

	denied := errors.New("AccessDenied")
	f = &fakeMarker{clrErr: denied}
	if line, err = ClearResidueAfterTeardown(ctx, f, marker(role, west), rmAcct, "us-west-2"); !errors.Is(err, denied) || line != "" {
		t.Errorf("a clear that fails: %q, %v", line, err)
	}
}
