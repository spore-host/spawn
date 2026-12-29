package aws

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/instancerole"
)

// stampAPI is the IAM client StampLastLaunch is given in these tests: the
// model answers it.
func (m *iamModel) stampAPI() LastLaunchStampAPI {
	return iam.NewFromConfig(sdkanswer.Config("us-east-1", m.answer))
}

// spawn#1802: `spawn schedule create` and `resume` stamp, with
// StampLastLaunch, the profiles a schedule's params name, as a launch
// stamps one it reuses. Only spawn's own per-task profiles take the stamp:
// inside spawn-instance-*, carrying spore.host's ownership (spawn:managed,
// or spore-host:managed-by=spawn), and claimed by no other tool. Another
// tool's profile is read and not written, even one that also carries
// spawn:managed=true from before #1800. A name outside spawn-instance-* is
// not even read. An ARN and a repeat name the same profile, stamped once.
// A profile that does not exist is reported, not stamped.
func TestStampLastLaunchStampsOnlySpawnsOwnPerTaskProfiles(t *testing.T) {
	when := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	at(t, when)
	m := newIAMModel()
	for name, tags := range map[string]map[string]string{
		"spawn-instance-own":       {instancerole.ManagedTagKey: instancerole.ManagedTagValue},
		"spawn-instance-sporehost": {"spore-host:managed-by": "spawn"},
		"spawn-instance-calque":    {"spore-host:managed-by": "calque", instancerole.ManagedTagKey: instancerole.ManagedTagValue},
		"spawn-instance-untagged":  {},
		SporedInstanceProfileName:  {instancerole.ManagedTagKey: instancerole.ManagedTagValue},
		"spawnd-role":              {instancerole.ManagedTagKey: instancerole.ManagedTagValue},
	} {
		m.profiles[name] = &modelProfile{tags: tags}
	}
	names := []string{
		"spawn-instance-own",
		"arn:aws:iam::123456789012:instance-profile/spawn-instance-own",
		" spawn-instance-sporehost ",
		"spawn-instance-calque",
		"spawn-instance-untagged",
		SporedInstanceProfileName,
		"spawnd-role",
		"spawn-instance-gone",
	}
	stamped, failed := StampLastLaunch(context.Background(), m.stampAPI(), names)

	if want := []string{"spawn-instance-own", "spawn-instance-sporehost"}; !slices.Equal(stamped, want) {
		t.Errorf("stamped %v, want %v", stamped, want)
	}
	want := instancerole.FormatLastLaunch(when)
	for name := range m.profiles {
		got := m.lastLaunch(name)
		switch name {
		case "spawn-instance-own", "spawn-instance-sporehost":
			if got != want {
				t.Errorf("%s: %s=%q, want %q", name, instancerole.LastLaunchTagKey, got, want)
			}
		default:
			if got != "" {
				t.Errorf("%s was stamped %s=%q; it is not spawn's own per-task profile", name, instancerole.LastLaunchTagKey, got)
			}
		}
	}
	if len(failed) != 1 || failed["spawn-instance-gone"] == nil {
		t.Fatalf("failed = %v, want only spawn-instance-gone, which does not exist", failed)
	}
	if err := failed["spawn-instance-gone"]; !strings.Contains(err.Error(), "iam:GetInstanceProfile") || !isNoSuchEntity(err) {
		t.Errorf("spawn-instance-gone: %v, want the read's NoSuchEntity", err)
	}
	// Read: the five spawn-instance-* names, once each. Written: the two.
	if n := m.called("GetInstanceProfile"); n != 5 {
		t.Errorf("%d GetInstanceProfile calls, want 5: one per distinct spawn-instance-* name, none for the others", n)
	}
	if n := m.called("TagInstanceProfile"); n != 2 {
		t.Errorf("%d TagInstanceProfile calls, want 2", n)
	}
}

// The stamp is best-effort for StampLastLaunch's callers too: a refused
// write is returned, not fatal, and the caller warns and goes on. As for a
// launch (TestCreateOrGetInstanceProfile_TheStampIsBestEffort), IAM's
// ConcurrentModification is another stamp in flight, so not a failure; and
// LimitExceeded, which retryIAM takes for success, is a profile at IAM's
// tag limit that did not take the stamp, so it is.
func TestStampLastLaunchIsBestEffort(t *testing.T) {
	for _, c := range []struct {
		code   string
		failed bool
	}{{"AccessDenied", true}, {"ConcurrentModification", false}, {"LimitExceeded", true}} {
		t.Run(c.code, func(t *testing.T) {
			m := newIAMModel()
			m.profiles["spawn-instance-own"] = &modelProfile{tags: map[string]string{instancerole.ManagedTagKey: instancerole.ManagedTagValue}}
			m.tagProfileErr = sdkanswer.Err(c.code)
			stamped, failed := StampLastLaunch(context.Background(), m.stampAPI(), []string{"spawn-instance-own"})
			err := failed["spawn-instance-own"]
			if (err != nil) != c.failed {
				t.Fatalf("failed = %v, want a failure: %v", failed, c.failed)
			}
			if err != nil {
				if len(stamped) != 0 {
					t.Errorf("stamped %v, and its write failed", stamped)
				}
				var code interface{ ErrorCode() string }
				if !strings.Contains(err.Error(), "iam:TagInstanceProfile") || !errors.As(err, &code) || code.ErrorCode() != c.code {
					t.Errorf("err = %v, want the write's %s", err, c.code)
				}
			}
			if n := m.called("TagInstanceProfile"); n != 1 {
				t.Errorf("%d TagInstanceProfile calls, want 1: a refusal is not retried", n)
			}
		})
	}
}
