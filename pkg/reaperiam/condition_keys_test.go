package reaperiam

import (
	"encoding/json"
	"path"
	"sort"
	"strings"
	"testing"
)

// validConditionKeys are, by the service of the action a statement grants,
// the condition keys the reaper's policies may condition it on: each is
// listed for that action, or for the resource type it acts on, in the
// Service Authorization Reference. A key a service does not define (an
// sqs:ResourceTag/..., which SQS never had) is absent from the request, so
// an Allow conditioned on it never matches and fails closed, silently, and a
// Deny conditioned on it never denies. TestConditionKeysBelongToTheirActionsService
// catches a key of another service; this catches a key no service defines
// for the action, under the action's own prefix or aws:'s.
//
// Patterns are path.Match globs on the key. Add a key here only from the
// reference, for the actions it conditions: this table is the check.
var validConditionKeys = map[string][]string{
	// ec2:ResourceTag and aws:ResourceTag are defined on every tagged EC2
	// resource type (instance, volume, security-group, ...).
	"ec2": {"ec2:ResourceTag/*", "aws:ResourceTag/*"},
	// Roles and instance profiles define iam:ResourceTag as well as
	// aws:ResourceTag; a managed policy defines aws:ResourceTag (the
	// permanent and service Denies, spawn#1657).
	"iam": {"iam:ResourceTag/*", "aws:ResourceTag/*"},
	// SQS defines no service key for a queue's tags: aws:ResourceTag only.
	"sqs": {"aws:ResourceTag/*"},
	// SSM's own key is spelled resourceTag (#652).
	"ssm": {"ssm:resourceTag/*", "aws:ResourceTag/*"},
	// FSx's file system: aws:ResourceTag only.
	"fsx": {"aws:ResourceTag/*"},
	// ListBucket by prefix.
	"s3": {"s3:prefix"},
	// The member role's trust policy.
	"sts": {"sts:ExternalId"},
}

// globalConditionKeys are aws: keys present in every request.
var globalConditionKeys = []string{"aws:PrincipalArn", "aws:PrincipalAccount", "aws:PrincipalOrgID", "aws:SourceAccount", "aws:SourceArn"}

// conditionedGrant is one action and the keys of the condition on it.
type conditionedGrant struct {
	where, action string
	keys          []string
}

// conditionKeysOf are the keys of a parsed IAM condition: operator → key → value.
func conditionKeysOf(t *testing.T, where string, c interface{}) []string {
	t.Helper()
	var ops map[string]map[string]interface{}
	b, err := json.Marshal(c)
	if err == nil {
		err = json.Unmarshal(b, &ops)
	}
	if err != nil {
		t.Errorf("%s: a condition this gate cannot read: %v (%v)", where, c, err)
		return nil
	}
	var keys []string
	for _, kv := range ops {
		for k := range kv {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// templateStatements walks a CloudFormation template for every IAM statement
// in it (a mapping with Effect and Action, in any policy, trust policy
// included), with the actions and condition keys of each.
func templateStatements(t *testing.T, where string, v interface{}, out *[]conditionedGrant) {
	switch n := v.(type) {
	case map[string]interface{}:
		if _, ok := n["Effect"]; ok {
			if acts, ok := n["Action"]; ok {
				var keys []string
				if c, ok := n["Condition"]; ok && c != nil {
					keys = conditionKeysOf(t, where, c)
				}
				for _, a := range asList(acts) {
					if s, ok := a.(string); ok {
						*out = append(*out, conditionedGrant{where, s, keys})
					}
				}
				return
			}
		}
		for _, c := range n {
			templateStatements(t, where, c, out)
		}
	case []interface{}:
		for _, c := range n {
			templateStatements(t, where, c, out)
		}
	}
}

func validKey(service, key string) bool {
	for _, g := range globalConditionKeys {
		if strings.EqualFold(g, key) {
			return true
		}
	}
	for _, p := range validConditionKeys[service] {
		if ok, _ := path.Match(p, key); ok {
			return true
		}
	}
	return false
}

// Every condition key on every statement of the reaper's policies, in
// pkg/reaperiam and in both templates, is one the action's service defines
// (validConditionKeys).
func TestConditionKeysAreValidForTheirActions(t *testing.T) {
	var grants []conditionedGrant
	for _, st := range append(ScanSelfStatements(), OwnAccountStatements()...) {
		var keys []string
		if st.Condition != nil {
			keys = conditionKeysOf(t, "pkg/reaperiam", st.Condition)
		}
		for _, a := range st.Action {
			grants = append(grants, conditionedGrant{"pkg/reaperiam", a, keys})
		}
	}
	for _, p := range []string{crossAccountRolePath, samTemplatePath} {
		templateStatements(t, p, loadCFN(t, p), &grants)
	}
	checked := map[string]int{}
	for _, g := range grants {
		service, _, ok := strings.Cut(g.action, ":")
		if !ok {
			continue // "*": no service; TestEveryDestructiveActionIsContained's
		}
		for _, k := range g.keys {
			checked[g.where]++
			if !validKey(service, k) {
				t.Errorf("%s: %s is conditioned on %s, which %s does not define for it (validConditionKeys): "+
					"the key is absent from the request, so an Allow never matches and a Deny never denies", g.where, g.action, k, service)
			}
		}
	}
	for _, where := range []string{"pkg/reaperiam", crossAccountRolePath, samTemplatePath} {
		if checked[where] == 0 {
			t.Errorf("%s: no condition key checked: the gate is asserting nothing there", where)
		}
	}
	t.Logf("condition keys checked: %v", checked)
}
