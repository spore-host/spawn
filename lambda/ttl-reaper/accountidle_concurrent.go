package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/spore-host/calque/pkg/calquefootprint"
)

// The account-idle sweep's reads, made at once (spawn#1839).
//
// Each due scope is re-checked after its claim by reading every activity
// signal again (accountVerdict): spawn's in each judged region and each
// enabled region, and calque's footprint in every enabled region. Read one
// region after another, that was about 170 calls a re-check in an account
// with 17 enabled regions of which 8 are judged, whatever the scope held: a
// run that judged 8 regions took 10m39s of the invocation's 900 s, about
// 50 s a region. Those reads are now made region by region at once, at most
// readConcurrency at a time, and what each says is applied in the order it
// always was, so a verdict is the same, in the same words and order.
//
// Only reads. Every write (an observation, a claim, a heartbeat, a release,
// a finish) and every delete is made where it was, one after another, and
// the plans run as before; nothing read at once writes anything shared but
// its own slot of a slice, which is read after every read has returned.

// readConcurrency bounds the sweep's reads in flight at once, each one
// region's: 17 regions are read in three rounds. Eight, not every region at
// once, because a region's pool-worker read lists every live instance there,
// and the Lambda has 256 MB. A test sets it to 1 to read one region after
// another, as the sweep did before.
var readConcurrency = 8

// eachRead calls read(i) for each i in [0, n), at most readConcurrency at
// once, and returns when every call has returned. read writes only what is
// its own (i's slot). It never skips a call: a read the context has ended
// (the invocation's deadline) fails, each with its own region, and a read
// not made would say nothing, which the verdict takes for idle.
func eachRead(n int, read func(i int)) {
	sem := make(chan struct{}, readConcurrency)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			read(i)
		})
	}
	wg.Wait()
}

// calqueInventory is calquefootprint.Inventory with each region read at once
// (spawn#1839): Collect, then Classify with the default grace, as Inventory
// is, but Collect's listings made in one Collect for IAM, one for each
// region and one for the buckets (the reaper names none), at most
// readConcurrency at a time, and merged in the order one Collect makes them
// (mergeCalqueSnapshot). The same calls, so the same footprint, in the time
// of the slowest reads rather than the sum of them: Inventory reads every
// enabled region one after the other, about 100 calls in an account with
// 17, and the sweep reads it on every re-check.
//
// Only the first Collect is given calque's IAM; the others are given one
// that lists nothing (noIAM), so IAM is read once. A listing that fails is
// Incomplete, and a warning, as in Collect; a region the context has ended
// is one.
func calqueInventory(ctx context.Context, c calquefootprint.Clients, o calquefootprint.Options, now time.Time) (*calquefootprint.Footprint, error) {
	// parts[0] is IAM's, parts[i] for 1 <= i <= len(o.Regions) region i-1's,
	// and the last the buckets', when there are any.
	n := len(o.Regions) + 1
	if len(o.Buckets) > 0 {
		n++
	}
	parts := make([]*calquefootprint.Snapshot, n)
	errs := make([]error, n)
	regional := c
	regional.IAM = noIAM{}
	eachRead(n, func(i int) {
		po, pc := o, regional
		switch {
		case i == 0:
			po.Regions, po.Buckets, pc = nil, nil, c
		case i <= len(o.Regions):
			po.Regions, po.Buckets = []string{o.Regions[i-1]}, nil
		default:
			po.Regions = nil
		}
		parts[i], errs[i] = calquefootprint.Collect(ctx, pc, po)
	})
	// Collect fails only on bad Options, the same for every part.
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	s := &calquefootprint.Snapshot{Account: o.Account, Partition: o.Partition, Regions: append([]string(nil), o.Regions...),
		AllRegions: o.AllRegions, Incomplete: map[string]bool{}}
	for _, p := range parts {
		mergeCalqueSnapshot(s, p)
	}
	return calquefootprint.Classify(s, now, calquefootprint.Grace), nil
}

// mergeCalqueSnapshot appends what p listed to s, as one Collect appends
// each listing to its Snapshot. A test holds it to every field Snapshot has.
func mergeCalqueSnapshot(s, p *calquefootprint.Snapshot) {
	s.Roles = append(s.Roles, p.Roles...)
	s.Profiles = append(s.Profiles, p.Profiles...)
	s.Queues = append(s.Queues, p.Queues...)
	s.SecurityGroups = append(s.SecurityGroups, p.SecurityGroups...)
	s.Images = append(s.Images, p.Images...)
	s.Snapshots = append(s.Snapshots, p.Snapshots...)
	s.Instances = append(s.Instances, p.Instances...)
	s.Objects = append(s.Objects, p.Objects...)
	for k, v := range p.Incomplete {
		if v {
			s.Incomplete[k] = true
		}
	}
	s.Warnings = append(s.Warnings, p.Warnings...)
}

// errNoIAM is what noIAM answers a call Collect makes only for a role or an
// instance profile it listed, which noIAM never lists, and every delete.
var errNoIAM = errors.New("calqueInventory: IAM is read by its own Collect, not a region's")

// noIAM is calque's IAM for a region's Collect in calqueInventory: no role
// and no instance profile. Any other call fails (errNoIAM), so a listing
// Collect might one day make through it is Incomplete, and calque active,
// never empty.
type noIAM struct{}

func (noIAM) ListRoles(context.Context, *iam.ListRolesInput, ...func(*iam.Options)) (*iam.ListRolesOutput, error) {
	return &iam.ListRolesOutput{}, nil
}

func (noIAM) ListInstanceProfiles(context.Context, *iam.ListInstanceProfilesInput, ...func(*iam.Options)) (*iam.ListInstanceProfilesOutput, error) {
	return &iam.ListInstanceProfilesOutput{}, nil
}

func (noIAM) GetRole(context.Context, *iam.GetRoleInput, ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	return nil, errNoIAM
}

func (noIAM) ListRolePolicies(context.Context, *iam.ListRolePoliciesInput, ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error) {
	return nil, errNoIAM
}

func (noIAM) GetRolePolicy(context.Context, *iam.GetRolePolicyInput, ...func(*iam.Options)) (*iam.GetRolePolicyOutput, error) {
	return nil, errNoIAM
}

func (noIAM) ListAttachedRolePolicies(context.Context, *iam.ListAttachedRolePoliciesInput, ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	return nil, errNoIAM
}

func (noIAM) GetInstanceProfile(context.Context, *iam.GetInstanceProfileInput, ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error) {
	return nil, errNoIAM
}

func (noIAM) ListInstanceProfilesForRole(context.Context, *iam.ListInstanceProfilesForRoleInput, ...func(*iam.Options)) (*iam.ListInstanceProfilesForRoleOutput, error) {
	return nil, errNoIAM
}

func (noIAM) DeleteRolePolicy(context.Context, *iam.DeleteRolePolicyInput, ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error) {
	return nil, errNoIAM
}

func (noIAM) DetachRolePolicy(context.Context, *iam.DetachRolePolicyInput, ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	return nil, errNoIAM
}

func (noIAM) RemoveRoleFromInstanceProfile(context.Context, *iam.RemoveRoleFromInstanceProfileInput, ...func(*iam.Options)) (*iam.RemoveRoleFromInstanceProfileOutput, error) {
	return nil, errNoIAM
}

func (noIAM) DeleteInstanceProfile(context.Context, *iam.DeleteInstanceProfileInput, ...func(*iam.Options)) (*iam.DeleteInstanceProfileOutput, error) {
	return nil, errNoIAM
}

func (noIAM) DeleteRole(context.Context, *iam.DeleteRoleInput, ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	return nil, errNoIAM
}

// logMargin logs how long the account's sweep has run, since began, and
// how much of the invocation is left, by its context's deadline (spawn#1839):
// one line as calque's scope is judged, as every scope has been, at the
// start of each due scope's turn, and when the sweep ends. The self-hosted
// reaper's removal, on the global scope's turn, needs 140 s of it. remaining
// is none for a context with no deadline.
func logMargin(ctx context.Context, acct account, phase string, began time.Time) {
	left := "none"
	if dl, ok := ctx.Deadline(); ok {
		left = time.Until(dl).Round(time.Second).String()
	}
	log.Printf("account-idle: account=%s margin phase=%s elapsed=%s remaining=%s", acct.accountID, phase, time.Since(began).Round(time.Second), left)
}
