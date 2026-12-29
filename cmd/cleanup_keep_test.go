package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/aws"
)

// A resource tagged to be kept is never removable (spawn#1686): a
// `spawn snapshot mount --keep` volume is unattached once its instance is
// gone, which is what made cleanup offer every such volume for deletion.
func TestSplitCleanupResources_KeptByTagIsNeverRemovable(t *testing.T) {
	permanent := map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true", libtags.Permanent: libtags.PermanentTrue}
	service := map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true", libtags.Role: libtags.RoleService}
	found := []aws.ManagedResource{
		{Service: "ec2", ResourceType: "volume", ID: "vol-kept", State: "available", Tags: permanent},
		{Service: "ec2", ResourceType: "security-group", ID: "sg-service", Tags: service},
		{Service: "ec2", ResourceType: "volume", ID: "vol-litter", State: "available",
			Tags: map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}},
		{Service: "ec2", ResourceType: "volume", ID: "vol-kept-gone", State: "deleted", Tags: permanent},
	}
	_, _, alreadyGone, notYet, removable := splitCleanupResources(found)
	if len(removable) != 1 || removable[0].ID != "vol-litter" {
		t.Errorf("removable = %v, want [vol-litter]: a kept resource must never be removed", idsOf(removable))
	}
	if ids := strings.Join(idsOf(notYet), ","); ids != "vol-kept,sg-service" {
		t.Errorf("notYet = %v, want the kept volume and the service group reported", ids)
	}
	if len(alreadyGone) != 1 || alreadyGone[0].ID != "vol-kept-gone" {
		t.Errorf("alreadyGone = %v, want [vol-kept-gone]", idsOf(alreadyGone))
	}
	if r := keptNotYetReason(found[0]); !strings.Contains(r, "spore-host:permanent=true") || !strings.Contains(r, "never removed") {
		t.Errorf("kept reason %q", r)
	}
	if r := keptNotYetReason(found[1]); !strings.Contains(r, "spore-host:role=service") {
		t.Errorf("service reason %q", r)
	}
}

// Another tool's IAM role or profile, found by the spawn:managed=true and
// spawn:created-by=spawn spawn's library stamped on it before spawn#1800
// (calque's real-run pair), is reported and never removable. spawn's own
// per-task role is removable as before.
func TestSplitCleanupResources_AnotherToolsIAMIsNeverRemovable(t *testing.T) {
	dual := map[string]string{libtags.ManagedBy: "calque", "calque:managed": "true", "spawn:managed": "true", "spawn:created-by": "spawn"}
	found := []aws.ManagedResource{
		{Service: "iam", ResourceType: "role", ID: "calque-real-run-0011223344556677", Tags: dual},
		{Service: "iam", ResourceType: "instance-profile", ID: "calque-real-run-0011223344556677", Tags: dual},
		{Service: "iam", ResourceType: "role", ID: "spawn-instance-b4848ca7",
			Tags: map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true", "spawn:created-by": "spawn"}},
	}
	_, _, _, notYet, removable := splitCleanupResources(found)
	if len(removable) != 1 || removable[0].ID != "spawn-instance-b4848ca7" {
		t.Errorf("removable = %v, want only spawn's own role: calque's must never be removed", idsOf(removable))
	}
	if len(notYet) != 2 {
		t.Errorf("notYet = %v, want calque's role and profile reported", idsOf(notYet))
	}
	if r := otherToolNotYetReason(found[0]); !strings.Contains(r, "calque's") || !strings.Contains(r, "spore-host:managed-by=calque") ||
		!strings.Contains(r, "never removed") {
		t.Errorf("reason %q", r)
	}
}

// The mount says how long the volume lives, and warns, naming what removes
// it, when it was meant to die with the instance and EC2 refused
// (spawn#1686). The warning asks for no IAM work (spawn#1728).
func TestPrintSnapshotMountLifetime(t *testing.T) {
	for _, c := range []struct {
		name            string
		res             aws.MountSnapshotResult
		wantOut, wantEr string
	}{
		{"dies with the instance", aws.MountSnapshotResult{VolumeID: "vol-1", DeviceName: "/dev/sdf", InstanceID: "i-1", DeleteOnTermination: true},
			"vol-1 is deleted when this instance terminates", ""},
		{"kept", aws.MountSnapshotResult{VolumeID: "vol-1", DeviceName: "/dev/sdf", InstanceID: "i-1", Kept: true},
			"kept: vol-1 outlives this instance", ""},
		{"refused", aws.MountSnapshotResult{VolumeID: "vol-1", DeviceName: "/dev/sdf", InstanceID: "i-1",
			DeleteOnTerminationErr: errors.New("UnauthorizedOperation")},
			"", `vol-1 will NOT be deleted when this instance terminates: UnauthorizedOperation`},
	} {
		var out, errw bytes.Buffer
		printSnapshotMountLifetime(&out, &errw, &c.res)
		if c.wantOut != "" && !strings.Contains(out.String(), c.wantOut) || c.wantOut == "" && out.Len() != 0 {
			t.Errorf("%s: stdout %q, want %q", c.name, out.String(), c.wantOut)
		}
		if c.wantEr != "" && !strings.Contains(errw.String(), c.wantEr) || c.wantEr == "" && errw.Len() != 0 {
			t.Errorf("%s: stderr %q, want %q", c.name, errw.String(), c.wantEr)
		}
		if c.wantEr != "" && !strings.Contains(errw.String(), "once this instance is gone, `spawn cleanup` removes it") {
			t.Errorf("%s: the warning does not say what removes the volume: %q", c.name, errw.String())
		}
		if strings.Contains(errw.String(), "ec2:") {
			t.Errorf("%s: the warning asks for IAM work: %q", c.name, errw.String())
		}
	}
}

// --keep is the one way to keep a snapshot mount's volume, and is off by
// default: the volume dies with the instance unless asked (spawn#1686).
func TestSnapshotMountKeepIsOptIn(t *testing.T) {
	f := snapshotMountCmd.Flags().Lookup("keep")
	if f == nil || f.DefValue != "false" {
		t.Fatalf("snapshot mount --keep = %+v, want a flag defaulting to false", f)
	}
	if !strings.Contains(snapshotMountCmd.Long, "EC2 deletes it when the") || !strings.Contains(snapshotMountCmd.Long, "--keep") {
		t.Errorf("snapshot mount help does not say the volume dies with the instance unless --keep")
	}
}

// A Ctrl-C stops the mount, which then cleans up its volume, and can take
// minutes doing it with nothing else printed (spawn#1686). It says so once,
// naming the volume and how to stop now, and stops relaying signals so a
// second Ctrl-C kills spawn; when the cleanup ends, it says how.
func TestSnapshotMountCancelSaysItIsCleaningUpOnce(t *testing.T) {
	const cancelling = "Cancelling: cleaning up "
	var errw bytes.Buffer
	m := &mountCancel{errw: &errw}
	sigs := make(chan os.Signal, 2)
	sigs <- os.Interrupt
	sigs <- os.Interrupt
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relayStops := 0
	cancelOnSignal(ctx, sigs, func() { relayStops++ }, cancel, m)
	m.stopped() // the second Ctrl-C, were the relay not stopped
	if ctx.Err() == nil || relayStops != 1 {
		t.Fatalf("after a signal: ctx %v, relay stopped %d time(s); want the mount cancelled and the relay stopped", ctx.Err(), relayStops)
	}
	if n := strings.Count(errw.String(), cancelling); n != 1 {
		t.Errorf("said %d times that it is cleaning up, want once: %q", n, errw.String())
	}
	for _, want := range []string{"the new volume", "this can take a few minutes", "press Ctrl-C again to stop now and leave it behind"} {
		if !strings.Contains(errw.String(), want) {
			t.Errorf("stderr %q does not say %q", errw.String(), want)
		}
	}

	m.done(fmt.Errorf("attach volume: %w", aws.ErrVolumeLeftBehind), false)
	if !strings.Contains(errw.String(), "Cleanup gave up") || !strings.Contains(errw.String(), "`spawn cleanup` removes it") {
		t.Errorf("a cleanup that left the volume behind: stderr %q, want it said, with what removes it", errw.String())
	}

	errw.Reset()
	m = &mountCancel{errw: &errw}
	m.madeVolume("vol-0snap")
	m.stopped()
	m.done(errors.New("the mount was stopped (volume vol-0snap was deleted again)"), false)
	if !strings.Contains(errw.String(), cancelling+"volume vol-0snap") || !strings.Contains(errw.String(), "Cleanup done") ||
		strings.Contains(errw.String(), "gave up") {
		t.Errorf("a cleanup of a known volume that ended well: stderr %q", errw.String())
	}

	// Not stopped, or stopped once the mount's AWS part was over: nothing
	// to clean up, so nothing said.
	errw.Reset()
	m = &mountCancel{errw: &errw}
	m.done(errors.New("refused"), false)
	m.stopped()
	if errw.Len() != 0 {
		t.Errorf("said %q with nothing to clean up", errw.String())
	}
}
