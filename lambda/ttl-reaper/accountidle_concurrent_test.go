package main

import (
	"context"
	"fmt"
	"hash/crc32"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/fsx"
	fsxtypes "github.com/aws/aws-sdk-go-v2/service/fsx/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/leasejudge"
)

// seventeenRegions are the regions an account has enabled by default.
func seventeenRegions() []string {
	return []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "eu-west-1", "eu-west-2", "eu-west-3",
		"eu-central-1", "eu-north-1", "ap-south-1", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-southeast-1",
		"ap-southeast-2", "sa-east-1"}
}

// eightRegions are the regions the self-hosted reaper of spawn#1839 judged:
// REAPER_REGIONS=us-west-2, and seven marked regions it does not scan.
func eightRegions() []string {
	return []string{"us-west-2", "us-east-1", "us-east-2", "eu-west-1", "eu-central-1", "ap-south-1", "ap-northeast-1", "ap-southeast-2"}
}

// describeRegions answers DescribeRegions with regions.
func describeRegions(regions []string) *ec2.DescribeRegionsOutput {
	out := &ec2.DescribeRegionsOutput{}
	for _, r := range regions {
		out.Regions = append(out.Regions, ec2types.Region{RegionName: aws.String(r)})
	}
	return out
}

// withConcurrency runs the test with readConcurrency n, and puts it back.
func withConcurrency(t *testing.T, n int) {
	t.Helper()
	was := readConcurrency
	readConcurrency = n
	t.Cleanup(func() { readConcurrency = was })
}

// latentAccount is a member account answered in-process (sdkanswer), with
// seventeen regions enabled and nothing in them, where every call takes lat,
// as a call to AWS takes its round trip, and is counted.
type latentAccount struct {
	lat   time.Duration
	calls atomic.Int64
}

func (l *latentAccount) answer(_ context.Context, service, op string, _ any) (any, error) {
	time.Sleep(l.lat)
	l.calls.Add(1)
	if service+"."+op == "EC2.DescribeRegions" {
		return describeRegions(seventeenRegions()), nil
	}
	return nil, nil
}

// latentInfra is the infra account's tables, empty, each Scan taking lat.
type latentInfra struct{ l *latentAccount }

func (i latentInfra) Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	time.Sleep(i.l.lat)
	i.l.calls.Add(1)
	return &dynamodb.ScanOutput{}, nil
}

// depthResult is one run of depthRun.
type depthResult struct {
	calls, depth int
	reported     int
	// phases are the margin lines' phase= in order (logMargin), elapsed and
	// remaining their times.
	phases             []string
	elapsed, remaining []time.Duration
	logs               string
}

// turn is how many calls deep phase's turn was: from its margin line to the
// next one.
func (d depthResult) turn(t *testing.T, phase string) int {
	t.Helper()
	i := slices.Index(d.phases, phase)
	if i < 0 || i+1 >= len(d.phases) {
		t.Fatalf("no margin line for %s's turn, or none after it: %v\n%s", phase, d.phases, d.logs)
	}
	return int((d.elapsed[i+1] - d.elapsed[i]) / time.Second)
}

var marginLine = regexp.MustCompile(`account-idle: account=\d+ margin phase=(\S+) elapsed=(\S+) remaining=(\S+)`)

// depthRun is the run spawn#1839 saw, in a synctest bubble, whose clock
// moves only when every goroutine in it waits: the self-hosted reaper's own
// account, 17 regions enabled, every one of the eight regions it judges and
// the global scope due, in report mode, through newAccount's own wiring
// (pkg/aws's footprint, calque's inventory, pkg/teardown's re-checks), with
// every AWS and DynamoDB call taking a second. So a phase's elapsed seconds
// are the calls it waited on one after another: how many calls deep it is.
// timeout is the invocation's (0 for none).
func depthRun(t *testing.T, timeout time.Duration) depthResult {
	t.Helper()
	var res depthResult
	synctest.Test(t, func(t *testing.T) {
		const lat = time.Second
		l := &latentAccount{lat: lat}
		w := newIdleWorld(t)
		w.r.regions = eightRegions()
		a := newAccount(idleAcct, idleAcct, sdkanswer.ConfigContext("us-west-2", l.answer))
		a.lease = w.lease
		w.acct = a
		w.markActive(append(eightRegions(), lifecycle.ScopeGlobal)...)
		w.run()
		w.clock.add(leasejudge.MarkBound + 25*time.Hour)
		w.table.Hook = func(context.Context, string) { time.Sleep(lat); l.calls.Add(1) }
		l.calls.Store(0)
		from := w.logs.Len()
		ctx := context.Background()
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		start := time.Now()
		var sum Summary
		w.r.sweepAccountIdle(ctx, w.acct, &infraReader{api: latentInfra{l}, now: w.clock.Now}, w.clock.Now(), &sum)
		res.depth, res.calls, res.reported = int(time.Since(start)/lat), int(l.calls.Load()), sum.AccountIdleReported
		res.logs = w.logs.String()[from:]
		for _, m := range marginLine.FindAllStringSubmatch(res.logs, -1) {
			el, err := time.ParseDuration(m[2])
			if err != nil {
				t.Fatal(err)
			}
			left := time.Duration(-1)
			if m[3] != "none" {
				if left, err = time.ParseDuration(m[3]); err != nil {
					t.Fatal(err)
				}
			}
			res.phases, res.elapsed, res.remaining = append(res.phases, m[1]), append(res.elapsed, el), append(res.remaining, left)
		}
	})
	return res
}

// spawn#1839: each due scope's turn claims it, re-checks every activity
// signal of the account, plans and releases it. Its re-check read them one
// region after another: spawn's in each judged region and each enabled one,
// and calque's footprint in all 17, so each regional turn was 170 calls
// deep whatever the region held, about 50 s at the 0.3 s a call the owner
// account's run took, and the run judging eight regions 1971 deep. Read
// region by region at once, at most readConcurrency at a time, a regional
// turn past the first (which also reads the footprint) is at most 40 deep,
// a quarter of what it was, and the run at most a third; the calls are the
// same, and so is every report.
func TestAccountIdleReChecksReadTheRegionsAtOnce(t *testing.T) {
	withConcurrency(t, 1)
	before := depthRun(t, 0)
	readConcurrency = 8
	after := depthRun(t, 0)
	if before.calls != after.calls {
		t.Errorf("%d calls read at once, %d one after another: the same reads must be made", after.calls, before.calls)
	}
	if before.reported != 9 || after.reported != 9 {
		t.Fatalf("reported %d one after another, %d at once; want all 9 scopes\n%s", before.reported, after.reported, after.logs)
	}
	t.Logf("the run: %d calls, %d deep one region after another, %d deep at once", after.calls, before.depth, after.depth)
	for i, region := range eightRegions() {
		b, a := before.turn(t, region), after.turn(t, region)
		t.Logf("%s's turn: %d deep, then %d", region, b, a)
		if i > 0 && (a > 40 || 4*a > b) {
			t.Errorf("%s's turn is %d calls deep (%d one region after another), want at most 40 and a quarter", region, a, b)
		}
	}
	b, a := before.turn(t, lifecycle.ScopeGlobal), after.turn(t, lifecycle.ScopeGlobal)
	t.Logf("global's turn: %d deep, then %d", b, a)
	if 3*after.depth > before.depth {
		t.Errorf("the run is %d calls deep, %d one region after another: want at most a third", after.depth, before.depth)
	}
}

// Each run logs how long the account's sweep has run and how much of the
// invocation is left (spawn#1839): as calque's scope is judged, as every
// scope has been, at the start of each due scope's turn, in order, and at
// the end. The two add up to the invocation's timeout, as its context's
// deadline says.
func TestAccountIdleLogsItsMargin(t *testing.T) {
	r := depthRun(t, 900*time.Second)
	want := append(append([]string{"calque", "judged"}, eightRegions()...), lifecycle.ScopeGlobal, "done")
	if !slices.Equal(r.phases, want) {
		t.Fatalf("margin lines for %v, want %v\n%s", r.phases, want, r.logs)
	}
	for i, p := range r.phases {
		if r.elapsed[i]+r.remaining[i] != 900*time.Second {
			t.Errorf("%s: elapsed %s and remaining %s, want them to add up to the 900 s timeout", p, r.elapsed[i], r.remaining[i])
		}
		if i > 0 && r.elapsed[i] < r.elapsed[i-1] {
			t.Errorf("%s: elapsed %s, before the line above's %s", p, r.elapsed[i], r.elapsed[i-1])
		}
	}
	if last := len(r.elapsed) - 1; r.elapsed[last] != time.Duration(r.depth)*time.Second {
		t.Errorf("done at %s, want the sweep's %d s", r.elapsed[last], r.depth)
	}
}

// regionAnswers answers a member account's calls region by region
// (awsmiddleware.GetRegion), each region's after its own latency.
type regionAnswers struct {
	lat   map[string]time.Duration
	calls atomic.Int64
	// answer is region's answer for service.op, nil for the zero output.
	answer func(region, call string, in any) (any, error)
}

func (a *regionAnswers) answerCtx(ctx context.Context, service, op string, in any) (any, error) {
	region := awsmiddleware.GetRegion(ctx)
	time.Sleep(a.lat[region])
	a.calls.Add(1)
	return a.answer(region, service+"."+op, in)
}

// filterNames are the names of in's filters.
func filterNames(in any) []string {
	var names []string
	if d, ok := in.(*ec2.DescribeInstancesInput); ok {
		for _, f := range d.Filters {
			names = append(names, aws.ToString(f.Name))
		}
	}
	return names
}

// sdkErr is what a call answered with code fails with, through the SDK.
func sdkErr(t *testing.T, call func(cfg aws.Config) error) string {
	t.Helper()
	err := call(sdkanswer.Config("us-east-1", func(string, string, any) (any, error) { return nil, sdkanswer.Err("UnauthorizedOperation") }))
	if err == nil {
		t.Fatal("the failing answer did not fail")
	}
	return err.Error()
}

// The verdict's reads are made at once, and what each says is added in the
// order it always was, to the scope it was read for: each judged region's
// own signals, and for the global scope the judged regions' in the order
// judged, then each other enabled region's instances in the enabled
// regions' order. Here every region answers after the ones that follow it,
// so the reads finish in the reverse of that order.
func TestAccountIdleVerdictReadAtOnceIsInTheOrderJudged(t *testing.T) {
	judged := []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "eu-west-1"}
	enabled := append(append([]string{}, judged...), "eu-central-1", "ap-south-1")
	ec2Err := sdkErr(t, func(cfg aws.Config) error {
		_, err := ec2.NewFromConfig(cfg).DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{})
		return err
	})
	fsxErr := sdkErr(t, func(cfg aws.Config) error {
		_, err := fsx.NewFromConfig(cfg).DescribeFileSystems(context.Background(), &fsx.DescribeFileSystemsInput{})
		return err
	})
	instances := func(n int) *ec2.DescribeInstancesOutput {
		out := &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{}}}
		for range n {
			out.Reservations[0].Instances = append(out.Reservations[0].Instances, ec2types.Instance{InstanceId: aws.String("i-0123456789abcdef0")})
		}
		return out
	}
	ra := &regionAnswers{lat: map[string]time.Duration{}, answer: func(region, call string, in any) (any, error) {
		names := filterNames(in)
		managed, egress := slices.Contains(names, "tag:spawn:managed"), slices.Contains(names, "tag-key")
		switch {
		case call == "EC2.DescribeRegions":
			return describeRegions(enabled), nil
		case call == "EC2.DescribeInstances" && region == "us-west-2" && (managed || egress):
			return nil, sdkanswer.Err("UnauthorizedOperation")
		case call == "EC2.DescribeInstances" && managed && region == "us-east-1":
			return instances(2), nil
		case call == "EC2.DescribeInstances" && managed && (region == "eu-central-1" || region == "ap-south-1"):
			return instances(1), nil
		case call == "EC2.DescribeInstances" && egress && region == "us-east-2":
			return instances(1), nil
		case call == "FSx.DescribeFileSystems" && region == "us-west-1":
			return &fsx.DescribeFileSystemsOutput{FileSystems: []fsxtypes.FileSystem{{FileSystemId: aws.String("fs-0west1"),
				Lifecycle: fsxtypes.FileSystemLifecycleCreating, Tags: []fsxtypes.Tag{{Key: aws.String("spawn:managed"), Value: aws.String("true")}}}}}, nil
		case call == "FSx.DescribeFileSystems" && region == "eu-west-1":
			return nil, sdkanswer.Err("UnauthorizedOperation")
		}
		return nil, nil
	}}
	// Each region answers after every one that follows it, judged or not.
	for i, region := range append(append([]string{}, judged...), "ap-south-1", "eu-central-1") {
		ra.lat[region] = time.Duration(10-i) * time.Second
	}
	want := map[string][]string{
		"us-east-1": {"2 spawn instance(s) pending through stopped"},
		"us-east-2": {"1 egress proxy instance(s)"},
		"us-west-1": {"FSx fs-0west1 is CREATING"},
		"us-west-2": {"instances could not be read: " + ec2Err, "egress proxies could not be read: " + ec2Err},
		"eu-west-1": {"FSx filesystems could not be read: " + fsxErr},
	}
	var global []string
	for _, region := range judged {
		for _, why := range want[region] {
			global = append(global, region+": "+why)
		}
	}
	want[lifecycle.ScopeGlobal] = append(global, "ap-south-1: 1 spawn instance(s) pending through stopped", "eu-central-1: 1 spawn instance(s) pending through stopped")
	synctest.Test(t, func(t *testing.T) {
		r := &reaper{regions: judged}
		acct := newAccount(idleAcct, idleAcct, sdkanswer.ConfigContext("us-east-1", ra.answerCtx))
		idle := ""
		v := r.accountVerdict(context.Background(), acct, judged, infraActivity{}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), &idle)
		if !reflect.DeepEqual(v.scopes, want) {
			for scope, w := range want {
				if got := v.reasons(scope); !slices.Equal(got, w) {
					t.Errorf("%s:\n got %q\nwant %q", scope, got, w)
				}
			}
			t.Errorf("verdict %q", v.scopes)
		}
	})
}

// A verdict read once the invocation's deadline has passed reads nothing,
// and every judged region is active for its own reads that failed, named by
// the region: a read the deadline ended is a failure, never a signal
// missing, so no region looks idle for want of one.
func TestAccountIdleVerdictPastTheDeadlineIsActiveInEveryRegion(t *testing.T) {
	l := &latentAccount{}
	acct := newAccount(idleAcct, idleAcct, sdkanswer.ConfigContext("us-west-2", l.answer))
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	idle := ""
	v := (&reaper{regions: eightRegions()}).accountVerdict(ctx, acct, eightRegions(), infraActivity{}, time.Now(), &idle)
	if n := l.calls.Load(); n != 0 {
		t.Errorf("%d calls answered past the deadline", n)
	}
	var global []string
	for _, region := range eightRegions() {
		got := v.reasons(region)
		for _, want := range []string{"instances could not be read: ", "egress proxies could not be read: ", "FSx filesystems could not be read: "} {
			i := slices.IndexFunc(got, func(why string) bool {
				return strings.HasPrefix(why, want) && strings.Contains(why, context.DeadlineExceeded.Error())
			})
			if i < 0 {
				t.Errorf("%s: no %q...%s among %q", region, want, context.DeadlineExceeded, got)
				continue
			}
			global = append(global, region+": "+got[i])
		}
	}
	for _, why := range global {
		if !slices.Contains(v.reasons(lifecycle.ScopeGlobal), why) {
			t.Errorf("global lacks %q", why)
		}
	}
}

// inFlight counts the calls being made at once, and the most there were.
type inFlight struct {
	mu       sync.Mutex
	now, max int
}

func (f *inFlight) add(d int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now += d
	f.max = max(f.max, f.now)
}

// eachRead makes every read, once, never more than readConcurrency at a
// time: twenty reads of one call each at eight at a time are three deep.
func TestEachReadIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &inFlight{}
		made := make([]int, 20)
		start := time.Now()
		eachRead(len(made), func(i int) {
			f.add(1)
			defer f.add(-1)
			time.Sleep(time.Second)
			made[i]++
		})
		if depth := time.Since(start) / time.Second; f.max != readConcurrency || depth != 3 {
			t.Errorf("%d reads at once, %d deep; want %d at once, 3 deep", f.max, depth, readConcurrency)
		}
		for i, n := range made {
			if n != 1 {
				t.Errorf("read %d made %d times, want once", i, n)
			}
		}
	})
}

// regionEC2 is one region's EC2 for calque's workers: n instances under the
// profiles asked for, or err, after lat.
type regionEC2 struct {
	lat time.Duration
	n   int
	err error
	f   *inFlight
}

func (e regionEC2) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	e.f.add(1)
	defer e.f.add(-1)
	time.Sleep(e.lat)
	if e.err != nil {
		return nil, e.err
	}
	out := &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{}}}
	for range e.n {
		out.Reservations[0].Instances = append(out.Reservations[0].Instances, ec2types.Instance{InstanceId: aws.String("i-0123456789abcdef0")})
	}
	return out, nil
}

func (regionEC2) TerminateInstances(context.Context, *ec2.TerminateInstancesInput, ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	panic("calque's workers terminated an instance")
}

func (regionEC2) CancelSpotInstanceRequests(context.Context, *ec2.CancelSpotInstanceRequestsInput, ...func(*ec2.Options)) (*ec2.CancelSpotInstanceRequestsOutput, error) {
	panic("calque's workers cancelled a Spot request")
}

// calque's workers are read in every enabled region at once, and said in
// the regions' order; the first region in that order that could not be
// listed decides, whichever failed first. Each region answers after every
// one that follows it.
func TestCalqueWorkersReadTheRegionsAtOnce(t *testing.T) {
	regions := seventeenRegions()
	slices.Sort(regions)
	fp := &calquefootprint.Footprint{Report: footprint.NewReport(calquefootprint.Tool, idleAcct, time.Now())}
	fp.Report.Resources = []footprint.Resource{{ARN: calqueProfile, Type: calquefootprint.TypeInstanceProfile, Region: calquefootprint.RegionGlobal}}
	run := func(t *testing.T, ec2s map[string]regionEC2) (string, bool) {
		acct := account{accountID: idleAcct,
			regionsFor: func() regionsAPI { return &idleEC2{regions: regions} },
			ec2For:     func(region string) ec2API { return ec2s[region] }}
		return (&reaper{regions: []string{"us-east-1"}}).calqueWorkers(context.Background(), acct, fp)
	}
	world := func(f *inFlight, reversed bool) map[string]regionEC2 {
		ec2s := map[string]regionEC2{}
		for i, region := range regions {
			lat := time.Second
			if reversed {
				lat = time.Duration(len(regions)-i) * time.Second
			}
			ec2s[region] = regionEC2{lat: lat, f: f}
		}
		return ec2s
	}
	t.Run("workers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ec2s := world(&inFlight{}, true)
			a, b := regions[3], regions[10]
			ec2s[a] = regionEC2{lat: ec2s[a].lat, n: 1, f: ec2s[a].f}
			ec2s[b] = regionEC2{lat: ec2s[b].lat, n: 2, f: ec2s[b].f}
			why, known := run(t, ec2s)
			want := a + ": 1 live instance(s) run under calque's instance profiles; " + b + ": 2 live instance(s) run under calque's instance profiles"
			if why != want || !known {
				t.Errorf("%q, %t; want %q, known", why, known, want)
			}
		})
	})
	t.Run("unreadable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ec2s := world(&inFlight{}, true)
			a, b := regions[5], regions[12]
			ec2s[a] = regionEC2{lat: ec2s[a].lat, err: fmt.Errorf("first in order"), f: ec2s[a].f}
			ec2s[b] = regionEC2{lat: ec2s[b].lat, err: fmt.Errorf("first to fail"), f: ec2s[b].f}
			why, known := run(t, ec2s)
			want := "the instances in " + a + " could not be listed, so calque's workers are unknown: first in order"
			if why != want || known {
				t.Errorf("%q, %t; want %q, unknown", why, known, want)
			}
		})
	})
	t.Run("depth", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := &inFlight{}
			start := time.Now()
			if why, known := run(t, world(f, false)); why != "" || !known {
				t.Fatalf("%q, %t; want no workers, known", why, known)
			}
			if depth := time.Since(start) / time.Second; depth != 3 || f.max != readConcurrency {
				t.Errorf("17 regions read %d deep, %d at once; want 3 deep, %d at once", depth, f.max, readConcurrency)
			}
		})
	})
}

// imageFor is a well-formed AMI id of region's own, so each region's image
// is told apart when two inventories are compared.
func imageFor(region string) string {
	return fmt.Sprintf("ami-%017x", crc32.ChecksumIEEE([]byte(region)))
}

// calqueWorld is an account of calque's, answered in-process region by
// region: in each region a pool queue, a live worker, calque-nfs-sg with a
// network interface, and a baked AMI and its snapshot; account-wide the
// pool worker role, with a queue grant and a managed policy, and its
// instance profile; in the bucket one object of calque's and one not. fail
// fails a call in a region: by region, the service.op.
func calqueWorld(fail map[string]string) func(region, call string, in any) (any, error) {
	tags := func() map[string]string {
		return map[string]string{libtags.ManagedBy: string(calquefootprint.Tool), "calque:managed": "true"}
	}
	ec2Tags := func() []ec2types.Tag {
		var ts []ec2types.Tag
		for k, v := range tags() {
			ts = append(ts, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		slices.SortFunc(ts, func(a, b ec2types.Tag) int { return strings.Compare(*a.Key, *b.Key) })
		return ts
	}
	iamTags := []iamtypes.Tag{{Key: aws.String(libtags.ManagedBy), Value: aws.String(string(calquefootprint.Tool))}}
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	role := calquefootprint.PoolWorkerRole
	roleARN := "arn:aws:iam::" + idleAcct + ":role/" + role
	return func(region, call string, in any) (any, error) {
		if fail[region] == call {
			return nil, sdkanswer.Err("AccessDenied")
		}
		switch call {
		case "IAM.ListRoles":
			return &iam.ListRolesOutput{Roles: []iamtypes.Role{{RoleName: aws.String("someone-elses")}, {RoleName: aws.String(role)}}}, nil
		case "IAM.GetRole":
			return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: aws.String(role), Arn: aws.String(roleARN), Tags: iamTags, CreateDate: &created}}, nil
		case "IAM.ListRolePolicies":
			return &iam.ListRolePoliciesOutput{PolicyNames: []string{"q-0123456789ab"}}, nil
		case "IAM.GetRolePolicy":
			doc := `{"Statement":[{"Effect":"Allow","Action":"sqs:*","Resource":"arn:aws:sqs:eu-west-1:` + idleAcct + `:calque-pool-eu-west-1"}]}`
			return &iam.GetRolePolicyOutput{PolicyDocument: aws.String(url.QueryEscape(doc))}, nil
		case "IAM.ListAttachedRolePolicies":
			return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: []iamtypes.AttachedPolicy{{PolicyArn: aws.String("arn:aws:iam::" + idleAcct + ":policy/spore-host/spored-baseline-policy")}}}, nil
		case "IAM.ListInstanceProfiles":
			return &iam.ListInstanceProfilesOutput{InstanceProfiles: []iamtypes.InstanceProfile{{InstanceProfileName: aws.String(role),
				Arn: aws.String(calqueProfile), CreateDate: &created, Roles: []iamtypes.Role{{RoleName: aws.String(role)}}}}}, nil
		case "IAM.GetInstanceProfile":
			return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{Tags: iamTags}}, nil
		case "SQS.ListQueues":
			if aws.ToString(in.(*sqs.ListQueuesInput).QueueNamePrefix) == calquefootprint.PoolQueuePrefix {
				return &sqs.ListQueuesOutput{QueueUrls: []string{"https://sqs." + region + ".amazonaws.com/" + idleAcct + "/calque-pool-" + region}}, nil
			}
		case "SQS.GetQueueAttributes":
			return &sqs.GetQueueAttributesOutput{Attributes: map[string]string{"QueueArn": "arn:aws:sqs:" + region + ":" + idleAcct + ":calque-pool-" + region,
				"CreatedTimestamp": "1764547200", "ApproximateNumberOfMessages": "0", "ApproximateNumberOfMessagesNotVisible": "0"}}, nil
		case "SQS.ListQueueTags":
			return &sqs.ListQueueTagsOutput{Tags: tags()}, nil
		case "EC2.DescribeInstances":
			return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
				InstanceId: aws.String("i-0" + region), State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
				IamInstanceProfile: &ec2types.IamInstanceProfile{Arn: aws.String(calqueProfile)}, Tags: ec2Tags()}}}}}, nil
		case "EC2.DescribeSecurityGroups":
			return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{{GroupId: aws.String("sg-0" + region),
				GroupName: aws.String(calquefootprint.NFSSecurityGroupName), VpcId: aws.String("vpc-0" + region), Tags: ec2Tags()}}}, nil
		case "EC2.DescribeNetworkInterfaces":
			return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: []ec2types.NetworkInterface{{NetworkInterfaceId: aws.String("eni-0" + region)}}}, nil
		case "EC2.DescribeImages":
			return &ec2.DescribeImagesOutput{Images: []ec2types.Image{{ImageId: aws.String(imageFor(region)), Name: aws.String("calque-" + region),
				State: ec2types.ImageStateAvailable, Tags: ec2Tags(),
				BlockDeviceMappings: []ec2types.BlockDeviceMapping{{Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String("snap-0" + region)}}}}}}, nil
		case "EC2.DescribeSnapshots":
			return &ec2.DescribeSnapshotsOutput{Snapshots: []ec2types.Snapshot{{SnapshotId: aws.String("snap-0" + region), Tags: ec2Tags()}}}, nil
		case "S3.ListObjectsV2":
			if aws.ToString(in.(*s3.ListObjectsV2Input).Prefix) == calquefootprint.S3Prefixes[0] {
				return &s3.ListObjectsV2Output{Contents: []s3types.Object{{Key: aws.String("runs/r1/out.json"), LastModified: &created, Size: aws.Int64(1)},
					{Key: aws.String("runs/r1/someone-elses.json"), LastModified: &created, Size: aws.Int64(1)}}}, nil
			}
		case "S3.GetObjectTagging":
			if aws.ToString(in.(*s3.GetObjectTaggingInput).Key) != "runs/r1/out.json" {
				return &s3.GetObjectTaggingOutput{}, nil
			}
			return &s3.GetObjectTaggingOutput{TagSet: []s3types.Tag{{Key: aws.String(libtags.ManagedBy), Value: aws.String(string(calquefootprint.Tool))}}}, nil
		}
		return nil, nil
	}
}

// calqueClients over ra, IAM and S3 answered as iamRegion.
func calqueWorldClients(ra *regionAnswers, iamRegion string) calquefootprint.Clients {
	return calquefootprint.Clients{
		IAM: iam.NewFromConfig(sdkanswer.ConfigContext(iamRegion, ra.answerCtx)),
		SQS: func(region string) (calquefootprint.SQSAPI, error) {
			return sqs.NewFromConfig(sdkanswer.ConfigContext(region, ra.answerCtx)), nil
		},
		EC2: func(region string) (calquefootprint.EC2API, error) {
			return ec2.NewFromConfig(sdkanswer.ConfigContext(region, ra.answerCtx)), nil
		},
		S3: func(context.Context, string) (calquefootprint.S3API, string, error) {
			return s3.NewFromConfig(sdkanswer.ConfigContext(iamRegion, ra.answerCtx)), iamRegion, nil
		},
	}
}

// calqueInventory is calquefootprint.Inventory, read at once: the same
// footprint, row for row, warning for warning, though each region answers
// after every one that follows it, so the reads finish in the reverse of
// Collect's order, and two listings fail, the queues of one region and the
// AMIs of another. The world fills every list a Snapshot has, so that a
// listing calqueInventory dropped or reordered would show.
func TestCalqueInventoryIsInventoryReadAtOnce(t *testing.T) {
	regions := []string{"eu-west-1", "eu-west-2", "eu-central-1", "ap-south-1", "sa-east-1"}
	o := calquefootprint.Options{Account: idleAcct, Partition: "aws", Regions: regions, AllRegions: true, Buckets: []string{"calque-bucket"}}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	synctest.Test(t, func(t *testing.T) {
		ra := &regionAnswers{lat: map[string]time.Duration{"us-east-1": 10 * time.Second},
			answer: calqueWorld(map[string]string{regions[1]: "SQS.ListQueues", regions[3]: "EC2.DescribeImages"})}
		for i, region := range regions {
			ra.lat[region] = time.Duration(len(regions)-i) * time.Second
		}
		c := calqueWorldClients(ra, "us-east-1")
		want, err := calquefootprint.Inventory(context.Background(), c, o, now)
		if err != nil {
			t.Fatal(err)
		}
		got, err := calqueInventory(context.Background(), c, o, now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("calqueInventory:\n%+v\n%+v\n%v\nInventory:\n%+v\n%+v\n%v", got.Report.Resources, got.Report.Warnings, got.Incomplete,
				want.Report.Resources, want.Report.Warnings, want.Incomplete)
		}
		s, err := calquefootprint.Collect(context.Background(), c, o)
		if err != nil {
			t.Fatal(err)
		}
		sv := reflect.ValueOf(s).Elem()
		for i := range sv.NumField() {
			f, name := sv.Field(i), sv.Type().Field(i).Name
			switch f.Kind() {
			case reflect.Slice, reflect.Map:
				if f.Len() == 0 {
					t.Errorf("the world lists no Snapshot.%s: fill it, so that mergeCalqueSnapshot is held to carry it", name)
				}
			default:
				if !slices.Contains([]string{"Account", "Partition", "AllRegions"}, name) {
					t.Errorf("Snapshot.%s is neither a list nor set from the Options: see that mergeCalqueSnapshot carries it", name)
				}
			}
		}
		if len(want.Incomplete) != 2 || len(want.Report.Warnings) < 3 {
			t.Errorf("the failed listings are not in the footprint: %v, %v", want.Incomplete, want.Report.Warnings)
		}
	})
}

// Read at once, calque's inventory of 17 regions, without a bucket as the
// reaper reads it, is as deep as its deepest reads at readConcurrency at a
// time: three rounds of a region's six calls, beside IAM's, not 17 regions
// one after another.
func TestCalqueInventoryReadsTheRegionsAtOnce(t *testing.T) {
	regions := seventeenRegions()
	o := calquefootprint.Options{Account: idleAcct, Regions: regions, AllRegions: true}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	synctest.Test(t, func(t *testing.T) {
		ra := &regionAnswers{lat: map[string]time.Duration{}, answer: calqueWorld(nil)}
		for _, region := range regions {
			ra.lat[region] = time.Second
		}
		c := calqueWorldClients(ra, "us-east-1")
		start := time.Now()
		want, err := calquefootprint.Inventory(context.Background(), c, o, now)
		if err != nil {
			t.Fatal(err)
		}
		seq, seqCalls := time.Since(start)/time.Second, ra.calls.Swap(0)
		start = time.Now()
		got, err := calqueInventory(context.Background(), c, o, now)
		if err != nil {
			t.Fatal(err)
		}
		depth, calls := time.Since(start)/time.Second, ra.calls.Load()
		t.Logf("Inventory %d calls, %d deep; calqueInventory %d calls, %d deep", seqCalls, seq, calls, depth)
		if !reflect.DeepEqual(got, want) || calls != seqCalls {
			t.Errorf("calqueInventory made %d calls to Inventory's %d, or read another footprint", calls, seqCalls)
		}
		// A region's reads: two queue listings and each queue's two reads,
		// its instances, its group and the group's interfaces, its AMIs and
		// its snapshots.
		const region = 9
		if depth > 3*region {
			t.Errorf("calqueInventory is %d calls deep, want at most three rounds of a region's %d", depth, region)
		}
	})
}
