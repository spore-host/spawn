package lastmilespawn

import (
	"context"
	"fmt"

	"github.com/spore-host/libs/footprint"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// HoldingDeleter is the last mile's Deleter, whose re-check fails for what a
// footprint gap holds (spawn#1689): the residue, which lastmile plans under
// the global scope, once Held names the global scope; and a resource of a
// held scope. lastmile (libs) has no hold of its own, and an action whose
// re-check fails is a warning, never a would-do.
type HoldingDeleter struct {
	footprint.Deleter
	// Held returns the scopes held now, each with why; nil when nothing is
	// known to be held (the footprint is not read yet).
	Held func() map[string]string
	// Residue are the resources lastmile plans under the global scope.
	Residue []footprint.Resource
}

// Describe fails, as held, for a resource of a held scope; otherwise it is
// the inner Deleter's.
func (d HoldingDeleter) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	scope := r.Region
	for _, res := range d.Residue {
		if res.ARN == r.ARN {
			scope = fs.RegionGlobal
			break
		}
	}
	if d.Held != nil {
		if why := d.Held()[scope]; why != "" {
			return footprint.Resource{}, fmt.Errorf("held: %s", why)
		}
	}
	return d.Deleter.Describe(ctx, r)
}
