// Package sporetags is how spawn puts the spore.host tags from
// github.com/spore-host/libs/tags on what it creates (spawn#1652, part of the
// leave-no-trace epic spore-host/spore-host#752), so that cleanup can find
// every resource spawn made and nothing it did not.
//
// # The keys
//
// Every resource spawn creates carries spore-host:managed-by=spawn,
// spore-host:created, spore-host:schema and, where known, spore-host:scope
// (the region for a regional resource, [ScopeGlobal] for IAM) and
// spore-host:owner (the creating principal's aws:userid). They sit beside the
// spawn:* tags, which are unchanged: the reaper, `spawn cleanup` and spored
// key on those, and TTL enforcement keeps keying on them.
//
// # Precedence: the caller's spore-host:* keys win
//
// spawn is also a library: calque and lagotto launch instances and create
// instance roles through pkg/aws, and pass their own
// spore-host:managed-by=calque (or lagotto) because they, not spawn, own those
// resources' lifecycle. spawn therefore writes each spore-host:* key only when
// the caller did not supply it ([Fill]). spawn:* keys stay spawn's own: a
// caller's spawn:* value never replaces spawn's (the --tag help reserves the
// prefix).
//
// # Another tool's IAM carries no spawn:* claim
//
// An IAM role or instance profile spawn's library creates for a caller whose
// spore-host:managed-by names another tool (calque's real-run role and
// profile, lagotto's before v0.73) gets none of spawn's legacy ownership tags,
// spawn:managed and spawn:created-by, nor the spawn:created-at and
// spawn:created stamps, which nothing reads on a resource spawn does not own
// (spawn#1800). The caller's claim is then its only one (libs#87). Roles and
// profiles created before that carry both claims. spawn ignores its legacy
// tags on an IAM resource wherever spore-host:managed-by names another tool
// ([OtherOwner]): `spawn cleanup`, `spawn orphans`, the per-task role sweep
// and the footprint never take one for spawn's. spawn never removes the
// legacy tags from such a resource either: it is the owning tool's to change.
//
// # No spore-host:role
//
// spawn never writes spore-host:role here. Its one value, "service", marks
// spore.host's own live service (pkg/servicetags, spore-host#750), which
// cleanup refuses to delete; what this package tags is workload and tool
// infrastructure that must stay deletable. The two resources kept on purpose,
// the permanent account setup `spawn setup-account` provisions (the
// spawn-instance permissions boundary and the user lifecycle policy), carry
// [PermanentKey] instead.
package sporetags

import (
	"time"

	"github.com/spore-host/libs/tags"
)

// ScopeGlobal is the spore-host:scope of an IAM resource, which belongs to no
// region.
const ScopeGlobal = "global"

// PermanentKey marks the spawn resources kept on purpose by owner decision
// (spore-host/spore-host#752): the permanent account setup, exactly two
// policies, spore-host/spawn-instance-boundary and
// spore-host/spawn-user-lifecycle, removed only by `spawn setup-account
// --remove`. Teardown keys on it and leaves the resource in place. Its value is
// [PermanentValue].
const (
	PermanentKey   = "spore-host:permanent"
	PermanentValue = "true"
)

// ReaperComponent is the spore-host:component of everything `spawn reaper
// deploy` creates for a self-hosted TTL reaper (pkg/reaperdeploy): its
// function, its EventBridge rules, its log group, its role, the
// spawn-reaper-teardown-invoke role, its artifact bucket and the
// self-removal's schedule group. The deploy writes the same value under
// [LegacyComponentKey]. `spawn reaper teardown`, or the reaper's own
// self-removal, removes them together and in order, so `spawn cleanup`
// and `spawn orphans` leave them to it (spawn#1821). The operated reaper in
// spore.host's infra account carries the same component and
// spore-host:role=service.
const ReaperComponent = "ttl-reaper"

// PortalOnboardComponent is the spore-host:component of the
// spore-portal-onboard role `spawn onboard` creates: the spore.host portal's
// access to the account, and the record that the account consented to it.
// Only `spawn setup-account --remove --offboard` removes it, so
// `spawn cleanup` and `spawn orphans` leave it alone (spawn#1821).
const PortalOnboardComponent = "portal-onboard"

// LegacyComponentKey is spawn:component, the component tag spawn wrote
// before spore-host:component. `spawn reaper deploy` still writes it beside
// spore-host:component, with the same value.
const LegacyComponentKey = "spawn:component"

// Now is the clock the spore-host:created tag is stamped from; a variable so
// tests can pin it.
var Now = time.Now

// For is the spore.host tag set for a resource spawn creates now in scope, for
// owner. An empty scope or owner is left out.
func For(scope, owner string) map[string]string {
	return tags.For(tags.ToolSpawn, scope, Now(), owner)
}

// At is [For] stamped at now instead of the current time.
func At(scope, owner string, now time.Time) map[string]string {
	return tags.For(tags.ToolSpawn, scope, now, owner)
}

// Permanent is [For] plus [PermanentKey]: the tags of the spawn-instance
// boundary and the user lifecycle policy.
func Permanent(owner string) map[string]string {
	m := For(ScopeGlobal, owner)
	m[PermanentKey] = PermanentValue
	return m
}

// Fill returns a new map holding dst and, for every key of add that dst does
// not have, add's value: the caller's keys win. Neither argument is modified.
// This is the precedence rule for a caller-supplied tag map.
func Fill(dst, add map[string]string) map[string]string {
	out := make(map[string]string, len(dst)+len(add))
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range add {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	return out
}

// Converge returns the tags to write so that an existing resource, carrying
// existing, also carries desired. It only adds: a key the resource already has
// keeps its value, so a re-run never moves spore-host:created (cleanup's grace
// clock) or spore-host:owner, and never relabels a resource another tool's
// spore-host:managed-by claims. A resource with every desired key yields nil,
// so the caller can skip the write. existing may be nil.
func Converge(existing, desired map[string]string) map[string]string {
	var out map[string]string
	for k, v := range desired {
		if _, ok := existing[k]; ok {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[k] = v
	}
	return out
}

// OtherOwner reports the tool t's spore-host:managed-by names when it names
// one other than spawn (spawn#1800). Where it does, a spawn legacy tag beside
// it (spawn:managed=true, spawn:created-by) is no claim of spawn's: spawn's
// library stamped it on IAM it created for that tool. A missing or empty
// spore-host:managed-by names no other owner.
//
// It reads spore-host:managed-by alone. libs' tags.ClaimedByOther (libs#87)
// also counts another tool's legacy tags.
func OtherOwner(t map[string]string) (tags.Tool, bool) {
	v := t[tags.ManagedBy]
	if v == "" || v == string(tags.ToolSpawn) {
		return "", false
	}
	return tags.Tool(v), true
}

// AdoptedKey is the tag `spawn footprint --adopt` (spawn#1811) writes, beside
// the spore-host:* set, on a resource it adopts: when it was adopted, in
// RFC 3339 UTC (tags.FormatCreated). A resource spawn made before it wrote
// the spore-host:* tags is adopted by a person who reviewed it; the tag
// records that it was, and when. Its spore-host:created is the resource's
// own creation time where the listing or the re-read gave one, else the
// adoption time, in which case the two are equal.
const AdoptedKey = "spore-host:adopted"

// legacyOwner is one tool's ownership tag from before spore-host:managed-by:
// key, with value when set, else with any non-empty value.
type legacyOwner struct {
	tool  tags.Tool
	key   string
	value string
}

// otherLegacyOwners are the other tools' ownership tags from before
// spore-host:managed-by, as libs' tags.ClaimedByOther (libs#87, on libs main,
// not yet in a release spawn requires) reads them: lagotto:managed with any
// value, and calque:managed=true. spawn's own legacy tags (spawn:managed,
// spawn:created-by) are no other tool's.
var otherLegacyOwners = []legacyOwner{
	{tags.ToolLagotto, "lagotto:managed", ""},
	{tags.ToolCalque, "calque:managed", "true"},
}

// ClaimedByOther reports a tool other than spawn that t names as an owner,
// and the tag that names it: spore-host:managed-by naming another tool
// ([OtherOwner]), else another tool's legacy ownership tag (lagotto:managed,
// calque:managed=true). It is spawn's copy of libs' tags.ClaimedByOther
// (libs#87), which no released libs has yet; once one does, this can call it.
//
// The rule it serves: spawn never adds its ownership tags to a resource
// another tool claims, so a back-fill (`spawn footprint --adopt`, spawn#1811)
// cannot make another tool's resource spawn's.
func ClaimedByOther(t map[string]string) (tool tags.Tool, key string, ok bool) {
	if o, ok := OtherOwner(t); ok {
		return o, tags.ManagedBy, true
	}
	for _, l := range otherLegacyOwners {
		v, has := t[l.key]
		if !has || v == "" || (l.value != "" && v != l.value) {
			continue
		}
		return l.tool, l.key, true
	}
	return "", "", false
}
