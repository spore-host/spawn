package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/instancerole"
)

// #1763: `--iam-role spored-instance-role --iam-policy …` went through
// CreateOrGetInstanceProfile, which wrote that launch's policies onto the role
// every spored instance in the account uses.

// CreateOrGetInstanceProfile refuses a spored-* role name itself, before any
// AWS call, whoever calls it: the shared role and profile names, any other name
// in the family, and each in another case, which IAM takes for the same name.
func TestCreateOrGetInstanceProfileRefusesASporedRoleNameBeforeAnyAWSCall(t *testing.T) {
	for _, name := range []string{
		SporedRoleName,
		SporedInstanceProfileName,
		"spored-anything",
		"Spored-Instance-Role",
		"SPORED-INSTANCE-ROLE",
	} {
		t.Run(name, func(t *testing.T) {
			c, tr := countingClient()
			_, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{
				RoleName: name,
				Policies: []string{"s3:ReadOnly"},
			})
			if !errors.Is(err, ErrSporedRoleReserved) {
				t.Fatalf("CreateOrGetInstanceProfile(RoleName %q) = %v, want ErrSporedRoleReserved", name, err)
			}
			if n := tr.n.Load(); n != 0 {
				t.Errorf("made %d AWS request(s) before refusing; want 0", n)
			}
		})
	}
}

// The nested-spawn refusal (#1375) is not escaped by changing case either.
func TestCreateOrGetInstanceProfileRefusesANestedRoleNameInAnyCase(t *testing.T) {
	c, tr := countingClient()
	name := strings.ToUpper(NestedSpawnRoleName())
	_, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: name, Policies: []string{"s3:ReadOnly"}})
	if !errors.Is(err, ErrNestedSpawnRoleReserved) {
		t.Fatalf("CreateOrGetInstanceProfile(RoleName %q) = %v, want ErrNestedSpawnRoleReserved", name, err)
	}
	if n := tr.n.Load(); n != 0 {
		t.Errorf("made %d AWS request(s) before refusing; want 0", n)
	}
}

// The guard does not reach the names spawn gives its own roles through the
// same call (the app role, a pool's role, the hash-named default) or a name a
// user chose: each goes on to IAM.
func TestCreateOrGetInstanceProfileTakesSpawnsOwnAndUsersRoleNames(t *testing.T) {
	for _, name := range []string{"", AppRoleName, instancerole.PoolWorkerRoleName("run-1763"), "my-job-role", "sporedish-role"} {
		t.Run(name, func(t *testing.T) {
			c, tr := countingClient()
			_, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: name, Policies: []string{"s3:ReadOnly"}})
			if errors.Is(err, ErrSporedRoleReserved) || errors.Is(err, ErrSpawnInstanceRoleReserved) || errors.Is(err, ErrNestedSpawnRoleReserved) {
				t.Fatalf("CreateOrGetInstanceProfile(RoleName %q) was refused: %v", name, err)
			}
			if n := tr.n.Load(); n == 0 {
				t.Errorf("RoleName %q made no AWS request (err = %v); it should have gone on to IAM", name, err)
			}
		})
	}
}

// What a user may name with --iam-role: nothing in spored-* or
// spawn-instance-*, in any case; anything else.
func TestCheckCallerRoleName(t *testing.T) {
	cases := []struct {
		role string
		want error // nil: accepted
	}{
		{"", nil},
		{"my-job-role", nil},
		{"spawnd-role", nil},
		{"sporedish-role", nil},
		{"spawn-instances", nil},
		{SporedRoleName, ErrSporedRoleReserved},
		{SporedInstanceProfileName, ErrSporedRoleReserved},
		{"spored-x", ErrSporedRoleReserved},
		{"Spored-Instance-Role", ErrSporedRoleReserved},
		{"spawn-instance-0123abcd", ErrSpawnInstanceRoleReserved},
		{"Spawn-Instance-0123ABCD", ErrSpawnInstanceRoleReserved},
		{instancerole.PoolWorkerRoleName("run-1763"), ErrSpawnInstanceRoleReserved},
		{AppRoleName, ErrSpawnInstanceRoleReserved},
		{"spawn-instance-mine", ErrSpawnInstanceRoleReserved},
		{NestedSpawnRoleName(), ErrNestedSpawnRoleReserved},
		{strings.ToUpper(NestedSpawnRoleName()), ErrNestedSpawnRoleReserved},
	}
	for _, tc := range cases {
		err := CheckCallerRoleName("--iam-role", tc.role)
		if tc.want == nil {
			if err != nil {
				t.Errorf("CheckCallerRoleName(%q) = %v, want accepted", tc.role, err)
			}
			continue
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("CheckCallerRoleName(%q) = %v, want %v", tc.role, err, tc.want)
		}
	}
}

// Each refusal names the flag and the role, and points at a role name of the
// user's own instead, and at --instance-profile for attaching one unchanged.
func TestReservedRoleRefusalsPointAtARoleOfYourOwn(t *testing.T) {
	for _, role := range []string{SporedRoleName, "spawn-instance-0123abcd"} {
		err := CheckCallerRoleName("--iam-role", role)
		if err == nil {
			t.Fatalf("CheckCallerRoleName(%q) accepted", role)
		}
		for _, want := range []string{`--iam-role "` + role + `"`, "--iam-role <your-job>-role", "leave --iam-role out", "--instance-profile"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal of %q: %q does not say %q", role, err, want)
			}
		}
	}
}
