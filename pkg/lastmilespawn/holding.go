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
	if why := d.held(r); why != "" {
		return footprint.Resource{}, fmt.Errorf("held: %s", why)
	}
	return d.Deleter.Describe(ctx, r)
}

// held is why r's scope is held now, or "".
func (d HoldingDeleter) held(r footprint.Resource) string {
	if d.Held == nil {
		return ""
	}
	scope := r.Region
	for _, res := range d.Residue {
		if res.ARN == r.ARN {
			scope = fs.RegionGlobal
			break
		}
	}
	return d.Held()[scope]
}

// CanDelete fails, as held, for a resource of a held scope, as Describe
// does; otherwise it is the inner Deleter's (footprint.CanDelete: an inner
// Deleter that is no footprint.Prober cannot tell).
func (d HoldingDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	if why := d.held(r); why != "" {
		return fmt.Errorf("held: %s", why)
	}
	return footprint.CanDelete(ctx, d.Deleter, r)
}
