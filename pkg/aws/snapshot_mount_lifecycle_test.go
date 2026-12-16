package aws

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	rgt "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	rgttypes "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spore-host/libs/footprint"
	libtags "github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/tagtest"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// A snapshot mount's volume is the instance's copy of the snapshot, so it
// dies with the instance (spawn#1686), as a `spawn launch --attach-volume`
// volume does; with --keep it outlives the instance, tagged so nothing spawn
// runs deletes it. These run the real EC2 client, answered in-process.

// snapshotMountEC2 answers a snapshot mount's EC2 calls, as one instance
// with only a root volume would, and records them.
type snapshotMountEC2 struct {
	ops       []string
	create    *ec2.CreateVolumeInput
	modify    *ec2.ModifyInstanceAttributeInput
	deleted   []string
	attachErr error
	modifyErr error
	deleteErr error
	attached  bool
	// attaching is how many post-attach describes report the attachment
	// still attaching; modifiedAttached, whether one had reported it
	// attached when DeleteOnTermination was set.
	attaching        int
	reportedAttached bool
	modifiedAttached bool
}

func (f *snapshotMountEC2) answer(service, op string, in any) (any, error) {
	f.ops = append(f.ops, op)
	switch in := in.(type) {
	case *ec2.CreateVolumeInput:
		f.create = in
		return &ec2.CreateVolumeOutput{VolumeId: aws.String("vol-0snap")}, nil
	case *ec2.DescribeVolumesInput:
		v := ec2types.Volume{VolumeId: aws.String("vol-0snap"), State: ec2types.VolumeStateAvailable}
		if f.attached {
			state := ec2types.VolumeAttachmentStateAttached
			if f.attaching > 0 {
				f.attaching--
				state = ec2types.VolumeAttachmentStateAttaching
			} else {
				f.reportedAttached = true
			}
			v.State = ec2types.VolumeStateInUse
			v.Attachments = []ec2types.VolumeAttachment{{InstanceId: aws.String("i-0self"), Device: aws.String("/dev/sdf"), State: state}}
		}
		return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{v}}, nil
	case *ec2.DescribeInstancesInput:
		return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
			InstanceId:          aws.String("i-0self"),
			BlockDeviceMappings: []ec2types.InstanceBlockDeviceMapping{{DeviceName: aws.String("/dev/xvda")}},
		}}}}}, nil
	case *ec2.AttachVolumeInput:
		if f.attachErr != nil {
			return nil, f.attachErr
		}
		f.attached = true
		return &ec2.AttachVolumeOutput{}, nil
	case *ec2.ModifyInstanceAttributeInput:
		f.modify = in
		f.modifiedAttached = f.reportedAttached
		if f.modifyErr != nil {
			return nil, f.modifyErr
		}
		return &ec2.ModifyInstanceAttributeOutput{}, nil
	case *ec2.DeleteVolumeInput:
		f.deleted = append(f.deleted, aws.ToString(in.VolumeId))
		if f.deleteErr != nil {
			return nil, f.deleteErr
		}
		return &ec2.DeleteVolumeOutput{}, nil
	}
	return nil, errors.New("snapshotMountEC2: unexpected " + service + " " + op)
}

// mountSnapshot runs a snapshot mount on instance i-0self in us-west-2a
// against f, with the tagtest Detector on the client.
func mountSnapshot(t *testing.T, f *snapshotMountEC2, opts SnapshotMountOptions) (*MountSnapshotResult, error) {
	t.Helper()
	restore := instanceIdentity
	instanceIdentity = func(context.Context, aws.Config) (*imds.GetInstanceIdentityDocumentOutput, error) {
		out := &imds.GetInstanceIdentityDocumentOutput{}
		out.InstanceID, out.Region, out.AvailabilityZone = "i-0self", "us-west-2", "us-west-2a"
		return out, nil
	}
	delays := snapshotAttachDelays
	snapshotAttachDelays = [2]time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { instanceIdentity, snapshotAttachDelays = restore, delays })
	cfg := sdkanswer.Config("us-west-2", f.answer)
	d := tagtest.New(t, libtags.ToolSpawn)
	d.Install(&cfg)
	res, err := NewClientFromConfig(cfg).AttachSnapshotToSelfWithOptions(context.Background(), "snap-0abc", opts)
	mustHaveCreate(t, d, "EC2", "CreateVolume")
	return res, err
}

func volumeTag(in *ec2.CreateVolumeInput, key string) (string, bool) {
	for _, ts := range in.TagSpecifications {
		for _, tg := range ts.Tags {
			if aws.ToString(tg.Key) == key {
				return aws.ToString(tg.Value), true
			}
		}
	}
	return "", false
}

func TestSnapshotMountVolumeDiesWithTheInstance(t *testing.T) {
	f := &snapshotMountEC2{attaching: 2}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	if !res.DeleteOnTermination || res.Kept || res.DeleteOnTerminationErr != nil {
		t.Errorf("result %+v: want DeleteOnTermination set, not kept", res)
	}
	if f.modify == nil {
		t.Fatalf("calls %v: DeleteOnTermination was never set", f.ops)
	}
	if aws.ToString(f.modify.InstanceId) != "i-0self" || len(f.modify.BlockDeviceMappings) != 1 {
		t.Fatalf("ModifyInstanceAttribute %+v: want one mapping on i-0self", f.modify)
	}
	m := f.modify.BlockDeviceMappings[0]
	if aws.ToString(m.DeviceName) != res.DeviceName || m.Ebs == nil || !aws.ToBool(m.Ebs.DeleteOnTermination) ||
		aws.ToString(m.Ebs.VolumeId) != "vol-0snap" {
		t.Errorf("mapping %+v: want %s -> vol-0snap DeleteOnTermination=true", m, res.DeviceName)
	}
	if !f.modifiedAttached {
		t.Errorf("calls %v: DeleteOnTermination was set before the attachment was attached; "+
			"an attach in progress may not be in the instance's device mappings yet", f.ops)
	}
	if _, ok := volumeTag(f.create, libtags.Permanent); ok {
		t.Errorf("a volume that dies with its instance is tagged %s", libtags.Permanent)
	}
	if v, _ := volumeTag(f.create, libtags.ManagedBy); v != "spawn" {
		t.Errorf("volume %s = %q, want spawn", libtags.ManagedBy, v)
	}
	if v, ok := volumeTag(f.create, libtags.Role); ok && v == "service" {
		t.Errorf("a tool's volume is tagged %s=service", libtags.Role)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted %v: an attached volume is never deleted", f.deleted)
	}
}

func TestSnapshotMountKeepOutlivesTheInstanceAndIsTaggedPermanent(t *testing.T) {
	f := &snapshotMountEC2{}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{Keep: true})
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	if res.DeleteOnTermination || !res.Kept {
		t.Errorf("result %+v: want kept, DeleteOnTermination off", res)
	}
	if f.modify != nil {
		t.Errorf("--keep set DeleteOnTermination: %+v", f.modify)
	}
	if v, _ := volumeTag(f.create, libtags.Permanent); v != libtags.PermanentTrue {
		t.Errorf("kept volume %s = %q, want %q: cleanup and teardown keep it by this tag", libtags.Permanent, v, libtags.PermanentTrue)
	}
	if v, ok := volumeTag(f.create, libtags.Role); ok && v == "service" {
		t.Errorf("a kept volume is tagged %s=service; that is only for spore.host's live service", libtags.Role)
	}
}

// A refused DeleteOnTermination (most often, no ec2:ModifyInstanceAttribute)
// doesn't undo a mount that worked: the result says so, and the caller warns.
func TestSnapshotMountReportsARefusedDeleteOnTermination(t *testing.T) {
	f := &snapshotMountEC2{modifyErr: sdkanswer.Err("UnauthorizedOperation")}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("mount failed over DeleteOnTermination: %v", err)
	}
	if res.DeleteOnTermination || res.DeleteOnTerminationErr == nil ||
		!strings.Contains(res.DeleteOnTerminationErr.Error(), "UnauthorizedOperation") {
		t.Errorf("result %+v: want DeleteOnTermination off and the refusal reported", res)
	}
	if res.VolumeID != "vol-0snap" || res.DeviceName == "" {
		t.Errorf("result %+v: the attached volume is still reported", res)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted %v: an attached volume is never deleted", f.deleted)
	}
}

// A volume the mount made but could not attach is deleted again, unless kept.
func TestSnapshotMountDeletesAVolumeItCouldNotAttach(t *testing.T) {
	f := &snapshotMountEC2{attachErr: sdkanswer.Err("VolumeInUse")}
	_, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err == nil {
		t.Fatal("a failed attach succeeded")
	}
	if len(f.deleted) != 1 || f.deleted[0] != "vol-0snap" {
		t.Errorf("deleted %v: want the unattached vol-0snap deleted", f.deleted)
	}
	if !strings.Contains(err.Error(), "vol-0snap was deleted again") {
		t.Errorf("error %q does not say the volume was deleted", err)
	}

	f = &snapshotMountEC2{attachErr: sdkanswer.Err("VolumeInUse"), deleteErr: sdkanswer.Err("UnauthorizedOperation")}
	_, err = mountSnapshot(t, f, SnapshotMountOptions{})
	if err == nil || !strings.Contains(err.Error(), "aws ec2 delete-volume --volume-id vol-0snap") {
		t.Errorf("error %v: a volume left behind must be named, with how to delete it", err)
	}

	f = &snapshotMountEC2{attachErr: sdkanswer.Err("VolumeInUse")}
	_, err = mountSnapshot(t, f, SnapshotMountOptions{Keep: true})
	if len(f.deleted) != 0 {
		t.Errorf("deleted %v: --keep asked to keep the volume", f.deleted)
	}
	if err == nil || !strings.Contains(err.Error(), "vol-0snap is kept") {
		t.Errorf("error %v: a kept volume must be named", err)
	}
}

// The attach wait ends when the attachment to this instance is attached, not
// when the volume is in use, which it is from the start of the attach.
func TestVolumeAttachedTo(t *testing.T) {
	vol := func(state ec2types.VolumeState, inst string, as ec2types.VolumeAttachmentState) *ec2.DescribeVolumesOutput {
		v := ec2types.Volume{VolumeId: aws.String("vol-1"), State: state}
		if inst != "" {
			v.Attachments = []ec2types.VolumeAttachment{{InstanceId: aws.String(inst), State: as}}
		}
		return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{v}}
	}
	retry := volumeAttachedTo("i-self")
	for _, c := range []struct {
		name      string
		out       *ec2.DescribeVolumesOutput
		wantRetry bool
		wantErr   bool
	}{
		{"available", vol(ec2types.VolumeStateAvailable, "", ""), true, false},
		{"in-use, attaching", vol(ec2types.VolumeStateInUse, "i-self", ec2types.VolumeAttachmentStateAttaching), true, false},
		{"in-use, attached to another", vol(ec2types.VolumeStateInUse, "i-other", ec2types.VolumeAttachmentStateAttached), true, false},
		{"attached", vol(ec2types.VolumeStateInUse, "i-self", ec2types.VolumeAttachmentStateAttached), false, false},
		{"deleted", vol(ec2types.VolumeStateDeleted, "", ""), false, true},
		{"error", vol(ec2types.VolumeStateError, "", ""), false, true},
		{"no volume yet", &ec2.DescribeVolumesOutput{}, true, false},
	} {
		got, err := retry(context.Background(), nil, c.out, nil)
		if got != c.wantRetry || (err != nil) != c.wantErr {
			t.Errorf("%s: retry %v err %v, want retry %v err %v", c.name, got, err, c.wantRetry, c.wantErr)
		}
	}
}

// A snapshot-mount volume that outlives its instance anyway (DeleteOnTermination
// refused, or the instance stopped and never terminated) is covered: carrying
// the tags the mount writes, an unattached one is litter the footprint may
// delete, so `spawn teardown` and the account-idle sweep's plan include it, and
// `spawn cleanup` offers it. A --keep volume is permanent: no plan deletes it,
// and cleanup and orphans keep it.
func TestALeftoverSnapshotMountVolumeIsCoveredAndAKeptOneIsNot(t *testing.T) {
	tagsOf := func(opts SnapshotMountOptions) map[string]string {
		f := &snapshotMountEC2{}
		if _, err := mountSnapshot(t, f, opts); err != nil {
			t.Fatalf("mount: %v", err)
		}
		return ec2TagMap(f.create.TagSpecifications[0].Tags)
	}
	const acct = "123456789012"
	volume := func(id, state string, tags map[string]string) ManagedResource {
		return ManagedResource{ARN: "arn:aws:ec2:us-west-2:" + acct + ":volume/" + id, Service: "ec2", ResourceType: "volume",
			ID: id, Region: "us-west-2", State: state, Tags: tags}
	}
	leftover := volume("vol-0aaaaaaaaaaaaaaa1", "available", tagsOf(SnapshotMountOptions{}))
	kept := volume("vol-0bbbbbbbbbbbbbbb2", "available", tagsOf(SnapshotMountOptions{Keep: true}))

	c := NewClientFromConfig(sdkanswer.Config("us-west-2", func(string, string, any) (any, error) { return nil, nil }))
	rep := c.FootprintReport(context.Background(), FootprintInput{Account: acct, Tagged: []ManagedResource{leftover, kept}})
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.Type+" "+r.Name] = r
	}
	wantRes(t, by, fs.TypeVolume+" vol-0aaaaaaaaaaaaaaa1", footprint.OwnershipTagged, footprint.ClassLitter, true)
	wantRes(t, by, fs.TypeVolume+" vol-0bbbbbbbbbbbbbbb2", footprint.OwnershipTagged, footprint.ClassPermanent, false)

	if !IsLikelyOrphan(leftover, true) || IsLikelyOrphan(kept, false) {
		t.Errorf("orphans: leftover %v kept %v, want the leftover listed and the kept one not",
			IsLikelyOrphan(leftover, true), IsLikelyOrphan(kept, false))
	}
	if IsKeptByTag(leftover) || !IsKeptByTag(kept) {
		t.Errorf("IsKeptByTag: leftover %v kept %v", IsKeptByTag(leftover), IsKeptByTag(kept))
	}
}

// The same through the scans: the account footprint the reaper's account-idle
// sweep and `spawn teardown` plan with finds a leftover snapshot-mount volume
// by its spawn:managed tag, reads it unattached, and plans its deletion; a
// kept one it finds and keeps.
func TestTheAccountFootprintPlansALeftoverSnapshotMountVolume(t *testing.T) {
	tagsOf := func(opts SnapshotMountOptions) []rgttypes.Tag {
		f := &snapshotMountEC2{}
		if _, err := mountSnapshot(t, f, opts); err != nil {
			t.Fatalf("mount: %v", err)
		}
		var ts []rgttypes.Tag
		for _, tg := range f.create.TagSpecifications[0].Tags {
			ts = append(ts, rgttypes.Tag{Key: tg.Key, Value: tg.Value})
		}
		return ts
	}
	const acct = "123456789012"
	arn := func(id string) string { return "arn:aws:ec2:us-west-2:" + acct + ":volume/" + id }
	mappings := []rgttypes.ResourceTagMapping{
		{ResourceARN: aws.String(arn("vol-0aaaaaaaaaaaaaaa1")), Tags: tagsOf(SnapshotMountOptions{})},
		{ResourceARN: aws.String(arn("vol-0bbbbbbbbbbbbbbb2")), Tags: tagsOf(SnapshotMountOptions{Keep: true})},
	}
	c := NewClientFromConfig(sdkanswer.Config("us-west-2", func(service, op string, in any) (any, error) {
		switch in := in.(type) {
		case *rgt.GetResourcesInput:
			return &rgt.GetResourcesOutput{ResourceTagMappingList: mappings}, nil
		case *ec2.DescribeVolumesInput:
			out := &ec2.DescribeVolumesOutput{}
			for _, id := range in.VolumeIds {
				out.Volumes = append(out.Volumes, ec2types.Volume{VolumeId: aws.String(id), State: ec2types.VolumeStateAvailable})
			}
			return out, nil
		case *sts.GetCallerIdentityInput:
			return &sts.GetCallerIdentityOutput{Account: aws.String(acct), Arn: aws.String("arn:aws:iam::" + acct + ":user/u")}, nil
		}
		return nil, nil
	}))
	rep, _ := c.AccountFootprintWithGaps(context.Background(), acct, []string{"us-west-2"}, time.Now())
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.Type+" "+r.Name] = r
	}
	wantRes(t, by, fs.TypeVolume+" vol-0aaaaaaaaaaaaaaa1", footprint.OwnershipTagged, footprint.ClassLitter, true)
	wantRes(t, by, fs.TypeVolume+" vol-0bbbbbbbbbbbbbbb2", footprint.OwnershipTagged, footprint.ClassPermanent, false)
}
