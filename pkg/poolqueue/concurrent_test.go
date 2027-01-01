package poolqueue

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/spore-host/spawn/pkg/instancerole"
)

// slowEC2 is fakeEC2 answering after lat, counting the reads in flight.
type slowEC2 struct {
	fakeEC2
	lat      time.Duration
	inFlight *flight
}

type flight struct {
	mu       sync.Mutex
	now, max int
}

func (f *flight) add(d int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now += d
	f.max = max(f.max, f.now)
}

func (s slowEC2) DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, o ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	s.inFlight.add(1)
	defer s.inFlight.add(-1)
	time.Sleep(s.lat)
	return s.fakeEC2.DescribeInstances(ctx, in, o...)
}

// nRegions is n regions, each with one live instance: a pool worker's profile
// in the even ones, a pool's run-id tag in the odd ones, and each instance
// latency lat away.
func nRegions(n int, lat time.Duration, f *flight) map[string]instancerole.EC2Describer {
	regions := map[string]instancerole.EC2Describer{}
	for i := range n {
		inst := ec2types.Instance{Tags: []ec2types.Tag{{Key: aws.String(RunIDTagKey), Value: aws.String(fmt.Sprintf("run-%d", i))}}}
		if i%2 == 0 {
			inst = ec2types.Instance{IamInstanceProfile: &ec2types.IamInstanceProfile{
				Arn: aws.String("arn:aws:iam::" + acct + ":instance-profile/" + instancerole.PoolWorkerRoleName(fmt.Sprintf("run-%d", i)))}}
		}
		regions[fmt.Sprintf("region-%02d", i)] = slowEC2{fakeEC2: fakeEC2{insts: []ec2types.Instance{inst}}, lat: lat, inFlight: f}
	}
	return regions
}

// spawn#1839: WorkersInUseConcurrently answers what WorkersInUse answers, and
// reads the regions at once, never more than limit at a time: 17 regions at a
// limit of 8 are three reads deep, not seventeen.
func TestWorkersInUseConcurrentlyIsWorkersInUseAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lat = 100 * time.Millisecond
		ctx := context.Background()
		seq := &flight{}
		want, err := WorkersInUse(ctx, nRegions(17, lat, seq))
		if err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{8, 1, 0, 32} {
			f := &flight{}
			start := time.Now()
			got, err := WorkersInUseConcurrently(ctx, nRegions(17, lat, f), limit)
			depth := time.Since(start) / lat
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("limit %d: %+v, want WorkersInUse's %+v", limit, got, want)
			}
			bound := min(max(limit, 1), 17)
			if wantDepth := (17 + bound - 1) / bound; f.max != bound || int(depth) != wantDepth {
				t.Errorf("limit %d: %d reads at once, %d deep; want %d at once, %d deep", limit, f.max, depth, bound, wantDepth)
			}
		}
		if seq.max != 1 {
			t.Errorf("WorkersInUse read %d regions at once, want one after another", seq.max)
		}
	})
}

// The error is the first region, in sorted order, that could not be read,
// whichever read failed first: here the later region fails first, and the
// earlier one decides. No answer is given with it, as WorkersInUse gives
// none.
func TestWorkersInUseConcurrentlyFailsOnTheFirstRegionInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &flight{}
		regions := nRegions(4, time.Millisecond, f)
		regions["region-01"] = slowEC2{fakeEC2: fakeEC2{err: errors.New("first in order")}, lat: time.Second, inFlight: f}
		regions["region-03"] = slowEC2{fakeEC2: fakeEC2{err: errors.New("first to fail")}, lat: time.Millisecond, inFlight: f}
		u, err := WorkersInUseConcurrently(context.Background(), regions, 8)
		if err == nil || !strings.HasPrefix(err.Error(), "region-01: describe instances: first in order") {
			t.Errorf("error %v, want region-01's, the first in order", err)
		}
		if u.Profiles != nil || u.RunIDs != nil || u.Regions != nil {
			t.Errorf("an answer came with the error: %+v", u)
		}
		if _, seqErr := WorkersInUse(context.Background(), regions); seqErr == nil || seqErr.Error() != err.Error() {
			t.Errorf("WorkersInUse fails with %v, WorkersInUseConcurrently with %v", seqErr, err)
		}
		if _, err := WorkersInUseConcurrently(context.Background(), nil, 8); err == nil {
			t.Error("no regions did not fail WorkersInUseConcurrently")
		}
	})
}
