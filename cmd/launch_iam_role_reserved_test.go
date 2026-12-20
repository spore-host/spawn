package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/instancerole"
)

// #1763: spawn writes a launch's policies onto the role --iam-role names
// (CreateOrGetInstanceProfile), so --iam-role naming one of spawn's own roles
// changed the grants of every other launch using it: the shared
// spored-instance-role above all.

// Gate: every launch path refuses an --iam-role naming a spored-* or
// spawn-instance-* role, before any AWS call.
func TestLaunchRefusesAnIAMRoleNamingSpawnsOwnRoleBeforeAnyAWSCall(t *testing.T) {
	sweepFile := filepath.Join(t.TempDir(), "sweep.json")
	if err := os.WriteFile(sweepFile, []byte(`{"defaults": {"instance_type": "t3.micro", "region": "us-east-1", "ttl": "1h"},
	          "params": [{"x": 1}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []struct {
		name  string
		flags [][2]string
	}{
		{"single launch", [][2]string{{"iam-policy", "s3:ReadOnly"}}},
		{"single launch, role only", nil},
		{"dry run", [][2]string{{"iam-policy", "s3:ReadOnly"}, {"dry-run", "true"}}},
		{"job array", [][2]string{{"iam-policy", "s3:ReadOnly"}, {"count", "3"}, {"job-array-name", "arr"}}},
		{"sweep from a param file", [][2]string{{"iam-policy", "s3:ReadOnly"}, {"param-file", sweepFile}}},
		{"inline sweep", [][2]string{{"iam-policy", "s3:ReadOnly"}, {"params", `{"params": [{"x": 1}]}`}}},
		{"batch queue", [][2]string{{"batch-queue", "queue.json"}}},
		{"with --instance-profile", [][2]string{{"instance-profile", "my-profile"}}},
	}
	roles := []struct {
		role string
		want error
	}{
		{aws.SporedRoleName, aws.ErrSporedRoleReserved},
		{"Spored-Instance-Role", aws.ErrSporedRoleReserved},
		{aws.SporedInstanceProfileName, aws.ErrSporedRoleReserved},
		{"spawn-instance-0123abcd", aws.ErrSpawnInstanceRoleReserved},
		{aws.AppRoleName, aws.ErrSpawnInstanceRoleReserved},
		{instancerole.PoolWorkerRoleName("run-1763"), aws.ErrSpawnInstanceRoleReserved},
	}
	for _, p := range paths {
		for _, r := range roles {
			t.Run(p.name+"/"+r.role, func(t *testing.T) {
				keepLaunchGlobals(t)
				prevYes := autoYes
				t.Cleanup(func() { autoYes = prevYes })
				autoYes = true
				setFlag(t, launchCmd, "instance-type", "t3.micro")
				setFlag(t, launchCmd, "region", "us-east-1")
				setFlag(t, launchCmd, "name", "job")
				setFlag(t, launchCmd, "ttl", "1h")
				setFlag(t, launchCmd, "iam-role", r.role)
				for _, f := range p.flags {
					setFlag(t, launchCmd, f[0], f[1])
				}
				calls := 0
				t.Setenv("AWS_ENDPOINT_URL", countingAWSEndpoint(t, &calls))
				t.Setenv("AWS_MAX_ATTEMPTS", "1")
				err := runLaunch(launchCmd, nil)
				if !errors.Is(err, r.want) {
					t.Fatalf("launch --iam-role %s: err = %v, want %v", r.role, err, r.want)
				}
				if !strings.Contains(err.Error(), "--iam-role") {
					t.Errorf("refusal %q does not name --iam-role", err)
				}
				if calls != 0 {
					t.Errorf("the refused launch made %d AWS call(s) first", calls)
				}
			})
		}
	}
}

// The control: a role name of the user's own is not refused, and the launch
// goes on to AWS. Without it the gate above would pass against a check that
// refused every --iam-role.
func TestLaunchTakesAnIAMRoleOfTheUsersOwn(t *testing.T) {
	keepLaunchGlobals(t)
	prevYes := autoYes
	t.Cleanup(func() { autoYes = prevYes })
	autoYes = true
	setFlag(t, launchCmd, "instance-type", "t3.micro")
	setFlag(t, launchCmd, "region", "us-east-1")
	setFlag(t, launchCmd, "name", "job")
	setFlag(t, launchCmd, "ttl", "1h")
	setFlag(t, launchCmd, "iam-role", "my-job-role")
	setFlag(t, launchCmd, "iam-policy", "s3:ReadOnly")
	calls := 0
	t.Setenv("AWS_ENDPOINT_URL", countingAWSEndpoint(t, &calls))
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	err := runLaunch(launchCmd, nil)
	if errors.Is(err, aws.ErrSporedRoleReserved) || errors.Is(err, aws.ErrSpawnInstanceRoleReserved) {
		t.Fatalf("launch --iam-role my-job-role was refused: %v", err)
	}
	if calls == 0 {
		t.Errorf("launch --iam-role my-job-role made no AWS call (err = %v); it should have gone on to launch", err)
	}
}

// Gate: a resume does not re-create a gone profile from a checkpoint whose
// recorded --iam-role is one launch now refuses (written before #1763): it
// would write the sweep's policies onto spawn's own role again. Nothing is
// created, and the refusal says why.
func TestResumeDoesNotRecreateARecordedSpawnOwnedRole(t *testing.T) {
	for _, tc := range []struct {
		role string
		want error
	}{
		{aws.SporedRoleName, aws.ErrSporedRoleReserved},
		{"spawn-instance-0123abcd", aws.ErrSpawnInstanceRoleReserved},
	} {
		t.Run(tc.role, func(t *testing.T) {
			cfg := aws.IAMRoleConfig{RoleName: tc.role, Policies: []string{"s3:ReadOnly"}}
			rec, err := newSweepIAMRole(tc.role, cfg, "--iam-role "+tc.role+" --iam-policy s3:ReadOnly")
			if err != nil {
				t.Fatal(err)
			}
			var log []string
			iam := &fakeProfileIAM{exists: map[string]bool{}, log: &log}
			err = ensureResumeProfiles(context.Background(), iam, rec, "p", []*aws.LaunchConfig{{IamInstanceProfile: tc.role}})
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "Nothing was launched") {
				t.Fatalf("err = %v, want %v and that nothing was launched", err, tc.want)
			}
			if len(iam.created) != 0 {
				t.Fatalf("re-created %+v from a refused --iam-role", iam.created)
			}
		})
	}
	// A recorded role of the user's own is still re-created, as before.
	cfg := aws.IAMRoleConfig{RoleName: "my-job-role", Policies: []string{"s3:ReadOnly"}}
	rec, err := newSweepIAMRole("my-job-role", cfg, "--iam-role my-job-role --iam-policy s3:ReadOnly")
	if err != nil {
		t.Fatal(err)
	}
	iam := &fakeProfileIAM{exists: map[string]bool{}}
	if err := ensureResumeProfiles(context.Background(), iam, rec, "p", []*aws.LaunchConfig{{IamInstanceProfile: "my-job-role"}}); err != nil {
		t.Fatalf("resume with a recorded role of the user's own: %v", err)
	}
	if len(iam.created) != 1 || iam.created[0].RoleName != "my-job-role" {
		t.Fatalf("created %+v, want my-job-role re-created", iam.created)
	}
}
