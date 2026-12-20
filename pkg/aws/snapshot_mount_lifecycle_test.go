package aws

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"sync"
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
// with only a root volume would, and records them. It keeps the volume's
// state as EC2 would: DeleteVolume refuses a volume still creating or in use.
type snapshotMountEC2 struct {
	mu        sync.Mutex
	ops       []string
	create    *ec2.CreateVolumeInput
	modify    *ec2.ModifyInstanceAttributeInput
	deleted   []string // volumes deleted
	deletes   int      // DeleteVolume calls
	attachErr error
	modifyErr error
	deleteErr error

	// The volume's life. creatingFor: how long it creates (<0: forever), on
	// the mount's virtual clock (virtualClock): it passes only as the mount's
	// own waits pause, not during the SDK waiters' polls.
	// attaching: describes, once the attach starts, that still find it
	// attaching (<0: forever). attachStarts: the attach starts although
	// AttachVolume answers attachErr. attachFails: the attach fails once it
	// starts, the volume available again. onDescribe runs on each
	// DescribeVolumes, before it is answered.
	creatingFor  time.Duration
	attaching    int
	attachStarts bool
	attachFails  bool
	onDescribe   func()

	// EC2 as the caller sees it. onCreate runs as CreateVolume makes the
	// volume, and a caller whose context is done by then gets its error,
	// the volume made all the same. createLost: CreateVolume calls whose
	// answer is lost (the volume made, the caller told only that the
	// connection broke). CreateVolume honours ClientToken: a second call
	// with the first's token answers the first's volume. hiddenFor:
	// describes, once it is made, that do not list the volume yet (<0:
	// none ever does). attachHidden: describes, once the attach starts,
	// that do not show it (<0: until a DeleteVolume is refused).
	onCreate     func()
	createErr    error
	createLost   int
	hiddenFor    int
	attachHidden int
	creates      int // CreateVolume calls
	volumes      int // volumes made

	// listed, when set, overrides hiddenFor: describes list the volume only
	// when it says so (it runs under the fake's lock, so it may read the
	// fake). deleteSeesListing: DeleteVolume of a volume describes do not
	// list answers InvalidVolume.NotFound, as EC2 can just after a create.
	// onDeleteRefused runs, under the lock, when DeleteVolume refuses.
	// attachBusy: the attach ends busy, not attached; attachedAtOnce: it
	// has ended by the first describe.
	listed             func() bool
	deleteSeesListing  bool
	onDeleteRefused    func()
	attachBusy         bool
	attachedAtOnce     bool
	describes          int // DescribeVolumes calls
	describesAtRefusal int // describes when DeleteVolume last refused
	refusals           int // DeleteVolume calls refused

	// modifyNeedsAttached: ModifyInstanceAttribute is refused until the
	// attach is done, as the instance has no mapping of the device before.
	// onModifyRefused runs, under the lock, when it is. modifyLags: the
	// first calls, attached or not, are refused all the same, as the
	// mapping catches up.
	modifyNeedsAttached bool
	modifyLags          int
	onModifyRefused     func()
	modifies            int // ModifyInstanceAttribute calls
	modifyRefusals      int // of them, refused for want of the attach

	clock       *virtualClock // set by mountSnapshotWith
	createdAt   time.Duration // on clock
	state       ec2types.VolumeState
	attachState ec2types.VolumeAttachmentState // "" while not attached
	// reportedAttached: a describe reported the attachment attached (busy
	// included), first in describe describesAtAttached; modifiedAttached: one
	// had when DeleteOnTermination was set.
	reportedAttached    bool
	describesAtAttached int
	modifiedAttached    bool
}

// errConnectionReset is a call whose answer never arrived.
var errConnectionReset = errors.New("read tcp 10.0.0.5:52114->52.94.0.1:443: read: connection reset by peer")

func (f *snapshotMountEC2) answer(ctx context.Context, service, op string, in any) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
	switch in := in.(type) {
	case *ec2.CreateVolumeInput:
		f.creates++
		if f.createErr != nil {
			return nil, f.createErr
		}
		token := aws.ToString(in.ClientToken)
		if f.create == nil || token == "" || token != aws.ToString(f.create.ClientToken) {
			if f.volumes++; f.volumes > 1 {
				return nil, errors.New("snapshotMountEC2: a second volume, for one mount")
			}
			f.create, f.createdAt, f.state = in, f.clock.Now(), ec2types.VolumeStateCreating
		}
		if f.onCreate != nil {
			f.onCreate()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.createLost > 0 {
			f.createLost--
			return nil, errConnectionReset
		}
		return &ec2.CreateVolumeOutput{VolumeId: aws.String("vol-0snap")}, nil
	case *ec2.DescribeVolumesInput:
		if f.onDescribe != nil {
			f.onDescribe()
		}
		return f.describe()
	case *ec2.DescribeInstancesInput:
		return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
			InstanceId:          aws.String("i-0self"),
			BlockDeviceMappings: []ec2types.InstanceBlockDeviceMapping{{DeviceName: aws.String("/dev/xvda")}},
		}}}}}, nil
	case *ec2.AttachVolumeInput:
		if f.attachErr == nil || f.attachStarts {
			f.state, f.attachState = ec2types.VolumeStateInUse, ec2types.VolumeAttachmentStateAttaching
			switch {
			case f.attachedAtOnce && f.attachBusy:
				f.attachState = ec2types.VolumeAttachmentStateBusy
			case f.attachedAtOnce:
				f.attachState = ec2types.VolumeAttachmentStateAttached
			}
		}
		if f.attachErr != nil {
			return nil, f.attachErr
		}
		return &ec2.AttachVolumeOutput{}, nil
	case *ec2.ModifyInstanceAttributeInput:
		f.modifies++
		f.modify = in
		f.modifiedAttached = f.reportedAttached
		if f.modifyErr != nil {
			return nil, f.modifyErr
		}
		if f.modifyLags > 0 {
			f.modifyLags--
			if f.onModifyRefused != nil {
				f.onModifyRefused()
			}
			return nil, sdkanswer.Err("InvalidParameterValue")
		}
		if f.modifyNeedsAttached && f.attachState != ec2types.VolumeAttachmentStateAttached &&
			f.attachState != ec2types.VolumeAttachmentStateBusy {
			f.modifyRefusals++
			if f.onModifyRefused != nil {
				f.onModifyRefused()
			}
			return nil, sdkanswer.Err("InvalidParameterValue")
		}
		return &ec2.ModifyInstanceAttributeOutput{}, nil
	case *ec2.DeleteVolumeInput:
		f.deletes++
		if f.deleteErr != nil {
			return nil, f.deleteErr
		}
		refuse := func(code string) (any, error) {
			f.refusals++
			f.describesAtRefusal = f.describes
			if f.onDeleteRefused != nil {
				f.onDeleteRefused()
			}
			return nil, sdkanswer.Err(code)
		}
		if f.deleteSeesListing && f.listed != nil && !f.listed() {
			return refuse("InvalidVolume.NotFound")
		}
		f.settleCreate()
		if f.state == ec2types.VolumeStateInUse {
			if f.attachHidden < 0 {
				f.attachHidden = 0
			}
			return refuse("VolumeInUse")
		}
		if f.state != ec2types.VolumeStateAvailable && f.state != ec2types.VolumeStateError {
			return refuse("IncorrectState")
		}
		f.state = ec2types.VolumeStateDeleted
		f.deleted = append(f.deleted, aws.ToString(in.VolumeId))
		return &ec2.DeleteVolumeOutput{}, nil
	}
	return nil, errors.New("snapshotMountEC2: unexpected " + service + " " + op)
}

// settleCreate ends the volume's creation once creatingFor has passed.
func (f *snapshotMountEC2) settleCreate() {
	if f.state == ec2types.VolumeStateCreating && f.creatingFor >= 0 && f.clock.Now()-f.createdAt >= f.creatingFor {
		f.state = ec2types.VolumeStateAvailable
	}
}

func (f *snapshotMountEC2) describe() (any, error) {
	f.settleCreate()
	if f.state == ec2types.VolumeStateDeleted || f.state == "" {
		return nil, sdkanswer.Err("InvalidVolume.NotFound")
	}
	f.describes++
	if f.listed != nil {
		if !f.listed() {
			return nil, sdkanswer.Err("InvalidVolume.NotFound")
		}
	} else if f.hiddenFor != 0 {
		if f.hiddenFor > 0 {
			f.hiddenFor--
		}
		return nil, sdkanswer.Err("InvalidVolume.NotFound")
	}
	v := ec2types.Volume{VolumeId: aws.String("vol-0snap"), State: f.state}
	if f.attachState != "" && f.attachHidden != 0 {
		if f.attachHidden > 0 {
			f.attachHidden--
		}
		v.State = ec2types.VolumeStateAvailable
		return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{v}}, nil
	}
	if f.attachState != "" {
		v.Attachments = []ec2types.VolumeAttachment{{InstanceId: aws.String("i-0self"), Device: aws.String("/dev/sdf"), State: f.attachState}}
		switch {
		case f.attachState != ec2types.VolumeAttachmentStateAttaching:
		case f.attachFails:
			// Reported attaching once, then the attach fails.
			f.state, f.attachState = ec2types.VolumeStateAvailable, ""
		case f.attaching == 0 && f.attachBusy:
			f.attachState = ec2types.VolumeAttachmentStateBusy
		case f.attaching == 0:
			f.attachState = ec2types.VolumeAttachmentStateAttached
		case f.attaching > 0:
			f.attaching--
		}
		if st := v.Attachments[0].State; (st == ec2types.VolumeAttachmentStateAttached || st == ec2types.VolumeAttachmentStateBusy) && !f.reportedAttached {
			f.reportedAttached, f.describesAtAttached = true, f.describes
		}
	}
	return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{v}}, nil
}

// mountRun is how mountSnapshotWith runs a mount: its context (nil:
// Background), and its waits (zero: the defaults below).
//
// settleWait and attachLook bound the mount's own waits, which run on a
// virtualClock: each is a number of polls (one per millisecond of it), the
// same on any runner, so a slow one cannot run a wait out early (#1768).
// mountWait bounds the SDK's waiters, which run on the wall clock. By default
// it is long, so a wait that is to end does, however slow the runner. A test
// whose SDK wait is to run out sets it short, and the fake must make no
// progress meanwhile, which a virtual creatingFor cannot: no virtual time
// passes during an SDK wait.
type mountRun struct {
	ctx        context.Context
	mountWait  time.Duration
	settleWait time.Duration
	attachLook time.Duration
}

// mountSnapshot runs a snapshot mount on instance i-0self in us-west-2a
// against f, with the tagtest Detector on the client.
func mountSnapshot(t *testing.T, f *snapshotMountEC2, opts SnapshotMountOptions) (*MountSnapshotResult, error) {
	t.Helper()
	return mountSnapshotWith(t, f, opts, mountRun{})
}

func mountSnapshotWith(t *testing.T, f *snapshotMountEC2, opts SnapshotMountOptions, run mountRun) (*MountSnapshotResult, error) {
	t.Helper()
	restore := instanceIdentity
	instanceIdentity = func(context.Context, aws.Config) (*imds.GetInstanceIdentityDocumentOutput, error) {
		out := &imds.GetInstanceIdentityDocumentOutput{}
		out.InstanceID, out.Region, out.AvailabilityZone = "i-0self", "us-west-2", "us-west-2a"
		return out, nil
	}
	delays, mountWait, settleWait, attachLook, clock := snapshotPollDelays, snapshotMountWait, snapshotSettleWait, snapshotAttachLook, snapshotClock
	t.Cleanup(func() {
		instanceIdentity, snapshotPollDelays, snapshotMountWait, snapshotSettleWait, snapshotAttachLook, snapshotClock =
			restore, delays, mountWait, settleWait, attachLook, clock
	})
	f.clock = newVirtualClock()
	snapshotClock = f.clock
	snapshotPollDelays = [2]time.Duration{time.Millisecond, time.Millisecond}
	snapshotMountWait, snapshotSettleWait, snapshotAttachLook = time.Minute, 2*time.Second, 50*time.Millisecond
	if run.mountWait > 0 {
		snapshotMountWait = run.mountWait
	}
	if run.settleWait > 0 {
		snapshotSettleWait = run.settleWait
	}
	if run.attachLook > 0 {
		snapshotAttachLook = run.attachLook
	}
	ctx := run.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := sdkanswer.ConfigContext("us-west-2", f.answer)
	d := tagtest.New(t, libtags.ToolSpawn)
	d.Install(&cfg)
	res, err := NewClientFromConfig(cfg).AttachSnapshotToSelfWithOptions(ctx, "snap-0abc", opts)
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
	if f.modifies != 1 {
		t.Errorf("%d ModifyInstanceAttribute calls: a refusal of the caller was asked again", f.modifies)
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
		{"busy (attached, device in use)", vol(ec2types.VolumeStateInUse, "i-self", ec2types.VolumeAttachmentStateBusy), false, false},
		{"busy on another", vol(ec2types.VolumeStateInUse, "i-other", ec2types.VolumeAttachmentStateBusy), true, false},
		{"deleted", vol(ec2types.VolumeStateDeleted, "", ""), false, true},
		{"error", vol(ec2types.VolumeStateError, "", ""), false, true},
		{"no volume yet", &ec2.DescribeVolumesOutput{}, true, false},
	} {
		retry := volumeAttachedTo("i-self")
		got, err := retry(context.Background(), nil, c.out, nil)
		if got != c.wantRetry || (err != nil) != c.wantErr {
			t.Errorf("%s: retry %v err %v, want retry %v err %v", c.name, got, err, c.wantRetry, c.wantErr)
		}
	}
	// Seen attaching, then available with no attachment: the attach failed,
	// and the wait ends there rather than running out.
	retry := volumeAttachedTo("i-self")
	_, _ = retry(context.Background(), nil, vol(ec2types.VolumeStateInUse, "i-self", ec2types.VolumeAttachmentStateAttaching), nil)
	if got, err := retry(context.Background(), nil, vol(ec2types.VolumeStateAvailable, "", ""), nil); got || err == nil {
		t.Errorf("attaching, then available: retry %v err %v, want the wait ended with the failed attach", got, err)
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

// The review findings on spawn#1725, each a way a volume the mount made could
// outlive the instance without --keep.

// 1. A cancelled mount (Ctrl-C, a caller's deadline) still deletes the volume
// it made: the cleanup runs on a context of its own, not the cancelled one.
func TestSnapshotMountCancelledStillDeletesItsVolume(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &snapshotMountEC2{creatingFor: 30 * time.Millisecond}
	f.onDescribe = cancel // cancelled while the volume is still creating
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{ctx: ctx})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled mount returned %v, want the cancellation", err)
	}
	if len(f.deleted) != 1 {
		t.Errorf("the cancelled mount left its volume (deletes tried %d, calls %v): %v", f.deletes, f.ops, err)
	}
	if !strings.Contains(err.Error(), "vol-0snap was deleted again") {
		t.Errorf("error %q does not say the volume was deleted", err)
	}
}

// 2. The attach fails after it started (the volume is available again): the
// wait for it fails, and the volume is deleted.
func TestSnapshotMountDeletesAVolumeWhoseAttachFailed(t *testing.T) {
	f := &snapshotMountEC2{attachFails: true}
	_, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err == nil {
		t.Fatal("a failed attach succeeded")
	}
	if len(f.deleted) != 1 {
		t.Errorf("the volume whose attach failed was left (calls %v): %v", f.ops, err)
	}
	if f.modify != nil {
		t.Errorf("DeleteOnTermination was set on a volume that is not attached: %+v", f.modify)
	}
}

// 2b. The wait for the attach runs out with the volume still attaching here:
// it is set to die with the instance, not left to outlive it.
func TestSnapshotMountStillAttachingIsSetToDieWithTheInstance(t *testing.T) {
	f := &snapshotMountEC2{attaching: -1}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 40 * time.Millisecond, settleWait: 40 * time.Millisecond})
	if err == nil {
		t.Fatal("an attach that never finished succeeded")
	}
	if f.modify == nil || !aws.ToBool(f.modify.BlockDeviceMappings[0].Ebs.DeleteOnTermination) {
		t.Errorf("the still-attaching volume was not set DeleteOnTermination (calls %v): %v", f.ops, err)
	}
	if f.deletes != 0 {
		t.Errorf("tried to delete an attaching volume %d time(s)", f.deletes)
	}
	if !strings.Contains(err.Error(), "set to be deleted when the instance terminates") {
		t.Errorf("error %q does not say what became of the volume", err)
	}
}

// 3. AttachVolume fails although the attach started (a retry that met the
// first attempt's attachment, a lost response): the volume is attaching
// here, so the mount goes on with it, and it dies with the instance. Deleting
// it instead fails (it is in use) and leaves it attached for good.
func TestSnapshotMountGoesOnWhenAFailedAttachStarted(t *testing.T) {
	f := &snapshotMountEC2{attachErr: sdkanswer.Err("VolumeInUse"), attachStarts: true, attaching: 1}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("the mount gave up on an attach that started: %v (calls %v)", err, f.ops)
	}
	if !res.DeleteOnTermination || res.DeviceName != "/dev/sdf" {
		t.Errorf("result %+v: want the attached volume, set DeleteOnTermination", res)
	}
	if f.deletes != 0 {
		t.Errorf("tried to delete the attached volume %d time(s)", f.deletes)
	}
}

// 4. The wait for the volume to be available runs out while it is still
// creating, which DeleteVolume refuses: the cleanup waits for it to finish,
// then deletes it.
func TestSnapshotMountWaitsOutACreatingVolumeToDeleteIt(t *testing.T) {
	f := &snapshotMountEC2{creatingFor: 120 * time.Millisecond}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 30 * time.Millisecond})
	if err == nil {
		t.Fatal("a volume that never became available in time was mounted")
	}
	if len(f.deleted) != 1 {
		t.Errorf("the volume still creating at the timeout was left (deletes tried %d): %v", f.deletes, err)
	}
}

// 4b. One that never stops creating cannot be deleted: the error says which
// volume is left, in what state, and the command that removes it.
func TestSnapshotMountNamesAVolumeItCannotDelete(t *testing.T) {
	f := &snapshotMountEC2{creatingFor: -1}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 20 * time.Millisecond, settleWait: 20 * time.Millisecond})
	if err == nil {
		t.Fatal("a volume that never became available was mounted")
	}
	for _, want := range []string{"volume vol-0snap is left behind, creating", "aws ec2 delete-volume --volume-id vol-0snap"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
}

// A Ctrl-C while CreateVolume is in flight: EC2 makes the volume, and a call
// on the cancelled context would never learn its id. The call runs on a
// context of its own, so the id comes back, and the volume is deleted again.
func TestSnapshotMountCtrlCDuringCreateStillDeletesItsVolume(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &snapshotMountEC2{onCreate: cancel}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{ctx: ctx})
	if err == nil {
		t.Fatal("a mount cancelled during CreateVolume succeeded")
	}
	if len(f.deleted) != 1 || f.deleted[0] != "vol-0snap" || f.volumes != 1 {
		t.Errorf("made %d volume(s), deleted %v: a Ctrl-C during CreateVolume left its volume behind (%v)", f.volumes, f.deleted, err)
	}
	if !strings.Contains(err.Error(), "vol-0snap was deleted again") {
		t.Errorf("error %q does not say the volume was deleted", err)
	}
}

// CreateVolume's answer lost (the volume made, the connection broken): it is
// asked again with the same ClientToken, which EC2 answers with the volume
// the first call made, and the mount goes on with that one volume. A refusal
// EC2 answered is not asked again; two lost answers say plainly that a volume
// may exist, and how to find it.
func TestSnapshotMountAsksAgainWhenCreateVolumesAnswerIsLost(t *testing.T) {
	f := &snapshotMountEC2{createLost: 1}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	if f.creates != 2 || f.volumes != 1 || res.VolumeID != "vol-0snap" || !res.DeleteOnTermination {
		t.Errorf("%d CreateVolume calls, %d volumes, result %+v: want the lost call asked again with its token, "+
			"and one volume, set to die with the instance", f.creates, f.volumes, res)
	}
	if tok := aws.ToString(f.create.ClientToken); !strings.HasPrefix(tok, "spawn-mount-") || len(tok) > 64 {
		t.Errorf("ClientToken %q", tok)
	}

	f = &snapshotMountEC2{createErr: sdkanswer.Err("UnauthorizedOperation")}
	if _, err := mountSnapshot(t, f, SnapshotMountOptions{}); err == nil || f.creates != 1 {
		t.Errorf("a refused CreateVolume: err %v after %d calls; want the refusal, asked once", err, f.creates)
	}

	f = &snapshotMountEC2{createLost: 2}
	_, err = mountSnapshot(t, f, SnapshotMountOptions{})
	if err == nil || !strings.Contains(err.Error(), "EC2 may have made the volume") ||
		!strings.Contains(err.Error(), "Name=tag:spawn:from-snapshot,Values=snap-0abc") {
		t.Errorf("two lost answers: error %v; want it to say a volume may exist, and how to find it", err)
	}
}

// DescribeVolumes is eventually consistent: a volume just made may not be
// listed at first. The mount waits for it to be listed, rather than failing.
func TestSnapshotMountWaitsForANewVolumeToBeListed(t *testing.T) {
	f := &snapshotMountEC2{hiddenFor: 3}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("a volume not listed at first failed the mount: %v", err)
	}
	if !res.DeleteOnTermination || len(f.deleted) != 0 {
		t.Errorf("result %+v, deleted %v", res, f.deleted)
	}
}

// A volume EC2 has not listed yet is not gone: when the mount gives up on
// one it never saw listed, it deletes it all the same.
func TestSnapshotMountDeletesAVolumeItNeverSawListed(t *testing.T) {
	f := &snapshotMountEC2{hiddenFor: -1}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 30 * time.Millisecond, settleWait: 30 * time.Millisecond})
	if err == nil {
		t.Fatal("a mount whose volume was never listed succeeded")
	}
	if strings.Contains(err.Error(), "is gone") {
		t.Errorf("error %q calls a volume never listed gone", err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "vol-0snap" {
		t.Errorf("deleted %v: the volume never listed was left behind (%v)", f.deleted, err)
	}
}

// An attach that started although AttachVolume failed, and that the first
// describes do not show yet: the mount looks for it a little while, finds
// it, and goes on.
func TestSnapshotMountFindsAnAttachTheDescribesShowLate(t *testing.T) {
	f := &snapshotMountEC2{attachErr: errConnectionReset, attachStarts: true, attachHidden: 3, attaching: 1}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("the attach started, and the mount failed: %v (deletes %d)", err, f.deletes)
	}
	if !res.DeleteOnTermination || res.DeviceName != "/dev/sdf" || f.deletes != 0 {
		t.Errorf("result %+v, %d deletes", res, f.deletes)
	}
}

// An attach the describes never showed in time: DeleteVolume is refused as
// the volume is in use, and the volume, attached here after all, is set to
// die with the instance rather than left attached for good.
func TestSnapshotMountSetsAVolumeItCouldNotDeleteToDieWithTheInstance(t *testing.T) {
	f := &snapshotMountEC2{attachErr: errConnectionReset, attachStarts: true, attachHidden: -1, attaching: 1}
	_, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err == nil {
		t.Fatal("the mount succeeded although its attach was never seen in time")
	}
	if f.deletes == 0 || len(f.deleted) != 0 {
		t.Fatalf("%d deletes, deleted %v: want the delete tried and refused", f.deletes, f.deleted)
	}
	if f.modify == nil || !aws.ToBool(f.modify.BlockDeviceMappings[0].Ebs.DeleteOnTermination) ||
		aws.ToString(f.modify.BlockDeviceMappings[0].DeviceName) != "/dev/sdf" {
		t.Fatalf("modify %+v: the volume attached here is left without DeleteOnTermination (%v)", f.modify, err)
	}
	if !strings.Contains(err.Error(), "set to be deleted when the instance terminates") {
		t.Errorf("error %q does not say the volume dies with the instance", err)
	}
}

// A volume still creating when the mount gave up is refused by DeleteVolume;
// once it is available it is deleted.
func TestSnapshotMountDeletesAVolumeOnceItCanBe(t *testing.T) {
	f := &snapshotMountEC2{creatingFor: 60 * time.Millisecond}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 40 * time.Millisecond})
	if err == nil {
		t.Fatal("the mount succeeded")
	}
	if len(f.deleted) != 1 {
		t.Errorf("deleted %v after %d deletes: the volume is left behind (%v)", f.deleted, f.deletes, err)
	}
}

// DeleteVolume can answer InvalidVolume.NotFound for a volume just made,
// as DescribeVolumes can: EC2 is eventually consistent. For a volume never
// seen listed, that is not "gone": the mount settles it and deletes it again.
func TestSnapshotMountDeletesAVolumeEC2DidNotKnowYet(t *testing.T) {
	f := &snapshotMountEC2{deleteSeesListing: true}
	f.listed = func() bool { return f.refusals > 0 }
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 30 * time.Millisecond})
	if err == nil {
		t.Fatal("the mount succeeded")
	}
	if f.refusals != 1 {
		t.Fatalf("%d DeleteVolume refusals: the test wants the first delete answered NotFound", f.refusals)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "vol-0snap" {
		t.Errorf("deleted %v after %d deletes: a NotFound from DeleteVolume left a volume never seen listed behind (%v)",
			f.deleted, f.deletes, err)
	}
}

// A refused delete is not a deleted volume: after DeleteVolume refuses one
// still creating, a describe that lags (NotFound for a volume never seen
// listed) is read as not listed yet, not as gone. The volume is settled and
// deleted once it can be, and never reported "deleted" while it exists.
func TestSnapshotMountARefusedDeleteIsNotADeletedVolume(t *testing.T) {
	f := &snapshotMountEC2{creatingFor: -1}
	f.onDeleteRefused = func() { f.creatingFor = 0 }
	f.listed = func() bool { return f.refusals > 0 && f.describes > f.describesAtRefusal+2 }
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 30 * time.Millisecond})
	if err == nil {
		t.Fatal("the mount succeeded")
	}
	if len(f.deleted) != 1 || f.deleted[0] != "vol-0snap" {
		t.Errorf("deleted %v after %d deletes: a refused delete was taken for a deleted volume (%v)", f.deleted, f.deletes, err)
	}
	if strings.Contains(err.Error(), "left behind, deleted") || strings.Contains(err.Error(), "is gone") {
		t.Errorf("error %q reports a volume that still existed as deleted", err)
	}
}

// "busy" is an attached volume whose device is in use: the attach wait ends
// on it at once, rather than running out, and the volume is set to die with
// the instance. "At once" is counted, not timed (#1768): the describe that
// shows the attachment busy is the mount's last.
func TestSnapshotMountABusyAttachmentIsAttached(t *testing.T) {
	f := &snapshotMountEC2{attachBusy: true, attaching: 1}
	res, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 3 * time.Second})
	if err != nil {
		t.Fatalf("a busy attachment failed the mount: %v (deletes %d)", err, f.deletes)
	}
	if !f.reportedAttached || f.describes != f.describesAtAttached {
		t.Errorf("describe %d of %d showed the attachment busy: the attach wait did not end on it",
			f.describesAtAttached, f.describes)
	}
	if !res.DeleteOnTermination || f.modify == nil || f.deletes != 0 {
		t.Errorf("result %+v, modify %+v, %d deletes: want the busy volume set to die with the instance", res, f.modify, f.deletes)
	}
}

// An attach wait that runs out while the attach is still attaching, and the
// attachment then busy: it is the mount's, set to die with the instance.
func TestSnapshotMountABusyAttachmentAfterTheWaitIsTheMounts(t *testing.T) {
	f := &snapshotMountEC2{attachBusy: true, attaching: 30}
	res, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("a busy attachment after the wait failed the mount: %v (deletes %d)", err, f.deletes)
	}
	if !res.DeleteOnTermination || f.deletes != 0 {
		t.Errorf("result %+v, %d deletes", res, f.deletes)
	}
}

// The same when the attach is found after AttachVolume failed: a busy
// attachment here is the mount's, not a volume to delete.
func TestSnapshotMountFindsABusyAttachAfterAFailedAttachVolume(t *testing.T) {
	f := &snapshotMountEC2{attachErr: errConnectionReset, attachStarts: true, attachBusy: true, attachedAtOnce: true}
	res, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{settleWait: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("a busy attachment, after a failed AttachVolume, failed the mount: %v (deletes %d)", err, f.deletes)
	}
	if !res.DeleteOnTermination || f.deletes != 0 {
		t.Errorf("result %+v, %d deletes", res, f.deletes)
	}
}

// The cleanup sets a volume still attaching here to die with the instance,
// and EC2 may refuse that until the attach is done, the instance having no
// mapping of the device yet. It is tried again as the attach goes on, and
// set once the attach is done, rather than tried once and the volume left
// attached without it.
func TestSnapshotMountSetsDeleteOnTerminationOnceTheAttachIsDone(t *testing.T) {
	f := &snapshotMountEC2{attaching: -1, modifyNeedsAttached: true}
	f.onModifyRefused = func() {
		if f.attaching < 0 {
			f.attaching = 2 // the attach finishes, a few describes on
		}
	}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 40 * time.Millisecond})
	if err == nil {
		t.Fatal("an attach that did not finish in the wait succeeded")
	}
	if f.modifyRefusals == 0 {
		t.Fatalf("ModifyInstanceAttribute was not refused while attaching (%d calls): the test wants it refused first", f.modifies)
	}
	if f.modifies != f.modifyRefusals+1 || f.deletes != 0 {
		t.Errorf("%d ModifyInstanceAttribute calls, %d refused; %d deletes: want it asked again until the attach "+
			"was done, and DeleteOnTermination set then (%v)", f.modifies, f.modifyRefusals, f.deletes, err)
	}
	if !strings.Contains(err.Error(), "set to be deleted when the instance terminates") || errors.Is(err, ErrVolumeLeftBehind) {
		t.Errorf("error %q: want the volume set to die with the instance", err)
	}
}

// An attach that fails while the cleanup waits to set it to die with the
// instance leaves the volume available, not attached: it is deleted.
func TestSnapshotMountDeletesAVolumeWhoseAttachFailedAsItWasSetToDie(t *testing.T) {
	f := &snapshotMountEC2{attaching: -1, modifyNeedsAttached: true}
	f.onModifyRefused = func() { f.attachFails = true }
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 40 * time.Millisecond})
	if err == nil {
		t.Fatal("an attach that failed succeeded")
	}
	if len(f.deleted) != 1 || f.deleted[0] != "vol-0snap" || errors.Is(err, ErrVolumeLeftBehind) {
		t.Errorf("deleted %v (%d ModifyInstanceAttribute calls): the volume whose attach failed was left behind (%v)",
			f.deleted, f.modifies, err)
	}
}

// A refusal of the caller (no ec2:ModifyInstanceAttribute) is not asked
// again: the volume is named as left behind at once, with what removes it.
func TestSnapshotMountDoesNotRetryARefusedCaller(t *testing.T) {
	f := &snapshotMountEC2{attaching: -1, modifyErr: sdkanswer.Err("UnauthorizedOperation")}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 40 * time.Millisecond})
	if err == nil {
		t.Fatal("the mount succeeded")
	}
	if f.modifies != 1 {
		t.Errorf("%d ModifyInstanceAttribute calls: a refusal of the caller was asked again", f.modifies)
	}
	if !errors.Is(err, ErrVolumeLeftBehind) || !strings.Contains(err.Error(), "`spawn cleanup` deletes it") {
		t.Errorf("error %q: want the volume named as left behind, with what removes it", err)
	}
}

// What a caller is told of the volume: its id as soon as it exists
// (OnVolume), and whether a failed mount left it behind (ErrVolumeLeftBehind).
func TestSnapshotMountTellsTheCallerItsVolume(t *testing.T) {
	var got []string
	f := &snapshotMountEC2{}
	if _, err := mountSnapshot(t, f, SnapshotMountOptions{OnVolume: func(id string) { got = append(got, id) }}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	if len(got) != 1 || got[0] != "vol-0snap" {
		t.Errorf("OnVolume got %v, want [vol-0snap]", got)
	}

	f = &snapshotMountEC2{creatingFor: -1}
	_, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{mountWait: 10 * time.Millisecond, settleWait: 10 * time.Millisecond})
	if !errors.Is(err, ErrVolumeLeftBehind) {
		t.Errorf("a volume that could not be deleted: %v, want ErrVolumeLeftBehind", err)
	}
	f = &snapshotMountEC2{createLost: 2}
	if _, err := mountSnapshot(t, f, SnapshotMountOptions{}); !errors.Is(err, ErrVolumeLeftBehind) {
		t.Errorf("a volume that may have been made: %v, want ErrVolumeLeftBehind", err)
	}
	f = &snapshotMountEC2{attachFails: true}
	if _, err := mountSnapshot(t, f, SnapshotMountOptions{}); err == nil || errors.Is(err, ErrVolumeLeftBehind) {
		t.Errorf("a volume deleted again: %v, want an error that is not ErrVolumeLeftBehind", err)
	}
	f = &snapshotMountEC2{attachFails: true}
	if _, err := mountSnapshot(t, f, SnapshotMountOptions{Keep: true}); err == nil || errors.Is(err, ErrVolumeLeftBehind) {
		t.Errorf("a volume kept, as --keep asked: %v, want an error that is not ErrVolumeLeftBehind", err)
	}
}

// Once the attach is done, EC2 may still refuse DeleteOnTermination for a
// moment, as the instance's mapping of the device catches up. The mount asks
// again, and the volume is set to die with the instance, with no warning,
// rather than reported as outliving it.
func TestSnapshotMountAsksAgainWhenDeleteOnTerminationLagsTheAttach(t *testing.T) {
	f := &snapshotMountEC2{attaching: 1, modifyLags: 1}
	res, err := mountSnapshot(t, f, SnapshotMountOptions{})
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	if !f.reportedAttached {
		t.Fatalf("the attach was never reported attached: the test wants the refusal after it")
	}
	if !res.DeleteOnTermination || res.DeleteOnTerminationErr != nil || f.modifies != 2 {
		t.Errorf("result %+v after %d ModifyInstanceAttribute calls: want the lagging refusal asked again, "+
			"and DeleteOnTermination set with no warning", res, f.modifies)
	}
	if f.deletes != 0 {
		t.Errorf("%d deletes of the mounted volume", f.deletes)
	}
}

// A Ctrl-C as DeleteOnTermination is asked again does not stop it: like the
// rest of the cleanup, it goes on, within its bound, so the volume still
// dies with the instance.
func TestSnapshotMountCtrlCDoesNotStopAskingForDeleteOnTermination(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &snapshotMountEC2{attaching: 1, modifyLags: 1}
	f.onModifyRefused = cancel
	res, err := mountSnapshotWith(t, f, SnapshotMountOptions{}, mountRun{ctx: ctx})
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the mount was not cancelled: the test wants a Ctrl-C at the refusal")
	}
	if !res.DeleteOnTermination || f.modifies != 2 {
		t.Errorf("result %+v after %d ModifyInstanceAttribute calls: a Ctrl-C stopped DeleteOnTermination being asked again",
			res, f.modifies)
	}
}

// virtualClock is a waitClock on virtual time (#1768). A pause takes no wall
// time: it moves the clock on by its length, or to the bound of the context it
// pauses under if that comes first, and a bound runs out once the pauses taken
// add up to it. So a mount's wait is a number of polls, the same on a fast
// laptop and on a slow Windows runner with a coarse timer: a 30 ms settle
// polling every millisecond describes the volume 30 times on either. On the
// wall clock the slower Windows runner ran such a wait out after two or three
// polls, before the fake reached the state the test was about.
type virtualClock struct {
	mu    sync.Mutex
	now   time.Duration
	bound map[*virtualCtx]struct{} // contexts not yet done
}

func newVirtualClock() *virtualClock {
	return &virtualClock{bound: map[*virtualCtx]struct{}{}}
}

// Now is the virtual time since the clock was made.
func (c *virtualClock) Now() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) WithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	v := &virtualCtx{parent: parent, done: make(chan struct{})}
	c.mu.Lock()
	v.deadline = c.now + d
	if d > 0 {
		c.bound[v] = struct{}{}
	}
	c.mu.Unlock()
	if d <= 0 {
		v.end(context.DeadlineExceeded)
	}
	stop := context.AfterFunc(parent, func() { v.end(parent.Err()) })
	return v, func() {
		stop()
		c.mu.Lock()
		delete(c.bound, v)
		c.mu.Unlock()
		v.end(context.Canceled)
	}
}

// Sleep moves the clock on by d, ending every context whose bound that
// reaches. It may only pause under a context this clock bounds: a pause bound
// by nothing on virtual time would never run out.
func (c *virtualClock) Sleep(ctx context.Context, d time.Duration) bool {
	v, ok := ctx.Value(virtualCtxKey{}).(*virtualCtx)
	if !ok {
		panic("virtualClock: a pause under a context with no virtual bound would never end")
	}
	if ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	to := c.now + d
	if v.deadline < to {
		to = v.deadline // a real pause ends when its context does
	}
	if to > c.now {
		c.now = to
	}
	var ended []*virtualCtx
	for b := range c.bound {
		if b.deadline <= c.now {
			ended = append(ended, b)
			delete(c.bound, b)
		}
	}
	c.mu.Unlock()
	for _, b := range ended {
		b.end(context.DeadlineExceeded)
	}
	return ctx.Err() == nil
}

type virtualCtxKey struct{}

// virtualCtx is a context bounded on a virtualClock. Its Err is
// DeadlineExceeded once the clock passes its bound, as a real timeout's is;
// its values, and cancellation, come from its parent.
type virtualCtx struct {
	parent   context.Context
	deadline time.Duration
	done     chan struct{}
	mu       sync.Mutex
	err      error
}

func (v *virtualCtx) Deadline() (time.Time, bool) { return v.parent.Deadline() }
func (v *virtualCtx) Done() <-chan struct{}       { return v.done }

func (v *virtualCtx) Err() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.err
}

func (v *virtualCtx) Value(key any) any {
	if key == (virtualCtxKey{}) {
		return v
	}
	return v.parent.Value(key)
}

func (v *virtualCtx) end(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err == nil {
		v.err = err
		close(v.done)
	}
}

// The virtual clock is what a real one would be to the mount: a bound runs
// out by the pauses under it, and not before; a pause ends with its context;
// a cancelled parent ends its children; and an ended bound reads as a
// deadline, not a cancellation.
func TestVirtualClockKeepsTime(t *testing.T) {
	c := newVirtualClock()
	ctx, cancel := c.WithTimeout(context.Background(), 3*time.Millisecond)
	defer cancel()
	polls := 0
	for c.Sleep(ctx, time.Millisecond) {
		polls++
	}
	if polls != 2 || c.Now() != 3*time.Millisecond || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("a 3ms bound polled every 1ms: %d polls, clock %v, err %v; want 2 polls, 3ms, DeadlineExceeded", polls, c.Now(), ctx.Err())
	}

	long, lcancel := c.WithTimeout(context.Background(), time.Hour)
	defer lcancel()
	short, scancel := c.WithTimeout(context.Background(), 2*time.Millisecond)
	defer scancel()
	if c.Sleep(short, 10*time.Millisecond) || c.Now() != 5*time.Millisecond || long.Err() != nil {
		t.Errorf("a 10ms pause under a 2ms bound: clock %v, long bound err %v; want it ended at the bound (5ms), the long one alive", c.Now(), long.Err())
	}

	parent, pcancel := context.WithCancel(context.Background())
	child, ccancel := c.WithTimeout(parent, time.Hour)
	defer ccancel()
	pcancel()
	<-child.Done()
	if !errors.Is(child.Err(), context.Canceled) {
		t.Errorf("a child of a cancelled context: err %v, want Canceled", child.Err())
	}

	sdkChild, sdkCancel := context.WithCancel(ctx) // as the SDK derives one
	defer sdkCancel()
	<-sdkChild.Done()
	if !errors.Is(sdkChild.Err(), context.DeadlineExceeded) {
		t.Errorf("a context derived from an ended bound: err %v, want DeadlineExceeded", sdkChild.Err())
	}
}

// Gate (#1768): the mount's own waits run on snapshotClock, so a test's budget
// for them is a number of polls. A wall-clock timer, sleep or timeout in the
// mount's code, or a direct call of wallClock, would bring the Windows flake
// back, and the tests above would not show it on a fast runner. Only
// wallClock's own methods may use one, and only snapshotClock's initializer
// may name wallClock; the SDK waiters' bound (snapshotMountWait) is handed to
// them, not waited on here. The files are discovered: every non-test file of
// the package that uses the mount's waits.
func TestSnapshotMountWaitsRunOnTheSnapshotClock(t *testing.T) {
	waitNames := map[string]bool{"snapshotClock": true, "cleanupContext": true, "mountVolume": true,
		"snapshotPollDelays": true, "snapshotSettleWait": true, "snapshotAttachLook": true}
	wall := map[string]map[string]bool{
		"time":    {"Sleep": true, "After": true, "AfterFunc": true, "NewTimer": true, "NewTicker": true, "Tick": true},
		"context": {"WithTimeout": true, "WithDeadline": true, "WithTimeoutCause": true, "WithDeadlineCause": true},
	}
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files, wallUses := 0, 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		uses := false
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && waitNames[id.Name] {
				uses = true
			}
			return !uses
		})
		if !uses {
			continue
		}
		files++
		for _, decl := range file.Decls {
			allowed := false // a wallClock method, its type, or snapshotClock's initializer
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv != nil && len(d.Recv.List) == 1 {
					if id, ok := d.Recv.List[0].Type.(*ast.Ident); ok && id.Name == "wallClock" {
						allowed = true
					}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch sp := spec.(type) {
					case *ast.TypeSpec:
						allowed = allowed || sp.Name.Name == "wallClock"
					case *ast.ValueSpec:
						for _, n := range sp.Names {
							allowed = allowed || n.Name == "snapshotClock"
						}
					}
				}
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if pkg, ok := n.X.(*ast.Ident); ok && wall[pkg.Name][n.Sel.Name] {
						if allowed {
							wallUses++
						} else {
							t.Errorf("%s: %s.%s runs a snapshot mount wait on the wall clock; use snapshotClock (cleanupContext, pause)",
								fset.Position(n.Pos()), pkg.Name, n.Sel.Name)
						}
					}
				case *ast.Ident:
					if n.Name == "wallClock" && !allowed {
						t.Errorf("%s: wallClock used directly; a snapshot mount wait must go through snapshotClock", fset.Position(n.Pos()))
					}
				}
				return true
			})
		}
	}
	if files == 0 || wallUses == 0 {
		t.Fatalf("found %d file(s) using the mount's waits and %d wall-clock call(s) in wallClock: the gate no longer sees what it looks for",
			files, wallUses)
	}
}
