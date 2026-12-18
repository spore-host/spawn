package instancerole_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/instancerole/instanceroletest"
)

// InspectOrphan and DeleteOrphan on the shared scenario's account, with an
// orphaned profile added to it (spawn#1739): it is decided from what IAM
// says now, a role of its name existing again keeps it, and the delete
// removes the profile and nothing else. In particular no role is taken out
// of anything: that is left to IAM's own refusal to delete a profile that
// holds one.
func TestInspectAndDeleteAnOrphan(t *testing.T) {
	ctx := context.Background()
	const name = "spawn-instance-orphan"
	s := instanceroletest.New()
	refs, err := instancerole.CollectReferences(ctx, s.Source())
	if err != nil {
		t.Fatal(err)
	}
	s.IAM.Orphans = map[string]map[string]string{name: {
		instancerole.ManagedTagKey: instancerole.ManagedTagValue, instancerole.LastLaunchTagKey: instancerole.FormatLastLaunch(s.Now.Add(-48 * time.Hour)),
	}}

	if _, err := instancerole.InspectOrphan(ctx, s.IAM, name, nil, instancerole.References{}, s.Now); !errors.Is(err, instancerole.ErrReferencesNotCollected) {
		t.Errorf("without the references: %v, want ErrReferencesNotCollected", err)
	}
	if d, err := instancerole.InspectOrphan(ctx, s.IAM, name, map[string]bool{name: true}, refs, s.Now); err != nil || d.Delete || d.Reason != instancerole.KeepInUse {
		t.Errorf("on an instance: %+v, %v; want kept, %q", d, err, instancerole.KeepInUse)
	}

	// The role of its name exists again: a launch is reusing the profile.
	s.IAM.Roles[name] = s.Now
	if d, err := instancerole.InspectOrphan(ctx, s.IAM, name, nil, refs, s.Now); err != nil || d.Delete || d.Reason != instancerole.KeepOrphanRoleBack {
		t.Errorf("with its role back: %+v, %v; want kept, %q", d, err, instancerole.KeepOrphanRoleBack)
	}
	delete(s.IAM.Roles, name)

	d, err := instancerole.InspectOrphan(ctx, s.IAM, name, nil, refs, s.Now)
	if err != nil || !d.Delete {
		t.Fatalf("past the grace: %+v, %v; want deletable", d, err)
	}
	if err := instancerole.DeleteOrphan(ctx, s.IAM, name); err != nil {
		t.Fatal(err)
	}
	if want := []string{"DeleteInstanceProfile " + name}; !slices.Equal(s.IAM.Mutated, want) {
		t.Errorf("mutations %v, want only %v", s.IAM.Mutated, want)
	}
	if _, err := instancerole.InspectOrphan(ctx, s.IAM, name, nil, refs, s.Now); !errors.Is(err, instancerole.ErrProfileGone) {
		t.Errorf("once deleted: %v, want ErrProfileGone", err)
	}
}
