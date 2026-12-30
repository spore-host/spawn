package reaperdeploy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// ResidueMarker is the lifecycle calls `spawn reaper teardown` makes on
// spawn's residue marker (spore-host/libs#118): the item a self-hosted
// reaper's committed self-removal writes in the control table, naming the
// teardown residue it leaves (TeardownInvokeRoleARN and the region's
// TeardownScheduleGroupARN), so that no tool closes that table while the
// residue is left. A *lifecycle.Client satisfies it.
type ResidueMarker interface {
	GetResidue(ctx context.Context, tool tags.Tool) (lifecycle.Residue, bool, error)
	ClearResidueIfUnchanged(ctx context.Context, r lifecycle.Residue) error
}

// NewResidueMarker is the lifecycle client for the residue marker, over
// cfg's credentials (NewLeaseReader's).
func NewResidueMarker(cfg awssdk.Config) (ResidueMarker, error) {
	return lifecycle.New(lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			c := cfg.Copy()
			c.Region = region
			return dynamodb.NewFromConfig(c), nil
		},
		ControlRegion: lifecyclemark.ControlRegion,
		Owner:         "spawn-reaper-teardown",
	})
}

// ResidueRemovedBy reports whether a teardown of the reaper in region
// removes everything marker r names: the teardown invoke role, and the
// teardown schedule group of that region. A marker naming another
// region's group (a reaper self-removed there too) is kept for that
// region's teardown, or for spawn's last mile. The second value names what
// it does not remove.
func ResidueRemovedBy(r lifecycle.Residue, account, region string) (bool, string) {
	covered := map[string]bool{
		TeardownInvokeRoleARN(account):            true,
		TeardownScheduleGroupARN(region, account): true,
	}
	var left []string
	for _, res := range r.Resources {
		if !covered[res] {
			left = append(left, res)
		}
	}
	return len(left) == 0, strings.Join(left, ", ")
}

// ClearResidueAfterTeardown clears spawn's residue marker r, read before a
// teardown of the reaper in region that removed everything it set out to,
// once that teardown removes everything r names (ResidueRemovedBy). It
// clears only the marker as read: one written again since (by a reaper's
// self-removal) is left (lifecycle.ErrChanged). It returns what it did, for
// the teardown's list, or why it left the marker.
func ClearResidueAfterTeardown(ctx context.Context, m ResidueMarker, r lifecycle.Residue, account, region string) (string, error) {
	key := lifecycle.ResidueKey(tags.ToolSpawn)
	if ok, left := ResidueRemovedBy(r, account, region); !ok {
		return fmt.Sprintf("kept residue marker %s: it also names %s, which a teardown in %s does not remove", key, left, region), nil
	}
	err := m.ClearResidueIfUnchanged(ctx, r)
	switch {
	case errors.Is(err, lifecycle.ErrChanged):
		return fmt.Sprintf("kept residue marker %s: it was written again during the teardown", key), nil
	case err != nil:
		return "", fmt.Errorf("clear residue marker %s: %w", key, err)
	}
	return "residue marker " + key, nil
}
