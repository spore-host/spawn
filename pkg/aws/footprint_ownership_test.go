package aws

import (
	"slices"
	"testing"

	"github.com/spore-host/libs/footprint"
	libtags "github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// spawn#1658: a row of spore.host's own service that makes no claim of
// spawn's (spore-host:role=service, not spore-host:managed-by=spawn) is not
// spawn's and is left out of the report, unless it depends on a row that is
// listed, directly or through another such row: then it stays, foreign, so
// that a plan keeps what it depends on. One that also carries spawn's tag is
// listed, as foreign.
func TestFootprintLeavesOutTheServicesOwnRows(t *testing.T) {
	svc := map[string]string{libtags.Role: libtags.RoleService, "spawn:managed": "true", libtags.Component: "ttl-reaper"}
	row := func(name string, tg map[string]string, deps ...string) footprint.Resource {
		r := footprint.Resource{ARN: "arn:aws:iam::" + fpAcct + ":role/" + name, Type: fs.TypeRole, Region: fs.RegionGlobal, Name: name,
			Tags: tg, DependsOn: deps}
		fs.Finish(&r, fs.Facts{Account: fpAcct})
		return r
	}
	policy := footprint.Resource{ARN: "arn:aws:iam::" + fpAcct + ":policy/spore-host/spored-policy-v3", Type: fs.TypeManagedPolicy,
		Region: fs.RegionGlobal, Name: "spored-policy-v3", Tags: spawnT()}
	fs.Finish(&policy, fs.Facts{Account: fpAcct, Residue: "attached only to 1 role(s) listed here"})
	usesPolicy := row("spawn-svc-uses-policy", svc, policy.ARN)
	res := []footprint.Resource{
		row("spawn-instance-a", spawnT()),
		policy,
		usesPolicy,
		row("spawn-svc-chain", svc, usesPolicy.ARN),
		row("spawn-svc-alone", svc),
		row("spawn-svc-unlisted-dep", svc, "arn:aws:iam::"+fpAcct+":policy/service-role/AWSLambdaBasicExecutionRole"),
		row("spawn-svc-and-spawns", spawnT(libtags.Role, libtags.RoleService)),
	}
	got := withoutServiceOnly(res)
	var names []string
	for _, r := range got {
		names = append(names, r.Name)
	}
	want := []string{"spawn-instance-a", "spored-policy-v3", "spawn-svc-uses-policy", "spawn-svc-chain", "spawn-svc-and-spawns"}
	if !slices.Equal(names, want) {
		t.Fatalf("listed %v, want %v", names, want)
	}
	for _, r := range got {
		if fs.ServiceOnly(r.Tags) || r.Name == "spawn-svc-and-spawns" {
			if r.Ownership != footprint.OwnershipForeign || r.Deletable {
				t.Errorf("%s: ownership %s deletable %v; a service row kept for what it depends on is foreign and never deleted",
					r.Name, r.Ownership, r.Deletable)
			}
		}
	}
}
