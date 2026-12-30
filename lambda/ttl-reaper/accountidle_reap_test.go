package main

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	spawnaws "github.com/spore-host/spawn/pkg/aws"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/leasejudge"
	"github.com/spore-host/spawn/pkg/teardown"
)

// The account-idle sweep's reap (spawn#1657, calque#229): what it deletes,
// in what order, how each lease ends, and what it never deletes.

const (
	reapSG      = "arn:aws:ec2:us-east-1:" + idleAcct + ":security-group/sg-0123456789abcdef0"
	reapProfile = "arn:aws:iam::" + idleAcct + ":instance-profile/spawn-instance-abc"
	reapRole    = "arn:aws:iam::" + idleAcct + ":role/spawn-instance-abc"
	reapPolicy  = "arn:aws:iam::" + idleAcct + ":policy/spore-host/spored-policy-v3"

	calqueQueue   = "arn:aws:sqs:us-east-1:" + idleAcct + ":calque-pool-x"
	calqueRole    = "arn:aws:iam::" + idleAcct + ":role/calque-pool-worker"
	calqueProfile = "arn:aws:iam::" + idleAcct + ":instance-profile/calque-pool-worker"
)

// spawnTags are the tags spawn's creators put on what they make.
func spawnTags(extra ...string) map[string]string {
	t := map[string]string{libtags.ManagedBy: string(fs.Tool), "spawn:managed": "true"}
	for i := 0; i+1 < len(extra); i += 2 {
		t[extra[i]] = extra[i+1]
	}
	return t
}

// reapRes is a resource spawn's footprint would report, with these tags and
// facts, finished by spawn's rules.
func reapRes(arn, typ, region, name string, tags map[string]string, f fs.Facts, dependsOn ...string) footprint.Resource {
	r := footprint.Resource{ARN: arn, Type: typ, Region: region, Name: name, Tags: tags, DependsOn: dependsOn}
	f.Account = idleAcct
	fs.Finish(&r, f)
	return r
}

// reapPlan is a spawn footprint whose plan has an order to keep: listed
// policy first, then the role that holds it, then the profile that holds
// the role, so the plan reverses them.
func reapPlan() []footprint.Resource {
	return []footprint.Resource{
		reapRes(reapSG, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(), fs.Facts{}),
		reapRes(reapPolicy, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v3", spawnTags(), fs.Facts{}),
		reapRes(reapRole, fs.TypeRole, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{}, reapPolicy),
		reapRes(reapProfile, fs.TypeInstanceProfile, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{}, reapRole),
	}
}

// calquePlan is a calque footprint of a queue, and a worker role with its
// profile.
func calquePlan(w *idleWorld) *calquefootprint.Footprint {
	rep := footprint.NewReport(calquefootprint.Tool, idleAcct, w.clock.Now())
	profile := calqueRes(calqueProfile, calquefootprint.TypeInstanceProfile, calquefootprint.RegionGlobal, "calque-pool-worker", footprint.ClassLitter, nil)
	profile.DependsOn = []string{calqueRole}
	rep.Resources = []footprint.Resource{
		calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassLitter, nil),
		calqueRes(calqueRole, calquefootprint.TypeRole, calquefootprint.RegionGlobal, "calque-pool-worker", footprint.ClassLitter, nil),
		profile,
	}
	return &calquefootprint.Footprint{Report: rep}
}

// reapWorld is an idle world in reap mode, with spawn's plan of reapPlan,
// one delete order shared by both tools' deleters, and calque's switch as
// given. due(reapScopes...) marks it and runs it past the grace.
func reapWorld(t *testing.T, calqueIdle string) (*idleWorld, *[]string) {
	t.Helper()
	w := newIdleWorld(t)
	w.setMode(accountIdleReap)
	w.r.calqueIdle = calqueIdle
	w.report.Resources = reapPlan()
	order := &[]string{}
	w.deleter.order, w.calqueDeleter.order = order, order
	return w, order
}

// reapScopes are the scopes of a reapWorld, for due.
var reapScopes = []string{"us-east-1", lifecycle.ScopeGlobal}

// exists reports whether tool's item for scope is in the lease table.
func (w *idleWorld) exists(tool string, scope string) bool {
	w.t.Helper()
	_, ok, err := w.lease.Get(context.Background(), calqueOrSpawn(tool), scope)
	if err != nil {
		w.t.Fatal(err)
	}
	return ok
}

func calqueOrSpawn(tool string) libtags.Tool {
	if tool == string(calquefootprint.Tool) {
		return calquefootprint.Tool
	}
	return fs.Tool
}

// creator is another spawn client on the same table: a CLI launching.
func (w *idleWorld) creator(owner string) *lifecycle.Client {
	w.t.Helper()
	lc, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return leaseTable{API: w.table, w: w}, nil },
		ControlRegion: leaseControlRegion, Owner: owner, Now: w.clock.Now,
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return lc
}

func wantLogs(t *testing.T, logs string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(logs, s) {
			t.Errorf("logs lack %q:\n%s", s, logs)
		}
	}
}

// spawn's reap deletes in the plan's order (what depends on a resource
// first; the regional scope before the global one), finishes both leases,
// and closes the table once no item is left; the next run finds the account
// unmarked and deletes nothing more.
func TestAccountIdleReapDeletesInOrderAndFinishes(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	sum := w.due(reapScopes...)

	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Fatalf("deleted %v, want %v", *order, want)
	}
	if sum.AccountIdleClaimed != 2 || sum.AccountIdleReaped != 2 || sum.AccountIdleDeleted != 4 || sum.AccountIdleFinished != 2 ||
		sum.AccountIdleLeftForNow != 0 || sum.AccountIdleFailed != 0 || sum.Errors != 0 || sum.AccountIdleReported != 0 {
		t.Errorf("summary %+v", sum)
	}
	for _, sc := range []string{"us-east-1", lifecycle.ScopeGlobal} {
		if w.exists(string(fs.Tool), sc) {
			t.Errorf("%s: the item is still there after a reap that left nothing; want it finished", sc)
		}
	}
	if d := w.table.Deletions(); len(d) != 1 || d[0].Table != lifecycle.TableName {
		t.Errorf("table deletions %+v, want the lifecycle table closed once", d)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) {
		t.Error("calque in report mode wrote a calque lease")
	}
	wantLogs(t, w.logs.String(),
		"account-idle DELETED account="+idleAcct+" region=us-east-1 type=AWS::EC2::SecurityGroup name=spawn-mpi-x arn="+reapSG+"\n",
		"account-idle REAP account="+idleAcct+" region=us-east-1 deleted=1 gone=0 kept=0 refused=0 skipped=0 failed=0 left_for_now=0 lease=finish",
		"account-idle REAP account="+idleAcct+" region=global deleted=3 gone=0 kept=0 refused=0 skipped=0 failed=0 left_for_now=0 lease=finish",
		"account-idle: account="+idleAcct+" region=us-east-1: finished: the lease item is deleted; the lifecycle table in us-east-1 stays (an item is left in it)",
		"account-idle: account="+idleAcct+" region=global: finished: the lease item is deleted, and the lifecycle table in us-east-1 with it (no tool's item was left)",
	)
	if strings.Contains(w.logs.String(), "account-idle REPORT account=") {
		t.Errorf("reap mode logged spawn's plan as a report:\n%s", w.logs.String())
	}

	w.clock.add(48 * time.Hour)
	before := len(*order)
	if sum := w.run(); sum.AccountIdleClaimed != 0 || len(*order) != before || sum.AccountIdleLeaseUnavailable != 2 {
		t.Errorf("the run after a finish: %+v, deleted %v; want both scopes unmarked, nothing claimed or deleted", sum, (*order)[before:])
	}
}

// What every teardown keeps is never re-read nor deleted in reap mode, and
// keeping it does not hold the lease: the boundary, spawn-user-lifecycle,
// permanent=true, role=service, a stack's, spawn:managed only (foreign since
// spawn#1658), another tool's,
// AMIs, snapshots, a results bucket that holds objects, and what such a
// resource still depends on.
func TestAccountIdleReapNeverDeletesWhatEveryTeardownKeeps(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	g, r := fs.RegionGlobal, "us-east-1"
	pfx := "arn:aws:iam::" + idleAcct + ":"
	ec2 := "arn:aws:ec2:us-east-1:" + idleAcct + ":"
	heldRole := pfx + "role/spawn-instance-held"
	never := []footprint.Resource{
		reapRes(pfx+"policy/spore-host/spawn-instance-boundary", fs.TypeManagedPolicy, g, "spawn-instance-boundary",
			spawnTags(libtags.Permanent, libtags.PermanentTrue), fs.Facts{}),
		reapRes(pfx+"policy/spore-host/spawn-user-lifecycle", fs.TypeManagedPolicy, g, "spawn-user-lifecycle", map[string]string{}, fs.Facts{}),
		reapRes(ec2+"security-group/sg-0000000000000000a", fs.TypeSecurityGroup, r, "spawn-keep", spawnTags(libtags.Permanent, libtags.PermanentTrue), fs.Facts{}),
		reapRes(pfx+"role/spawn-instance-svc", fs.TypeRole, g, "spawn-instance-svc", spawnTags(libtags.Role, libtags.RoleService), fs.Facts{}),
		// A service profile that holds a role of spawn's: the role waits
		// on it, for good.
		reapRes(pfx+"instance-profile/spawn-instance-svc", fs.TypeInstanceProfile, g, "spawn-instance-svc",
			spawnTags(libtags.Role, libtags.RoleService), fs.Facts{}, heldRole),
		reapRes(heldRole, fs.TypeRole, g, "spawn-instance-held", spawnTags(), fs.Facts{}),
		reapRes(ec2+"security-group/sg-0000000000000000b", fs.TypeSecurityGroup, r, "spawn-stack-sg", spawnTags(), fs.Facts{Stack: "my-stack"}),
		reapRes(ec2+"security-group/sg-0000000000000000c", fs.TypeSecurityGroup, r, "spawn-legacy", map[string]string{"spawn:managed": "true"}, fs.Facts{}),
		reapRes(ec2+"security-group/sg-0000000000000000d", fs.TypeSecurityGroup, r, "spawn-theirs",
			map[string]string{libtags.ManagedBy: "lagotto"}, fs.Facts{}),
		reapRes(ec2+"image/ami-0123456789abcdef0", fs.TypeImage, r, "ami-0123456789abcdef0", spawnTags(), fs.Facts{UserData: "an AMI"}),
		reapRes(ec2+"snapshot/snap-0123456789abcdef0", fs.TypeSnapshot, r, "snap-0123456789abcdef0", spawnTags(), fs.Facts{UserData: "a snapshot"}),
		reapRes("arn:aws:s3:::spawn-results-"+idleAcct+"-us-east-1", fs.TypeBucket, r, "spawn-results-"+idleAcct+"-us-east-1",
			spawnTags(), fs.Facts{UserData: "holds 3 objects"}),
	}
	for _, res := range never {
		if res.Deletable && res.ARN != heldRole {
			t.Fatalf("fixture: %s is deletable (%s)", res.ARN, res.Reason)
		}
	}
	w.report.Resources = append(w.report.Resources, never...)
	sum := w.due(reapScopes...)

	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want only %v", *order, want)
	}
	for _, res := range never {
		if slices.Contains(w.deleter.describedARNs, res.ARN) || slices.Contains(w.deleter.deleted, res.ARN) {
			t.Errorf("%s (%s) was re-read or deleted: every teardown keeps it", res.Name, res.Reason)
		}
	}
	if sum.AccountIdleKept != len(never) || sum.AccountIdleLeftForNow != 0 || sum.AccountIdleFinished != 2 {
		t.Errorf("summary %+v; want %d kept for good, none left for now, both leases finished", sum, len(never))
	}
	wantLogs(t, w.logs.String(),
		"outcome=kept type=AWS::IAM::ManagedPolicy name=spawn-instance-boundary",
		"outcome=kept type=AWS::IAM::ManagedPolicy name=spawn-user-lifecycle",
		"outcome=skipped type=AWS::IAM::Role name=spawn-instance-held",
		"outcome=kept type=AWS::EC2::Image name=ami-0123456789abcdef0",
		"outcome=kept type=AWS::S3::Bucket name=spawn-results-"+idleAcct+"-us-east-1",
	)
}

// A launch that lands during the reap: the deleter's re-check finds the
// instance profile in use and refuses it, what waits on it is skipped, and
// the lease is released, not finished, so the grace starts over.
func TestAccountIdleReapALaunchDuringTheReapIsRefusedAndReleases(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.deleter.onDelete = func(arn string) {
		if arn == reapSG {
			// Between the regional plan and the global one.
			w.deleter.setInUse(reapProfile, "instance i-0fedcba9876543210 (running) uses it")
		}
	}
	sum := w.due(reapScopes...)

	if want := []string{reapSG}; !slices.Equal(*order, want) {
		t.Fatalf("deleted %v, want only the group, deleted before the launch", *order)
	}
	if sum.AccountIdleLeftForNow != 3 || sum.AccountIdleFinished != 1 || sum.AccountIdleFailed != 0 || sum.Errors != 0 {
		t.Errorf("summary %+v; want the profile refused and the role and policy behind it left for now, the region finished, no failure", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero() {
		t.Errorf("global after the refusal: %+v, want released: ACTIVE, no lease, no idleSince", it)
	}
	if len(w.table.Deletions()) != 0 {
		t.Error("the table was closed under a released lease")
	}
	wantLogs(t, w.logs.String(),
		"outcome=refused type=AWS::IAM::InstanceProfile name=spawn-instance-abc arn="+reapProfile+` reason="at the re-check: in use: instance i-0fedcba9876543210 (running) uses it"`,
		"outcome=skipped type=AWS::IAM::Role name=spawn-instance-abc",
		"account-idle REAP account="+idleAcct+" region=global deleted=0 gone=0 kept=0 refused=1 skipped=2 failed=0 left_for_now=3 lease=release",
	)

	// The grace starts over from the release.
	w.clock.add(time.Hour)
	if sum := w.run(); sum.AccountIdleClaimed != 0 || len(*order) != 1 {
		t.Errorf("an hour after the release: %+v, deleted %v; want the global scope waiting again", sum, *order)
	}
}

// The deleter's own read right before an IAM delete (pkg/teardown,
// spawn#1743) refuses it at the delete: the same outcome, the same release.
func TestAccountIdleReapRefusedAtTheDeleteReleases(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.deleter.failDelete = map[string]error{reapRole: teardown.InUse("instance i-0fedcba9876543210 (pending) holds it")}
	sum := w.due(reapScopes...)
	if want := []string{reapSG, reapProfile}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want %v", *order, want)
	}
	if sum.AccountIdleLeftForNow != 2 || sum.AccountIdleFailed != 0 {
		t.Errorf("summary %+v", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("global: %+v, want released", it)
	}
	wantLogs(t, w.logs.String(), `outcome=refused type=AWS::IAM::Role name=spawn-instance-abc arn=`+reapRole+` reason="at the delete: in use: instance i-0fedcba9876543210 (pending) holds it"`)
}

// A delete that fails (a member role without spawn#1657's grants) is failed,
// counted as an error, skips what depends on it, and releases the lease.
func TestAccountIdleReapFailedDeleteReleasesAndCounts(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.deleter.failDelete = map[string]error{reapProfile: errors.New("AccessDenied: not authorized to perform iam:DeleteInstanceProfile")}
	sum := w.due(reapScopes...)
	if want := []string{reapSG}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want %v", *order, want)
	}
	if sum.AccountIdleFailed != 1 || sum.Errors != 1 || sum.AccountIdleLeftForNow != 3 || sum.AccountIdleFinished != 1 {
		t.Errorf("summary %+v", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("global: %+v, want released", it)
	}
	wantLogs(t, w.logs.String(), "outcome=failed type=AWS::IAM::InstanceProfile", "failed=1 left_for_now=3 lease=release")
}

// A creator that takes the lease mid-reap (it went stale, and a CLI's
// MarkActive removed it) stops the reap at the next heartbeat: nothing more
// is deleted, the lease is not given back (it is not the sweep's), and the
// creator's mark stands.
func TestAccountIdleReapStopsWhenTheLeaseIsLost(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	cli := w.creator("spawn-cli")
	w.deleter.onDelete = func(arn string) {
		if arn == reapProfile {
			w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
			if err := cli.MarkActive(context.Background(), fs.Tool, lifecycle.ScopeGlobal); err != nil {
				t.Errorf("the creator's MarkActive: %v", err)
			}
		}
	}
	sum := w.due(reapScopes...)
	if want := []string{reapSG, reapProfile}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want %v", *order, want)
	}
	if sum.AccountIdleFailed != 0 || sum.Errors != 0 || sum.AccountIdleLeftForNow != 2 || sum.AccountIdleFinished != 1 {
		t.Errorf("summary %+v; want the role stopped and the policy not run, left for now, and no error", sum)
	}
	it := w.item(lifecycle.ScopeGlobal)
	if it.State != lifecycle.StateActive || it.Lease != nil || it.Epoch != 2 {
		t.Errorf("global: %+v, want the creator's mark (epoch 2)", it)
	}
	wantLogs(t, w.logs.String(),
		"outcome=stopped type=AWS::IAM::Role",
		"outcome=not-run type=AWS::IAM::ManagedPolicy",
		"left_for_now=2 lease=lost",
		"region=global: the lease was lost mid-reap",
	)
}

// Both switches on, end to end: calque's teardown runs on the global
// scope's turn, before spawn's global plan, under calque's own lease, which
// it finishes; then spawn's global lease is finished and the table closed.
func TestAccountIdleReapBothToolsEndToEnd(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	legacy := calqueRes("arn:aws:sqs:us-east-1:"+idleAcct+":calque-pool-old", calquefootprint.TypeQueue, "us-east-1", "calque-pool-old",
		footprint.ClassLitter, map[string]string{"calque:managed": "true"})
	foreign := calqueRes("arn:aws:sqs:us-east-1:"+idleAcct+":calque-pool-theirs", calquefootprint.TypeQueue, "us-east-1", "calque-pool-theirs",
		footprint.ClassLitter, map[string]string{libtags.ManagedBy: "lagotto"})
	ami := calqueRes("arn:aws:ec2:us-east-1:"+idleAcct+":image/ami-0123", calquefootprint.TypeImage, "us-east-1", "ami-0123", footprint.ClassUserData, nil)
	w.calque.Report.Resources = append(w.calque.Report.Resources, legacy, foreign, ami)
	sum := w.due(reapScopes...)

	want := []string{reapSG, calqueQueue, calqueProfile, calqueRole, reapProfile, reapRole, reapPolicy}
	if !slices.Equal(*order, want) {
		t.Fatalf("deleted\n %v\nwant\n %v", *order, want)
	}
	for _, res := range []footprint.Resource{legacy, foreign, ami} {
		if slices.Contains(w.calqueDeleter.describedARNs, res.ARN) {
			t.Errorf("calque's %s was re-read: %s", res.Name, res.Reason)
		}
	}
	// calque deleted something after spawn's footprint was read, so
	// spawn's global lease is released, not finished (see
	// TestAccountIdleCalqueDeletingReleasesSpawnsGlobal).
	if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReaped != 1 || sum.CalqueIdleDeleted != 3 || sum.CalqueIdleFinished != 1 ||
		sum.CalqueIdleLeftForNow != 0 || sum.CalqueIdleFailed != 0 || sum.AccountIdleFinished != 1 || sum.Errors != 0 {
		t.Errorf("summary %+v", sum)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) {
		t.Error("calque's lease item is left after its reap finished")
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	logs := w.logs.String()
	wantLogs(t, logs,
		"account-idle DELETED tool=calque account="+idleAcct+" region=us-east-1 type=AWS::SQS::Queue name=calque-pool-x",
		"account-idle DELETED tool=calque account="+idleAcct+" region=global type=AWS::IAM::Role name=calque-pool-worker",
		"account-idle REAP tool=calque account="+idleAcct+" region=us-east-1 outcome=kept type=AWS::SQS::Queue name=calque-pool-old",
		"account-idle REAP tool=calque account="+idleAcct+" region=us-east-1 outcome=kept type=AWS::EC2::Image name=ami-0123",
		"account-idle REAP tool=calque account="+idleAcct+" deleted=3 gone=0 kept=3 refused=0 skipped=0 failed=0 left_for_now=0 lease=finish",
		"account-idle: tool=calque account="+idleAcct+" region=global: finished: the lease item is deleted",
		"account-idle REAP account="+idleAcct+" region=global deleted=3",
		"region=global: spawn's plan is done, but the lease is released, not finished: calque deleted 3 resource(s) after spawn's footprint was read",
	)
	// calque's lines come before spawn's global plan's.
	if strings.Index(logs, "account-idle REAP tool=calque account="+idleAcct+" deleted=") > strings.Index(logs, "account-idle DELETED account="+idleAcct+" region=global ") {
		t.Errorf("calque's reap was logged after spawn's global plan:\n%s", logs)
	}
	if strings.Contains(logs, "account-idle REPORT") {
		t.Errorf("a reap logged a report:\n%s", logs)
	}
}

// spawn's plan is made from a footprint read before calque's turn. A spored
// policy attached to calque-pool-worker is skipped behind that role, which
// spawn's footprint lists as calque's (kept); calque then deletes the role.
// Were spawn's global lease finished, the scope would not be judged again
// until a creator marked it, and the policy would stay. It is released
// instead, and the next run, from a fresh footprint, deletes the policy and
// finishes.
func TestAccountIdleCalqueDeletingReleasesSpawnsGlobal(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	held := "arn:aws:iam::" + idleAcct + ":policy/spore-host/spored-policy-v4"
	policy := reapRes(held, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v4", spawnTags(), fs.Facts{})
	theirs := reapRes(calqueRole, fs.TypeRole, fs.RegionGlobal, "calque-pool-worker",
		map[string]string{libtags.ManagedBy: string(calquefootprint.Tool), "calque:managed": "true"}, fs.Facts{}, held)
	w.report.Resources = []footprint.Resource{policy, theirs}
	w.calque = calquePlan(w)
	sum := w.due(reapScopes...)
	if slices.Contains(*order, held) {
		t.Fatalf("the policy was deleted while spawn's plan had calque's role holding it: %v", *order)
	}
	if want := []string{calqueQueue, calqueProfile, calqueRole}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want calque's %v", *order, want)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Fatalf("spawn's global: %+v, want released, so that it is judged again", it)
	}
	if sum.CalqueIdleDeleted != 3 || sum.AccountIdleFinished != 1 {
		t.Errorf("summary %+v; want calque's 3 deleted and only us-east-1 finished", sum)
	}
	wantLogs(t, w.logs.String(), "outcome=skipped type=AWS::IAM::ManagedPolicy name=spored-policy-v4",
		"region=global: spawn's plan is done, but the lease is released, not finished: calque deleted 3 resource(s) after spawn's footprint was read; the next run plans what they held")

	// The next run: calque's role is gone from both footprints.
	w.report.Resources = []footprint.Resource{policy}
	w.calque = nil
	*order = nil
	w.run() // the release left it ACTIVE: observed idle from now
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	sum = w.run()
	if want := []string{held}; !slices.Equal(*order, want) {
		t.Errorf("next run deleted %v, want %v", *order, want)
	}
	if sum.AccountIdleFinished != 1 || w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
		t.Errorf("next run: %+v; want spawn's global finished", sum)
	}
}

// calque's switch alone: calque reaps, spawn reports and deletes nothing.
func TestAccountIdleCalqueReapsWhileSpawnReports(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.setMode(accountIdleReport)
	w.calque = calquePlan(w)
	sum := w.due(reapScopes...)
	if want := []string{calqueQueue, calqueProfile, calqueRole}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want calque's only, %v", *order, want)
	}
	if len(w.deleter.deleted) != 0 || sum.AccountIdleReported != 2 || sum.AccountIdleReaped != 0 || sum.CalqueIdleFinished != 1 {
		t.Errorf("summary %+v, spawn deleted %v", sum, w.deleter.deleted)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global under report: %+v, want released as report mode always has", it)
	}
	if len(w.table.Deletions()) != 0 {
		t.Error("report mode closed the table")
	}
	logs := w.logs.String()
	wantLogs(t, logs, "account-idle REAP tool=calque account="+idleAcct+" deleted=3", "account-idle REPORT account="+idleAcct+" region=global would_delete=3")
	if strings.Contains(logs, "account-idle REPORT tool=calque") {
		t.Errorf("calque was reported as well as reaped:\n%s", logs)
	}
}

// spawn's switch alone: calque's deletable rows are reported, not deleted,
// and they keep spawn's global lease from being finished, as a finished
// scope would not be judged again until a spawn creator marks it.
func TestAccountIdleSpawnReapsWhileCalqueReports(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.calque = calquePlan(w)
	sum := w.due(reapScopes...)
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want spawn's only, %v", *order, want)
	}
	if len(w.calqueDeleter.deleted) != 0 || sum.CalqueIdleClaimed != 0 || sum.AccountIdleFinished != 1 {
		t.Errorf("summary %+v, calque deleted %v", sum, w.calqueDeleter.deleted)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("global: %+v, want released while calque has rows to delete", it)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) {
		t.Error("calque in report mode wrote a calque lease")
	}
	wantLogs(t, w.logs.String(),
		"account-idle REPORT tool=calque account="+idleAcct+" would_delete=3",
		"region=global: spawn's plan is done, but the lease is released, not finished: calque: 3 of its resources are deletable, and REAPER_CALQUE_IDLE is report",
	)
}

// A `calque teardown` holding calque's lease refuses calque's turn: calque
// is active, as its lease says (calque#254), and that is all that is read of
// it. Its footprint is not inventoried and its item not written, so the
// teardown keeps its lease, and nothing of calque's is deleted. calque's
// activity is spawn's, for every scope: neither of spawn's is claimed.
func TestAccountIdleCalqueTeardownHoldingItsLeaseRefusesTheTurn(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	calqueReads := 0
	inner := w.acct.calqueFor
	w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
		calqueReads++
		return inner(ctx, now)
	}
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	ct := w.creator("calque-teardown")
	if _, _, err := ct.Observe(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ct.Claim(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal, 0); err != nil {
		t.Fatal(err)
	}
	calqueReads = 0
	sum := w.run()
	if len(w.calqueDeleter.deleted) != 0 || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleActive != 1 {
		t.Errorf("calque deleted %v under another teardown's lease; %+v", w.calqueDeleter.deleted, sum)
	}
	if calqueReads != 0 {
		t.Errorf("calque's footprint was read %d time(s) while its item was in use", calqueReads)
	}
	if len(*order) != 0 || sum.AccountIdleClaimed != 0 || sum.AccountIdleActive != 2 {
		t.Errorf("deleted %v (claimed %d, active %d), want nothing of spawn's claimed", *order, sum.AccountIdleClaimed, sum.AccountIdleActive)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want ACTIVE and unclaimed", it)
	}
	it, _, err := w.lease.Get(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal)
	if err != nil || it.State != lifecycle.StateTeardown || it.Lease == nil || it.Lease.Owner != "calque-teardown" {
		t.Errorf("calque's global: %+v (%v), want calque teardown's lease standing", it, err)
	}
	wantLogs(t, w.logs.String(), "tool=calque: in use by its lease: a lease is held by calque-teardown", "; not read or reaped",
		"region=global: active: calque: its lease is in use: a lease is held by calque-teardown",
		"region=us-east-1: active: calque: its lease is in use: a lease is held by calque-teardown")
}

// calque found active once its lease is claimed (a launch since the
// verdict) releases calque's lease with nothing deleted.
func TestAccountIdleCalqueActiveAfterItsClaimReleases(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	active := calquePlan(w)
	active.Report.Resources = append(active.Report.Resources, footprint.Resource{
		ARN: "arn:aws:ec2:us-east-1:" + idleAcct + ":instance/i-0123456789abcdef0", Type: calquefootprint.TypeInstance,
		Region: "us-east-1", Name: "i-0123456789abcdef0", Class: footprint.ClassActive})
	inner := w.acct.calqueFor
	w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
		if it, ok, _ := w.lease.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal); ok && it.Lease != nil {
			return active, nil
		}
		return inner(ctx, now)
	}
	sum := w.due(reapScopes...)
	if len(w.calqueDeleter.deleted) != 0 || sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReaped != 0 {
		t.Errorf("calque deleted %v; %+v", w.calqueDeleter.deleted, sum)
	}
	it, _, err := w.lease.Get(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal)
	if err != nil || it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("calque's lease: %+v (%v), want released", it, err)
	}
	if g := w.item(lifecycle.ScopeGlobal); g.Lease != nil || g.State != lifecycle.StateActive {
		t.Errorf("spawn's global: %+v, want released", g)
	}
	if len(*order) != 4 {
		t.Errorf("deleted %v, want spawn's plan", *order)
	}
	wantLogs(t, w.logs.String(), "tool=calque: active again after the claim (AWS::EC2::Instance i-0123456789abcdef0 is active); released")
}

// A launch during calque's reap: the re-check refuses calque's role, the
// profile waiting on nothing is deleted, and calque's lease is released.
func TestAccountIdleCalqueRefusedAtTheReCheckReleases(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueDeleter.onDelete = func(arn string) {
		if arn == calqueProfile {
			w.calqueDeleter.setInUse(calqueRole, "a calque run started")
		}
	}
	sum := w.due(reapScopes...)
	if slices.Contains(*order, calqueRole) {
		t.Errorf("calque's role was deleted under a run: %v", *order)
	}
	if sum.CalqueIdleLeftForNow != 1 || sum.CalqueIdleFinished != 0 || sum.AccountIdleFinished != 1 {
		t.Errorf("summary %+v", sum)
	}
	it, _, err := w.lease.Get(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal)
	if err != nil || it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("calque's lease: %+v (%v), want released", it, err)
	}
	wantLogs(t, w.logs.String(), "left_for_now=1 lease=release", "not finished: calque: 1 of its resources are left for now")
}

// A calque listing that fails at the turn's own read (after the verdict and
// the re-check found calque complete and idle) reaps nothing of calque's and
// writes no calque lease, and spawn's global lease is released, not
// finished: what calque left could not be told.
func TestAccountIdleCalqueIncompleteAtItsTurnReapsNothing(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	inner := w.acct.calqueFor
	w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
		if pc, _, _, ok := runtime.Caller(1); ok && strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".(*reaper).reapCalque") {
			return &calquefootprint.Footprint{Report: w.calque.Report, Incomplete: []string{"iam:ListRoles"}}, nil
		}
		return inner(ctx, now)
	}
	sum := w.due(reapScopes...)
	if len(w.calqueDeleter.deleted) != 0 || len(w.calqueDeleter.describedARNs) != 0 || sum.CalqueIdleClaimed != 0 {
		t.Errorf("calque's turn ran on an incomplete footprint: deleted %v, read %v; %+v",
			w.calqueDeleter.deleted, w.calqueDeleter.describedARNs, sum)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) {
		t.Error("calque's lease was written for a footprint that could not be read whole")
	}
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want spawn's plan, %v", *order, want)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	wantLogs(t, w.logs.String(),
		"tool=calque: footprint incomplete, listings failed: iam:ListRoles; not reaped",
		"the lease is released, not finished: calque: footprint incomplete, listings failed: iam:ListRoles")
}

// calque with nothing to delete writes no lease of its own, and does not
// keep spawn's global lease from being finished.
func TestAccountIdleCalqueWithNothingToReapWritesNoLease(t *testing.T) {
	w, _ := reapWorld(t, accountIdleReap)
	rep := footprint.NewReport(calquefootprint.Tool, idleAcct, w.clock.Now())
	rep.Resources = []footprint.Resource{
		calqueRes("arn:aws:ec2:us-east-1:"+idleAcct+":image/ami-0123", calquefootprint.TypeImage, "us-east-1", "ami-0123", footprint.ClassUserData, nil),
	}
	w.calque = &calquefootprint.Footprint{Report: rep}
	sum := w.due(reapScopes...)
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) || sum.CalqueIdleClaimed != 0 {
		t.Errorf("calque's lease was written for a footprint with nothing to delete; %+v", sum)
	}
	if sum.AccountIdleFinished != 2 || len(w.table.Deletions()) != 1 {
		t.Errorf("summary %+v, table deletions %v; want both of spawn's leases finished and the table closed", sum, w.table.Deletions())
	}
	wantLogs(t, w.logs.String(), "tool=calque: nothing to reap (1 resource(s), none calque's to delete); its lease is not written")
}

// A held global plan (a covered region's lease unreadable) is not claimed,
// and calque's turn never comes: nothing of either is deleted.
func TestAccountIdleReapHeldGlobalReapsNoCalque(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	w.unreadable["us-east-1"] = true
	sum := w.run()
	if len(*order) != 0 || sum.CalqueIdleClaimed != 0 || sum.AccountIdleHeldUnmarked != 1 {
		t.Errorf("deleted %v; %+v", *order, sum)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) {
		t.Error("calque's lease was written under a held global plan")
	}
	if strings.Contains(w.logs.String(), "tool=calque") {
		t.Errorf("calque was read or reported under a held reap:\n%s", w.logs.String())
	}
}

// A global plan held for an incomplete footprint (a listing that failed) is
// claimed, then released unplanned, and calque's turn never comes either:
// nothing of calque's is deleted and no calque lease is written, though
// calque's own footprint is complete. Its reap runs only for a global plan
// with no hold of either kind.
func TestAccountIdleReapIncompleteGlobalReapsNoCalque(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.gaps = []spawnaws.FootprintGap{{Region: lifecycle.ScopeGlobal, Warning: "global: iam roles: AccessDenied"}}
	sum := w.due(reapScopes...)
	// The global gap holds the global plan only: the region's is reaped.
	if want := []string{reapSG}; !slices.Equal(*order, want) || len(w.calqueDeleter.deleted) != 0 || sum.CalqueIdleClaimed != 0 || sum.AccountIdleHeldIncomplete != 1 {
		t.Errorf("deleted %v (want %v), calque deleted %v; %+v", *order, want, w.calqueDeleter.deleted, sum)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) {
		t.Error("calque's lease was written under a held global plan")
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	if strings.Contains(w.logs.String(), "tool=calque") {
		t.Errorf("calque was read, reaped or reported under a held reap:\n%s", w.logs.String())
	}
	wantLogs(t, w.logs.String(), "region=global: held: the footprint is incomplete, listings failed: global: iam roles: AccessDenied; released, nothing planned or deleted")
}

// calque's own lease, there before this run and idle for less than the
// grace by its own record, refuses calque's turn: nothing of calque's is
// deleted, and spawn's global lease is released, not finished. (A fresh
// item, written by this turn, is claimed at once: spawn's grace has passed.)
func TestAccountIdleCalqueLeaseIdleUnderTheGraceRefusesTheTurn(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	// A calque client observed calque idle two hours ago: the item exists
	// and has been idle 2 h of the 24 h grace.
	cq := w.creator("calque-teardown")
	w.clock.add(-2 * time.Hour)
	if _, _, err := cq.Observe(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	w.clock.add(2 * time.Hour)
	sum := w.run()
	if len(w.calqueDeleter.deleted) != 0 || sum.CalqueIdleClaimed != 0 {
		t.Errorf("calque deleted %v inside its own grace; %+v", w.calqueDeleter.deleted, sum)
	}
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want spawn's plan, %v", *order, want)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	wantLogs(t, w.logs.String(), "tool=calque: its lease has been idle for 2h0m0s of the 24h0m0s grace; not reaped",
		"the lease is released, not finished: calque: its lease has been idle for 2h0m0s")
}

// calque's creators mark tool#calque#global before each create (calque#253).
// A mark within the hour refuses calque's turn, and so does one made after
// the reaper observed calque's lease idle, as late as right before the
// claim's write: the mark bumps the epoch, so the claim, made exactly as
// observed, fails. Either way nothing of calque's is deleted. A mark within
// the hour is calque's activity, and so spawn's, for every scope
// (calque#254): neither of spawn's is claimed. A
// mark at the claim, on spawn's global turn (no calque item before it), is
// read once more after calque's turn (spawn#1785): spawn's global lease is
// released, as at the re-check, and nothing of its plan is run.
func TestAccountIdleACalqueCreatorsMarkFencesTheTurn(t *testing.T) {
	calqueGlobal := "tool#" + string(calquefootprint.Tool) + "#" + lifecycle.ScopeGlobal
	for name, tc := range map[string]struct {
		before      bool // mark before the run, rather than between the claim's read and its write
		wantLog     []string
		wantDeleted []string
	}{
		"marked within the hour": {true, []string{"tool=calque: in use by its lease: a creator",
			"region=global: active: calque: its lease is in use: a creator marked it active",
			"region=us-east-1: active: calque: its lease is in use: a creator marked it active"}, nil},
		"marked as the reaper claims": {false, []string{"tool=calque: not claimed: lifecycle: calque/global not claimable: changed while claiming",
			"region=global: active again after calque's turn (calque: its lease is in use: a creator marked it active at "}, []string{reapSG}},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.markActive(reapScopes...)
			w.run()
			w.clock.add(leasejudge.MarkBound + 25*time.Hour)
			cq := w.creator("calque-cli")
			if tc.before {
				w.clock.add(-30 * time.Minute)
				if err := cq.MarkActive(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal); err != nil {
					t.Fatal(err)
				}
				w.clock.add(30 * time.Minute)
			} else {
				marked := false
				w.beforeClaim = func(key string) {
					if key != calqueGlobal || marked {
						return
					}
					marked = true
					if err := cq.MarkActive(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal); err != nil {
						t.Errorf("the calque creator's MarkActive: %v", err)
					}
				}
			}
			sum := w.run()
			if len(w.calqueDeleter.deleted) != 0 || len(w.calqueDeleter.describedARNs) != 0 || sum.CalqueIdleClaimed != 0 {
				t.Errorf("calque's turn ran past a creator's mark: deleted %v, read %v; %+v",
					w.calqueDeleter.deleted, w.calqueDeleter.describedARNs, sum)
			}
			if !slices.Equal(*order, tc.wantDeleted) {
				t.Errorf("deleted %v, want %v", *order, tc.wantDeleted)
			}
			if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
				t.Errorf("spawn's global: %+v, want ACTIVE with no lease", it)
			}
			// The creator's mark stands: no lease, and its time is on the item,
			// so the next run's verdict sees it too.
			it, ok, err := w.lease.Get(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal)
			if err != nil || !ok || it.Lease != nil || it.PulseAt.IsZero() {
				t.Errorf("calque's global: %+v (exists %v, %v), want the creator's mark standing", it, ok, err)
			}
			wantLogs(t, w.logs.String(), tc.wantLog...)
		})
	}
}

// A detached spawn volume (litter in spawn's footprint) may hold a user's
// data: the reaper plans it as user data, which every teardown keeps, and
// says so, in report mode as in reap mode. It is never re-read or deleted,
// and it is kept for good: the region's lease is still finished.
func TestAccountIdleKeepsSpawnsVolumes(t *testing.T) {
	vol := "arn:aws:ec2:us-east-1:" + idleAcct + ":volume/vol-0123456789abcdef0"
	for _, mode := range []string{accountIdleReport, accountIdleReap} {
		t.Run(mode, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReport)
			w.setMode(mode)
			w.report.Resources = append(w.report.Resources,
				reapRes(vol, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef0", spawnTags(), fs.Facts{}))
			if r := w.report.Resources[len(w.report.Resources)-1]; r.Class != footprint.ClassLitter || !r.Deletable {
				t.Fatalf("spawn's footprint plans the detached volume %s deletable=%v; the test assumes litter", r.Class, r.Deletable)
			}
			sum := w.due(reapScopes...)
			if slices.Contains(*order, vol) || slices.Contains(w.deleter.describedARNs, vol) {
				t.Errorf("a volume was re-read or deleted: deleted %v, re-read %v", *order, w.deleter.describedARNs)
			}
			label := "REPORT"
			if mode == accountIdleReap {
				label = "REAP"
				if sum.AccountIdleFinished != 2 {
					t.Errorf("summary %+v; want both leases finished: the volume is kept for good", sum)
				}
			}
			wantLogs(t, w.logs.String(),
				"account-idle "+label+" account="+idleAcct+" region=us-east-1 outcome=kept type=AWS::EC2::Volume name=vol-0123456789abcdef0 arn="+vol+
					` reason="class user-data is never deleted by teardown (user-data: `+teardown.KeepVolumeReason+`)"`)
		})
	}
}

// REAPER_DRY_RUN=true wins over both switches: the sweep reports and
// deletes nothing, and writes no calque lease.
func TestAccountIdleDryRunReapsNothing(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.r.dryRun = true
	w.calque = calquePlan(w)
	sum := w.due(reapScopes...)
	if len(*order) != 0 || sum.AccountIdleReaped != 0 || sum.CalqueIdleClaimed != 0 || sum.AccountIdleReported != 2 {
		t.Errorf("deleted %v; %+v", *order, sum)
	}
	if w.exists(string(calquefootprint.Tool), lifecycle.ScopeGlobal) || len(w.table.Deletions()) != 0 {
		t.Error("a dry run wrote calque's lease or closed the table")
	}
	wantLogs(t, w.logs.String(), "account-idle REPORT tool=calque account="+idleAcct+" would_delete=3")
}

// tallyOf follows what a row left for now through the plan: a row skipped
// behind a refused one is left for now, one skipped behind a kept one is
// kept for good; endOf finishes only when nothing is left for now.
func TestAccountIdleReapTally(t *testing.T) {
	plan := &footprint.Plan{Steps: []footprint.Step{{Then: []int{2}}, {Then: []int{3}}, {}, {}, {}}}
	res := &footprint.Result{Actions: []footprint.Action{
		{Outcome: footprint.OutcomeRefused},
		{Outcome: footprint.OutcomeKept},
		{Outcome: footprint.OutcomeSkipped},
		{Outcome: footprint.OutcomeSkipped},
		{Outcome: footprint.OutcomeDeleted},
	}}
	got := tallyOf(plan, res)
	if got.refused != 1 || got.kept != 1 || got.skipped != 2 || got.deleted != 1 || got.leftForNow != 2 || got.skippedLeft != 1 || got.keptForGood() != 2 {
		t.Errorf("tally %+v (kept for good %d)", got, got.keptForGood())
	}
	if endOf(got, nil) != endRelease {
		t.Error("a row left for now finished the lease")
	}
	if endOf(reapTally{deleted: 3, kept: 1}, nil) != endFinish {
		t.Error("a reap that left nothing did not finish the lease")
	}
	lost := reapTally{stopped: 1, leftForNow: 1}
	if end := endOf(lost, errors.Join(errors.New("x"), lifecycle.ErrLeaseLost)); end != endLost || lost.failures(end) != 0 {
		t.Errorf("a lost lease: %s, %d failures; want lost and none", end, lost.failures(end))
	}
	if stopped := (reapTally{stopped: 1, leftForNow: 1}); stopped.failures(endRelease) != 1 {
		t.Error("a heartbeat that failed for another reason is not counted a failure")
	}
	for _, o := range []footprint.Outcome{footprint.OutcomeNotRun, footprint.OutcomeFailed, footprint.OutcomeStopped} {
		one := tallyOf(&footprint.Plan{Steps: []footprint.Step{{}}}, &footprint.Result{Actions: []footprint.Action{{Outcome: o}}})
		if one.leftForNow != 1 {
			t.Errorf("%s is not left for now: %+v", o, one)
		}
	}
}
