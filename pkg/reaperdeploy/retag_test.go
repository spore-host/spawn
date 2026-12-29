package reaperdeploy

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	libtags "github.com/spore-host/libs/tags"
)

// #1810: PutRule ignores Tags when it updates an existing rule, and
// CreateLogGroup is the only call that tags a log group, so a reaper first
// deployed before tagging kept an untagged schedule rule and log group
// through every upgrade, and `spawn footprint` listed both as legacy-name.

const retagAccount = "111122223333"

func retagOpts() Options {
	return Options{AccountID: retagAccount, Region: "us-east-1", Version: "v0.187.0", Artifact: "/tmp/x.zip"}
}

// existingUntagged is an events fake holding both rules, untagged, as an
// older spawn left them.
func existingUntagged() *fakeEvents {
	return &fakeEvents{tags: map[string]map[string]string{RuleName: {}, InstanceEventRuleName: {}}}
}

// redeployRetag runs Deploy over an existing reaper, returning what it wrote to
// stderr.
func redeployRetag(t *testing.T, ev *fakeEvents, logs *fakeLogs) (*Result, string) {
	t.Helper()
	d := newTestDeployer(&fakeIAM{roleExists: true}, &fakeLambda{exists: true, dryRun: "true"}, ev, &fakeS3{bucketExists: true})
	d.Logs = logs
	var res *Result
	stderr := captureStderr(t, func() {
		var err error
		if res, err = d.Deploy(context.Background(), retagOpts()); err != nil {
			t.Fatalf("Deploy: %v", err)
		}
	})
	return res, stderr
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() {
		os.Stderr = old
		_ = w.Close()
		_ = r.Close()
	}()
	fn()
	os.Stderr = old
	_ = w.Close()
	return <-done
}

// wantReaperTags checks the tags a deploy writes on a regional resource of
// the reaper's, and that it carries no spore-host:role: that tag is for the
// live spore.host service only.
func wantReaperTags(t *testing.T, what string, got map[string]string) {
	t.Helper()
	for k, v := range map[string]string{
		libtags.ManagedBy: "spawn", libtags.Component: "ttl-reaper", libtags.Scope: "us-east-1",
		"spawn:managed": "true", "spawn:version": "0.187.0",
	} {
		if got[k] != v {
			t.Errorf("%s: %s = %q, want %q (tags %v)", what, k, got[k], v, got)
		}
	}
	if got[libtags.Created] == "" {
		t.Errorf("%s: no %s (tags %v)", what, libtags.Created, got)
	}
	if r, ok := got[libtags.Role]; ok {
		t.Errorf("%s: carries %s=%q; the reaper is tool infrastructure, never the service", what, libtags.Role, r)
	}
}

func TestRedeployTagsAnExistingUntaggedRuleAndLogGroup(t *testing.T) {
	ev, logs := existingUntagged(), &fakeLogs{groupExists: true, retention: 30}
	_, stderr := redeployRetag(t, ev, logs)

	for _, rule := range []string{RuleName, InstanceEventRuleName} {
		wantReaperTags(t, "rule "+rule, ev.tags[rule])
	}
	wantReaperTags(t, "log group", logs.tags)

	if len(logs.taggedARNs) != 1 || logs.taggedARNs[0] != LogGroupARN("us-east-1", retagAccount) {
		t.Errorf("log group TagResource ARNs = %v, want [%s]", logs.taggedARNs, LogGroupARN("us-east-1", retagAccount))
	}
	if want := []string{fakeRuleARN(RuleName), fakeRuleARN(InstanceEventRuleName)}; strings.Join(ev.taggedARNs, ",") != strings.Join(want, ",") {
		t.Errorf("rule TagResource ARNs = %v, want %v (PutRule's RuleArn)", ev.taggedARNs, want)
	}
	if strings.Contains(stderr, "could not add") {
		t.Errorf("a deploy that tagged everything warned:\n%s", stderr)
	}
}

// Re-tagging keeps the first spore-host:created (and owner), which cleanup's
// grace counts from, and moves spawn:version to the release deployed.
func TestRedeployKeepsTheFirstCreatedStamp(t *testing.T) {
	first := map[string]string{
		libtags.ManagedBy: "spawn", libtags.Created: "2026-01-01T00:00:00Z", libtags.Owner: "AIDAFIRST",
		"spawn:version": "0.150.0",
	}
	clone := func() map[string]string {
		m := map[string]string{}
		for k, v := range first {
			m[k] = v
		}
		return m
	}
	ev := &fakeEvents{tags: map[string]map[string]string{RuleName: clone(), InstanceEventRuleName: clone()}}
	logs := &fakeLogs{groupExists: true, retention: 30, tags: clone()}
	redeployRetag(t, ev, logs)

	for what, got := range map[string]map[string]string{
		"rule " + RuleName: ev.tags[RuleName], "rule " + InstanceEventRuleName: ev.tags[InstanceEventRuleName], "log group": logs.tags,
	} {
		if got[libtags.Created] != first[libtags.Created] || got[libtags.Owner] != first[libtags.Owner] {
			t.Errorf("%s: created %q owner %q, want the first stamp %q %q kept", what,
				got[libtags.Created], got[libtags.Owner], first[libtags.Created], first[libtags.Owner])
		}
		wantReaperTags(t, what, got)
	}
}

func accessDenied(op string) error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform " + op}
}

// #1652's rule: a working untagged reaper beats a failed deploy. A refused
// TagResource warns, naming what was left untagged, and the deploy finishes.
func TestRetagRefusedWarnsAndStillDeploys(t *testing.T) {
	ev, logs := existingUntagged(), &fakeLogs{groupExists: true, retention: 30}
	ev.tagErr, logs.tagErr = accessDenied("events:TagResource"), accessDenied("logs:TagResource")
	res, stderr := redeployRetag(t, ev, logs)

	for _, want := range []string{"rule " + RuleName, "rule " + InstanceEventRuleName, "log group " + LogGroupName()} {
		if !strings.Contains(stderr, "could not add the spore-host:* tags to "+want) {
			t.Errorf("no warning for %s; stderr:\n%s", want, stderr)
		}
	}
	if len(ev.targeted) != 2 {
		t.Errorf("rules targeted %v: the deploy stopped at the refusal", ev.targeted)
	}
	if !strings.Contains(strings.Join(res.Actions, "\n"), "subscribed "+InstanceEventRuleName) {
		t.Errorf("the deploy did not finish: %v", res.Actions)
	}
}

// A first stamp that cannot be read is never overwritten: a refused
// ListTagsForResource writes nothing, and warns.
func TestRetagWritesNothingWhenTheTagsCannotBeRead(t *testing.T) {
	ev, logs := existingUntagged(), &fakeLogs{groupExists: true, retention: 30}
	ev.listErr, logs.listErr = accessDenied("events:ListTagsForResource"), accessDenied("logs:ListTagsForResource")
	_, stderr := redeployRetag(t, ev, logs)

	if len(ev.taggedARNs) != 0 || len(logs.taggedARNs) != 0 {
		t.Errorf("tagged without reading the tags first: rules %v, log group %v", ev.taggedARNs, logs.taggedARNs)
	}
	if strings.Count(stderr, "could not add the spore-host:* tags") != 3 {
		t.Errorf("want a warning for each rule and the log group; stderr:\n%s", stderr)
	}
}

// A fresh deploy tags at creation, so it writes no tags a second time, and a
// re-deploy of the same release onto converged tags writes none either.
func TestRetagWritesNothingWhenTheTagsAreAlreadyThere(t *testing.T) {
	ev, logs := &fakeEvents{}, &fakeLogs{}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, ev, &fakeS3{})
	d.Logs = logs
	if _, err := d.Deploy(context.Background(), retagOpts()); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(ev.taggedARNs) != 0 || len(logs.taggedARNs) != 0 {
		t.Errorf("a fresh deploy re-tagged what it had just tagged: rules %v, log group %v", ev.taggedARNs, logs.taggedARNs)
	}
	wantReaperTags(t, "fresh log group", logs.tags)

	ev.calls, logs.calls = nil, nil
	_, _ = redeployRetag(t, ev, logs)
	if len(ev.taggedARNs) != 0 || len(logs.taggedARNs) != 0 {
		t.Errorf("a re-deploy of the same release re-tagged converged tags: rules %v, log group %v", ev.taggedARNs, logs.taggedARNs)
	}
}
