package aws

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/sporetags"
)

// spawn's library creates IAM for other tools (calque's real-run role and
// profile, lagotto's before v0.73), and stamped spawn's legacy ownership pair
// on all of it, so those resources carried two owners' claims (spawn#1800).

// spawnLegacyKeys are the spawn:* keys iamTagMap writes on spawn's own IAM.
var spawnLegacyKeys = []string{"spawn:managed", "spawn:created-by", "spawn:created-at", "spawn:created"}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// calqueRealRunTags is what calque's RealRunInstanceProfile passes as
// IAMRoleConfig.Tags (calquetags.For with a bucket scope).
func calqueRealRunTags() map[string]string {
	return map[string]string{
		libtags.ManagedBy: "calque",
		libtags.Scope:     "bucket:results",
		libtags.Created:   "2026-12-01T00:00:00Z",
		libtags.Schema:    libtags.SchemaVersion,
		"calque:managed":  "true",
	}
}

// Another tool's role or profile gets none of spawn's spawn:* keys, and a
// spawn:managed or spawn:created-by the caller passed is dropped: the
// caller's claim is the only one. Its spore-host:* keys win as before, and
// the ones it left out are filled in.
func TestIAMTagMap_AnotherToolsRoleCarriesNoSpawnClaim(t *testing.T) {
	c := &Client{}
	for _, tc := range []struct {
		name   string
		caller map[string]string
		want   map[string]string // the exact result, but for spore-host:created when filled
	}{
		{"calque's real-run role", calqueRealRunTags(), calqueRealRunTags()},
		{"calque's, passing spawn's pair itself", func() map[string]string {
			m := calqueRealRunTags()
			m["spawn:managed"], m["spawn:created-by"] = "true", "spawn"
			return m
		}(), calqueRealRunTags()},
		{"lagotto's instance role", map[string]string{libtags.ManagedBy: "lagotto", "lagotto:managed": "instance-profile"},
			map[string]string{libtags.ManagedBy: "lagotto", "lagotto:managed": "instance-profile",
				libtags.Scope: sporetags.ScopeGlobal, libtags.Schema: libtags.SchemaVersion, libtags.Created: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(tc.caller)
			got := c.iamTagMap(tc.caller)
			for _, k := range spawnLegacyKeys {
				if v, ok := got[k]; ok {
					t.Errorf("%s=%q on another tool's IAM: spawn's claim beside %s=%s", k, v, libtags.ManagedBy, got[libtags.ManagedBy])
				}
			}
			if !reflect.DeepEqual(keysOf(got), keysOf(tc.want)) {
				t.Errorf("keys = %v, want %v", keysOf(got), keysOf(tc.want))
			}
			for k, v := range tc.want {
				if v != "" && got[k] != v {
					t.Errorf("%s = %q, want %q", k, got[k], v)
				}
			}
			if len(tc.caller) != before {
				t.Errorf("the caller's tag map was modified: %v", tc.caller)
			}
			if tool, ok := sporetags.OtherOwner(got); !ok || string(tool) != tc.caller[libtags.ManagedBy] {
				t.Errorf("OtherOwner = %q, %v; want the caller's tool", tool, ok)
			}
		})
	}
}

// spawn's own IAM, with no caller tags, a caller's tags that name no owner,
// or the caller's managed-by=spawn, is tagged exactly as before #1800.
func TestIAMTagMap_SpawnsOwnKeySetIsUnchanged(t *testing.T) {
	base := []string{"spawn:created", "spawn:created-at", "spawn:created-by", "spawn:managed",
		libtags.Created, libtags.ManagedBy, libtags.Schema, libtags.Scope}
	c := &Client{}
	for _, tc := range []struct {
		name   string
		caller map[string]string
		want   []string
	}{
		{"no caller tags", nil, base},
		{"empty caller tags", map[string]string{}, base},
		{"a caller's tags naming no owner", map[string]string{"team": "research"}, append([]string{"team"}, base...)},
		{"the caller's managed-by=spawn", map[string]string{libtags.ManagedBy: "spawn"}, base},
		{"spawn's own purpose tag (the app role)", map[string]string{"spawn:purpose": "app"}, append([]string{"spawn:purpose"}, base...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := c.iamTagMap(tc.caller)
			want := append([]string(nil), tc.want...)
			sort.Strings(want)
			if !reflect.DeepEqual(keysOf(got), want) {
				t.Errorf("keys = %v, want %v", keysOf(got), want)
			}
			if got["spawn:managed"] != "true" || got["spawn:created-by"] != "spawn" {
				t.Errorf("spawn:managed=%q spawn:created-by=%q, want true and spawn", got["spawn:managed"], got["spawn:created-by"])
			}
			if _, err := time.Parse(time.RFC3339, got["spawn:created-at"]); err != nil || got["spawn:created"] != got["spawn:created-at"] {
				t.Errorf("spawn:created-at=%q spawn:created=%q, want one RFC 3339 stamp in both", got["spawn:created-at"], got["spawn:created"])
			}
			if got[libtags.ManagedBy] != "spawn" || got[libtags.Scope] != sporetags.ScopeGlobal || got[libtags.Schema] != libtags.SchemaVersion {
				t.Errorf("spore-host:* = %v", got)
			}
		})
	}
	// buildIAMTags is the same set as a tag list.
	if got, want := len(c.buildIAMTags(nil)), len(base); got != want {
		t.Errorf("buildIAMTags(nil) has %d tags, want %d", got, want)
	}
}

// seedIAMPair puts a role and its same-name instance profile, holding it, in
// the model, as an earlier run left them: capped by spawn's boundary.
func (m *iamModel) seedIAMPair(name string, roleTags, profileTags map[string]string) {
	m.roles[name] = &modelRole{tags: roleTags, boundary: spawnInstanceBoundaryARN(m.partition, m.account),
		inline: map[string]string{}, attached: map[string]string{}}
	m.profiles[name] = &modelProfile{tags: profileTags, roles: []string{name}}
}

// The converge on a found role and profile (CreateOrGetInstanceProfile,
// #1652) writes only spore-host:* keys, so it adds spawn's claim to no other
// tool's role or profile, and it removes none either: a role spawn's library
// stamped before #1800 keeps what it carries (spawn never strips tags from
// what it does not own). spawn's own found role converges as before.
func TestCreateOrGetInstanceProfile_ConvergeFollowsTheOwnerRule(t *testing.T) {
	const calqueRole = "calque-real-run-0011223344556677"
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	calqueConfig := func() IAMRoleConfig {
		return IAMRoleConfig{RoleName: calqueRole, TrustServices: []string{"ec2"}, InlinePolicyJSON: policy, Tags: calqueRealRunTags()}
	}

	t.Run("an older calque's role, with no spawn tags", func(t *testing.T) {
		m := newIAMModel()
		m.seedBoundary()
		old := map[string]string{libtags.ManagedBy: "calque", "calque:managed": "true"}
		m.seedIAMPair(calqueRole, copyMap(old), copyMap(old))
		if _, err := m.client(t).CreateOrGetInstanceProfile(context.Background(), calqueConfig()); err != nil {
			t.Fatalf("CreateOrGetInstanceProfile: %v", err)
		}
		if m.called("TagRole") == 0 || m.called("TagInstanceProfile") == 0 {
			t.Fatalf("the converge did not run (TagRole %d, TagInstanceProfile %d)", m.called("TagRole"), m.called("TagInstanceProfile"))
		}
		for what, got := range map[string]map[string]string{"role": m.roles[calqueRole].tags, "profile": m.profiles[calqueRole].tags} {
			for _, k := range spawnLegacyKeys {
				if _, ok := got[k]; ok {
					t.Errorf("the converge wrote %s onto calque's %s: %v", k, what, got)
				}
			}
			if got[libtags.ManagedBy] != "calque" || got[libtags.Scope] != "bucket:results" || got[libtags.Schema] != libtags.SchemaVersion {
				t.Errorf("calque's %s tags = %v, want calque's managed-by with the missing spore-host:* keys added", what, got)
			}
		}
	})

	t.Run("a dual-claimed calque role is left as it is", func(t *testing.T) {
		m := newIAMModel()
		m.seedBoundary()
		dual := calqueRealRunTags()
		for k, v := range map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn",
			"spawn:created-at": "2026-11-01T00:00:00Z", "spawn:created": "2026-11-01T00:00:00Z"} {
			dual[k] = v
		}
		m.seedIAMPair(calqueRole, copyMap(dual), copyMap(dual))
		if _, err := m.client(t).CreateOrGetInstanceProfile(context.Background(), calqueConfig()); err != nil {
			t.Fatalf("CreateOrGetInstanceProfile: %v", err)
		}
		if n := m.called("UntagRole") + m.called("UntagInstanceProfile"); n != 0 {
			t.Errorf("%d untag calls: spawn removed tags from calque's role or profile: %v", n, m.calls)
		}
		for what, got := range map[string]map[string]string{"role": m.roles[calqueRole].tags, "profile": m.profiles[calqueRole].tags} {
			// Every key it carried keeps its value; the converge only adds
			// the spore-host:* keys it lacked (here spore-host:owner).
			for k, v := range dual {
				if got[k] != v {
					t.Errorf("calque's %s: %s = %q, want %q unchanged", what, k, got[k], v)
				}
			}
			for k := range got {
				if _, had := dual[k]; !had && !strings.HasPrefix(k, "spore-host:") {
					t.Errorf("calque's %s gained %s", what, k)
				}
			}
		}
	})

	t.Run("spawn's own per-task role converges as before", func(t *testing.T) {
		m := newIAMModel()
		m.seedBoundary()
		cfg := IAMRoleConfig{InlinePolicyJSON: policy}
		name := PredictedInstanceRoleName(cfg)
		old := map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn", "spawn:created-at": "2026-01-02T00:00:00Z"}
		m.seedIAMPair(name, copyMap(old), copyMap(old))
		if _, err := m.client(t).CreateOrGetInstanceProfile(context.Background(), cfg); err != nil {
			t.Fatalf("CreateOrGetInstanceProfile: %v", err)
		}
		for what, got := range map[string]map[string]string{"role": m.roles[name].tags, "profile": m.profiles[name].tags} {
			if got[libtags.ManagedBy] != "spawn" || got[libtags.Schema] != libtags.SchemaVersion {
				t.Errorf("spawn's %s tags = %v, want managed-by=spawn converged on", what, got)
			}
			for k, v := range old {
				if got[k] != v {
					t.Errorf("spawn's %s: %s = %q, want %q kept", what, k, got[k], v)
				}
			}
		}
	})
}

// dualClaimedCalque is calque's real-run role or profile as spawn's library
// left it before #1800, as the Resource Groups Tagging API reports it.
func dualClaimedCalque(resourceType string) ManagedResource {
	tags := calqueRealRunTags()
	tags["spawn:managed"], tags["spawn:created-by"] = "true", "spawn"
	return ManagedResource{ARN: "arn:aws:iam::123456789012:" + resourceType + "/calque-real-run-0011223344556677",
		Service: "iam", ResourceType: resourceType, ID: "calque-real-run-0011223344556677", Tags: tags}
}

// `spawn orphans` and `spawn cleanup` find IAM by spawn:managed=true. A
// dual-claimed role or profile is calque's: never an orphan, and
// RemoveResource refuses it before any IAM call. spawn's own per-task pair
// is still reclaimable, and the rule reaches only IAM.
func TestCleanup_AnotherToolsDualClaimedIAMIsNotSpawns(t *testing.T) {
	for _, rt := range []string{"role", "instance-profile"} {
		r := dualClaimedCalque(rt)
		if tool, ok := OtherToolsIAM(r); !ok || tool != libtags.ToolCalque {
			t.Errorf("%s: OtherToolsIAM = %q, %v; want calque", rt, tool, ok)
		}
		if IsLikelyOrphan(r, false) || IsLikelyOrphan(r, true) {
			t.Errorf("calque's %s is an orphan: `spawn cleanup --yes` would delete it", rt)
		}
		m := newIAMModel()
		err := m.client(t).RemoveResource(context.Background(), r)
		if err == nil || !strings.Contains(err.Error(), "calque's, not spawn's") {
			t.Errorf("RemoveResource(calque's %s) = %v, want a refusal naming calque", rt, err)
		}
		if len(m.calls) != 0 {
			t.Errorf("RemoveResource(calque's %s) made IAM calls: %v", rt, m.calls)
		}
	}

	// spawn's own: tagged spore-host:managed-by=spawn.
	own := ManagedResource{Service: "iam", ResourceType: "role", ID: "spawn-instance-b4848ca7",
		Tags: map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn", libtags.ManagedBy: "spawn"}}
	if isOtherToolsIAM(own) || !IsLikelyOrphan(own, false) {
		t.Errorf("spawn's own per-task role (%v) is no longer an orphan in an idle account", own.Tags)
	}
	m := newIAMModel()
	if err := m.client(t).RemoveResource(context.Background(), own); err != nil || m.called("DeleteRole") != 1 {
		t.Errorf("RemoveResource(spawn's own role) = %v, DeleteRole calls %d; want it deleted", err, m.called("DeleteRole"))
	}

	// spawn#1658: the legacy tags alone are no claim of spawn's. Such a role
	// is not an orphan, and RemoveResource refuses it before any IAM call.
	legacy := ManagedResource{Service: "iam", ResourceType: "role", ID: "spawn-instance-b4848ca7",
		Tags: map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}}
	if IsLikelyOrphan(legacy, false) {
		t.Error("a role tagged spawn:managed alone is an orphan: `spawn cleanup --yes` would delete it")
	}
	m = newIAMModel()
	err := m.client(t).RemoveResource(context.Background(), legacy)
	if err == nil || !strings.Contains(err.Error(), "is not tagged "+libtags.ManagedBy+"=spawn") {
		t.Errorf("RemoveResource(spawn:managed-only role) = %v, want a refusal naming %s=spawn", err, libtags.ManagedBy)
	}
	if len(m.calls) != 0 {
		t.Errorf("RemoveResource(spawn:managed-only role) made IAM calls: %v", m.calls)
	}

	// The IAM rule is IAM's, but the refusal reaches everything: an Elastic
	// IP spawn's library allocated for another tool's launch carries that
	// tool's managed-by, and is that tool's.
	eip := ManagedResource{Service: "ec2", ResourceType: "address", ID: "eipalloc-1", State: "unassociated",
		LaunchInstanceState: LaunchInstanceGone,
		Tags:                map[string]string{"spawn:managed": "true", libtags.ManagedBy: "calque", ElasticIPInstanceTagKey: "i-1"}}
	if isOtherToolsIAM(eip) {
		t.Error("the IAM rule reached an Elastic IP")
	}
	if tool, ok := OtherTool(eip); !ok || tool != libtags.ToolCalque {
		t.Errorf("OtherTool(calque's launch address) = %q, %v; want calque", tool, ok)
	}
	if IsOrphanedSpawnAddress(eip) {
		t.Error("calque's launch address is spawn's orphan: `spawn cleanup --elastic-ips` would release it")
	}
	if err := (&Client{}).RemoveResource(context.Background(), eip); err == nil || !strings.Contains(err.Error(), "spawn does not own it") {
		t.Errorf("RemoveResource(calque's launch address) = %v, want a refusal", err)
	}
}
