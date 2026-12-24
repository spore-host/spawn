package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/libs/lifecycle"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/teardown"
)

// template.yaml's run concurrency and the account-idle reap's failure alarm
// (spawn#1762).

// templateResource is one entry of template.yaml's Resources: its logical ID,
// its Type and its whole block, as text.
type templateResource struct {
	id, typ, block string
}

// templateResources discovers every resource in template.yaml's Resources
// section, from the file. Resources sit at two spaces, their attributes at
// four; the section ends at the next top-level key.
func templateResources(t *testing.T) map[string]templateResource {
	t.Helper()
	b, err := os.ReadFile("template.yaml")
	if err != nil {
		t.Fatalf("read template.yaml: %v", err)
	}
	header := regexp.MustCompile(`^  ([A-Za-z0-9]+):\s*$`)
	typ := regexp.MustCompile(`(?m)^    Type: (\S+)\s*$`)
	out := map[string]templateResource{}
	in, id := false, ""
	var block []string
	flush := func() {
		if id == "" {
			return
		}
		r := templateResource{id: id, block: strings.Join(block, "\n")}
		if m := typ.FindStringSubmatch(r.block); m != nil {
			r.typ = m[1]
		}
		out[id] = r
	}
	for _, l := range strings.Split(string(b), "\n") {
		switch {
		case l == "Resources:":
			in = true
			continue
		case !in:
			continue
		case l != "" && l[0] != ' ' && l[0] != '#':
			// The next top-level key: the section is over.
			flush()
			in, id = false, ""
			continue
		}
		if m := header.FindStringSubmatch(l); m != nil {
			flush()
			id, block = m[1], nil
			continue
		}
		block = append(block, l)
	}
	flush()
	if len(out) < 10 || out["TTLReaperFunction"].typ != "AWS::Serverless::Function" {
		t.Fatalf("found %d resources in template.yaml, TTLReaperFunction %+v: the extraction has broken", len(out), out["TTLReaperFunction"])
	}
	return out
}

// ofType are the resources of type typ, failing when there are none: a
// discovery that finds nothing has broken (CLAUDE.md rule 4).
func ofType(t *testing.T, res map[string]templateResource, typ string) []templateResource {
	t.Helper()
	var out []templateResource
	for _, r := range res {
		if r.typ == typ {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s in template.yaml: the extraction has broken", typ)
	}
	return out
}

// The function runs one invocation at a time: its 900 s Timeout outlasts the
// 10-minute default Schedule, so without this two runs can overlap, and only
// the account-idle sweep is fenced by a lease. 1, not 0, which stops it.
func TestTTLReaperFunctionRunsOneAtATime(t *testing.T) {
	res := templateResources(t)
	fn := res["TTLReaperFunction"]
	set := regexp.MustCompile(`(?m)^      ReservedConcurrentExecutions:\s*(\S+)\s*$`)
	m := set.FindAllStringSubmatch(fn.block, -1)
	if len(m) != 1 || m[0][1] != "1" {
		t.Fatalf("TTLReaperFunction sets ReservedConcurrentExecutions %v, want exactly once, to 1", m)
	}
	for _, f := range ofType(t, res, "AWS::Serverless::Function") {
		if f.id != fn.id {
			t.Errorf("%s is a second function: it would need its own reserved concurrency", f.id)
		}
	}
	// Why 1 is needed at all: a run may outlast a tick.
	timeout := regexp.MustCompile(`(?m)^      Timeout:\s*(\d+)\s*$`).FindStringSubmatch(fn.block)
	if timeout == nil || timeout[1] != "900" {
		t.Errorf("TTLReaperFunction Timeout %v, want 900: re-check whether runs can still overlap", timeout)
	}
}

// Every metric filter and alarm is created only with AlarmsEnabled
// (ObservabilityEnabled), every alarm notifies AlarmTopicArn only when one is
// set (AlarmActionsEnabled), both on alarm and on OK, and every metric filter
// reads the reaper's own log group and feeds an alarm. Discovered from the
// template, so a new alarm is held to it the moment it is added.
func TestEveryAlarmAndMetricFilterIsGatedLikeItsNeighbours(t *testing.T) {
	res := templateResources(t)
	gated := regexp.MustCompile(`(?m)^    Condition: ObservabilityEnabled\s*$`)
	actions := map[string]*regexp.Regexp{
		"AlarmActions": regexp.MustCompile(`(?m)^      AlarmActions: !If \[AlarmActionsEnabled, \[!Ref AlarmTopicArn\], !Ref 'AWS::NoValue'\]\s*$`),
		"OKActions":    regexp.MustCompile(`(?m)^      OKActions: !If \[AlarmActionsEnabled, \[!Ref AlarmTopicArn\], !Ref 'AWS::NoValue'\]\s*$`),
	}
	alarmMetric := regexp.MustCompile(`(?m)^      MetricName: (\S+)\s*$`)
	alarmed := map[string]bool{}
	for _, a := range ofType(t, res, "AWS::CloudWatch::Alarm") {
		if !gated.MatchString(a.block) {
			t.Errorf("alarm %s is not under Condition: ObservabilityEnabled", a.id)
		}
		for name, re := range actions {
			if !re.MatchString(a.block) {
				t.Errorf("alarm %s: %s is not gated by AlarmActionsEnabled on AlarmTopicArn", a.id, name)
			}
		}
		if m := alarmMetric.FindStringSubmatch(a.block); m != nil {
			alarmed[m[1]] = true
		}
	}
	filterMetric := regexp.MustCompile(`(?m)^        - MetricName: (\S+)\s*$`)
	for _, f := range ofType(t, res, "AWS::Logs::MetricFilter") {
		if !gated.MatchString(f.block) {
			t.Errorf("metric filter %s is not under Condition: ObservabilityEnabled", f.id)
		}
		if !regexp.MustCompile(`(?m)^      LogGroupName: !Ref LogGroup\s*$`).MatchString(f.block) {
			t.Errorf("metric filter %s does not read the reaper's LogGroup", f.id)
		}
		m := filterMetric.FindStringSubmatch(f.block)
		switch {
		case m == nil:
			t.Errorf("metric filter %s has no MetricName", f.id)
		case !alarmed[m[1]]:
			t.Errorf("metric filter %s feeds %s, which no alarm watches: a signal wired to nothing", f.id, m[1])
		}
	}
}

// The account-idle reap's alarm watches its filter's metric, in its
// namespace, and fires on one failed scope's reap within the hour.
func TestAccountIdleReapFailedAlarmWatchesItsFilter(t *testing.T) {
	res := templateResources(t)
	f, a := res["AccountIdleReapFailedMetricFilter"], res["AccountIdleReapFailedAlarm"]
	if f.typ != "AWS::Logs::MetricFilter" || a.typ != "AWS::CloudWatch::Alarm" {
		t.Fatalf("AccountIdleReapFailedMetricFilter is %q and AccountIdleReapFailedAlarm %q", f.typ, a.typ)
	}
	for _, want := range []string{
		"        - MetricName: AccountIdleReapFailed\n          MetricNamespace: !Sub spawn/ttl-reaper/${Environment}\n          MetricValue: '1'\n          DefaultValue: 0",
	} {
		if !strings.Contains(f.block, want) {
			t.Errorf("the filter lacks\n%s\nin\n%s", want, f.block)
		}
	}
	for _, want := range []string{
		"      AlarmName: !Sub spawn-ttl-reaper-${Environment}-account-idle-reap-failed\n",
		"      Namespace: !Sub spawn/ttl-reaper/${Environment}\n      MetricName: AccountIdleReapFailed\n      Statistic: Sum\n",
		"      Threshold: 1\n      ComparisonOperator: GreaterThanOrEqualToThreshold\n      TreatMissingData: notBreaching\n",
		"      Period: 3600\n      EvaluationPeriods: 1\n",
	} {
		if !strings.Contains(a.block, want) {
			t.Errorf("the alarm lacks\n%s\nin\n%s", want, a.block)
		}
	}
}

// cloudWatchRegex is a CloudWatch Logs regex filter pattern (%...%) as a Go
// regexp, after checking that it uses only what CloudWatch's regex supports
// (FilterAndPatternSyntax, "Supported regex syntax"): alphanumerics, the
// symbols : _ # = @ / ; , -, the operators ^ $ ? [ ] { } | \ * + ., and the
// escapes \d \D \s \S \w \W \xhh or an escaped operator. No parentheses, and
// no literal space, which is not in the list. Within that subset CloudWatch
// and Go's RE2 agree, and both match anywhere in the event.
func cloudWatchRegex(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	if len(pattern) < 3 || pattern[0] != '%' || pattern[len(pattern)-1] != '%' {
		t.Fatalf("FilterPattern %q is not a %%regex%%", pattern)
	}
	body := pattern[1 : len(pattern)-1]
	const symbols, operators = ":_#=@/;,-", `^$?[]{}|\*+.`
	for i := 0; i < len(body); i++ {
		c := body[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && !strings.ContainsRune(symbols+operators, rune(c)) {
			t.Fatalf("FilterPattern %q uses %q, which CloudWatch regex does not support", pattern, c)
		}
		if c == '\\' {
			if i+1 == len(body) || !strings.ContainsRune(`dDsSwWx`+operators, rune(body[i+1])) {
				t.Fatalf("FilterPattern %q has an escape CloudWatch does not define at %d", pattern, i)
			}
			i++
		}
	}
	re, err := regexp.Compile(body)
	if err != nil {
		t.Fatalf("FilterPattern %q: %v", pattern, err)
	}
	return re
}

// reapFailedFilter is AccountIdleReapFailedMetricFilter's pattern, as Go.
func reapFailedFilter(t *testing.T) *regexp.Regexp {
	t.Helper()
	f := templateResources(t)["AccountIdleReapFailedMetricFilter"]
	m := regexp.MustCompile(`(?m)^      FilterPattern: '(.*)'\s*$`).FindStringSubmatch(f.block)
	if m == nil {
		t.Fatalf("AccountIdleReapFailedMetricFilter has no single-quoted FilterPattern:\n%s", f.block)
	}
	return cloudWatchRegex(t, strings.ReplaceAll(m[1], "''", "'"))
}

// matching are the lines of logs the filter matches.
func matching(re *regexp.Regexp, logs string) []string {
	var out []string
	for _, l := range strings.Split(logs, "\n") {
		if re.MatchString(l) {
			out = append(out, l)
		}
	}
	return out
}

// The filter, run against what the sweep itself logs: it matches each scope
// whose reap left a row failed (account_idle_failed, calque_idle_failed),
// spawn's and calque's, including a row stopped by a heartbeat that failed
// for a reason other than the lease being lost, which no outcome=failed row
// shows; and it matches nothing in a clean reap, a refusal, a lease lost to
// a creator, or report mode.
func TestAccountIdleReapFailedFilterMatchesTheReapsOwnLines(t *testing.T) {
	re := reapFailedFilter(t)
	throttled := &ddbtypes.ProvisionedThroughputExceededException{Message: strPtr("Rate of requests exceeds the allowed throughput")}
	for name, c := range map[string]struct {
		calque string
		setup  func(w *idleWorld)
		want   int // lines matched: scopes whose reap failed
		// shows, when set, is a fragment the scenario's logs must have, and
		// lacks one they must not: that it is the case it is named for.
		shows, lacks string
	}{
		"a failed delete": {setup: func(w *idleWorld) {
			w.deleter.failDelete = map[string]error{reapProfile: errors.New("AccessDenied: not authorized to perform iam:DeleteInstanceProfile")}
		}, want: 1},
		"a heartbeat that failed": {setup: func(w *idleWorld) {
			w.failUpdate = func(in *dynamodb.UpdateItemInput) error {
				k, _ := in.Key["pk"].(*ddbtypes.AttributeValueMemberS)
				if _, step := in.ExpressionAttributeValues[":step"]; step && k != nil && k.Value == spawnGlobalKey {
					return throttled
				}
				return nil
			}
		}, want: 1, shows: "outcome=stopped type=AWS::IAM::InstanceProfile", lacks: "outcome=failed"},
		"calque's failed delete": {calque: accountIdleReap, setup: func(w *idleWorld) {
			w.calque = calquePlan(w)
			w.calqueDeleter.failDelete = map[string]error{calqueQueue: errors.New("AccessDenied: not authorized to perform sqs:DeleteQueue")}
		}, want: 1},
		"failures in both tools": {calque: accountIdleReap, setup: func(w *idleWorld) {
			w.calque = calquePlan(w)
			w.calqueDeleter.failDelete = map[string]error{calqueQueue: errors.New("AccessDenied")}
			w.deleter.failDelete = map[string]error{reapSG: errors.New("AccessDenied"), reapProfile: errors.New("AccessDenied")}
		}, want: 3},
		"a clean reap": {calque: accountIdleReap, setup: func(w *idleWorld) { w.calque = calquePlan(w) }},
		"a refusal only": {setup: func(w *idleWorld) {
			w.deleter.failDelete = map[string]error{reapRole: teardown.InUse("instance i-0fedcba9876543210 holds it")}
		}},
		"the lease lost to a creator": {setup: func(w *idleWorld) {
			cli := w.creator("spawn-cli")
			w.deleter.onDelete = func(arn string) {
				if arn == reapProfile {
					w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
					if err := cli.MarkActive(context.Background(), fs.Tool, lifecycle.ScopeGlobal); err != nil {
						t.Errorf("the creator's MarkActive: %v", err)
					}
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			calque := c.calque
			if calque == "" {
				calque = accountIdleReport
			}
			w, _ := reapWorld(t, calque)
			c.setup(w)
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			if !strings.Contains(logs, "account-idle REAP account="+idleAcct+" region=global ") {
				t.Fatalf("the scenario reaped nothing, so it shows nothing:\n%s", logs)
			}
			if c.shows != "" && !strings.Contains(logs, c.shows) || c.lacks != "" && strings.Contains(logs, c.lacks) {
				t.Fatalf("the scenario does not show %q without %q:\n%s", c.shows, c.lacks, logs)
			}
			got := matching(re, logs)
			if len(got) != c.want {
				t.Errorf("the filter matched %d line(s), want %d:\n%s\n\nfull output:\n%s", len(got), c.want, strings.Join(got, "\n"), logs)
			}
			// The alarm's documented intent: account_idle_failed or
			// calque_idle_failed above 0.
			if failed := sum.AccountIdleFailed + sum.CalqueIdleFailed; (failed > 0) != (len(got) > 0) {
				t.Errorf("account_idle_failed %d, calque_idle_failed %d, but the filter matched %d line(s)", sum.AccountIdleFailed, sum.CalqueIdleFailed, len(got))
			}
		})
	}

	// Report mode deletes nothing, so nothing fails: neither its pinned
	// output nor a live run's matches.
	golden, err := os.ReadFile(filepath.Join("testdata", "account_idle_report.golden"))
	if err != nil {
		t.Fatal(err)
	}
	for what, logs := range map[string]string{"the report golden": string(golden), "a report run": reportScenario(t)} {
		if got := matching(re, logs); len(got) != 0 {
			t.Errorf("%s: the filter matched %q", what, got)
		}
	}
}

func strPtr(s string) *string { return &s }
