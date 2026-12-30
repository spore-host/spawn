package aws

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// errPastTheProfile is the answer to a launch's first call that is not IAM
// or STS: the launch got past its profile, and the test stops it there.
var errPastTheProfile = errors.New("stop here: the launch got past its instance profile")

// reuseAccount is an account for a launch that reuses spawn's IAM: the IAM
// model, and every call the launch makes, in order, by service.
type reuseAccount struct {
	m   *iamModel
	mu  sync.Mutex
	ops []string
	// iamErr, when set, answers an IAM operation before the model does.
	iamErr func(op string) error
}

func newReuseAccount() *reuseAccount { return &reuseAccount{m: newIAMModel()} }

func (a *reuseAccount) client() *Client {
	return NewClientFromConfig(sdkanswer.Config("eu-west-1", func(service, op string, in any) (any, error) {
		a.mu.Lock()
		a.ops = append(a.ops, service+"."+op)
		iamErr := a.iamErr
		a.mu.Unlock()
		switch service {
		case "STS":
		case "IAM":
			if iamErr != nil {
				if err := iamErr(op); err != nil {
					return nil, err
				}
			}
		default:
			return nil, errPastTheProfile
		}
		return a.m.answer(service, op, in)
	}))
}

// iamOps are the IAM calls made, and past reports whether the launch made a
// call that is not IAM or STS, and none of IAM after it.
func (a *reuseAccount) iamOps() (ops []string, past bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, op := range a.ops {
		switch {
		case strings.HasPrefix(op, "IAM."):
			if past {
				return append(ops, op+" (after the launch went on)"), true
			}
			ops = append(ops, strings.TrimPrefix(op, "IAM."))
		case !strings.HasPrefix(op, "STS."):
			past = true
		}
	}
	return ops, past
}

// seedProfile puts profile, holding role, in the model, as an earlier spawn
// made it.
func (a *reuseAccount) seedProfile(profile, role string) {
	a.m.mu.Lock()
	defer a.m.mu.Unlock()
	a.m.profiles[profile] = &modelProfile{tags: map[string]string{"spawn:managed": "true"}, roles: []string{role}}
	a.m.roles[role] = &modelRole{tags: map[string]string{"spawn:managed": "true"}, inline: map[string]string{}, attached: map[string]string{}}
}

func (a *reuseAccount) hasProfile(profile string) bool {
	a.m.mu.Lock()
	defer a.m.mu.Unlock()
	_, ok := a.m.profiles[profile]
	return ok
}

// globalTeardown installs lease tables in which a teardown holds the global
// scope when held is set, and finishes on the mark's first wait, having
// deleted the profiles (and their roles) in deletes from a's model, as a
// global teardown deletes spawn's. Without held no teardown runs.
func globalTeardown(t *testing.T, a *reuseAccount, held bool, deletes map[string]string) {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	tables := map[string]*lifecycletest.Fake{}
	var lease *lifecycle.Lease
	t.Cleanup(lifecyclemark.Override(func(_ sdkaws.Config, r string) (lifecycle.API, error) {
		mu.Lock()
		defer mu.Unlock()
		if f, ok := tables[r]; ok {
			return f, nil
		}
		f := lifecycletest.New()
		tables[r] = f
		if r != lifecyclemark.ControlRegion || !held {
			return f, nil
		}
		reaperNow := time.Now().Add(-lifecycle.DefaultMarkBound)
		reaper, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
			ControlRegion: lifecyclemark.ControlRegion, Owner: "spawn-ttl-reaper",
			Now: func() time.Time { return reaperNow }, Sleep: func(context.Context, time.Duration) error { return nil }})
		if err != nil {
			return nil, err
		}
		if err := reaper.MarkActive(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal); err != nil {
			return nil, err
		}
		reaperNow = time.Now()
		it, _, err := reaper.Observe(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal, false)
		if err != nil {
			return nil, err
		}
		if lease, err = reaper.ClaimIfUnchanged(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal, 0, lifecycle.ExpectOf(it, true)); err != nil {
			return nil, err
		}
		return f, nil
	}, io.Discard, func(string, ...any) {}))
	t.Cleanup(lifecyclemark.OverrideSleep(func(ctx context.Context, _ time.Duration) error {
		mu.Lock()
		l := lease
		lease = nil
		mu.Unlock()
		if l == nil {
			return nil
		}
		a.m.mu.Lock()
		for profile, role := range deletes {
			delete(a.m.profiles, profile)
			delete(a.m.roles, role)
		}
		a.m.mu.Unlock()
		return l.Finish(ctx)
	}))
}

func reuseLaunches() map[string]func(context.Context, *Client, LaunchConfig) error {
	return map[string]func(context.Context, *Client, LaunchConfig) error{
		"Launch": func(ctx context.Context, c *Client, lc LaunchConfig) error {
			_, err := c.Launch(ctx, lc)
			return err
		},
		"LaunchWithZoneFallback": func(ctx context.Context, c *Client, lc LaunchConfig) error {
			_, err := c.LaunchWithZoneFallback(ctx, lc, io.Discard)
			return err
		},
	}
}

func reuseConfig(profile string) LaunchConfig {
	return LaunchConfig{Region: "eu-west-1", InstanceType: "t3.micro", AMI: "ami-0123456789abcdef0",
		IamInstanceProfile: profile, TTL: "1h"}
}

// spawn#1754: a launch that reuses spawn's IAM and whose global mark waited
// out a teardown checks, before anything else, that the teardown did not
// delete its profile. spored-instance-profile, which spawn sets up with no
// configuration, is set up again and the launch goes on; any other spawn
// profile that is gone refuses the launch at once, naming it, instead of
// failing at RunInstances a minute later. A profile that is still there is
// read once and not written.
func TestAReuseLaunchAfterAGlobalTeardownChecksItsProfile(t *testing.T) {
	const custom = "spawn-instance-0123abcd"
	for name, launch := range reuseLaunches() {
		t.Run(name+"/spored-instance-profile deleted: set up again", func(t *testing.T) {
			a := newReuseAccount()
			a.seedProfile(SporedInstanceProfileName, SporedRoleName)
			globalTeardown(t, a, true, map[string]string{SporedInstanceProfileName: SporedRoleName})
			err := launch(context.Background(), a.client(), reuseConfig(SporedInstanceProfileName))
			if !errors.Is(err, errPastTheProfile) {
				t.Fatalf("err = %v, want the launch to go on past its profile", err)
			}
			ops, past := a.iamOps()
			if !past || !a.hasProfile(SporedInstanceProfileName) {
				t.Fatalf("IAM calls %v; went on %t, profile there %t: want it set up again, before the launch goes on",
					ops, past, a.hasProfile(SporedInstanceProfileName))
			}
			for _, want := range []string{"CreateRole", "CreateInstanceProfile", "AddRoleToInstanceProfile"} {
				if !containsString(ops, want) {
					t.Errorf("IAM calls %v lack %s: the profile was not set up again", ops, want)
				}
			}
		})
		t.Run(name+"/another spawn profile deleted: refused at once", func(t *testing.T) {
			a := newReuseAccount()
			a.seedProfile(custom, custom)
			globalTeardown(t, a, true, map[string]string{custom: custom})
			err := launch(context.Background(), a.client(), reuseConfig(custom))
			var gone *profileGoneError
			if !errors.As(err, &gone) || !strings.Contains(err.Error(), custom) || !strings.Contains(err.Error(), "no longer exists") {
				t.Fatalf("err = %v, want a refusal naming %s as gone", err, custom)
			}
			if ops, past := a.iamOps(); past || strings.Join(ops, ",") != "GetInstanceProfile" {
				t.Errorf("IAM calls %v, went on %t: want one read of the profile and nothing else", ops, past)
			}
		})
		t.Run(name+"/spawn profile still there: read, not written", func(t *testing.T) {
			a := newReuseAccount()
			a.seedProfile(custom, custom)
			globalTeardown(t, a, true, nil)
			if err := launch(context.Background(), a.client(), reuseConfig(custom)); !errors.Is(err, errPastTheProfile) {
				t.Fatalf("err = %v, want the launch to go on", err)
			}
			if ops, past := a.iamOps(); !past || strings.Join(ops, ",") != "GetInstanceProfile" {
				t.Errorf("IAM calls %v, went on %t: want one read of the profile, then the launch", ops, past)
			}
		})
		t.Run(name+"/spored-instance-profile deleted, set-up denied: refused at once", func(t *testing.T) {
			a := newReuseAccount()
			a.seedProfile(SporedInstanceProfileName, SporedRoleName)
			globalTeardown(t, a, true, map[string]string{SporedInstanceProfileName: SporedRoleName})
			a.iamErr = func(op string) error {
				if strings.HasPrefix(op, "Create") {
					return sdkanswer.Err("AccessDenied")
				}
				return nil
			}
			err := launch(context.Background(), a.client(), reuseConfig(SporedInstanceProfileName))
			var gone *profileGoneError
			if !errors.As(err, &gone) || gone.err == nil || !strings.Contains(err.Error(), "could not set it up again") ||
				!strings.Contains(err.Error(), "AccessDenied") {
				t.Fatalf("err = %v, want a refusal naming the profile as gone and why it could not be set up again", err)
			}
			if _, past := a.iamOps(); past {
				t.Error("the launch went on past a profile that is gone")
			}
		})
	}
}

// What does not change (spawn#1754): a launch on spawn's IAM whose process
// has waited out no global teardown makes no IAM call at all (--instance-
// profile names a profile, and spawn takes it, #550); nor does a launch on a
// profile no teardown of spawn's deletes, even after one; nor one on a
// profile spawn set up after the teardown it waited for. A check that cannot
// read the profile leaves the launch to EC2, as before.
func TestAReuseLaunchChecksItsProfileOnlyAfterAGlobalTeardown(t *testing.T) {
	ctx := context.Background()
	launch := reuseLaunches()["Launch"]
	t.Run("no teardown waited out", func(t *testing.T) {
		a := newReuseAccount()
		a.seedProfile(SporedInstanceProfileName, SporedRoleName)
		globalTeardown(t, a, false, nil)
		if err := launch(ctx, a.client(), reuseConfig(SporedInstanceProfileName)); !errors.Is(err, errPastTheProfile) {
			t.Fatalf("err = %v, want the launch to go on", err)
		}
		if ops, _ := a.iamOps(); len(ops) != 0 {
			t.Errorf("IAM calls %v: a reuse launch with no teardown waited out calls no IAM", ops)
		}
	})
	t.Run("not spawn's profile", func(t *testing.T) {
		a := newReuseAccount()
		globalTeardown(t, a, true, nil)
		c := a.client()
		if err := lifecyclemark.Mark(ctx, c.Config(), lifecyclemark.ScopeGlobal); err != nil {
			t.Fatal(err)
		}
		if lifecyclemark.TeardownWaitedOut(ctx, c.Config(), lifecyclemark.ScopeGlobal) == 0 {
			t.Fatal("the mark waited out no teardown: the test wants one that did")
		}
		if err := launch(ctx, c, reuseConfig("my-team-profile")); !errors.Is(err, errPastTheProfile) {
			t.Fatalf("err = %v, want the launch to go on", err)
		}
		if ops, _ := a.iamOps(); len(ops) != 0 {
			t.Errorf("IAM calls %v: no teardown of spawn's deletes my-team-profile, so nothing is checked", ops)
		}
	})
	t.Run("set up after the teardown", func(t *testing.T) {
		a := newReuseAccount()
		a.seedProfile(SporedInstanceProfileName, SporedRoleName)
		globalTeardown(t, a, true, map[string]string{SporedInstanceProfileName: SporedRoleName})
		c := a.client()
		if _, err := c.SetupSporedIAMRole(ctx); err != nil {
			t.Fatal(err)
		}
		before, _ := a.iamOps()
		if err := launch(ctx, c, reuseConfig(SporedInstanceProfileName)); !errors.Is(err, errPastTheProfile) {
			t.Fatalf("err = %v, want the launch to go on", err)
		}
		if after, _ := a.iamOps(); len(after) != len(before) {
			t.Errorf("IAM calls %v after the set-up: the profile spawn set up after the teardown is not checked again", after[len(before):])
		}
	})
	t.Run("the check cannot tell", func(t *testing.T) {
		a := newReuseAccount()
		a.seedProfile("spawn-instance-0123abcd", "spawn-instance-0123abcd")
		globalTeardown(t, a, true, nil)
		a.iamErr = func(op string) error {
			if op == "GetInstanceProfile" {
				return sdkanswer.Err("AccessDenied")
			}
			return nil
		}
		if err := launch(ctx, a.client(), reuseConfig("spawn-instance-0123abcd")); !errors.Is(err, errPastTheProfile) {
			t.Fatalf("err = %v, want the launch to go on to EC2, which decides", err)
		}
	})
}
