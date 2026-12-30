// Package footprintadopt is `spawn footprint --adopt` (spawn#1811, part of the
// leave-no-trace epic spore-host/spore-host#752): it tags the legacy
// name-only rows of spawn's footprint, after a person has reviewed them, so
// that spawn's teardown can manage them. It is the prerequisite for retiring
// name-only matching (spawn#1658).
//
// The footprint reports a resource that only spawn's name or the old
// spawn:managed tag matched as ownership legacy-name, and never deletes it.
// Adopting it writes the spore-host:* tags spawn writes on what it creates
// now, so the footprint reads it as spawn's (ownership tagged) from then on.
//
// # Human-only
//
// Adoption is the human-reviewed path. Only the spawn CLI imports this
// package (a test holds it so): no reaper, Lambda or automated role reaches
// it, and no program but the CLI is granted its tag writes. `spawn footprint
// --adopt` is a dry run unless --yes is given.
//
// # What is adopted
//
// A row is a candidate when its ownership is legacy-name and its class is
// residue or litter: spawn's own machinery, or what it left. Never adopted:
//
//   - user-data (AMIs, snapshots, key pairs, Elastic IPs, results buckets):
//     these stay human-only;
//   - permanent, and active (in use now: run again once it is not);
//   - the account's permissions boundary, spore-host/spawn-instance-boundary,
//     and the user lifecycle policy, spore-host/spawn-user-lifecycle;
//   - anything tagged spore-host:role=service, spore.host's own service;
//   - anything another tool claims: spore-host:managed-by naming another
//     tool, or another tool's legacy tag, lagotto:managed or
//     calque:managed=true (sporetags.ClaimedByOther);
//   - anything that carries spore-host:managed-by already, or
//     spore-host:permanent=true;
//   - a type adopt cannot tag (Refused), or has no tagger for.
//
// # The re-read
//
// Before each write, as teardown re-checks a row before it deletes it, the
// resource is read again from the account, and the same rules are applied to
// what the account says now. A row that is gone, now carries another tool's
// tag, role=service, managed-by or the permanent tag, or whose tags are not
// the ones listed, is skipped and says why. The dry run re-reads too, so it
// shows what --yes would write.
//
// # The tags
//
// spore-host:managed-by=spawn, spore-host:scope (the region, or "global" for
// IAM, as spawn's tag writer derives it), spore-host:schema=1,
// spore-host:created (the resource's creation time where its listing or its
// re-read gave one, else the adoption time) and spore-host:adopted (the
// adoption time). Only the keys the resource lacks are written
// (sporetags.Converge): an existing spore-host:* value is never overwritten.
// spore-host:role is never written, nor spawn:managed.
package footprintadopt

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/sporetags"
)

// Outcome is what adopt did with a row.
type Outcome string

// Outcomes.
const (
	// OutcomeWouldAdopt: a dry run's candidate, re-read, that --yes tags.
	OutcomeWouldAdopt Outcome = "would-adopt"
	// OutcomeAdopted: tagged.
	OutcomeAdopted Outcome = "adopted"
	// OutcomeSkipped: not a candidate, or no longer one at the re-read.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeFailed: its re-read or its tag write failed.
	OutcomeFailed Outcome = "failed"
)

// Action is one row of the footprint and what adopt did with it.
type Action struct {
	// Resource is the row as the footprint listed it.
	Resource footprint.Resource
	Outcome  Outcome
	// Reason is why it is a candidate (would-adopt, adopted), or why it was
	// skipped.
	Reason string
	// Tags are the tags written, or that --yes writes.
	Tags map[string]string
	// Err is a failed row's error.
	Err error
}

// Live is what a re-read found.
type Live struct {
	// Gone: the resource no longer exists.
	Gone bool
	// Tags are its tags now.
	Tags map[string]string
	// Created is its creation time, when the read returned one.
	Created time.Time
	// Refused is why its tagger cannot tag it as it is now, when it cannot
	// (a bucket carrying AWS system tags): it is skipped, with this reason.
	Refused string
	// handle is what the write names where the ARN does not: a placement
	// group's id, a queue's URL.
	handle string
}

// Tagger re-reads and tags one type of resource.
type Tagger interface {
	// Read reads r from the account now.
	Read(ctx context.Context, r footprint.Resource) (Live, error)
	// Write adds add to r's tags, keeping every tag it has. live is Read's.
	Write(ctx context.Context, r footprint.Resource, live Live, add map[string]string) error
}

// ByType is a Tagger per footprint type.
type ByType map[string]Tagger

// Refused are the types adopt never tags, and why. A type neither here nor
// in New's taggers is skipped with a generic reason.
var Refused = map[string]string{
	fs.TypeStack: "a CloudFormation stack's tags change only through UpdateStack, which re-applies them to every resource " +
		"the stack made; adopt does not update stacks: adopt it by redeploying it with the spore-host:* tags, or by hand",
	fs.TypeSchedule: "an EventBridge Scheduler schedule cannot carry tags (only schedule groups can): there is nothing to " +
		"adopt; keep or delete it by hand",
	fs.TypeInstance: "an instance is litter here only once terminated, and EC2 removes a terminated instance on its own: " +
		"there is nothing to adopt",
	fs.TypeImage:    "an AMI is the user's: adopt never tags user data",
	fs.TypeSnapshot: "a snapshot is the user's: adopt never tags user data",
}

// Options configures Run.
type Options struct {
	// Apply writes the tags. Without it Run is a dry run: it re-reads every
	// candidate and writes nothing.
	Apply bool
	// Now is the adoption time; zero is time.Now.
	Now time.Time
	// Created are the creation times the footprint's listings gave, by ARN
	// (a role's, an instance profile's, a bucket's, a log group's). A
	// re-read's own creation time wins.
	Created map[string]time.Time
}

// claimed is why tags t keep a resource from adoption, or "": spore.host's
// own service, another tool's claim, spore-host:managed-by already, or
// spore-host:permanent=true.
func claimed(t map[string]string) string {
	if tags.IsService(t) {
		return "tagged " + tags.Role + "=" + tags.RoleService + ": spore.host's own service, which adopt never tags"
	}
	if tool, key, ok := sporetags.ClaimedByOther(t); ok {
		return fmt.Sprintf("%s's (%s=%s): another tool's, which adopt never tags", tool, key, t[key])
	}
	if v, ok := t[tags.ManagedBy]; ok {
		return fmt.Sprintf("carries %s=%q already", tags.ManagedBy, v)
	}
	if tags.IsPermanent(t) {
		return "tagged " + tags.Permanent + "=" + tags.PermanentTrue
	}
	return ""
}

// Candidate reports whether the footprint row r is one adopt tags: when it is,
// why (its ownership, class and the footprint's reason); when not, why not.
// It reads only the row; Run re-reads a candidate before tagging it.
func Candidate(r footprint.Resource) (bool, string) {
	switch {
	case footprint.IsBoundary(r):
		return false, "the account's permissions boundary (spore-host/spawn-instance-boundary): permanent account setup, never adopted"
	case fs.IsUserLifecyclePolicy(r):
		return false, "the account's user lifecycle policy (spore-host/" + fs.UserLifecyclePolicyName + "): permanent account setup, never adopted"
	}
	if why := claimed(r.Tags); why != "" {
		return false, why
	}
	if r.Ownership != footprint.OwnershipLegacyName {
		if t, ok := fs.ForeignByName(r.Name); ok {
			return false, fmt.Sprintf("%s's, by its name: another tool's, which adopt never tags", t)
		}
		return false, fmt.Sprintf("ownership %s: only legacy-name rows are adopted", r.Ownership)
	}
	because := ""
	if cr := fs.ClassReason(r); cr != "" {
		because = " (" + cr + ")"
	}
	switch r.Class {
	case footprint.ClassResidue, footprint.ClassLitter:
	case footprint.ClassUserData:
		return false, "user-data, which stays human-only: adopt never tags it" + because
	case footprint.ClassActive:
		return false, "active, in use now: adopt tags only residue and litter; run again once it is not in use" + because
	default:
		return false, fmt.Sprintf("%s: adopt tags only residue and litter%s", r.Class, because)
	}
	return true, fmt.Sprintf("legacy-name %s%s", r.Class, because)
}

// Scope is the spore-host:scope adopt writes on r, as spawn's tag writer
// derives it for what it creates: the region of a regional resource, and
// sporetags.ScopeGlobal for IAM and anything else account-wide.
func Scope(r footprint.Resource) string {
	if r.Region == "" || r.Region == fs.RegionGlobal || strings.HasPrefix(r.Type, "AWS::IAM::") {
		return sporetags.ScopeGlobal
	}
	return r.Region
}

// Desired is the full tag set adopt writes on r, created at created and
// adopted at now: spore-host:managed-by=spawn, scope, schema, created and
// adopted. Run writes only the keys the resource lacks.
func Desired(r footprint.Resource, created, now time.Time) map[string]string {
	if created.IsZero() {
		created = now
	}
	t := sporetags.At(Scope(r), "", created)
	t[sporetags.AdoptedKey] = tags.FormatCreated(now)
	return t
}

// Run adopts the candidates in rep, in its order, with taggers: re-reads
// each, and with opts.Apply tags it. It returns an action for every row. A
// failed re-read or write is that row's (OutcomeFailed, Err) and the rest
// still run.
func Run(ctx context.Context, rep *footprint.Report, taggers ByType, opts Options) []Action {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	out := make([]Action, 0, len(rep.Resources))
	for _, r := range rep.Resources {
		out = append(out, adopt(ctx, r, taggers, opts, now))
	}
	return out
}

func adopt(ctx context.Context, r footprint.Resource, taggers ByType, opts Options, now time.Time) Action {
	a := Action{Resource: r, Outcome: OutcomeSkipped}
	ok, why := Candidate(r)
	if !ok {
		a.Reason = why
		return a
	}
	if refused, no := Refused[r.Type]; no {
		a.Reason = refused
		return a
	}
	tg, has := taggers[r.Type]
	if !has {
		a.Reason = "adopt does not tag " + r.Type + ": tag it by hand once you have reviewed it"
		return a
	}
	live, err := tg.Read(ctx, r)
	switch {
	case err != nil:
		a.Outcome, a.Err = OutcomeFailed, fmt.Errorf("re-read %s: %w", r.ARN, err)
		a.Reason = "its re-read failed, so it was not tagged"
		return a
	case live.Gone:
		a.Reason = "at the re-read: gone since it was listed"
		return a
	}
	if w := claimed(live.Tags); w != "" {
		a.Reason = "at the re-read: " + w
		return a
	}
	if !maps.Equal(r.Tags, live.Tags) {
		a.Reason = "at the re-read: its tags are not the ones listed (" + tagDiff(r.Tags, live.Tags) +
			"): it changed, or its listing could not read them; run --adopt again to review it as it is now"
		return a
	}
	if live.Refused != "" {
		a.Reason = "at the re-read: " + live.Refused
		return a
	}
	created := live.Created
	if created.IsZero() {
		created = opts.Created[r.ARN]
	}
	add := sporetags.Converge(live.Tags, Desired(r, created, now))
	a.Tags, a.Reason = add, why
	if !opts.Apply {
		a.Outcome = OutcomeWouldAdopt
		return a
	}
	if err := tg.Write(ctx, r, live, add); err != nil {
		a.Outcome, a.Err = OutcomeFailed, fmt.Errorf("tag %s: %w", r.ARN, err)
		return a
	}
	a.Outcome = OutcomeAdopted
	return a
}

// tagDiff names the keys that differ between listed and live, sorted.
func tagDiff(listed, live map[string]string) string {
	var keys []string
	for k, v := range listed {
		if lv, ok := live[k]; !ok || lv != v {
			keys = append(keys, k)
		}
	}
	for k := range live {
		if _, ok := listed[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if len(keys) > 5 {
		keys = append(keys[:5], fmt.Sprintf("and %d more", len(keys)-5))
	}
	return strings.Join(keys, ", ")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
