package cmd

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/egressproxy/deploy"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// seqAPI is a lease table that records each mark's transaction in seq, as
// "mark <region>".
type seqAPI struct {
	lifecycle.API
	region string
	add    func(string)
}

func (a seqAPI) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	a.add("mark " + a.region)
	return a.API.TransactWriteItems(ctx, in, opts...)
}

// proxySeq stubs the proxy's client and find-or-create, which runs the
// proxy's RunInstances, so that each records itself in the sequence it
// returns, after the marks, which record themselves there too. held are the
// scopes a teardown holds.
func proxySeq(t *testing.T, held ...string) (*[]string, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var seq []string
	add := func(s string) { mu.Lock(); seq = append(seq, s); mu.Unlock() }
	tables := map[string]*lifecycletest.Fake{}
	restore := lifecyclemark.Override(func(_ awssdk.Config, region string) (lifecycle.API, error) {
		f, ok := tables[region]
		if !ok {
			f = lifecycletest.New()
			for _, s := range held {
				if leaseTableRegion(s) == region {
					holdSpawnLease(t, f, s)
				}
			}
			tables[region] = f
		}
		return seqAPI{API: f, region: region, add: add}, nil
	}, io.Discard, func(string, ...any) {})
	t.Cleanup(restore)
	t.Cleanup(lifecyclemark.OverrideSleep(func(context.Context, time.Duration) error { return nil }))

	prevFind, prevClient := egressProxyFindOrCreate, egressProxyClient
	egressProxyClient = func(*aws.Client, string) deploy.Client {
		return deploy.Client{Profile: func(context.Context) (string, error) {
			add("profile")
			return aws.SporedInstanceProfileName, nil
		}}
	}
	egressProxyFindOrCreate = func(_ context.Context, _ deploy.Deps, r deploy.Request) (deploy.Result, error) {
		add("find-or-create " + r.InstanceProfile)
		return deploy.Result{Proxy: deploy.Proxy{InstanceID: "i-proxy", PrivateIP: "10.0.1.5", Created: true}}, nil
	}
	t.Cleanup(func() { egressProxyFindOrCreate, egressProxyClient = prevFind, prevClient })
	return &seq, &mu
}

// spawn#1743: the egress proxy runs on spored-instance-profile, which a
// global teardown deletes, so its launch marks the global scope as well as
// its region, and before anything else: before Profile sets up (or, on a
// nested spore, only names) the profile, and before find-or-create, whose
// RunInstances starts the proxy.
func TestTheEgressProxyMarksTheGlobalScopeBeforeItsRunInstances(t *testing.T) {
	if got, want := egressProxyLeaseScopes("eu-west-1"), []string{"eu-west-1", lifecyclemark.ScopeGlobal}; !slices.Equal(got, want) {
		t.Fatalf("egressProxyLeaseScopes(eu-west-1) = %v, want %v", got, want)
	}
	seq, mu := proxySeq(t)
	client := aws.NewClientFromConfig(testCredentials())
	if _, err := findOrCreateEgressProxy(t.Context(), client, "eu-west-1", aws.PrivateNetwork{VPCID: "vpc-1"}, time.Hour, io.Discard); err != nil {
		t.Fatalf("findOrCreateEgressProxy: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	// A region's first mark writes twice: it creates the table, then marks.
	got := slices.Compact(slices.Clone(*seq))
	want := []string{"mark eu-west-1", "mark " + lifecyclemark.ControlRegion, "profile", "find-or-create " + aws.SporedInstanceProfileName}
	if !slices.Equal(got, want) {
		t.Errorf("sequence %v, want %v: the global scope marked before the profile and the proxy's RunInstances", got, want)
	}
}

// While a teardown holds the global scope's lease, the proxy is not
// launched, and its profile is not set up: the teardown may delete both.
func TestTheEgressProxyIsNotLaunchedWhileAGlobalTeardownRuns(t *testing.T) {
	seq, mu := proxySeq(t, lifecyclemark.ScopeGlobal)
	client := aws.NewClientFromConfig(testCredentials())
	var err error
	_ = captureStderr(t, func() {
		_, err = findOrCreateEgressProxy(t.Context(), client, "eu-west-1", aws.PrivateNetwork{VPCID: "vpc-1"}, time.Hour, io.Discard)
	})
	if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
		t.Fatalf("findOrCreateEgressProxy with a global teardown running: %v, want ErrTeardownRunning", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, s := range *seq {
		if s == "profile" || s == "find-or-create "+aws.SporedInstanceProfileName {
			t.Errorf("%s ran while a teardown holds the global scope (sequence %v)", s, *seq)
		}
	}
}
