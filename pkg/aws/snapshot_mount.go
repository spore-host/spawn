package aws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// MountSnapshotResult reports the volume created + attached for a snapshot mount.
type MountSnapshotResult struct {
	VolumeID   string
	DeviceName string // the EC2 device name requested (e.g. /dev/sdf)
	InstanceID string
	// DeleteOnTermination is whether EC2 deletes the volume when the
	// instance terminates. It is set unless the caller asked to keep the
	// volume (Kept) or EC2 refused the change (DeleteOnTerminationErr).
	DeleteOnTermination bool
	// Kept is SnapshotMountOptions.Keep: the volume is tagged
	// spore-host:permanent=true and outlives the instance, and no spawn
	// cleanup or teardown deletes it.
	Kept bool
	// DeleteOnTerminationErr is why DeleteOnTermination could not be set
	// (most often, the caller may not call ec2:ModifyInstanceAttribute). The
	// volume is attached and usable, but it outlives the instance until it
	// is deleted by hand, by `spawn cleanup`, or by an idle teardown of the
	// region. Nil when it was set, or when Kept.
	DeleteOnTerminationErr error
}

// SnapshotMountOptions are AttachSnapshotToSelfWithOptions' choices.
type SnapshotMountOptions struct {
	// Keep keeps the volume after the instance terminates: DeleteOnTermination
	// is left off and the volume is tagged spore-host:permanent=true, the tag
	// spawn cleanup and every teardown keep a resource by (spawn#1686). Its
	// owner deletes it.
	Keep bool
	// OnVolume, when set, is called with the volume's id as soon as
	// CreateVolume returns it, before the mount goes on: a caller can then
	// name the volume while a cancelled mount cleans it up.
	OnVolume func(volumeID string)
}

// ErrVolumeLeftBehind is in a snapshot mount's error (errors.Is) when the
// mount failed and the volume it made, or may have made, is left behind: not
// deleted, and not set to be deleted with the instance. The error names it
// and the command that removes it; `spawn cleanup` removes it once it is no
// longer attached. A volume kept by SnapshotMountOptions.Keep is not left
// behind.
var ErrVolumeLeftBehind = errors.New("the snapshot mount's volume is left behind")

// leftBehind is a mount's error that left its volume behind: it is
// ErrVolumeLeftBehind too, its text unchanged.
type leftBehind struct{ error }

func (e leftBehind) Unwrap() []error { return []error{e.error, ErrVolumeLeftBehind} }

// instanceIdentity is the instance this process runs on, from IMDS. A var so
// a test needs no instance.
var instanceIdentity = func(ctx context.Context, cfg aws.Config) (*imds.GetInstanceIdentityDocumentOutput, error) {
	return imds.NewFromConfig(cfg).GetInstanceIdentityDocument(ctx, &imds.GetInstanceIdentityDocumentInput{})
}

// AttachSnapshotToSelf is AttachSnapshotToSelfWithOptions with no options:
// the volume is deleted when the instance terminates.
func (c *Client) AttachSnapshotToSelf(ctx context.Context, snapshotID string) (*MountSnapshotResult, error) {
	return c.AttachSnapshotToSelfWithOptions(ctx, snapshotID, SnapshotMountOptions{})
}

// AttachSnapshotToSelfWithOptions creates an EBS volume from a snapshot and
// attaches it to the EC2 instance this process is running on, returning the
// volume id + device name (#161 follow-up — the head-node convenience for the
// reference-data-volume recipe). It does NOT mount: mounting is a privileged
// local step the caller runs (the NVMe device-name remap means the live device
// must be resolved on-box, the same as the launch path). Only works ON an EC2
// instance — IMDS identifies it.
//
// The volume is this instance's copy of the snapshot, as each
// `spawn launch --attach-volume` volume is its spore's, so it dies with the
// instance: once attached it is set DeleteOnTermination (spawn#1686), unless
// opts.Keep. A volume made but never attached is deleted again, unless
// opts.Keep; if that fails, the error names it.
func (c *Client) AttachSnapshotToSelfWithOptions(ctx context.Context, snapshotID string, opts SnapshotMountOptions) (*MountSnapshotResult, error) {
	// Who am I? IMDS gives the instance id + AZ; the volume must be in the same AZ.
	idDoc, err := instanceIdentity(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("not running on an EC2 instance (IMDS unavailable): %w", err)
	}

	ec2Client := c.regionalEC2(idDoc.Region)
	if err := lifecyclemark.Mark(ctx, c.cfg, idDoc.Region); err != nil { // before the volume (spawn#1654)
		return nil, err
	}

	tags := []ec2types.Tag{
		{Key: aws.String("spawn:managed"), Value: aws.String("true")},
		{Key: aws.String("spawn:from-snapshot"), Value: aws.String(snapshotID)},
	}
	if opts.Keep {
		tags = append(tags, ec2types.Tag{Key: aws.String(libtags.Permanent), Value: aws.String(libtags.PermanentTrue)})
	}
	return attachSnapshot(ctx, ec2Client, snapshotID, idDoc.InstanceID, idDoc.AvailabilityZone,
		appendMissingTags(tags, c.sporeTags(idDoc.Region)), opts)
}

// The waits on a snapshot mount's volume. Vars so a test need not wait.
var (
	// snapshotMountWait bounds each wait of the mount itself.
	snapshotMountWait = 5 * time.Minute
	// snapshotPollDelays are every wait's min and max poll delays.
	snapshotPollDelays = [2]time.Duration{2 * time.Second, 15 * time.Second}
	// snapshotSettleWait bounds the wait, after a step failed, for the
	// volume to stop creating or attaching, so it can be deleted or set to
	// die with the instance.
	snapshotSettleWait = 2 * time.Minute
	// snapshotAttachLook bounds the look, after an AttachVolume that may
	// have started although it failed, for the attachment: DescribeVolumes
	// is eventually consistent, and may not show it at first.
	snapshotAttachLook = 20 * time.Second
)

const (
	// snapshotCleanupCall bounds each call that cleans up after a failure.
	snapshotCleanupCall = 30 * time.Second
	// snapshotCreateCall bounds each CreateVolume call.
	snapshotCreateCall = time.Minute
)

// waitClock is what the mount's own waits run on: the bound of each cleanup
// context (cleanupContext) and the pause between two polls. snapshotClock is
// the wall clock. A test runs the waits on virtual time instead, where a pause
// takes no wall time and a bound runs out only by the pauses taken under it,
// so the budget of a wait is a number of polls, the same on any runner (#1768).
// The SDK waiters, bounded by snapshotMountWait, take no clock and stay on the
// wall clock.
type waitClock interface {
	// WithTimeout is context.WithTimeout on this clock.
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
	// Sleep waits d. It is false, without waiting it out, if ctx is done
	// first.
	Sleep(ctx context.Context, d time.Duration) bool
}

var snapshotClock waitClock = wallClock{}

// wallClock is the real clock.
type wallClock struct{}

func (wallClock) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func (wallClock) Sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// attachSnapshot creates the volume from snapshotID in az, tagged tags,
// attaches it to instanceID and, unless opts.Keep, sets it
// DeleteOnTermination.
//
// Whatever step fails after the volume exists, the volume does not outlive
// the instance unless opts.Keep (spawn#1686): one attached (or attaching) here
// is set DeleteOnTermination, and one that is not is deleted, once it has
// stopped creating. That cleanup runs on a context of its own, so a cancelled
// or timed-out ctx (a Ctrl-C) still cleans up; what it cannot clean up, the
// error names, with the command that does.
func attachSnapshot(ctx context.Context, ec2Client *ec2.Client, snapshotID, instanceID, az string,
	tags []ec2types.Tag, opts SnapshotMountOptions) (*MountSnapshotResult, error) {
	// Cancelled (a Ctrl-C during the lease's wait) before the volume is
	// asked for: nothing is made.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("create volume from %s: %w", snapshotID, err)
	}
	// Create the volume from the snapshot, in this instance's AZ.
	id, err := createMountVolume(ctx, ec2Client, &ec2.CreateVolumeInput{
		SnapshotId:        aws.String(snapshotID),
		AvailabilityZone:  aws.String(az),
		VolumeType:        ec2types.VolumeTypeGp3,
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeVolume, Tags: tags}},
	})
	if err != nil {
		return nil, err
	}
	if opts.OnVolume != nil {
		opts.OnVolume(id)
	}
	v := &mountVolume{c: ec2Client, id: id, instance: instanceID, keep: opts.Keep}
	if err := ctx.Err(); err != nil {
		return nil, v.giveUp(ctx, fmt.Errorf("the mount was stopped as volume %s was made: %w", v.id, err))
	}

	// Wait until the volume is available before attaching.
	availWaiter := ec2.NewVolumeAvailableWaiter(ec2Client, func(o *ec2.VolumeAvailableWaiterOptions) {
		o.MinDelay, o.MaxDelay = snapshotPollDelays[0], snapshotPollDelays[1]
		o.Retryable = v.becameAvailable
	})
	if err := availWaiter.Wait(ctx, v.input(), snapshotMountWait); err != nil {
		return nil, v.giveUp(ctx, fmt.Errorf("volume %s never became available: %w", v.id, err))
	}

	// Pick a free device name not already in use on this instance.
	device, err := freeDeviceName(ctx, ec2Client, instanceID)
	if err != nil {
		return nil, v.giveUp(ctx, err)
	}
	v.device = device

	if _, err := ec2Client.AttachVolume(ctx, &ec2.AttachVolumeInput{
		VolumeId:   aws.String(v.id),
		InstanceId: aws.String(instanceID),
		Device:     aws.String(device),
	}); err != nil {
		// The attach may have started although the call failed: a retry
		// that met its first attempt's attachment (VolumeInUse), or a
		// response lost to a client timeout or a Ctrl-C. Then the volume is
		// attaching here after all, and the mount goes on with it. A refusal
		// EC2 answered (no permission, the wrong zone) started nothing.
		if !attachMayHaveStarted(err) || v.attachmentAppears(ctx) == nil {
			return nil, v.giveUp(ctx, fmt.Errorf("attach volume %s to %s: %w", v.id, instanceID, err))
		}
	}

	// Wait until the attachment is complete, not only until the volume is
	// in use (it is from the moment the attach starts): DeleteOnTermination
	// is set on the instance's mapping of the device, which an attach still
	// in progress may not have yet.
	attachedWaiter := ec2.NewVolumeInUseWaiter(ec2Client, func(o *ec2.VolumeInUseWaiterOptions) {
		o.MinDelay, o.MaxDelay = snapshotPollDelays[0], snapshotPollDelays[1]
		o.Retryable = volumeAttachedTo(instanceID)
	})
	if err := attachedWaiter.Wait(ctx, v.input(), snapshotMountWait); err != nil {
		werr := fmt.Errorf("volume %s never attached to %s: %w", v.id, instanceID, err)
		// The wait may have run out as the attach finished: a volume
		// attached here by then is the mount's, unless the mount was
		// cancelled.
		if ctx.Err() != nil {
			return nil, v.giveUp(ctx, werr)
		}
		if a := v.settledHere(ctx); a == nil || !attachedHere(a.State) {
			return nil, v.giveUp(ctx, werr)
		}
	}

	res := &MountSnapshotResult{VolumeID: v.id, DeviceName: v.device, InstanceID: instanceID, Kept: opts.Keep}
	if opts.Keep {
		return res, nil
	}
	// EC2 may refuse it for a moment even now, as the instance's mapping of
	// the device catches up with the attach: it is tried again, as the
	// cleanup's is.
	var vol ec2types.Volume
	if err := v.keepSettingDeleteOnTermination(ctx, &vol); err != nil {
		res.DeleteOnTerminationErr = err
		return res, nil
	}
	res.DeleteOnTermination = true
	return res, nil
}

// createMountVolume makes the mount's volume and returns its id. The call
// runs on a context of its own, bounded by snapshotCreateCall, with a
// ClientToken: one cut off by a Ctrl-C or a deadline may still have made the
// volume, and its id is what cleans the volume up. When EC2's answer is lost
// (no reply, or a server fault), the call is made again with the same token,
// which EC2 answers with the volume the first call made, if it made one,
// rather than making a second.
func createMountVolume(ctx context.Context, c *ec2.Client, in *ec2.CreateVolumeInput) (string, error) {
	in.ClientToken = aws.String(newMountClientToken())
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		cctx, cancel := cleanupContext(ctx, snapshotCreateCall)
		out, cerr := c.CreateVolume(cctx, in)
		cancel()
		if cerr == nil {
			return aws.ToString(out.VolumeId), nil
		}
		if err = cerr; !outcomeUnknown(cerr) {
			return "", fmt.Errorf("create volume from %s: %w", aws.ToString(in.SnapshotId), cerr)
		}
	}
	snap := aws.ToString(in.SnapshotId)
	return "", leftBehind{fmt.Errorf("create volume from %s: %w. EC2 may have made the volume all the same, and spawn could not "+
		"learn its id: find it with `aws ec2 describe-volumes --filters Name=tag:spawn:from-snapshot,Values=%s` "+
		"and delete it, or run `spawn cleanup`", snap, err, snap)}
}

// newMountClientToken is a CreateVolume ClientToken: unique, at most 64
// ASCII characters.
func newMountClientToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read does not fail (Go 1.24+)
	return "spawn-mount-" + hex.EncodeToString(b)
}

// outcomeUnknown reports whether a call that failed with err may have acted
// all the same: EC2's answer never arrived (a timeout, a cancelled context,
// a broken connection), or it was a server fault. A refusal EC2 answered did
// not act.
func outcomeUnknown(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	return apiErr.ErrorFault() == smithy.FaultServer
}

// attachMayHaveStarted reports whether an AttachVolume that failed with err
// may have started the attach: its outcome is unknown, or EC2 says the volume
// is in use already (a retry that met its first attempt's attach).
func attachMayHaveStarted(err error) bool {
	return outcomeUnknown(err) || apiErrorCode(err) == "VolumeInUse"
}

// apiErrorCode is err's API error code, "" when it has none.
func apiErrorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

// mountVolume is the volume a snapshot mount made, and what it knows of it.
type mountVolume struct {
	c        *ec2.Client
	id       string
	instance string
	device   string // the device it was attached as ("" before the attach)
	keep     bool
	// seen: DescribeVolumes has listed the volume. Until it has, a volume
	// EC2 does not list is one not listed yet, not one that is gone:
	// DescribeVolumes is eventually consistent, and a volume just created
	// may not be in it at first.
	seen bool
	// deleteAsked: DeleteVolume was called for the volume, whatever came of
	// it. A volume not listed after that is gone.
	deleteAsked bool
}

func (v *mountVolume) input() *ec2.DescribeVolumesInput {
	return &ec2.DescribeVolumesInput{VolumeIds: []string{v.id}}
}

// cleanupContext is a context for cleaning up after a failure: not cancelled
// with ctx, which may be what failed, and bounded by d on snapshotClock.
func cleanupContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return snapshotClock.WithTimeout(context.WithoutCancel(ctx), d)
}

// describe is the volume now. One EC2 does not list is deleted once it has
// been seen, or deleted here; until then its state is "", not listed yet.
func (v *mountVolume) describe(ctx context.Context) (ec2types.Volume, error) {
	out, err := v.c.DescribeVolumes(ctx, v.input())
	if err != nil {
		if isVolumeNotFound(err) {
			return v.unlisted(), nil
		}
		return ec2types.Volume{}, err
	}
	if len(out.Volumes) == 0 {
		return v.unlisted(), nil
	}
	v.seen = true
	return out.Volumes[0], nil
}

// unlisted is the volume when DescribeVolumes does not list it.
func (v *mountVolume) unlisted() ec2types.Volume {
	if v.seen || v.deleteAsked {
		return ec2types.Volume{VolumeId: aws.String(v.id), State: ec2types.VolumeStateDeleted}
	}
	return ec2types.Volume{VolumeId: aws.String(v.id)}
}

// becameAvailable is the availability waiter's Retryable: the SDK's rule
// (available ends the wait, deleted fails it), except that a volume not
// listed yet is waited for, and one in error fails the wait.
func (v *mountVolume) becameAvailable(_ context.Context, _ *ec2.DescribeVolumesInput, out *ec2.DescribeVolumesOutput, err error) (bool, error) {
	if err != nil {
		if isVolumeNotFound(err) && !v.seen {
			return true, nil
		}
		return false, err
	}
	if out == nil || len(out.Volumes) == 0 {
		if v.seen {
			return false, fmt.Errorf("volume %s is gone", v.id)
		}
		return true, nil
	}
	v.seen = true
	switch st := out.Volumes[0].State; st {
	case ec2types.VolumeStateAvailable:
		return false, nil
	case ec2types.VolumeStateDeleting, ec2types.VolumeStateDeleted, ec2types.VolumeStateError:
		return false, fmt.Errorf("volume %s is %s", v.id, st)
	}
	return true, nil
}

// attachedHere reports whether an attachment in state s is attached: EC2's
// "busy" is an attached volume whose device is in use (mounted, say), and is
// as attached as "attached".
func attachedHere(s ec2types.VolumeAttachmentState) bool {
	return s == ec2types.VolumeAttachmentStateAttached || s == ec2types.VolumeAttachmentStateBusy
}

// attachment is vol's attachment to the mount's instance, attaching or
// attached (busy included); nil if it has none.
func (v *mountVolume) attachment(vol ec2types.Volume) *ec2types.VolumeAttachment {
	for i, a := range vol.Attachments {
		if aws.ToString(a.InstanceId) != v.instance {
			continue
		}
		if a.State == ec2types.VolumeAttachmentStateAttaching || attachedHere(a.State) {
			if d := aws.ToString(a.Device); d != "" {
				v.device = d
			}
			return &vol.Attachments[i]
		}
	}
	return nil
}

// attachmentAppears looks, on a cleanup context, for the volume's attachment
// to the instance, for up to snapshotAttachLook: a describe may not show an
// attach that has started at first. Nil if none appeared.
func (v *mountVolume) attachmentAppears(ctx context.Context) *ec2types.VolumeAttachment {
	cctx, cancel := cleanupContext(ctx, snapshotAttachLook)
	defer cancel()
	delay := snapshotPollDelays[0]
	for {
		if vol, err := v.describe(cctx); err == nil {
			if a := v.attachment(vol); a != nil {
				return a
			}
		}
		if !snapshotClock.Sleep(cctx, delay) {
			return nil
		}
		if delay *= 2; delay > snapshotPollDelays[1] {
			delay = snapshotPollDelays[1]
		}
	}
}

// settledHere is the volume's attachment to the instance once the volume has
// settled (settle); nil if it has none.
func (v *mountVolume) settledHere(ctx context.Context) *ec2types.VolumeAttachment {
	sctx, cancel := cleanupContext(ctx, snapshotSettleWait)
	defer cancel()
	vol, err := v.settle(sctx)
	if err != nil {
		return nil
	}
	return v.attachment(vol)
}

// settle polls the volume until it has stopped creating, and its attachment
// to the instance has stopped attaching or detaching, or ctx is done. It
// returns the volume as last seen, and why it could not settle.
func (v *mountVolume) settle(ctx context.Context) (ec2types.Volume, error) {
	delay := snapshotPollDelays[0]
	var last ec2types.Volume
	for {
		vol, err := v.describe(ctx)
		if err != nil {
			return last, err
		}
		if last = vol; v.settled(vol) {
			return vol, nil
		}
		if !snapshotClock.Sleep(ctx, delay) {
			return vol, fmt.Errorf("volume %s is still %s: %w", v.id, v.stateOf(vol), ctx.Err())
		}
		if delay *= 2; delay > snapshotPollDelays[1] {
			delay = snapshotPollDelays[1]
		}
	}
}

func (v *mountVolume) settled(vol ec2types.Volume) bool {
	if vol.State == ec2types.VolumeStateCreating || vol.State == "" {
		return false
	}
	// Attaching and detaching are on their way; attached and busy
	// (attachedHere) are settled.
	for _, a := range vol.Attachments {
		if aws.ToString(a.InstanceId) == v.instance &&
			(a.State == ec2types.VolumeAttachmentStateAttaching || a.State == ec2types.VolumeAttachmentStateDetaching) {
			return false
		}
	}
	return true
}

// stateOf is vol's state for a message, its attachment's when it has one.
func (v *mountVolume) stateOf(vol ec2types.Volume) string {
	for _, a := range vol.Attachments {
		if aws.ToString(a.InstanceId) == v.instance {
			return fmt.Sprintf("%s (%s to %s)", vol.State, a.State, v.instance)
		}
	}
	if vol.State == "" {
		return "not listed by EC2 yet"
	}
	return string(vol.State)
}

// setDeleteOnTermination sets the volume, attached to the instance as
// v.device, to be deleted when the instance terminates. On a cleanup
// context: it is what keeps the volume from outliving the instance, so it is
// not skipped because the mount was cancelled.
func (v *mountVolume) setDeleteOnTermination(ctx context.Context) error {
	cctx, cancel := cleanupContext(ctx, snapshotCleanupCall)
	defer cancel()
	if _, err := v.c.ModifyInstanceAttribute(cctx, &ec2.ModifyInstanceAttributeInput{
		InstanceId: aws.String(v.instance),
		BlockDeviceMappings: []ec2types.InstanceBlockDeviceMappingSpecification{{
			DeviceName: aws.String(v.device),
			Ebs: &ec2types.EbsInstanceBlockDeviceSpecification{
				DeleteOnTermination: aws.Bool(true),
				VolumeId:            aws.String(v.id),
			},
		}},
	}); err != nil {
		return fmt.Errorf("set DeleteOnTermination on %s (%s) of %s: %w", v.id, v.device, v.instance, err)
	}
	return nil
}

// giveUp is err, once the volume has been dealt with after the mount failed
// (spawn#1686), and saying how: once it has settled, a volume attached here
// is set to be deleted with the instance, and any other is deleted, unless
// kept. What cannot be done is said plainly, with the command that does it.
func (v *mountVolume) giveUp(ctx context.Context, err error) error {
	sctx, cancel := cleanupContext(ctx, snapshotSettleWait)
	defer cancel()
	vol, serr := v.settle(sctx)
	if serr != nil {
		// What it is now, on a context of its own: the settle's may be spent.
		cctx, ccancel := cleanupContext(ctx, snapshotCleanupCall)
		if now, err := v.describe(cctx); err == nil {
			vol = now
		}
		ccancel()
	}
	if gone(vol) {
		return fmt.Errorf("%w (volume %s is gone)", err, v.id)
	}
	if a := v.attachment(vol); a != nil {
		if v.keep {
			return fmt.Errorf("%w (volume %s is attached to %s as %s and kept, as --keep asked)", err, v.id, v.instance, v.device)
		}
		if derr := v.dieWithInstance(ctx, err, &vol); derr != nil {
			return derr
		}
		// The attach failed as it was waited for: the volume is deleted
		// below, if it is still there.
		if gone(vol) {
			return fmt.Errorf("%w (volume %s is gone)", err, v.id)
		}
	}
	if v.keep {
		return fmt.Errorf("%w (volume %s is kept, as --keep asked: delete it with `aws ec2 delete-volume --volume-id %s` if you don't need it)",
			err, v.id, v.id)
	}
	derr := v.deleteVolume(ctx)
	if derr == nil {
		return fmt.Errorf("%w (volume %s was deleted again)", err, v.id)
	}
	// EC2 may refuse a volume that has not settled: one still creating
	// (IncorrectState), one attached here after all (VolumeInUse: an attach
	// the describes did not show), or one never seen listed, which EC2 may
	// not know yet anywhere (InvalidVolume.NotFound). Within one more
	// snapshotSettleWait, it is settled again and dealt with as it then is:
	// attached here, it is set to die with the instance; gone, it is gone;
	// otherwise the delete is tried again.
	rctx, rcancel := cleanupContext(ctx, snapshotSettleWait)
	defer rcancel()
	delay := snapshotPollDelays[0]
	for v.deleteMayYetSucceed(derr) {
		now, nerr := v.settle(rctx)
		if now.State != "" || vol.State == "" {
			vol = now
		}
		if gone(now) {
			return fmt.Errorf("%w (volume %s is gone)", err, v.id)
		}
		if v.attachment(now) != nil {
			if derr := v.dieWithInstance(ctx, err, &now); derr != nil {
				return derr
			}
			if vol = now; gone(now) {
				return fmt.Errorf("%w (volume %s is gone)", err, v.id)
			}
		}
		if nerr != nil || !pause(rctx, &delay) {
			if nerr != nil {
				serr = nerr
			}
			break
		}
		if derr = v.deleteVolume(ctx); derr == nil {
			return fmt.Errorf("%w (volume %s was deleted again)", err, v.id)
		}
	}
	why := derr.Error()
	if serr != nil {
		why = serr.Error() + "; " + why
	}
	return leftBehind{fmt.Errorf("%w; volume %s is left behind, %s, and spawn could not delete it (%s): delete it with "+
		"`aws ec2 delete-volume --volume-id %s` once it is available, or run `spawn cleanup`",
		err, v.id, v.stateOf(vol), why, v.id)}
}

// gone reports whether vol is deleted, or being deleted.
func gone(vol ec2types.Volume) bool {
	return vol.State == ec2types.VolumeStateDeleted || vol.State == ec2types.VolumeStateDeleting
}

// deleteVolume asks EC2 to delete the volume, on a cleanup context.
// deleteAsked is set only when EC2 took the request: after a refusal (a
// volume still creating, say), a describe that lags is not read as the
// volume being gone.
func (v *mountVolume) deleteVolume(ctx context.Context) error {
	dctx, cancel := cleanupContext(ctx, snapshotCleanupCall)
	defer cancel()
	_, err := v.c.DeleteVolume(dctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(v.id)})
	if err == nil {
		v.deleteAsked = true
	}
	return err
}

// deleteMayYetSucceed reports whether a DeleteVolume refused with err may
// succeed once the volume has settled.
func (v *mountVolume) deleteMayYetSucceed(err error) bool {
	switch apiErrorCode(err) {
	case "VolumeInUse", "IncorrectState":
		return true
	case "InvalidVolume.NotFound":
		return !v.seen
	}
	return false
}

// pause waits *delay, then doubles it up to snapshotPollDelays[1]; false if
// ctx is done first.
func pause(ctx context.Context, delay *time.Duration) bool {
	if !snapshotClock.Sleep(ctx, *delay) {
		return false
	}
	if *delay *= 2; *delay > snapshotPollDelays[1] {
		*delay = snapshotPollDelays[1]
	}
	return true
}

// errNotAttachedHere is keepSettingDeleteOnTermination's error when the
// volume's attachment to the instance is gone (the attach failed).
var errNotAttachedHere = errors.New("the volume is no longer attached to this instance")

// keepSettingDeleteOnTermination sets the volume, attached (or attaching)
// to the instance, to be deleted when the instance terminates.
//
// EC2 may refuse that while the attach is in progress, or just after it, as
// the instance's mapping of the device catches up. So within one
// snapshotSettleWait, on a context of its own (a Ctrl-C does not stop it),
// it is tried again with backoff, the volume described between tries, until
// EC2 takes it or refuses the caller (no permission), which is not asked
// again. *vol is the volume as last described (unchanged if it never was).
// If the attachment is gone meanwhile, it is errNotAttachedHere.
func (v *mountVolume) keepSettingDeleteOnTermination(ctx context.Context, vol *ec2types.Volume) error {
	wctx, cancel := cleanupContext(ctx, snapshotSettleWait)
	defer cancel()
	delay := snapshotPollDelays[0]
	merr := v.setDeleteOnTermination(ctx)
	for merr != nil && !callerRefused(merr) && pause(wctx, &delay) {
		if now, derr := v.describe(wctx); derr == nil {
			if *vol = now; gone(now) || v.attachment(now) == nil {
				return fmt.Errorf("set DeleteOnTermination on %s: %w", v.id, errNotAttachedHere)
			}
		}
		merr = v.setDeleteOnTermination(ctx)
	}
	return merr
}

// dieWithInstance is err once the volume, attached (or attaching) to the
// instance as *vol says, is set to be deleted when the instance terminates
// (keepSettingDeleteOnTermination). If that cannot be done, the volume is
// left behind, and the error says how to remove it.
//
// If the attachment is gone meanwhile (the attach failed), dieWithInstance
// is nil, having set nothing, and *vol is the volume as last seen: it is
// giveUp's to delete.
func (v *mountVolume) dieWithInstance(ctx context.Context, err error, vol *ec2types.Volume) error {
	merr := v.keepSettingDeleteOnTermination(ctx, vol)
	if errors.Is(merr, errNotAttachedHere) {
		return nil
	}
	if merr != nil {
		return leftBehind{fmt.Errorf("%w; volume %s is %s as %s, and setting it to be deleted with the instance failed (%v): "+
			"once the instance is gone, `spawn cleanup` deletes it, or run `aws ec2 modify-instance-attribute "+
			"--instance-id %s --block-device-mappings '[{\"DeviceName\":\"%s\",\"Ebs\":{\"DeleteOnTermination\":true}}]'`",
			err, v.id, v.stateOf(*vol), v.device, merr, v.instance, v.device)}
	}
	return fmt.Errorf("%w (volume %s is attached to %s as %s, and set to be deleted when the instance terminates)",
		err, v.id, v.instance, v.device)
}

// callerRefused reports whether EC2 refused a call because of who made it
// (no permission): asking again changes nothing.
func callerRefused(err error) bool {
	switch apiErrorCode(err) {
	case "UnauthorizedOperation", "AccessDenied", "AccessDeniedException":
		return true
	}
	return false
}

// volumeAttachedTo is a VolumeInUse waiter's Retryable that waits for the
// volume's attachment to instanceID to be attached, or busy (attachedHere).
// A volume that is gone or failed ends the wait with an error, as does one
// whose attachment, once seen, is gone again (the attach failed).
func volumeAttachedTo(instanceID string) func(context.Context, *ec2.DescribeVolumesInput, *ec2.DescribeVolumesOutput, error) (bool, error) {
	seen := false
	return func(_ context.Context, _ *ec2.DescribeVolumesInput, out *ec2.DescribeVolumesOutput, err error) (bool, error) {
		if err != nil {
			return false, err
		}
		if out == nil {
			return true, nil
		}
		for _, v := range out.Volumes {
			switch v.State {
			case ec2types.VolumeStateDeleting, ec2types.VolumeStateDeleted, ec2types.VolumeStateError:
				return false, fmt.Errorf("volume %s is %s", aws.ToString(v.VolumeId), v.State)
			}
			here := false
			for _, a := range v.Attachments {
				if aws.ToString(a.InstanceId) != instanceID {
					continue
				}
				here = true
				if attachedHere(a.State) {
					return false, nil
				}
			}
			if here {
				seen = true
			} else if seen && v.State == ec2types.VolumeStateAvailable {
				return false, fmt.Errorf("volume %s is available again: the attach to %s failed", aws.ToString(v.VolumeId), instanceID)
			}
		}
		return true, nil
	}
}

// freeDeviceName returns an EC2 device name (/dev/sdf … /dev/sdp) not already
// mapped on the instance, so a new attach doesn't collide with the root or an
// existing data volume.
func freeDeviceName(ctx context.Context, ec2Client *ec2.Client, instanceID string) (string, error) {
	desc, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{instanceID}})
	if err != nil {
		return "", fmt.Errorf("describe self %s: %w", instanceID, err)
	}
	used := map[string]bool{}
	for _, r := range desc.Reservations {
		for _, inst := range r.Instances {
			for _, bdm := range inst.BlockDeviceMappings {
				used[aws.ToString(bdm.DeviceName)] = true
			}
		}
	}
	dev := pickFreeDevice(used)
	if dev == "" {
		return "", fmt.Errorf("no free device name available on %s (/dev/sdf../dev/sdp all in use)", instanceID)
	}
	return dev, nil
}

// pickFreeDevice returns the first /dev/sd[f-p] device not present in `used`
// (checking the /dev/xvd alias too), or "" if all are taken. Pure, for testing.
func pickFreeDevice(used map[string]bool) string {
	for c := byte('f'); c <= 'p'; c++ {
		dev := "/dev/sd" + string(rune(c))
		if !used[dev] && !used["/dev/xvd"+string(rune(c))] {
			return dev
		}
	}
	return ""
}
