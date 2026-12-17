package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/platform"
)

// A mark that a running teardown makes give up refuses the create
// (spawn#1726): each step of a detached sweep that marks stops there, and
// creates nothing in the scope the teardown holds.

// holdSpawnLease has a teardown (the reaper) claim spawn's lease in scope on
// f, now, as the account-idle sweep does.
func holdSpawnLease(t *testing.T, f *lifecycletest.Fake, scope string) {
	t.Helper()
	ctx := context.Background()
	// A mark bound back, so the scope's MarkActive has aged out by the claim:
	// a claim refuses a MarkActive younger than the bound.
	reaperNow := time.Now().Add(-lifecycle.DefaultMarkBound)
	reaper, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		ControlRegion: lifecyclemark.ControlRegion, Owner: "spawn-ttl-reaper", Now: func() time.Time { return reaperNow }, Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := reaper.MarkActive(ctx, lifecyclemark.Tool, scope); err != nil {
		t.Fatal(err)
	}
	reaperNow = time.Now()
	it, _, err := reaper.Observe(ctx, lifecyclemark.Tool, scope, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reaper.ClaimIfUnchanged(ctx, lifecyclemark.Tool, scope, 0, lifecycle.ExpectOf(it, true)); err != nil {
		t.Fatal(err)
	}
}

// leaseTableRegion is the region whose lifecycle table holds scope.
func leaseTableRegion(scope string) string {
	if scope == lifecyclemark.ScopeGlobal {
		return lifecyclemark.ControlRegion
	}
	return scope
}

// installHeldLease answers every lifecycle table with a fake in which a
// teardown holds spawn's lease in each of held, and makes a mark's waits
// take no time.
func installHeldLease(t *testing.T, held ...string) {
	t.Helper()
	var mu sync.Mutex
	tables := map[string]*lifecycletest.Fake{}
	restore := lifecyclemark.Override(func(_ awssdk.Config, region string) (lifecycle.API, error) {
		mu.Lock()
		defer mu.Unlock()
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
		return f, nil
	}, io.Discard, func(string, ...any) {})
	t.Cleanup(restore)
	t.Cleanup(lifecyclemark.OverrideSleep(func(context.Context, time.Duration) error { return nil }))
}

func testCredentials() awssdk.Config {
	return awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("AKIDTEST", "secret", "")}
}

// SpawnSweepCrossAccountRole is not created while a teardown holds the
// global scope's lease: IAM is not called at all.
func TestSweepRoleIsNotCreatedWhileATeardownRuns(t *testing.T) {
	installHeldLease(t, lifecyclemark.ScopeGlobal)
	role := &roleIAMFake{err: errNoCrossAccountRole}
	stubSweepRoleIAM(t, role)
	var out bytes.Buffer
	var err error
	_ = captureStderr(t, func() { err = ensureSweepRole(t.Context(), testCredentials(), "111122223333", false, &out) })
	if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
		t.Fatalf("ensure with a teardown running: %v, want ErrTeardownRunning", err)
	}
	if ops := role.allOps(); len(ops) != 0 || role.created {
		t.Errorf("IAM calls %v (created %v) while a teardown holds the lease", ops, role.created)
	}
}

// detachedLaunchAWS answers a detached launch's first calls: the caller's
// identity, and nothing else, which it records.
type detachedLaunchAWS struct {
	mu    sync.Mutex
	other []string
}

func (f *detachedLaunchAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	action := r.Header.Get("X-Amz-Target")
	if action == "" {
		form, _ := url.ParseQuery(string(body))
		action = form.Get("Action")
	}
	if action == "GetCallerIdentity" {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/test</Arn><UserId>AIDATEST</UserId><Account>123456789012</Account></GetCallerIdentityResult><ResponseMetadata><RequestId>t</RequestId></ResponseMetadata></GetCallerIdentityResponse>`)
		return
	}
	f.mu.Lock()
	f.other = append(f.other, r.Method+" "+r.URL.Path+" "+action)
	f.mu.Unlock()
	w.WriteHeader(http.StatusInternalServerError)
}

// A detached sweep launch stops at its mark when a teardown holds a region
// its members launch in: nothing is uploaded, no record is written, and the
// orchestrator is not invoked.
func TestDetachedSweepLaunchStopsWhileATeardownRuns(t *testing.T) {
	dir := isolateAWSEnv(t)
	withLogDir(t, false)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("SPAWN_INFRA_PROFILE", "")
	t.Setenv("SPAWN_COMPUTE_PROFILE", "")
	_ = os.Unsetenv("SPAWN_COMPUTE_PROFILE")
	f := &detachedLaunchAWS{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	installHeldLease(t, "us-west-2")

	pf := &ParamFileFormat{
		Defaults: map[string]interface{}{"instance_type": "m7i.large", "region": "us-east-1"},
		Params:   []map[string]interface{}{{"trial": "a"}, {"trial": "b", "region": "us-west-2"}},
	}
	plat := &platform.Platform{OS: "linux", HomeDir: dir}
	var err error
	_ = captureStderr(t, func() {
		err = launchSweepDetached(context.Background(), pf, &aws.LaunchConfig{Region: "us-east-1", InstanceType: "m7i.large"},
			plat, "sweep-lease-held", "lease", 1, "", nil)
	})
	if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
		t.Fatalf("a detached launch with a teardown running in us-west-2: %v, want ErrTeardownRunning", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.other) != 0 {
		t.Errorf("AWS calls after the refused mark: %v", f.other)
	}
}
