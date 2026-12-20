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
	// Every IAM resource type defines aws:ResourceTag. iam:ResourceTag is
	// defined for roles and users only, so it is valid only on the actions
	// of iamResourceTagActions, on role and user ARNs (validIAMResourceTag):
	// not on a managed policy's (DeletePolicy, DeletePolicyVersion: the
	// permanent and service Denies, spawn#1657) nor an instance profile's
	// (RemoveRoleFromInstanceProfile, DeleteInstanceProfile).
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

// iamResourceTagActions are the IAM actions whose resource type in the
// Service Authorization Reference is a role or a user, the two IAM resource
// types that define iam:ResourceTag. Add one only from the reference: an
// action on an instance profile or a managed policy defines aws:ResourceTag
// alone.
var iamResourceTagActions = map[string]bool{
	"iam:AttachRolePolicy": true, "iam:DeleteRole": true, "iam:DeleteRolePermissionsBoundary": true,
	"iam:DeleteRolePolicy": true, "iam:DetachRolePolicy": true, "iam:GetRole": true, "iam:GetRolePolicy": true,
	"iam:ListAttachedRolePolicies": true, "iam:ListInstanceProfilesForRole": true, "iam:ListRolePolicies": true,
	"iam:ListRoleTags": true, "iam:PassRole": true, "iam:PutRolePermissionsBoundary": true, "iam:PutRolePolicy": true,
	"iam:TagRole": true, "iam:UntagRole": true, "iam:UpdateAssumeRolePolicy": true, "iam:UpdateRole": true,
	"iam:UpdateRoleDescription": true,
	"iam:DeleteUser":            true, "iam:GetUser": true, "iam:ListUserTags": true, "iam:TagUser": true, "iam:UntagUser": true,
}

// validIAMResourceTag reports whether iam:ResourceTag may condition action
// on resources: a role or user action (iamResourceTagActions), on role or
// user ARNs only.
func validIAMResourceTag(action string, resources []string) bool {
	if !iamResourceTagActions[action] || len(resources) == 0 {
		return false
	}
	for _, r := range resources {
		if !strings.Contains(r, ":role/") && !strings.Contains(r, ":user/") {
			return false
		}
	}
	return true
}

// globalConditionKeys are aws: keys present in every request.
var globalConditionKeys = []string{"aws:PrincipalArn", "aws:PrincipalAccount", "aws:PrincipalOrgID", "aws:SourceAccount", "aws:SourceArn"}

// conditionedGrant is one action, the resources it is granted on, and the
// keys of the condition on it.
type conditionedGrant struct {
	where, action string
	resources     []string
	keys          []string
}

// templateResources are a template statement's resources as written, a !Sub
// as its template string. Anything else is "", which no role or user ARN
// check passes.
func templateResources(v interface{}) []string {
	var out []string
	for _, r := range asList(v) {
		switch x := r.(type) {
		case string:
			out = append(out, x)
		case map[string]interface{}:
			sub, _ := x["Fn::Sub"].(string)
			out = append(out, sub)
		default:
			out = append(out, "")
		}
	}
	return out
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
				res := templateResources(n["Resource"])
				for _, a := range asList(acts) {
					if s, ok := a.(string); ok {
						*out = append(*out, conditionedGrant{where, s, res, keys})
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
			grants = append(grants, conditionedGrant{"pkg/reaperiam", a, []string{st.Resource}, keys})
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
				continue
			}
			if strings.HasPrefix(k, "iam:ResourceTag/") && !validIAMResourceTag(g.action, g.resources) {
				t.Errorf("%s: %s on %v is conditioned on %s, which IAM defines only for a role or a user "+
					"(iamResourceTagActions): use aws:ResourceTag", g.where, g.action, g.resources, k)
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
