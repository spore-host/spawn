package aws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
)

// What spawn may do to an IAM role it finds rather than creates (#1780):
// the boundary on it, the tags on it and its instance profile, and the
// AdministratorRole opt-in that leaves an administrator's role as it is. Every
// boundary and launch test runs in the aws and the aws-us-gov partitions.

// testPartitions are the partitions the boundary and launch tests run in.
var testPartitions = []string{"aws", "aws-us-gov"}

// foreignBoundary is a permissions boundary an administrator set: a
// customer-managed policy that is not spawn's.
func foreignBoundary(partition string) string {
	return "arn:" + partition + ":iam::" + testAccount + ":policy/org-boundary"
}

// recorded is a model client that records every IAM operation it answers,
// so a test can say exactly what was written.
type recorded struct {
	mu  sync.Mutex
	ops []string
}

func (r *recorded) writes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var w []string
	for _, op := range r.ops {
		if !strings.HasPrefix(op, "Get") && !strings.HasPrefix(op, "List") {
			w = append(w, op)
		}
	}
	return w
}

func (r *recorded) count(op string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, o := range r.ops {
		if o == op {
			n++
		}
	}
	return n
}

// modelIn is an iamModel in partition, with a client recording the IAM
// operations it answers.
func modelIn(t *testing.T, partition string) (*iamModel, *Client, *recorded) {
	t.Helper()
	m := newIAMModel()
	m.partition = partition
	rec := &recorded{}
	cfg := sdkanswer.Config(regionIn(partition), func(service, op string, in any) (any, error) {
		if service == "IAM" {
			rec.mu.Lock()
			rec.ops = append(rec.ops, op)
			rec.mu.Unlock()
		}
		return m.answer(service, op, in)
	})
	return m, NewClientFromConfig(cfg), rec
}

func regionIn(partition string) string {
	if partition == "aws-us-gov" {
		return "us-gov-west-1"
	}
	return "us-east-1"
}

// adminRole puts an administrator's role in m: no spore.host tags, the given
// boundary ("" for none).
func adminRole(m *iamModel, name, boundary string) {
	m.roles[name] = &modelRole{tags: map[string]string{"owner": "admin"}, boundary: boundary,
		inline: map[string]string{}, attached: map[string]string{}}
}

// --- item 2: the boundary on a found role ------------------------------------

// Each row of the found-role boundary rule, where it lives (ensureRoleBoundary)
// and in each partition: no boundary gets spawn's, spawn's is left with no
// write, and another is refused with no write, naming the role, its boundary
// and spawn's.
func TestEnsureRoleBoundary_FoundRoleRows(t *testing.T) {
	type row struct {
		name, current, want string
		put, refused        bool
	}
	for _, p := range testPartitions {
		spawns := spawnInstanceBoundaryARN(p, testAccount)
		rows := []row{
			{"no boundary", "", spawns, true, false},
			{"spawn's boundary", spawns, spawns, false, false},
			{"another boundary", foreignBoundary(p), foreignBoundary(p), false, true},
		}
		if p != "aws" {
			// spawn's ARN in the aws partition is not spawn's boundary here.
			awsARN := spawnInstanceBoundaryARN("aws", testAccount)
			rows = append(rows, row{"spawn's ARN in the aws partition", awsARN, awsARN, false, true})
		}
		for _, c := range rows {
			t.Run(p+"/"+c.name, func(t *testing.T) {
				f := newBoundaryFake()
				f.roleBoundary = c.current
				err := ensureRoleBoundary(context.Background(), f, "team-gpu", p, testAccount)
				var foreign *ForeignBoundaryError
				if got := errors.As(err, &foreign); got != c.refused || (!c.refused && err != nil) {
					t.Fatalf("err = %v, want refused=%v", err, c.refused)
				}
				if c.refused {
					if foreign.Role != "team-gpu" || foreign.Boundary != c.current || foreign.SpawnBoundary != spawns {
						t.Errorf("ForeignBoundaryError = %+v", foreign)
					}
					for _, s := range []string{"team-gpu", c.current, spawns, "will not replace"} {
						if !strings.Contains(err.Error(), s) {
							t.Errorf("the refusal does not say %q: %v", s, err)
						}
					}
				}
				puts := 0
				for _, call := range f.calls {
					if call == "PutRolePermissionsBoundary" {
						puts++
					}
				}
				if (puts == 1) != c.put || puts > 1 {
					t.Errorf("PutRolePermissionsBoundary called %d times, want put=%v (calls %v)", puts, c.put, f.calls)
				}
				if f.roleBoundary != c.want {
					t.Errorf("boundary %q, want %q", f.roleBoundary, c.want)
				}
			})
		}
	}
}

// The same rows through CreateOrGetInstanceProfile, against IAM through real
// SDK clients: a found role with another boundary is refused before anything
// at all is written, the account's boundary policy included.
func TestCreateOrGetInstanceProfile_FoundRoleBoundary(t *testing.T) {
	for _, p := range testPartitions {
		spawns := spawnInstanceBoundaryARN(p, testAccount)
		t.Run(p+"/no boundary gets spawn's", func(t *testing.T) {
			m, c, rec := modelIn(t, p)
			adminRole(m, "team-gpu", "")
			if _, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-gpu"}); err != nil {
				t.Fatal(err)
			}
			if got := m.roles["team-gpu"].boundary; got != spawns {
				t.Errorf("boundary %q, want spawn's %q", got, spawns)
			}
			if rec.count("PutRolePermissionsBoundary") != 1 {
				t.Errorf("PutRolePermissionsBoundary %d times, want 1", rec.count("PutRolePermissionsBoundary"))
			}
		})
		t.Run(p+"/spawn's boundary is left", func(t *testing.T) {
			m, c, rec := modelIn(t, p)
			m.seedBoundary()
			adminRole(m, "team-gpu", spawns)
			if _, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-gpu"}); err != nil {
				t.Fatal(err)
			}
			if n := rec.count("PutRolePermissionsBoundary"); n != 0 || m.roles["team-gpu"].boundary != spawns {
				t.Errorf("PutRolePermissionsBoundary %d times, boundary %q; want none, %q", n, m.roles["team-gpu"].boundary, spawns)
			}
		})
		t.Run(p+"/another boundary is refused, nothing written", func(t *testing.T) {
			m, c, rec := modelIn(t, p)
			adminRole(m, "team-gpu", foreignBoundary(p))
			m.policies[foreignBoundary(p)] = &modelPolicy{name: "org-boundary", tags: map[string]string{}}
			_, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-gpu",
				Policies: []string{"s3:ReadOnly"}})
			var foreign *ForeignBoundaryError
			if !errors.As(err, &foreign) || foreign.Boundary != foreignBoundary(p) || foreign.SpawnBoundary != spawns {
				t.Fatalf("err = %v, want a ForeignBoundaryError naming %s and %s", err, foreignBoundary(p), spawns)
			}
			if w := rec.writes(); len(w) != 0 {
				t.Errorf("the refused call wrote to IAM: %v", w)
			}
			if r := m.roles["team-gpu"]; r.boundary != foreignBoundary(p) || len(r.inline) != 0 || len(r.attached) != 0 || len(r.tags) != 1 {
				t.Errorf("the role changed: %+v", r)
			}
		})
	}
}

// The shared spored role and the sweep role are spawn's own, but the same
// rule holds for them: spawn does not replace a boundary it did not set, and
// says so before writing anything to the role.
func TestSpawnsOwnRolesRefuseAForeignBoundary(t *testing.T) {
	for _, p := range testPartitions {
		t.Run(p+"/spored-instance-role", func(t *testing.T) {
			m, c, rec := modelIn(t, p)
			m.roles[SporedRoleName] = &modelRole{tags: map[string]string{"spawn:managed": "true"}, boundary: foreignBoundary(p),
				inline: map[string]string{}, attached: map[string]string{}}
			_, err := c.SetupSporedIAMRole(context.Background())
			var foreign *ForeignBoundaryError
			if !errors.As(err, &foreign) || foreign.Role != SporedRoleName {
				t.Fatalf("err = %v, want a ForeignBoundaryError", err)
			}
			if w := rec.writes(); len(w) != 0 {
				t.Errorf("the refused setup wrote to IAM: %v", w)
			}
		})
	}
	t.Run("SpawnSweepCrossAccountRole", func(t *testing.T) {
		f := scriptRole(t)
		f.roleBoundary = foreignBoundary("aws")
		_, err := EnsureSweepCrossAccountRole(t.Context(), f, sweepCompute, sweepOrchestrator, noWarn(t))
		var foreign *ForeignBoundaryError
		if !errors.As(err, &foreign) {
			t.Fatalf("err = %v, want a ForeignBoundaryError", err)
		}
		for _, call := range f.iamCalls() {
			if !strings.HasPrefix(call, "GetRole") {
				t.Errorf("the refused ensure made %s, want only the GetRole", call)
			}
		}
		if f.roleBoundary != foreignBoundary("aws") {
			t.Errorf("the sweep role's boundary is now %s", f.roleBoundary)
		}
	})
}

// --- item 1: tags on a found role and profile ---------------------------------

// A found role and profile that carry no spore.host ownership get no tags; one
// that carries spore-host:managed-by (any tool) or spawn's legacy
// spawn:managed=true gets the spore-host:* keys it lacks, keeping its own.
func TestCreateOrGetInstanceProfile_FoundRoleTags(t *testing.T) {
	lagottos := map[string]string{libtags.ManagedBy: "lagotto", libtags.Created: "2026-01-01T00:00:00Z"}
	for _, c := range []struct {
		name     string
		tags     map[string]string
		converge bool
	}{
		{"no spore.host ownership", map[string]string{"owner": "admin"}, false},
		{"another key with the prefix only", map[string]string{libtags.Scope: "x"}, false},
		{"spawn:managed not true", map[string]string{"spawn:managed": "false"}, false},
		{"spore-host:managed-by=lagotto", lagottos, true},
		{"legacy spawn:managed=true", map[string]string{"spawn:managed": "true"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, cl, rec := modelIn(t, "aws")
			m.roles["team-gpu"] = &modelRole{tags: copyMap(c.tags), inline: map[string]string{}, attached: map[string]string{}}
			m.profiles["team-gpu"] = &modelProfile{tags: copyMap(c.tags), roles: []string{"team-gpu"}}
			if _, err := cl.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-gpu"}); err != nil {
				t.Fatal(err)
			}
			for what, got := range map[string]map[string]string{"role": m.roles["team-gpu"].tags, "profile": m.profiles["team-gpu"].tags} {
				if !c.converge {
					if !sameMap(got, c.tags) {
						t.Errorf("%s tags %v, want %v unchanged", what, got, c.tags)
					}
					continue
				}
				if got[libtags.ManagedBy] == "" || got[libtags.Schema] != libtags.SchemaVersion {
					t.Errorf("%s tags %v, want the spore-host:* keys it lacked", what, got)
				}
				for k, v := range c.tags {
					if got[k] != v {
						t.Errorf("%s tag %s = %q, want its own %q kept", what, k, got[k], v)
					}
				}
			}
			tagged := rec.count("TagRole") + rec.count("TagInstanceProfile")
			if !c.converge && tagged != 0 {
				t.Errorf("%d tag writes on a role and profile spore.host does not own", tagged)
			}
			if c.converge && tagged != 2 {
				t.Errorf("%d tag writes, want TagRole and TagInstanceProfile", tagged)
			}
		})
	}

	// A role spawn creates is tagged at create, and converges on reuse.
	m, cl, _ := modelIn(t, "aws")
	name, err := cl.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{Policies: []string{"s3:ReadOnly"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.roles[name].tags; got[libtags.ManagedBy] != "spawn" || got["spawn:managed"] != "true" {
		t.Errorf("created role tags %v", got)
	}
	m.stripSporeTags()
	if _, err := cl.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{Policies: []string{"s3:ReadOnly"}}); err != nil {
		t.Fatal(err)
	}
	if got := m.roles[name].tags; got[libtags.ManagedBy] != "spawn" {
		t.Errorf("a role spawn created was not converged on reuse: %v", got)
	}
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// --- item 3: the AdministratorRole opt-in -----------------------------------

// An administrator's role, with its own boundary or none, and a profile an
// earlier `spawn launch --iam-role` made (spawn:managed=true): spawn attaches
// SSM and the spored baseline, and changes no boundary and no tags, and does
// not create its boundary policy either.
func TestCreateOrGetInstanceProfile_AdministratorRole(t *testing.T) {
	for _, p := range testPartitions {
		for _, boundary := range []string{"", foreignBoundary(p)} {
			t.Run(p+"/boundary="+boundary, func(t *testing.T) {
				m, c, rec := modelIn(t, p)
				adminRole(m, "team-gpu", boundary)
				if boundary != "" {
					m.policies[boundary] = &modelPolicy{name: "org-boundary", tags: map[string]string{}}
				}
				spawns := map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}
				m.profiles["team-gpu"] = &modelProfile{tags: copyMap(spawns), roles: []string{"team-gpu"}}
				lagotto := map[string]string{libtags.ManagedBy: "lagotto", "lagotto:managed": "true"}
				name, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-gpu",
					Tags: lagotto, AdministratorRole: true})
				if err != nil || name != "team-gpu" {
					t.Fatalf("CreateOrGetInstanceProfile = %q, %v", name, err)
				}
				r := m.roles["team-gpu"]
				if r.boundary != boundary {
					t.Errorf("boundary %q, want %q left as it was", r.boundary, boundary)
				}
				if !sameMap(r.tags, map[string]string{"owner": "admin"}) {
					t.Errorf("the administrator's role was tagged: %v", r.tags)
				}
				if !sameMap(m.profiles["team-gpu"].tags, spawns) {
					t.Errorf("the found profile was tagged: %v", m.profiles["team-gpu"].tags)
				}
				ssm := ssmManagedInstanceCoreARNIn(p)
				if _, ok := r.attached[ssm]; !ok {
					t.Errorf("SSM %s not attached: %v", ssm, r.attached)
				}
				baseline := false
				for arn := range r.attached {
					if strings.HasPrefix(arn, "arn:"+p+":iam::"+testAccount+":policy/spore-host/"+sporedBaselinePolicyBase) {
						baseline = true
					}
				}
				if !baseline && len(r.inline) == 0 {
					t.Errorf("the spored baseline is not on the role: attached %v, inline %v", r.attached, r.inline)
				}
				for _, op := range []string{"PutRolePermissionsBoundary", "TagRole", "TagInstanceProfile", "PutRolePolicy", "CreateRole"} {
					if n := rec.count(op); n != 0 {
						t.Errorf("%s made %d times on an administrator's role", op, n)
					}
				}
				if _, ok := m.policies[spawnInstanceBoundaryARN(p, testAccount)]; ok {
					t.Error("spawn's boundary policy was created for an administrator's role, which it never caps")
				}
			})
		}
	}

	// A role that does carry spore.host's ownership (one an earlier `spawn
	// launch --iam-role` created, which an administrator then authorized) is
	// left as it is too under the opt-in: no tags, no boundary.
	owned := map[string]string{"spawn:managed": "true"}
	m, c, rec := modelIn(t, "aws")
	m.roles["made-by-spawn"] = &modelRole{tags: copyMap(owned), inline: map[string]string{}, attached: map[string]string{}}
	m.profiles["made-by-spawn"] = &modelProfile{tags: copyMap(owned), roles: []string{"made-by-spawn"}}
	if _, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "made-by-spawn", AdministratorRole: true}); err != nil {
		t.Fatal(err)
	}
	if r := m.roles["made-by-spawn"]; !sameMap(r.tags, owned) || r.boundary != "" || !sameMap(m.profiles["made-by-spawn"].tags, owned) ||
		rec.count("TagRole") != 0 || rec.count("TagInstanceProfile") != 0 {
		t.Errorf("an owned role under the opt-in changed: role %+v, profile %v", r, m.profiles["made-by-spawn"].tags)
	}

	// No profile: spawn creates it, holding the role, tagged at create, and
	// still writes nothing on the role but SSM and the baseline.
	m, c, rec = modelIn(t, "aws")
	adminRole(m, "team-cpu", "")
	if _, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-cpu", AdministratorRole: true}); err != nil {
		t.Fatal(err)
	}
	if p := m.profiles["team-cpu"]; p == nil || strings.Join(p.roles, ",") != "team-cpu" || p.tags["spawn:managed"] != "true" {
		t.Errorf("the created profile: %+v", p)
	}
	if m.roles["team-cpu"].boundary != "" || rec.count("TagRole") != 0 {
		t.Errorf("the role changed: %+v", m.roles["team-cpu"])
	}
}

// The opt-in refuses, before any AWS call, a config that asks for more than an
// administrator's role takes; and a role that does not exist, before any
// write: spawn equips an administrator's role, never creates one.
func TestCreateOrGetInstanceProfile_AdministratorRoleRefusals(t *testing.T) {
	for name, cfg := range map[string]IAMRoleConfig{
		"no role name":         {},
		"spawn-instance-*":     {RoleName: "spawn-instance-abc"},
		"spored-*":             {RoleName: "spored-instance-role"},
		"nested-spawn role":    {RoleName: NestedSpawnRolePrefix + "x"},
		"with Policies":        {RoleName: "team-gpu", Policies: []string{"s3:ReadOnly"}},
		"with ManagedPolicies": {RoleName: "team-gpu", ManagedPolicies: []string{"arn:aws:iam::aws:policy/ReadOnlyAccess"}},
		"with PolicyFile":      {RoleName: "team-gpu", PolicyFile: "p.json"},
		"with InlinePolicy":    {RoleName: "team-gpu", InlinePolicyJSON: "{}"},
		"with TrustServices":   {RoleName: "team-gpu", TrustServices: []string{"lambda"}},
	} {
		t.Run(name, func(t *testing.T) {
			m, c, rec := modelIn(t, "aws")
			adminRole(m, "team-gpu", "")
			cfg.AdministratorRole = true
			if _, err := c.CreateOrGetInstanceProfile(context.Background(), cfg); err == nil {
				t.Fatal("accepted")
			}
			if len(rec.ops) != 0 || len(m.calls) != 0 {
				t.Errorf("AWS calls before the refusal: IAM %v, all %v", rec.ops, m.calls)
			}
		})
	}
	m, c, rec := modelIn(t, "aws")
	_, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{RoleName: "team-gpu", AdministratorRole: true})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("err = %v, want the missing role named", err)
	}
	if w := rec.writes(); len(w) != 0 || m.roles["team-gpu"] != nil {
		t.Errorf("a missing administrator's role was written to or created: %v", w)
	}
}

// No document can set the opt-in: it is not decoded from JSON.
func TestAdministratorRoleIsNotDecoded(t *testing.T) {
	var c IAMRoleConfig
	if err := json.Unmarshal([]byte(`{"RoleName":"r","AdministratorRole":true,"administratorrole":true}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.AdministratorRole || c.RoleName != "r" {
		t.Errorf("decoded %+v", c)
	}
}

// --- item 4: the partition ---------------------------------------------------

// The boundary's ARN and document in each partition: aws is unchanged, byte
// for byte (so no schema change and no rewrite of a deployed boundary), and
// elsewhere only the partition of the PassRole resources differs.
func TestSpawnInstanceBoundaryInPartition(t *testing.T) {
	for p, want := range map[string]string{
		"":           "arn:aws:iam::" + testAccount + ":policy/spore-host/spawn-instance-boundary",
		"aws":        "arn:aws:iam::" + testAccount + ":policy/spore-host/spawn-instance-boundary",
		"aws-us-gov": "arn:aws-us-gov:iam::" + testAccount + ":policy/spore-host/spawn-instance-boundary",
		"aws-cn":     "arn:aws-cn:iam::" + testAccount + ":policy/spore-host/spawn-instance-boundary",
	} {
		if got := spawnInstanceBoundaryARN(p, testAccount); got != want {
			t.Errorf("spawnInstanceBoundaryARN(%q) = %s, want %s", p, got, want)
		}
	}
	if spawnInstanceBoundaryDocumentIn("aws") != spawnInstanceBoundaryDocument || spawnInstanceBoundaryDocumentIn("") != spawnInstanceBoundaryDocument {
		t.Error("the aws document is not spawnInstanceBoundaryDocument")
	}
	gov := spawnInstanceBoundaryDocumentIn("aws-us-gov")
	if strings.Contains(gov, "arn:aws:") {
		t.Errorf("the aws-us-gov document names the aws partition:\n%s", gov)
	}
	if s, _ := boundaryDocumentSchema(gov); s != spawnInstanceBoundarySchema {
		t.Errorf("the aws-us-gov document declares schema %d, want %d", s, spawnInstanceBoundarySchema)
	}
	var awsDoc, govDoc struct {
		Statement []map[string]any
	}
	if err := json.Unmarshal([]byte(spawnInstanceBoundaryDocument), &awsDoc); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(gov), &govDoc); err != nil {
		t.Fatalf("the aws-us-gov document is not JSON: %v", err)
	}
	if len(awsDoc.Statement) != len(govDoc.Statement) {
		t.Fatalf("%d statements, want %d", len(govDoc.Statement), len(awsDoc.Statement))
	}
	passRoles := 0
	for i, st := range govDoc.Statement {
		a, _ := json.Marshal(awsDoc.Statement[i])
		g, _ := json.Marshal(st)
		if st["Action"] == "iam:PassRole" {
			for _, r := range st["Resource"].([]any) {
				passRoles++
				if !strings.HasPrefix(r.(string), "arn:aws-us-gov:iam::*:role/") {
					t.Errorf("PassRole resource %v is not in aws-us-gov", r)
				}
			}
			if strings.ReplaceAll(string(a), "arn:aws:", "arn:aws-us-gov:") != string(g) {
				t.Errorf("statement %d differs beyond the partition:\n%s\n%s", i, a, g)
			}
			continue
		}
		if string(a) != string(g) {
			t.Errorf("statement %d differs:\n%s\n%s", i, a, g)
		}
	}
	if passRoles == 0 {
		t.Error("found no PassRole resource")
	}
}

// A launch in aws-us-gov creates the boundary there with its document, caps a
// new role with it, attaches only aws-us-gov policies, and takes a found role
// already on it as spawn's (no rewrite, no refusal); so does the shared
// spored role.
func TestLaunchIAMInEachPartition(t *testing.T) {
	for _, p := range testPartitions {
		t.Run(p, func(t *testing.T) {
			m, c, rec := modelIn(t, p)
			arn := spawnInstanceBoundaryARN(p, testAccount)
			name, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{Policies: []string{"s3:ReadOnly"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.SetupSporedIAMRole(context.Background()); err != nil {
				t.Fatal(err)
			}
			b := m.policies[arn]
			if b == nil || !samePolicyDocument(b.doc, spawnInstanceBoundaryDocumentIn(p)) {
				t.Fatalf("the boundary at %s: %+v", arn, b)
			}
			for _, role := range []string{name, SporedRoleName} {
				r := m.roles[role]
				if r.boundary != arn {
					t.Errorf("%s boundary %q, want %q", role, r.boundary, arn)
				}
				for a := range r.attached {
					if !strings.HasPrefix(a, "arn:"+p+":") {
						t.Errorf("%s has %s attached, outside %s", role, a, p)
					}
				}
			}
			// Again: every role found on spawn's boundary is reused as it is.
			before := rec.count("PutRolePermissionsBoundary")
			if _, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{Policies: []string{"s3:ReadOnly"}}); err != nil {
				t.Fatalf("reuse: %v", err)
			}
			if _, err := c.SetupSporedIAMRole(context.Background()); err != nil {
				t.Fatalf("spored reuse: %v", err)
			}
			if n := rec.count("PutRolePermissionsBoundary"); n != before {
				t.Errorf("a role on spawn's boundary had it written again (%d times)", n-before)
			}
		})
	}
}

// The boundary helpers in each partition: the launch's check creates the
// partition's document, a non-admin's refusal names the partition's ARN, the
// admin path converges to the partition's document, and readiness reads the
// launch's ARN and compares with the partition's document.
func TestBoundaryInEachPartition(t *testing.T) {
	for _, p := range testPartitions {
		t.Run(p, func(t *testing.T) {
			ctx := context.Background()
			arn := spawnInstanceBoundaryARN(p, testAccount)
			f := newBoundaryFake()
			if err := ensureBoundaryForLaunch(ctx, f, p, testAccount, noWarnB(t)); err != nil {
				t.Fatal(err)
			}
			if f.docs["v1"] != spawnInstanceBoundaryDocumentIn(p) {
				t.Errorf("the launch created another partition's document")
			}

			denied := newBoundaryFake()
			denied.createPolicyErr = accessDenied("iam:CreatePolicy")
			err := ensureBoundaryForLaunch(ctx, denied, p, testAccount, noWarnB(t))
			var missing *BoundaryMissingError
			if !errors.As(err, &missing) || !strings.Contains(err.Error(), arn) {
				t.Errorf("err = %v, want a BoundaryMissingError naming %s", err, arn)
			}

			admin := newBoundaryFake()
			out, err := ensureSpawnInstanceBoundary(ctx, admin, p, testAccount, noWarnB(t))
			if err != nil || !out.Created || out.ARN != arn || admin.docs["v1"] != spawnInstanceBoundaryDocumentIn(p) {
				t.Fatalf("ensureSpawnInstanceBoundary = %+v, %v", out, err)
			}
			if out, err = ensureSpawnInstanceBoundary(ctx, admin, p, testAccount, noWarnB(t)); err != nil || !out.Unchanged {
				t.Errorf("a re-run = %+v, %v; want Unchanged", out, err)
			}

			sim := &fakeSetupIAM{simulate: "allowed"}
			if got, why := boundaryCreatable(ctx, sim, testAccount, "arn:"+p+":sts::"+testAccount+":assumed-role/Dev/me"); got == nil || !*got ||
				len(sim.simResources) != 1 || strings.Join(sim.simResources[0], ",") != arn {
				t.Errorf("boundaryCreatable = %v (%s), simulated on %v; want %s", got, why, sim.simResources, arn)
			}

			present := map[string]*iamtypes.Policy{arn: {DefaultVersionId: aws.String("v1")}}
			s, err := boundaryStatus(ctx, &fakeSetupIAM{policies: present, documents: map[string]string{arn: spawnInstanceBoundaryDocumentIn(p)}}, p, testAccount)
			if err != nil || !s.Current() || s.ARN != arn || s.Partition != p {
				t.Errorf("boundaryStatus = %+v, %v; want current at %s in %s", s, err, arn, p)
			}
			if p != "aws" {
				s, _ = boundaryStatus(ctx, &fakeSetupIAM{policies: present, documents: map[string]string{arn: spawnInstanceBoundaryDocument}}, p, testAccount)
				if s.Matches == nil || *s.Matches {
					t.Errorf("the aws document deployed in %s reads as current: %+v", p, s)
				}
			}
		})
	}
}
