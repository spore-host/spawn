package aws

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/instancerole"
)

// at makes tagClock, the launch's instant, t for the rest of the test.
func at(t *testing.T, when time.Time) {
	t.Helper()
	prev := tagClock
	tagClock = func() time.Time { return when }
	t.Cleanup(func() { tagClock = prev })
}

// lastLaunch is the profile's spawn:last-launch in m.
func (m *iamModel) lastLaunch(profile string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.profiles[profile]; ok {
		return p.tags[instancerole.LastLaunchTagKey]
	}
	return ""
}

// spawn#1739: every launch records itself on the instance profile it
// creates or reuses, since a profile's CreateDate does not show a launch
// reusing it, and a teardown's grace for a profile whose role is gone
// counts from the stamp. On create the stamp goes with CreateInstanceProfile
// itself; on reuse it is refreshed; and when the reused profile is empty
// (its role was deleted) it is written before the role is put back in it, so
// a teardown's last read before its delete sees this launch.
func TestCreateOrGetInstanceProfile_StampsTheLastLaunch(t *testing.T) {
	ctx := context.Background()
	m := newIAMModel()
	m.seedBoundary()
	c := m.client(t)
	cfg := IAMRoleConfig{Policies: []string{"s3:ReadOnly"}}

	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at(t, created)
	name, err := c.CreateOrGetInstanceProfile(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := m.lastLaunch(name), instancerole.FormatLastLaunch(created); got != want {
		t.Errorf("created: %s=%q, want %q", instancerole.LastLaunchTagKey, got, want)
	}
	if n := m.called("TagInstanceProfile"); n != 0 {
		t.Errorf("created: %d TagInstanceProfile call(s); the stamp goes with CreateInstanceProfile", n)
	}
	if _, onRole := m.roles[name].tags[instancerole.LastLaunchTagKey]; onRole {
		t.Error("the role carries the stamp; only the profile does")
	}

	reused := created.Add(72 * time.Hour)
	at(t, reused)
	if _, err := c.CreateOrGetInstanceProfile(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if got, want := m.lastLaunch(name), instancerole.FormatLastLaunch(reused); got != want {
		t.Errorf("reused: %s=%q, want %q (refreshed)", instancerole.LastLaunchTagKey, got, want)
	}

	// An orphan: an earlier teardown deleted the role and not the profile.
	m.mu.Lock()
	delete(m.roles, name)
	m.profiles[name].roles = nil
	m.calls = nil
	m.mu.Unlock()
	again := reused.Add(72 * time.Hour)
	at(t, again)
	if _, err := c.CreateOrGetInstanceProfile(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if got, want := m.lastLaunch(name), instancerole.FormatLastLaunch(again); got != want {
		t.Errorf("reused orphan: %s=%q, want %q", instancerole.LastLaunchTagKey, got, want)
	}
	m.mu.Lock()
	calls := slices.Clone(m.calls)
	roles := slices.Clone(m.profiles[name].roles)
	m.mu.Unlock()
	stamp, add := slices.Index(calls, "TagInstanceProfile"), slices.Index(calls, "AddRoleToInstanceProfile")
	if stamp < 0 || add < 0 || stamp > add {
		t.Errorf("calls %v: want the stamp (TagInstanceProfile) before the role is put back (AddRoleToInstanceProfile)", calls)
	}
	if !slices.Equal(roles, []string{name}) {
		t.Errorf("the reused profile holds %v, want its role back", roles)
	}
}

// The stamp is best-effort: a launch whose principal may not tag the
// profile goes on, says so once, and makes no further attempt. IAM's
// ConcurrentModification, another tag write on the profile in flight (a
// concurrent launch's stamp, in a fan-out), is not waited out or warned
// about. LimitExceeded, a profile at IAM's 50-tag limit, is warned about,
// although retryIAM takes it for success elsewhere.
func TestCreateOrGetInstanceProfile_TheStampIsBestEffort(t *testing.T) {
	ctx := context.Background()
	cfg := IAMRoleConfig{Policies: []string{"s3:ReadOnly"}}
	for _, c := range []struct {
		code  string
		warns bool
	}{{"AccessDenied", true}, {"ConcurrentModification", false}, {"LimitExceeded", true}} {
		t.Run(c.code, func(t *testing.T) {
			m := newIAMModel()
			m.seedBoundary()
			cl := m.client(t)
			name, err := cl.CreateOrGetInstanceProfile(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			m.mu.Lock()
			m.tagProfileErr = sdkanswer.Err(c.code)
			m.calls = nil
			m.mu.Unlock()
			var warned []string
			prev := warnStamp
			warnStamp = func(profile string, _ error) { warned = append(warned, profile) }
			t.Cleanup(func() { warnStamp = prev })

			if got, err := cl.CreateOrGetInstanceProfile(ctx, cfg); err != nil || got != name {
				t.Fatalf("reuse with the stamp refused: %q, %v; want the launch to go on", got, err)
			}
			if n := m.called("TagInstanceProfile"); n != 1 {
				t.Errorf("%d TagInstanceProfile call(s), want 1, not retried", n)
			}
			if (len(warned) == 1) != c.warns || len(warned) > 1 {
				t.Errorf("warned %v, want a warning: %v", warned, c.warns)
			}
		})
	}
}

// Only a per-task profile is stamped: teardown deletes no other, so a
// profile a user named (--iam-role) is left as it was, and a launch whose
// principal may not tag it is not warned that teardown will misjudge it.
func TestCreateOrGetInstanceProfile_StampsOnlyAPerTaskProfile(t *testing.T) {
	ctx := context.Background()
	m := newIAMModel()
	m.seedBoundary()
	c := m.client(t)
	cfg := IAMRoleConfig{RoleName: "my-lab-role", Policies: []string{"s3:ReadOnly"}}
	at(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	var warned []string
	prev := warnStamp
	warnStamp = func(profile string, _ error) { warned = append(warned, profile) }
	t.Cleanup(func() { warnStamp = prev })

	name, err := c.CreateOrGetInstanceProfile(ctx, cfg)
	if err != nil || name != "my-lab-role" {
		t.Fatalf("created %q, %v; want my-lab-role", name, err)
	}
	if got := m.lastLaunch(name); got != "" {
		t.Errorf("created: %s=%q on a user-named profile, want none", instancerole.LastLaunchTagKey, got)
	}

	m.mu.Lock()
	m.tagProfileErr = sdkanswer.Err("AccessDenied")
	m.calls = nil
	m.mu.Unlock()
	if _, err := c.CreateOrGetInstanceProfile(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if n := m.called("TagInstanceProfile"); n != 0 {
		t.Errorf("reused: %d TagInstanceProfile call(s) on a user-named profile, want 0", n)
	}
	if got := m.lastLaunch(name); got != "" {
		t.Errorf("reused: %s=%q on a user-named profile, want none", instancerole.LastLaunchTagKey, got)
	}
	if len(warned) != 0 {
		t.Errorf("warned %v, want no warning for a profile teardown never deletes", warned)
	}
}
