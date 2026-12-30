package aws

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// spawn#1772: IAM does not distinguish names by case, so GetRole on
// "Spawn-Instance-Nested-x" finds spawn-instance-nested-x. A check that
// refuses a family of names, or holds it to a rule, must ignore case too, or a
// mixed-case spelling walks past it while naming the same role.

// mixedCaseNested are spellings of one nested-spawn role name that IAM takes
// for the same name.
func mixedCaseNested() []string {
	n := NestedSpawnRoleName()
	suffix := strings.TrimPrefix(n, NestedSpawnRolePrefix)
	return []string{
		strings.ToUpper(n),
		"Spawn-Instance-Nested-" + suffix,
		"spawn-instance-NESTED-" + suffix,
	}
}

func TestIsNestedSpawnRoleIgnoresCase(t *testing.T) {
	for _, name := range append([]string{NestedSpawnRoleName()}, mixedCaseNested()...) {
		if !IsNestedSpawnRole(name) {
			t.Errorf("IsNestedSpawnRole(%q) = false; IAM takes it for %s", name, NestedSpawnRoleName())
		}
	}
	// The control: names outside the family, in any case, are not nested.
	for _, name := range []string{"", "spawn-instance-nested", "Spawn-Instance-0123abcd", SporedRoleName, "my-nested-role"} {
		if IsNestedSpawnRole(name) {
			t.Errorf("IsNestedSpawnRole(%q) = true; it is not a nested-spawn role", name)
		}
	}
}

// The --ttl rule (#1375) holds for every spelling, and so does Client.Launch,
// the backstop every SDK caller reaches: refused before any AWS call.
func TestNestedSpawnTTLRuleHoldsForMixedCaseNames(t *testing.T) {
	for _, name := range mixedCaseNested() {
		if err := CheckNestedSpawnTTL("--instance-profile", name, ""); !errors.Is(err, ErrNestedSpawnNeedsTTL) {
			t.Errorf("CheckNestedSpawnTTL(%q, no ttl) = %v, want ErrNestedSpawnNeedsTTL", name, err)
		}
		c, tr := countingClient()
		_, err := c.Launch(context.Background(), LaunchConfig{
			InstanceType:       "m7i.large",
			Region:             "us-east-1",
			AMI:                "ami-12345678",
			IamInstanceProfile: name,
			IdleTimeout:        "1h",
		})
		if !errors.Is(err, ErrNestedSpawnNeedsTTL) {
			t.Errorf("Launch with instance profile %q and no ttl = %v, want the nested-spawn TTL refusal", name, err)
		}
		if n := tr.n.Load(); n != 0 {
			t.Errorf("Launch with %q made %d AWS request(s) before refusing; want 0", name, n)
		}
	}
}

// NestedSpawnRoleFromCallerARN matches exactly, on purpose. STS reports the
// name as IAM stores it, and spawn stores its nested roles in lower case. A
// caller counted as nested hands its own role to a --nested-spawn child and
// imports session keys, which the key-pair sweep deletes, so a role spawn did
// not create is not counted.
func TestNestedSpawnRoleFromCallerARNMatchesTheStoredNameExactly(t *testing.T) {
	n := NestedSpawnRoleName()
	if got, ok := NestedSpawnRoleFromCallerARN("arn:aws:sts::123456789012:assumed-role/" + n + "/i-0abc"); !ok || got != n {
		t.Fatalf("NestedSpawnRoleFromCallerARN(spawn's own nested role) = %q, %v; want %q, true", got, ok, n)
	}
	for _, name := range mixedCaseNested() {
		arn := "arn:aws:sts::123456789012:assumed-role/" + name + "/i-0abc"
		if got, ok := NestedSpawnRoleFromCallerARN(arn); ok || got != "" {
			t.Errorf("NestedSpawnRoleFromCallerARN(%q) = %q, %v; want a role stored as %q not counted as nested", arn, got, ok, name)
		}
	}
}

// cleanup's guard keeps the shared spored identity whatever its stored case.
// It keeps, so ignoring case keeps more and never deletes more. cleanup
// selects IAM resources by the spawn:managed tag, not by name, so a
// "Spored-Instance-Role" a pre-#1763 --iam-role created (tagged, and adopted
// by SetupSporedIAMRole, since GetRole ignores case) reaches it.
func TestSharedSporedIdentityIsKeptWhateverItsCase(t *testing.T) {
	for _, r := range []ManagedResource{
		{Service: "iam", ResourceType: "role", ID: "Spored-Instance-Role", Tags: spawnT()},
		{Service: "iam", ResourceType: "role", ID: "SPORED-INSTANCE-ROLE", Tags: spawnT()},
		{Service: "iam", ResourceType: "instance-profile", ID: "Spored-Instance-Profile", Tags: spawnT()},
	} {
		if !IsSharedSporedIdentity(r) {
			t.Errorf("IsSharedSporedIdentity(%s %s) = false; IAM takes it for spawn's shared identity", r.ResourceType, r.ID)
		}
		if IsLikelyOrphan(r, false) {
			t.Errorf("%s %s is an orphan in an idle account: 'spawn cleanup --yes' would delete the shared identity", r.ResourceType, r.ID)
		}
	}
	// The control: a per-run role is still reclaimable.
	if perRun := (ManagedResource{Service: "iam", ResourceType: "role", ID: "spawn-instance-b4848ca7", Tags: spawnT()}); !IsLikelyOrphan(perRun, false) {
		t.Error("a per-run spawn-instance-<hash> role is no longer an orphan in an idle account")
	}
}
