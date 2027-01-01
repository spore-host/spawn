package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/leasejudge"
)

var updateReportGolden = flag.Bool("update-report-golden", false, "rewrite testdata/account_idle_report.golden from this build")

// calqueRes is a resource calque's footprint would report, judged by
// calque's own guard: tagged calque's unless tags say otherwise.
func calqueRes(arn, typ, region, name string, class footprint.Class, tags map[string]string) footprint.Resource {
	if tags == nil {
		tags = map[string]string{libtags.ManagedBy: string(calquefootprint.Tool), "calque:managed": "true"}
	}
	r := footprint.Resource{ARN: arn, Type: typ, Region: region, Name: name, Tags: tags, Class: class}
	switch v := tags[libtags.ManagedBy]; {
	case v == string(calquefootprint.Tool):
		r.Ownership = footprint.OwnershipTagged
	case v != "":
		r.Ownership = footprint.OwnershipForeign
	default:
		r.Ownership = footprint.OwnershipLegacyName
	}
	r.Deletable, r.Reason = footprint.Deletable(r, calquefootprint.Tool, calquefootprint.Patterns())
	return r
}

// reportScenario is one member account through the account-idle sweep in
// report mode, the default: marked, observed idle, then due a grace later,
// with a spawn plan of a group the re-check finds in use, a role and a log
// group no deleter takes, and a calque footprint of a deletable queue and a
// kept AMI. It returns everything the sweep logged, without timestamps.
func reportScenario(t *testing.T) string {
	t.Helper()
	w := newIdleWorld(t)
	flags := log.Flags()
	log.SetFlags(0)
	t.Cleanup(func() { log.SetFlags(flags) })
	sg := "arn:aws:ec2:us-east-1:" + idleAcct + ":security-group/sg-0123456789abcdef0"
	w.deleter.inUse = map[string]string{sg: "on 1 network interface(s)"}
	rep := footprint.NewReport(calquefootprint.Tool, idleAcct, w.clock.Now())
	rep.Resources = []footprint.Resource{
		calqueRes("arn:aws:sqs:us-east-1:"+idleAcct+":calque-pool-x", calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassLitter, nil),
		calqueRes("arn:aws:ec2:us-east-1:"+idleAcct+":image/ami-0123", calquefootprint.TypeImage, "us-east-1", "ami-0123", footprint.ClassUserData, nil),
	}
	w.calque = &calquefootprint.Footprint{Report: rep}
	w.markActive("us-east-1", lifecycle.ScopeGlobal)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	w.run()
	return w.logs.String()
}

// Report mode logs what it logged before spawn#1657, byte for byte: the
// golden is that build's output for reportScenario (regenerate it only for a
// reasoned change to report mode's lines, with -update-report-golden). The
// reap path's lines are its own (account-idle REAP).
//
// The scenario runs in a synctest bubble, whose clock moves only when every
// goroutine in it waits: no read here waits, so the margin lines (logMargin,
// spawn#1839) say elapsed=0s, and, with no deadline, remaining=none.
func TestAccountIdleReportModeLogsAreUnchanged(t *testing.T) {
	var got string
	synctest.Test(t, func(t *testing.T) { got = reportScenario(t) })
	path := filepath.Join("testdata", "account_idle_report.golden")
	if *updateReportGolden {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		gl, wl := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(gl) || i < len(wl); i++ {
			var g, w string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				w = wl[i]
			}
			if g != w {
				t.Fatalf("report mode's logs changed at line %d:\n got: %s\nwant: %s\n\nfull output:\n%s", i+1, g, w, got)
			}
		}
	}
	if !strings.Contains(got, "account-idle REPORT tool=calque account="+idleAcct+" would_delete=1 kept=1") ||
		!strings.Contains(got, "account-idle REPORT account="+idleAcct+" region=us-east-1 would_delete=0 kept=2") {
		t.Errorf("the scenario no longer reaches the report it pins:\n%s", got)
	}
	if strings.Contains(got, "account-idle REAP") {
		t.Errorf("report mode logged a reap:\n%s", got)
	}
}
