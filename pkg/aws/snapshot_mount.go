package aws

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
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
}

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
	lifecyclemark.Mark(ctx, c.cfg, idDoc.Region) // before the volume (spawn#1654)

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

// snapshotMountWait bounds each wait on the volume.
const snapshotMountWait = 5 * time.Minute

// snapshotAttachDelays are the attach wait's min and max poll delays; a var
// so a test need not wait.
var snapshotAttachDelays = [2]time.Duration{2 * time.Second, 15 * time.Second}

// attachSnapshot creates the volume from snapshotID in az, tagged tags,
// attaches it to instanceID and, unless opts.Keep, sets it
// DeleteOnTermination.
func attachSnapshot(ctx context.Context, ec2Client *ec2.Client, snapshotID, instanceID, az string,
	tags []ec2types.Tag, opts SnapshotMountOptions) (*MountSnapshotResult, error) {
	// Create the volume from the snapshot, in this instance's AZ.
	cv, err := ec2Client.CreateVolume(ctx, &ec2.CreateVolumeInput{
		SnapshotId:        aws.String(snapshotID),
		AvailabilityZone:  aws.String(az),
		VolumeType:        ec2types.VolumeTypeGp3,
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeVolume, Tags: tags}},
	})
	if err != nil {
		return nil, fmt.Errorf("create volume from %s: %w", snapshotID, err)
	}
	volumeID := aws.ToString(cv.VolumeId)

	// Until it is attached the volume is nobody's: one this command made but
	// could not attach is deleted again, not left to bill.
	unattached := func(err error) error {
		if opts.Keep {
			return fmt.Errorf("%w (volume %s is kept, as --keep asked: delete it with `aws ec2 delete-volume --volume-id %s` if you don't need it)",
				err, volumeID, volumeID)
		}
		if _, derr := ec2Client.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(volumeID)}); derr != nil {
			return fmt.Errorf("%w; volume %s is left behind and deleting it failed (%v): delete it with `aws ec2 delete-volume --volume-id %s`, "+
				"or run `spawn cleanup`", err, volumeID, derr, volumeID)
		}
		return fmt.Errorf("%w (volume %s was deleted again)", err, volumeID)
	}

	// Wait until the volume is available before attaching.
	availWaiter := ec2.NewVolumeAvailableWaiter(ec2Client)
	if err := availWaiter.Wait(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{volumeID}}, snapshotMountWait); err != nil {
		return nil, unattached(fmt.Errorf("volume %s never became available: %w", volumeID, err))
	}

	// Pick a free device name not already in use on this instance.
	device, err := freeDeviceName(ctx, ec2Client, instanceID)
	if err != nil {
		return nil, unattached(err)
	}

	if _, err := ec2Client.AttachVolume(ctx, &ec2.AttachVolumeInput{
		VolumeId:   aws.String(volumeID),
		InstanceId: aws.String(instanceID),
		Device:     aws.String(device),
	}); err != nil {
		return nil, unattached(fmt.Errorf("attach volume %s to %s: %w", volumeID, instanceID, err))
	}

	// Wait until the attachment is complete, not only until the volume is
	// in use (it is from the moment the attach starts): DeleteOnTermination
	// is set on the instance's mapping of the device, which an attach still
	// in progress may not have yet.
	attachedWaiter := ec2.NewVolumeInUseWaiter(ec2Client, func(o *ec2.VolumeInUseWaiterOptions) {
		o.MinDelay, o.MaxDelay = snapshotAttachDelays[0], snapshotAttachDelays[1]
		o.Retryable = volumeAttachedTo(instanceID)
	})
	if err := attachedWaiter.Wait(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{volumeID}}, snapshotMountWait); err != nil {
		return nil, fmt.Errorf("volume %s never attached to %s: %w (it may still be attaching; if it is not, detach and delete it, "+
			"or run `spawn cleanup`)", volumeID, instanceID, err)
	}

	res := &MountSnapshotResult{VolumeID: volumeID, DeviceName: device, InstanceID: instanceID, Kept: opts.Keep}
	if opts.Keep {
		return res, nil
	}
	if _, err := ec2Client.ModifyInstanceAttribute(ctx, &ec2.ModifyInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		BlockDeviceMappings: []ec2types.InstanceBlockDeviceMappingSpecification{{
			DeviceName: aws.String(device),
			Ebs: &ec2types.EbsInstanceBlockDeviceSpecification{
				DeleteOnTermination: aws.Bool(true),
				VolumeId:            aws.String(volumeID),
			},
		}},
	}); err != nil {
		res.DeleteOnTerminationErr = fmt.Errorf("set DeleteOnTermination on %s (%s) of %s: %w", volumeID, device, instanceID, err)
		return res, nil
	}
	res.DeleteOnTermination = true
	return res, nil
}

// volumeAttachedTo is a VolumeInUse waiter's Retryable that waits for the
// volume's attachment to instanceID to be attached. A volume that is gone or
// failed ends the wait with an error.
func volumeAttachedTo(instanceID string) func(context.Context, *ec2.DescribeVolumesInput, *ec2.DescribeVolumesOutput, error) (bool, error) {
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
			for _, a := range v.Attachments {
				if aws.ToString(a.InstanceId) == instanceID && a.State == ec2types.VolumeAttachmentStateAttached {
					return false, nil
				}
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
