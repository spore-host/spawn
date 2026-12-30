package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	fsxtypes "github.com/aws/aws-sdk-go-v2/service/fsx/types"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/leasejudge"
)

// spawn#1830: spawn's lifecycle items in the regions a self-hosted reaper
// does not scan (REAPER_REGIONS). Its removal must not leave them, nor their
// tables, behind.

const (
	southSG = "arn:aws:ec2:ap-south-1:" + idleAcct + ":security-group/sg-0aaaaaaaaaaaaaaaa"
	eastSG  = "arn:aws:ec2:us-east-1:" + idleAcct + ":security-group/sg-0bbbbbbbbbbbbbbbb"
)

// regionTables gives w one lease table per region, as DynamoDB has, in
// place of the one table every region shares in newIdleWorld: a table
// closed in one region leaves the others. w.table is the control region's.
func (w *idleWorld) regionTables() func(region string) *lifecycletest.Fake {
	w.t.Helper()
	var mu sync.Mutex
	tables := map[string]*lifecycletest.Fake{}
	table := func(region string) *lifecycletest.Fake {
		mu.Lock()
		defer mu.Unlock()
		if tables[region] == nil {
			tables[region] = lifecycletest.New()
		}
		return tables[region]
	}
	lc, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(region string) (lifecycle.API, error) { return leaseTable{API: table(region), w: w}, nil },
		ControlRegion: leaseControlRegion, Owner: leaseOwner, Now: w.clock.Now,
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		w.t.Fatal(err)
	}
	w.lease, w.acct.lease, w.table = lc, lc, table(leaseControlRegion)
	return table
}

// regionalFootprint makes the footprint list only the regions it is asked
// for (and the account-wide rows), as pkg/aws's scan does, and records them.
func (w *idleWorld) regionalFootprint() *[][]string {
	asked := &[][]string{}
	w.acct.footprintFor = func(_ context.Context, regions []string, _ instancerole.References, now time.Time) idleFootprint {
		*asked = append(*asked, append([]string(nil), regions...))
		rep := footprint.NewReport(fs.Tool, idleAcct, now)
		for _, res := range w.report.Resources {
			if res.Region == fs.RegionGlobal || slices.Contains(regions, res.Region) {
				rep.Resources = append(rep.Resources, res)
			}
		}
		return idleFootprint{report: rep, gaps: w.gaps, deleter: w.deleter}
	}
	return asked
}

// A region spawn has marked, outside REAPER_REGIONS, is judged with the
// scanned ones: its footprint is read and its plan reported, and, as any
// scope, it holds the due scopes until it is due too, so that the removal
// is planned in a run that reported it. Before spawn#1830 the removal was
// planned as soon as us-east-1 and global were, and ap-south-1's item was
// never judged.
func TestSelfRemovalJudgesAMarkedRegionItDoesNotScan(t *testing.T) {
	w, f := selfWorld(t)
	w.ec2.regions = []string{"ap-south-1", "us-east-1", "us-west-2"}
	w.report.Resources = append(w.report.Resources, spawnRes(southSG, fs.TypeSecurityGroup, "ap-south-1", "spawn-mpi-south"))
	asked := w.regionalFootprint()
	w.markActive("us-east-1", lifecycle.ScopeGlobal)
	w.run()
	w.clock.add(12 * time.Hour)
	w.markActive("ap-south-1") // a launch there, 12 h later
	w.run()
	w.clock.add(13 * time.Hour) // us-east-1 and global due; ap-south-1 12 h short
	sum := w.run()
	if sum.AccountIdleHeld != 2 || sum.AccountIdleClaimed != 0 || sum.SelfRemovalPlanned != 0 {
		t.Fatalf("want us-east-1 and global held for ap-south-1: %+v\n%s", sum, w.logs.String())
	}
	wantLogs(t, w.logs.String(),
		"held until ap-south-1 are too",
		"account-idle: account="+idleAcct+" region=ap-south-1: spawn is marked in this region, which the reaper does not scan")

	w.clock.add(12 * time.Hour)
	sum = w.run()
	if sum.AccountIdleReported != 3 || sum.SelfRemovalPlanned != 1 || sum.SelfRemovalBlocked != 0 {
		t.Fatalf("once every scope is due: %+v\n%s", sum, w.logs.String())
	}
	if len(*asked) == 0 || !slices.Contains((*asked)[len(*asked)-1], "ap-south-1") {
		t.Errorf("the footprint was read for %v, want ap-south-1 among them", *asked)
	}
	wantLogs(t, w.logs.String(),
		"account-idle REPORT account="+idleAcct+" region=ap-south-1 outcome=would-delete type="+fs.TypeSecurityGroup+" name=spawn-mpi-south arn="+southSG,
		"account-idle REPORT account="+idleAcct+" region=ap-south-1 would_delete=1 kept=0")
	// us-west-2 is enabled and unscanned too, but never marked: not judged.
	if strings.Contains(w.logs.String(), "region=us-west-2") {
		t.Errorf("us-west-2, never marked, was judged:\n%s", w.logs.String())
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

// The live case of spawn#1830: a reaper in us-west-2 scanning us-west-2
// alone, with spawn marked in ap-south-1 and in us-east-1, next to global.
// In reap mode the unscanned regions are finished as a scanned one is: what
// spawn left there deleted, the item finished and the region's table closed;
// us-east-1's table stays, the control table of a self-hosted reaper's own
// account (spawn#1827). The removal is then planned.
func TestSelfHostedReapFinishesAMarkedRegionItDoesNotScan(t *testing.T) {
	w, f := selfReapWorld(t, accountIdleReap, accountIdleReport)
	w.r.regions = []string{"us-west-2"}
	w.r.self.region = "us-west-2"
	w.ec2.regions = []string{"ap-south-1", "us-east-1", "us-west-2"}
	table := w.regionTables()
	w.report.Resources = append(w.report.Resources,
		reapRes(southSG, fs.TypeSecurityGroup, "ap-south-1", "spawn-mpi-south", spawnTags(), fs.Facts{}),
		reapRes(eastSG, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-east", spawnTags(), fs.Facts{}))
	w.regionalFootprint()
	scopes := []string{"us-west-2", "ap-south-1", "us-east-1", lifecycle.ScopeGlobal}
	sum := w.due(scopes...)

	if sum.AccountIdleFinished != 4 || sum.AccountIdleFailed != 0 || sum.Errors != 0 || sum.SelfRemovalPlanned != 1 {
		t.Fatalf("want every scope finished and the removal planned: %+v\n%s", sum, w.logs.String())
	}
	for _, sc := range scopes {
		if w.exists(string(fs.Tool), sc) {
			t.Errorf("%s: the item is still there; want it finished", sc)
		}
	}
	for _, arn := range []string{southSG, eastSG} {
		if !slices.Contains(w.deleter.deleted, arn) {
			t.Errorf("%s was not deleted; deleted %v", arn, w.deleter.deleted)
		}
	}
	for region, closes := range map[string]int{"ap-south-1": 1, "us-west-2": 1, "us-east-1": 0} {
		if d := table(region).Deletions(); len(d) != closes {
			t.Errorf("%s: table deletions %+v, want %d", region, d, closes)
		}
	}
	wantLogs(t, w.logs.String(),
		"account-idle REAP account="+idleAcct+" region=ap-south-1 deleted=1 gone=0 kept=0 refused=0 skipped=0 failed=0 left_for_now=0 lease=finish",
		"account-idle: account="+idleAcct+" region=ap-south-1: finished: the lease item is deleted, and the lifecycle table in ap-south-1 with it",
		"account-idle: account="+idleAcct+" region=us-east-1: finished: the lease item is deleted; the lifecycle table in us-east-1 stays", "spawn#1827")
	if len(f.writes) != 0 {
		t.Fatalf("the reaper's own removal wrote %v", f.writes)
	}
}

// Activity in a marked region the reaper does not scan, that only that
// region's own signals see (an FSx being created there), counts as it does
// in a scanned region: at the verdict it keeps the region and global active,
// so the removal is not planned; once the region is claimed, it is seen at
// the re-check, which releases the claim with nothing deleted.
func TestActivityInAMarkedRegionItDoesNotScanCounts(t *testing.T) {
	creating := &idleFSx{fss: []fsxtypes.FileSystem{{FileSystemId: aws.String("fs-south"), Lifecycle: fsxtypes.FileSystemLifecycleCreating,
		Tags: []fsxtypes.Tag{{Key: aws.String("spawn:managed"), Value: aws.String("true")}}}}}
	world := func(t *testing.T) (*idleWorld, *bool) {
		w, _ := selfReapWorld(t, accountIdleReap, accountIdleReport)
		w.ec2.regions = []string{"ap-south-1", "us-east-1"}
		w.report.Resources = append(w.report.Resources,
			reapRes(southSG, fs.TypeSecurityGroup, "ap-south-1", "spawn-mpi-south", spawnTags(), fs.Facts{}))
		w.regionalFootprint()
		busy := new(bool)
		w.acct.fsxFor = func(region string) fsxAPI {
			if region == "ap-south-1" && *busy {
				return creating
			}
			return w.fsx
		}
		return w, busy
	}
	t.Run("at the verdict", func(t *testing.T) {
		w, busy := world(t)
		*busy = true
		sum := w.due("us-east-1", "ap-south-1", lifecycle.ScopeGlobal)
		if sum.SelfRemovalPlanned != 0 || slices.Contains(w.deleter.deleted, southSG) {
			t.Fatalf("planned, or deleted in ap-south-1, while an FSx is being created there: %+v\n%s", sum, w.logs.String())
		}
		wantLogs(t, w.logs.String(),
			"account-idle: account="+idleAcct+" region=ap-south-1: active: FSx fs-south is CREATING",
			"account-idle: account="+idleAcct+" region=global: active: ap-south-1: FSx fs-south is CREATING")
	})
	t.Run("at the re-check", func(t *testing.T) {
		w, busy := world(t)
		w.beforeClaim = func(key string) {
			if key == lifecycle.ItemKey(fs.Tool, "ap-south-1") {
				*busy = true
			}
		}
		sum := w.due("us-east-1", "ap-south-1", lifecycle.ScopeGlobal)
		if slices.Contains(w.deleter.deleted, southSG) || sum.SelfRemovalPlanned != 0 {
			t.Fatalf("ap-south-1 was reaped, or the removal planned, though an FSx started there after the claim: %+v\n%s", sum, w.logs.String())
		}
		if !w.exists(string(fs.Tool), "ap-south-1") {
			t.Error("ap-south-1's item is gone; want it released")
		}
		wantLogs(t, w.logs.String(), "account-idle: account="+idleAcct+" region=ap-south-1: active again after the claim (FSx fs-south is CREATING); released")
	})
}

// A region outside REAPER_REGIONS whose lease cannot be read counts as
// marked: the removal is held, saying so. The region is not judged, and the
// global scope is not held by it: the global plan is reported as before.
func TestSelfRemovalHeldForAnUnscannedRegionItCannotRead(t *testing.T) {
	w, f := selfWorld(t)
	w.ec2.regions = []string{"ap-south-1", "us-east-1", "us-west-2"}
	w.unreadable["ap-south-1"] = true
	sum := w.due("us-east-1", lifecycle.ScopeGlobal)
	if sum.SelfRemovalPlanned != 0 || sum.SelfRemovalBlocked != 1 || sum.AccountIdleReported != 2 || sum.AccountIdleHeldUnmarked != 0 {
		t.Fatalf("want both scopes reported and the removal held: %+v\n%s", sum, w.logs.String())
	}
	wantLogs(t, w.logs.String(), "reaper-selfremoval: account="+idleAcct+": not planned: spawn's lease could not be read in ap-south-1, "+
		"which this reaper does not scan, so spawn may be marked there")

	delete(w.unreadable, "ap-south-1")
	w.run()
	w.clock.add(25 * time.Hour)
	if sum := w.run(); sum.SelfRemovalPlanned != 1 || sum.SelfRemovalBlocked != 0 {
		t.Fatalf("once it can be read, and spawn is not marked there: %+v\n%s", sum, w.logs.String())
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

// onceFailingRegions fails the next DescribeRegions once fail is set: a
// listing that fails at the run's first read and not after.
type onceFailingRegions struct {
	*idleEC2
	fail *bool
}

func (o onceFailingRegions) DescribeRegions(ctx context.Context, in *ec2.DescribeRegionsInput, opts ...func(*ec2.Options)) (*ec2.DescribeRegionsOutput, error) {
	if *o.fail {
		*o.fail = false
		return nil, errors.New("RequestLimitExceeded")
	}
	return o.idleEC2.DescribeRegions(ctx, in, opts...)
}

// The enabled regions not listed when the unscanned ones are read: no region
// outside REAPER_REGIONS could be read, so the removal is held.
func TestSelfRemovalHeldWhileTheUnscannedRegionsCannotBeListed(t *testing.T) {
	w, f := selfWorld(t)
	fail := false
	w.acct.regionsFor = func() regionsAPI { return onceFailingRegions{w.ec2, &fail} }
	w.markActive("us-east-1", lifecycle.ScopeGlobal)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	fail = true
	sum := w.run()
	if sum.SelfRemovalPlanned != 0 || sum.SelfRemovalBlocked != 1 || sum.AccountIdleReported != 2 {
		t.Fatalf("want both scopes reported and the removal held: %+v\n%s", sum, w.logs.String())
	}
	wantLogs(t, w.logs.String(), "reaper-selfremoval: account="+idleAcct+": not planned: the account's enabled regions could not be listed, "+
		"so whether spawn is marked in a region this reaper does not scan cannot be told")
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

// A region outside REAPER_REGIONS that spawn has not marked holds nothing
// (spawn#1743): no table there, or a table whose spawn item no creator
// marked (epoch 0). Neither is judged nor written to.
func TestSelfRemovalNotHeldByAnUnmarkedUnscannedRegion(t *testing.T) {
	w, f := selfWorld(t)
	w.ec2.regions = []string{"ap-south-1", "eu-west-2", "us-east-1"}
	table := w.regionTables()
	if _, _, err := w.lease.Observe(context.Background(), fs.Tool, "eu-west-2", false); err != nil {
		t.Fatal(err)
	}
	before := w.item("eu-west-2")
	if before.Epoch != 0 {
		t.Fatalf("eu-west-2's item has epoch %d, want 0", before.Epoch)
	}
	sum := w.due("us-east-1", lifecycle.ScopeGlobal)
	if sum.SelfRemovalPlanned != 1 || sum.SelfRemovalBlocked != 0 || sum.AccountIdleReported != 2 {
		t.Fatalf("want the removal planned: %+v\n%s", sum, w.logs.String())
	}
	if n := len(table("ap-south-1").CreateTableInputs()); n != 0 {
		t.Errorf("a table was created in ap-south-1 (%d), where spawn never ran", n)
	}
	if after := w.item("eu-west-2"); after.State != before.State || !after.IdleSince.Equal(before.IdleSince) || after.Epoch != 0 {
		t.Errorf("eu-west-2's item was written: %+v, was %+v", after, before)
	}
	for _, region := range []string{"ap-south-1", "eu-west-2"} {
		if strings.Contains(w.logs.String(), "region="+region) {
			t.Errorf("%s was judged:\n%s", region, w.logs.String())
		}
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

// Only a reaper that may remove itself from the account reads the regions
// it does not scan: the operated reaper, a self-hosted one with
// REAPER_SELF_REMOVAL=off, or one judging another account, judge
// REAPER_REGIONS alone and read nothing more than before.
func TestUnscannedRegionsReadOnlyWhenTheSelfRemovalApplies(t *testing.T) {
	for name, world := range map[string]func(t *testing.T) *idleWorld{
		"the operated reaper": func(t *testing.T) *idleWorld { return newIdleWorld(t) },
		"self-removal off": func(t *testing.T) *idleWorld {
			w, _ := selfWorld(t)
			w.r.selfRemoval = selfRemovalOff
			return w
		},
		"another account": func(t *testing.T) *idleWorld {
			w, _ := selfWorld(t)
			w.r.self.accountID = "444455556666"
			return w
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := world(t)
			w.ec2.regions = []string{"ap-south-1", "us-east-1"}
			w.markActive("us-east-1", "ap-south-1", lifecycle.ScopeGlobal)
			var read []string
			w.beforeGet = func(key string) { read = append(read, key) }
			w.run()
			w.clock.add(leasejudge.MarkBound + 25*time.Hour)
			sum := w.run()
			if sum.AccountIdleReported != 2 || sum.SelfRemovalPlanned != 0 {
				t.Errorf("want us-east-1 and global reported, nothing else: %+v\n%s", sum, w.logs.String())
			}
			if k := lifecycle.ItemKey(fs.Tool, "ap-south-1"); slices.Contains(read, k) {
				t.Errorf("read %s, a region this reaper does not scan", k)
			}
			if strings.Contains(w.logs.String(), "region=ap-south-1") {
				t.Errorf("ap-south-1 was judged:\n%s", w.logs.String())
			}
		})
	}
}

func TestUnscannedRegionsBlocker(t *testing.T) {
	for _, tc := range []struct {
		u    unscannedRegions
		want string
	}{
		{unscannedRegions{}, ""},
		{unscannedRegions{marked: []string{"ap-south-1"}}, ""},
		{unscannedRegions{unreadable: []string{"ap-south-1", "eu-west-2"}},
			"spawn's lease could not be read in ap-south-1, eu-west-2, which this reaper does not scan, so spawn may be marked there"},
		{unscannedRegions{err: errors.New("boom")}, "the account's enabled regions could not be listed, so whether spawn is marked in a " +
			"region this reaper does not scan cannot be told: boom"},
	} {
		if got := tc.u.blocker(); got != tc.want {
			t.Errorf("%+v: blocker %q, want %q", tc.u, got, tc.want)
		}
	}
}
