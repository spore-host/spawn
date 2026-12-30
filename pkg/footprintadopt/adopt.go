// Package footprintadopt is `spawn footprint --adopt` (spawn#1811, part of the
// leave-no-trace epic spore-host/spore-host#752): it tags the rows of spawn's
// footprint that only spawn's name or the old spawn:managed tag matched,
// after a person has reviewed them, so that spawn's teardown can manage them.
//
// Only spore-host:managed-by=spawn makes a resource spawn's (spawn#1658): the
// footprint reports a resource that only spawn's name or the old
// spawn:managed tag matched as ownership foreign, and never deletes it. A
// spawn from before spawn#1652 made such resources, and so can anyone else.
// Adopting one writes the spore-host:* tags spawn writes on what it creates
// now, so the footprint reads it as spawn's (ownership tagged) from then on.
//
// # Human-only
//
// Adoption is the human-reviewed path. Only the spawn CLI imports this
// package (a test holds it so): no reaper, Lambda or automated role reaches
// it, and no program but the CLI is granted its tag writes. `spawn footprint
// --adopt` is a dry run unless --yes is given.
//
// # Row by row
//
// The review decides each row, and Run holds it so: it tags only the rows
// named in Options.Only, each by its ARN or its name (Matches), and refuses
// Apply without them (ErrApplyNeedsOnly). There is no way to tag every
// candidate at once: a name-only match is no proof of spawn's, and a row
// spawn's names match can be another account's or service's (a live
// service's cross-account role in a dev account, say). An Only value that
// names no candidate (NotCandidate) fails a dry run, and refuses an Apply
// before anything is read or tagged.
//
// # What is adopted
//
// A row is a candidate when its ownership is foreign, it carries no
// spore-host:managed-by and no other tool's claim, it has one of the names
// spawn registers for its type in the account (footprintspawn.HasSpawnName:
// a name spawn's teardown may delete, or the self-hosted reaper's artifact
// bucket under its default name), and its class is residue or litter:
// spawn's own machinery, or what it left. A row found by a broader name
// prefix (spore-*, spawn* with a name spawn does not register, a fixed
// control-plane name) is not a candidate: such a name is no claim of
// spawn's. Never adopted:
//
//   - user-data (AMIs, snapshots, key pairs, Elastic IPs, results buckets):
//     these stay human-only;
//   - permanent, and active (in use now: run again once it is not);
//   - the account's permissions boundary, spore-host/spawn-instance-boundary,
//     and the user lifecycle policy, spore-host/spawn-user-lifecycle;
//   - anything tagged spore-host:role=service, spore.host's own service;
//   - anything another tool claims: spore-host:managed-by naming another
//     tool, or another tool's legacy tag, lagotto:managed or
//     calque:managed=true (sporetags.ClaimedByOther), or a name of another
//     tool's (calque-*, lagotto-*, truffle-*);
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
	"errors"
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
	// OutcomeNotSelected: Options.Only does not name it, so it was not
	// re-read, and is not tagged.
	OutcomeNotSelected Outcome = "not-selected"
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
	// spawn#1658: types spawn registers no names for (footprintspawn.Patterns),
	// so spawn's teardown never deletes one. Adopting one would change its
	// ownership and nothing else.
	fs.TypeSpotRequest: noSpawnNames,
	fs.TypeTopic:       noSpawnNames,
	fs.TypeFunction:    noSpawnNames + "; a self-hosted reaper's are tagged by redeploying it ('spawn reaper deploy')",
	fs.TypeLogGroup:    noSpawnNames + "; a self-hosted reaper's are tagged by redeploying it ('spawn reaper deploy')",
	fs.TypeTable:       noSpawnNames,
	fs.TypeEventBus:    noSpawnNames,
	fs.TypeRule:        noSpawnNames + "; a self-hosted reaper's are tagged by redeploying it ('spawn reaper deploy')",
	fs.TypeFileSystem:  noSpawnNames,
}

// noSpawnNames is why adopt refuses a type spawn registers no names for.
const noSpawnNames = "spawn registers no names for this type, so its teardown never deletes one: adopting it would change its " +
	"ownership and nothing else, and its name alone is no claim of spawn's (spawn#1658); keep or delete it by hand"

// Options configures Run.
type Options struct {
	// Apply writes the tags. Without it Run is a dry run: it re-reads every
	// candidate (every one Only names, with Only) and writes nothing. Apply
	// needs Only: without it, Run refuses (ErrApplyNeedsOnly).
	Apply bool
	// Only are the rows a person has reviewed and chosen to adopt, each by
	// its ARN or its name (Matches): `spawn footprint --adopt --only`. Run
	// re-reads and tags no other row.
	Only []string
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

// Candidate reports whether the footprint row r of account is one adopt
// tags: when it is, why (its class and the footprint's reason); when not, why
// not. It reads only the row (and Refused, for its type); Run re-reads a
// candidate before tagging it.
//
// A row a spawn from before spawn#1658 reported as legacy-name (in a plan
// file, say) is judged as the foreign row it is now.
func Candidate(r footprint.Resource, account string) (bool, string) {
	switch {
	case footprint.IsBoundary(r):
		return false, "the account's permissions boundary (spore-host/spawn-instance-boundary): permanent account setup, never adopted"
	case fs.IsUserLifecyclePolicy(r):
		return false, "the account's user lifecycle policy (spore-host/" + fs.UserLifecyclePolicyName + "): permanent account setup, never adopted"
	}
	if why := claimed(r.Tags); why != "" {
		return false, why
	}
	if t, ok := fs.ForeignByName(r.Name); ok {
		return false, fmt.Sprintf("%s's, by its name: another tool's, which adopt never tags", t)
	}
	if r.Ownership == footprint.OwnershipTagged {
		// Not reachable from spawn's own footprint (claimed refuses
		// managed-by first), but a row is judged as given.
		return false, "ownership tagged: spawn's already"
	}
	if refused, no := Refused[r.Type]; no {
		return false, refused
	}
	if !fs.HasSpawnName(r, account) {
		return false, fmt.Sprintf("its name %q is not one spawn registers for %s: found by a broader name or by the legacy "+
			"spawn:managed tag alone, which is no claim of spawn's (spawn#1658); adopt tags only a name spawn's teardown may "+
			"delete, or the self-hosted reaper's default-named artifact bucket", r.Name, r.Type)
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
	return true, fmt.Sprintf("spawn's name, no %s: %s%s", tags.ManagedBy, r.Class, because)
}

// Eligible reports whether adopt tags the row r of account with taggers: a
// Candidate (which is never of a type adopt refuses) that taggers has a
// tagger for. When it is, why (as Candidate); when not, why not.
func Eligible(r footprint.Resource, account string, taggers ByType) (bool, string) {
	ok, why := Candidate(r, account)
	if !ok {
		return false, why
	}
	if _, has := taggers[r.Type]; !has {
		return false, "adopt does not tag " + r.Type + ": tag it by hand once you have reviewed it"
	}
	return true, why
}

// isIAM is whether r is an IAM resource, whose names IAM compares without
// regard to case.
func isIAM(r footprint.Resource) bool { return strings.HasPrefix(r.Type, "AWS::IAM::") }

// Matches reports whether the --only value v names the row r: its ARN
// exactly, or its name exactly. An IAM name matches without regard to case,
// as IAM compares names (no two roles may differ only in case); every other
// name, and every ARN, is compared exactly.
func Matches(r footprint.Resource, v string) bool {
	if v == "" {
		return false
	}
	if r.ARN == v || r.Name == v {
		return true
	}
	return isIAM(r) && r.Name != "" && strings.EqualFold(r.Name, v)
}

// ParseOnly is the --only values as Run takes them: each trimmed, the empty
// ones dropped, and each once, in their order.
func ParseOnly(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// NotCandidate is an --only value that names no row adopt tags, and why:
// no row has that ARN or name, the rows it names are not candidates, or it
// names more than one.
type NotCandidate struct {
	Value  string
	Reason string
}

// ErrApplyNeedsOnly is Run's refusal of Apply without Only.
var ErrApplyNeedsOnly = errors.New("--adopt --yes refused, and nothing was read or tagged: --yes tags only the rows named " +
	"with --only. Run 'spawn footprint --adopt' (the dry run) first, review each row under \"Would adopt\", then pass each " +
	"one to adopt with --only <arn> (repeat --only, or give a comma list) and --yes. There is no way to adopt every " +
	"candidate at once")

// selectRows is which rows the --only values only name, by index, and the
// values that name no candidate. A value names a row by Matches; it selects
// it when that row is Eligible and no other eligible row matches it too (a
// name two regions share is ambiguous: its ARN picks one).
func selectRows(rows []footprint.Resource, account string, taggers ByType, only []string) (map[int]bool, []NotCandidate) {
	picked := map[int]bool{}
	var misses []NotCandidate
	for _, v := range only {
		var hits, others []int
		for i, r := range rows {
			if !Matches(r, v) {
				continue
			}
			if ok, _ := Eligible(r, account, taggers); ok {
				hits = append(hits, i)
			} else {
				others = append(others, i)
			}
		}
		switch {
		case len(hits) == 1:
			picked[hits[0]] = true
		case len(hits) > 1:
			where := make([]string, 0, len(hits))
			for _, i := range hits {
				where = append(where, rows[i].Type+" in "+rows[i].Region)
			}
			misses = append(misses, NotCandidate{Value: v, Reason: fmt.Sprintf("it names %d candidates (%s): pass the ARN of the one to adopt",
				len(hits), strings.Join(where, ", "))})
		case len(others) == 0:
			misses = append(misses, NotCandidate{Value: v, Reason: "not found: no row of this footprint has this ARN or name; " +
				"is it in another region? See --region and --all-regions"})
		default:
			why := make([]string, 0, len(others))
			for _, i := range others {
				_, w := Eligible(rows[i], account, taggers)
				why = append(why, fmt.Sprintf("%s %s in %s: %s", rows[i].Type, rows[i].Name, rows[i].Region, w))
			}
			misses = append(misses, NotCandidate{Value: v, Reason: strings.Join(why, "; ")})
		}
	}
	return picked, misses
}

// Scope is the spore-host:scope adopt writes on r, as spawn's tag writer
// derives it for what it creates: the region of a regional resource, and
// sporetags.ScopeGlobal for IAM and anything else account-wide.
func Scope(r footprint.Resource) string {
	if r.Region == "" || r.Region == fs.RegionGlobal || isIAM(r) {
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

// Result is what Run did.
type Result struct {
	// Actions has one action for every row of the report, in its order.
	Actions []Action
	// NotCandidates are the Only values that name no row adopt tags.
	NotCandidates []NotCandidate
}

// Run adopts the candidates in rep, in its order, with taggers: re-reads
// each one opts.Only names (every candidate, in a dry run without Only),
// and with opts.Apply tags it. A failed re-read or write is that row's
// (OutcomeFailed, Err) and the rest still run.
//
// Run refuses, reading and tagging nothing, Apply without Only
// (ErrApplyNeedsOnly), and Apply with an Only value that names no
// candidate: then Result has only the NotCandidates. A dry run reports
// them in Result, and re-reads the rows the other values name.
func Run(ctx context.Context, rep *footprint.Report, taggers ByType, opts Options) (Result, error) {
	only := ParseOnly(opts.Only)
	if opts.Apply && len(only) == 0 {
		return Result{}, ErrApplyNeedsOnly
	}
	var res Result
	var picked map[int]bool
	if len(only) > 0 {
		picked, res.NotCandidates = selectRows(rep.Resources, rep.Account, taggers, only)
		if opts.Apply && len(res.NotCandidates) > 0 {
			return res, fmt.Errorf("--adopt --yes refused, and nothing was read or tagged: %d --only value(s) name no row "+
				"adopt tags; run the dry run, and name only the rows under \"Would adopt\"", len(res.NotCandidates))
		}
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	res.Actions = make([]Action, 0, len(rep.Resources))
	for i, r := range rep.Resources {
		if len(only) > 0 && !picked[i] {
			res.Actions = append(res.Actions, Action{Resource: r, Outcome: OutcomeNotSelected, Reason: "not named by --only"})
			continue
		}
		res.Actions = append(res.Actions, adopt(ctx, r, rep.Account, taggers, opts, now))
	}
	return res, nil
}

func adopt(ctx context.Context, r footprint.Resource, account string, taggers ByType, opts Options, now time.Time) Action {
	a := Action{Resource: r, Outcome: OutcomeSkipped}
	ok, why := Eligible(r, account, taggers)
	if !ok {
		a.Reason = why
		return a
	}
	tg := taggers[r.Type]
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
