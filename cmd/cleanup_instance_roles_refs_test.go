package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/instancerole/instanceroletest"
)

func runScenarioRolesCleanup(t *testing.T, s *instanceroletest.Scenario, dryRun bool) (string, error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	savedDry, savedYes := cleanupDryRun, cleanupYes
	t.Cleanup(func() { cleanupDryRun, cleanupYes = savedDry, savedYes })
	cleanupDryRun, cleanupYes = dryRun, true
	var out bytes.Buffer
	c := &cobra.Command{}
	c.SetOut(&out)
	c.SetErr(&out)
	err := runCleanupInstanceRoles(context.Background(), c, s.IAM, nil, s.EC2Clients(),
		[]instancerole.ReferenceSource{s.Source()}, s.Now)
	return out.String(), err
}

// Gate (#1378): `spawn cleanup --instance-roles` deletes exactly what the
// shared scenario says, the same answer the reaper gives on it
// (TestInstanceRoleSweepAgreesWithTheCLI), and its preview says why each
// schedule-named role is kept.
func TestCleanupInstanceRolesAgreesWithTheReaper(t *testing.T) {
	dry := instanceroletest.New()
	out, err := runScenarioRolesCleanup(t, dry, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.IAM.Mutated) != 0 {
		t.Errorf("--dry-run changed IAM: %q", dry.IAM.Mutated)
	}
	for role, why := range instanceroletest.WantReferenced {
		found := false
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, role) && strings.Contains(line, "keep") && strings.Contains(line, why) {
				found = true
			}
		}
		if !found {
			t.Errorf("preview does not keep %s as %q:\n%s", role, why, out)
		}
	}

	s := instanceroletest.New()
	if out, err = runScenarioRolesCleanup(t, s, false); err != nil {
		t.Fatal(err)
	}
	if got, want := instanceroletest.Joined(s.IAM.DeletedSorted()), instanceroletest.Joined(instanceroletest.WantDeleted); got != want {
		t.Errorf("cleanup deleted %s, want %s\n%s", got, want, out)
	}
}

// Gate (#1378): if the schedules cannot be read, the CLI deletes nothing and
// says so.
func TestCleanupInstanceRolesFailsClosedOnUnreadableSchedules(t *testing.T) {
	for name, brk := range map[string]func(*instanceroletest.Scenario){
		"access denied": func(s *instanceroletest.Scenario) {
			s.Schedules.Err = errors.New("AccessDeniedException: not authorized to perform dynamodb:Scan")
		},
		// #1795: only DynamoDB's typed not-found is a missing table.
		"not found, as text": func(s *instanceroletest.Scenario) {
			s.Schedules.Err = errors.New("ResourceNotFoundException: Requested resource not found")
		},
		"missing params object": func(s *instanceroletest.Scenario) {
			for k := range s.Schedules.Objects {
				if strings.Contains(k, "sched-defaults") {
					delete(s.Schedules.Objects, k)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := instanceroletest.New()
			brk(s)
			_, err := runScenarioRolesCleanup(t, s, false)
			if err == nil || !strings.Contains(err.Error(), "no IAM role was deleted") {
				t.Errorf("unreadable schedules: err %v, want a refusal saying no role was deleted", err)
			}
			if len(s.IAM.Mutated) != 0 {
				t.Errorf("deleted roles without the schedules: %q", s.IAM.Mutated)
			}
		})
	}
}

// Gate (#1795): a schedules table that does not exist names no role, so the
// CLI sweeps, as the reaper does on the same scenario
// (TestInstanceRoleSweepRunsWithoutASchedulesTable): it deletes what nothing
// else keeps, keeps the role an instance holds, and notes why no schedule
// keeps a role, with the setting to check if the schedules are elsewhere.
func TestCleanupInstanceRolesRunsWithoutASchedulesTable(t *testing.T) {
	s := instanceroletest.New()
	s.Schedules.Err = instanceroletest.NoScheduleTable()
	out, err := runScenarioRolesCleanup(t, s, false)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := instanceroletest.Joined(s.IAM.DeletedSorted()), instanceroletest.Joined(instanceroletest.WantDeletedWithoutSchedules); got != want {
		t.Errorf("cleanup deleted %s, want %s\n%s", got, want, out)
	}
	if n := strings.Count(out, "the table does not exist, so no schedule names a role"); n != 1 || !strings.Contains(out, "SPAWN_INFRA_PROFILE") {
		t.Errorf("want one note that the table does not exist, naming SPAWN_INFRA_PROFILE (got %d):\n%s", n, out)
	}
}
