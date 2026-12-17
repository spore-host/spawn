package cmd

import (
	"bytes"
	"errors"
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
