package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/queue"
	"github.com/spore-host/spawn/pkg/sweep"
)

// VPC Block Public Access (#1691), CLI side.

// stubBlockPublicAccess replaces the BPA check: it records each config it is
// asked about and returns err.
func stubBlockPublicAccess(t *testing.T, err error) *[]aws.LaunchConfig {
	t.Helper()
	var seen []aws.LaunchConfig
	prev := preflightBlockPublicAccessFor
	preflightBlockPublicAccessFor = func(_ context.Context, _ *aws.Client, cfg *aws.LaunchConfig, _ []string, _ io.Writer) (aws.BPACheck, error) {
		seen = append(seen, *cfg)
		return aws.BPACheck{}, err
	}
	t.Cleanup(func() { preflightBlockPublicAccessFor = prev })
	return &seen
}

// Gate: on every launch path a public-IP launch takes through
// ensureAMIAndPreflight (single launch, its dry-run, a job array and an MPI
// cohort), the BPA check runs, on the subnet the launch lands in, and a
// refusal stops the launch before a single mutating AWS call: no key pair, no
// role, no security group, no instance. --allow-block-public-access reaches
// the check.
func TestBlockPublicAccessCheckRunsBeforeAnyMutatingCall(t *testing.T) {
	refused := fmt.Errorf("%w: the instance would land in subnet subnet-0abc", aws.ErrBlockPublicAccess)
	for name, extra := range map[string]map[string]string{
		"single launch": {},
		"dry-run":       {"dry-run": "true"},
		"job array":     {"count": "2", "job-array-name": "arr"},
		"mpi cohort":    {"count": "2", "job-array-name": "arr", "mpi": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &efaSubnetAWS{}
			serveEFASubnetAWS(t, f)
			seen := stubBlockPublicAccess(t, refused)
			setEFALaunchFlags(t, extra)
			setLaunchFlag(t, "subnet-id", "subnet-0abc")
			setLaunchFlag(t, "allow-block-public-access", "true")
			err := runLaunch(launchCmd, nil)
			if !errors.Is(err, aws.ErrBlockPublicAccess) {
				t.Fatalf("runLaunch = %v, want the BPA refusal", err)
			}
			if len(*seen) != 1 || (*seen)[0].NoPublicIP || (*seen)[0].SubnetID != "subnet-0abc" || !(*seen)[0].AllowBlockPublicAccess {
				t.Errorf("BPA check asked about %+v, want one public-IP config in subnet-0abc with AllowBlockPublicAccess", *seen)
			}
			if m := f.mutating(); len(m) != 0 {
				t.Errorf("mutating AWS call(s) before the refusal: %v", m)
			}
		})
	}
}

// A --no-public-ip launch is checked by its subnet check, which has the
// subnet's network; this check leaves it alone.
func TestBlockPublicAccessCheckLeavesNoPublicIPToTheSubnetCheck(t *testing.T) {
	seen := stubBlockPublicAccess(t, errors.New("must not be asked"))
	if err := preflightBlockPublicAccess(context.Background(), nil, &aws.LaunchConfig{NoPublicIP: true, SubnetID: "subnet-1"}, nil, io.Discard); err != nil {
		t.Errorf("--no-public-ip: %v", err)
	}
	if len(*seen) != 0 {
		t.Errorf("asked about %+v", *seen)
	}
}

// A sweep checks each public-IP member and names the parameter set it
// refuses.
func TestSweepBlockPublicAccessNamesTheParameterSet(t *testing.T) {
	var seen []string
	prev := preflightBlockPublicAccessFor
	preflightBlockPublicAccessFor = func(_ context.Context, _ *aws.Client, cfg *aws.LaunchConfig, _ []string, _ io.Writer) (aws.BPACheck, error) {
		seen = append(seen, cfg.SubnetID)
		if cfg.SubnetID == "subnet-blocked" {
			return aws.BPACheck{}, aws.ErrBlockPublicAccess
		}
		return aws.BPACheck{}, nil
	}
	t.Cleanup(func() { preflightBlockPublicAccessFor = prev })
	cfgs := []*aws.LaunchConfig{{SubnetID: "subnet-open"}, {SubnetID: "subnet-private", NoPublicIP: true}, {SubnetID: "subnet-blocked"}}
	err := preflightSweepBlockPublicAccess(context.Background(), nil, cfgs, []int{3, 5, 7}, io.Discard)
	if !errors.Is(err, aws.ErrBlockPublicAccess) || !strings.HasPrefix(err.Error(), "parameter set 7: ") {
		t.Errorf("err = %v, want parameter set 7's refusal", err)
	}
	if strings.Join(seen, ",") != "subnet-open,subnet-blocked" {
		t.Errorf("checked %v, want the two public-IP members", seen)
	}
}

// A detached sweep checks each public-IP member at --detach: the orchestrator
// launches without the check. A refusal names the param set; a --no-public-ip
// member is left to its subnet check.
func TestDetachedSweepChecksBlockPublicAccess(t *testing.T) {
	b := testDetachedBootstrap(t)
	var seen []bool
	b.publicAccessOf = func(cfg *aws.LaunchConfig) error {
		seen = append(seen, cfg.NoPublicIP)
		if cfg.AvailabilityZone == "us-east-1c" { // the second row's
			return aws.ErrBlockPublicAccess
		}
		return nil
	}
	pf := twoRows()
	pf.Defaults["ami"] = "ami-1"
	base := aws.LaunchConfig{InstanceType: "m7i.large", Region: "us-east-1"}
	err := seedDetachedBootstrap(pf, base, "sw-1", "sw", b)
	if !errors.Is(err, aws.ErrBlockPublicAccess) || !strings.HasPrefix(err.Error(), "param set 1: ") {
		t.Errorf("err = %v, want param set 1's refusal", err)
	}
	if len(seen) != 2 || seen[0] || seen[1] {
		t.Errorf("checked %v, want both public-IP members", seen)
	}

	seen = nil
	pf = twoRows()
	pf.Defaults["ami"] = "ami-1"
	base.NoPublicIP, base.SubnetID = true, "subnet-private"
	if err := seedDetachedBootstrap(pf, base, "sw-1", "sw", b); err != nil {
		t.Fatalf("--no-public-ip members: %v", err)
	}
	if len(seen) != 0 {
		t.Errorf("--no-public-ip members were given to the BPA check: %v", seen)
	}
}

// Every path that builds a detached sweep's bootstrap for `spawn launch
// --detach` sets the BPA check, as it sets the subnet check: the code that
// sets privateNetOf also sets publicAccessOf.
func TestDetachedLaunchSetsTheBlockPublicAccessCheck(t *testing.T) {
	body, err := os.ReadFile("launch_sweep.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	if n, m := strings.Count(src, "boot.privateNetOf = "), strings.Count(src, "boot.publicAccessOf = detachedBlockPublicAccessCheck("); n == 0 || n != m {
		t.Errorf("launch_sweep.go sets privateNetOf %d time(s) and publicAccessOf %d: a detached sweep would launch public-IP members BPA blocks", n, m)
	}
}

// Every place that runs the --no-public-ip subnet check before anything is
// created also runs the BPA check for the public-IP launches beside it:
// discovered from the source, so a new launch path that copies one copies
// both. Each file's calls of the subnet check (single, sweep) are matched by
// calls of the BPA check.
func TestEveryPreflightSiteChecksBlockPublicAccess(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	pairs := map[string]string{
		"preflightNoPublicIP(ctx, ":      "preflightBlockPublicAccess(ctx, ",
		"preflightSweepNoPublicIP(ctx, ": "preflightSweepBlockPublicAccess(ctx, ",
	}
	found := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(name) //nolint:gosec // the package's own source
		if err != nil {
			t.Fatal(err)
		}
		src := string(body)
		for private, public := range pairs {
			// Calls, not the definitions ("func name(").
			n := strings.Count(src, private) - strings.Count(src, "func "+private)
			if n == 0 {
				continue
			}
			found += n
			if m := strings.Count(src, public) - strings.Count(src, "func "+public); m < n {
				t.Errorf("%s calls %s… %d time(s) but %s… only %d: a public-IP launch there is not checked for VPC Block Public Access (#1691)",
					name, strings.TrimSuffix(private, "(ctx, "), n, strings.TrimSuffix(public, "(ctx, "), m)
			}
		}
	}
	if found < 3 {
		t.Fatalf("found %d subnet-check call sites; the discovery has broken", found)
	}
}

// #1691 review, finding 2: every launching command's config carries
// --allow-block-public-access, since aws.Client.Launch refuses a launch BPA
// blocks on every path. (internal/iamcoverage holds every command whose
// code reaches the BPA read to registering the flag.)
func TestLaunchingCommandsCarryAllowBlockPublicAccess(t *testing.T) {
	prev := allowBlockPublicAccess
	allowBlockPublicAccess = true
	t.Cleanup(func() { allowBlockPublicAccess = prev })

	if !serviceLaunchConfig("svc", "us-east-1").AllowBlockPublicAccess {
		t.Error("spawn service drops the flag")
	}
	if !poolWorkerBaseConfig("us-east-1", "ami-1", "p", "").AllowBlockPublicAccess {
		t.Error("spawn pool create drops the flag")
	}
	if !taskDeps(nil, nil, io.Discard).AllowBlockPublicAccess {
		t.Error("spawn task run drops the flag")
	}
	members, err := burstMemberConfigs(burstTestParams())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if !m.AllowBlockPublicAccess {
			t.Error("spawn burst drops the flag")
		}
	}
	qc := &queue.QueueConfig{QueueID: "q-1", QueueName: "q", GlobalTimeout: "2h"}
	cfg, err := batchQueueLaunchConfig(context.Background(), qc)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowBlockPublicAccess {
		t.Error("spawn launch --batch-queue drops the flag")
	}
	// The two configs built inline in a RunE: app launch and image import's
	// warm seed. Matched on the assignment, not the name (CLAUDE.md, rule 3).
	for _, file := range []string{"app.go", "image.go"} {
		body, err := os.ReadFile(file) //nolint:gosec // the package's own source
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`(?m)^\s*AllowBlockPublicAccess:\s+allowBlockPublicAccess,`).Match(body) {
			t.Errorf("%s builds a LaunchConfig without AllowBlockPublicAccess: allowBlockPublicAccess", file)
		}
	}
}

// #1691 review, finding 6: `spawn schedule create` checks each member now,
// with --allow-block-public-access, and says once that the schedule's later
// runs are not checked again.
func TestScheduleCreateChecksBlockPublicAccessAndSaysItMayGoStale(t *testing.T) {
	var seen []bool
	prevFor := preflightBlockPublicAccessFor
	preflightBlockPublicAccessFor = func(_ context.Context, _ *aws.Client, cfg *aws.LaunchConfig, _ []string, _ io.Writer) (aws.BPACheck, error) {
		seen = append(seen, cfg.AllowBlockPublicAccess)
		return aws.BPACheck{BPA: aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeBlockIngress}}, nil
	}
	prevAllow := allowBlockPublicAccess
	allowBlockPublicAccess = true
	t.Cleanup(func() { preflightBlockPublicAccessFor, allowBlockPublicAccess = prevFor, prevAllow })

	var out bytes.Buffer
	check := scheduleBlockPublicAccessCheck(context.Background(), nil, &out)
	for i := 0; i < 2; i++ {
		if err := check(&aws.LaunchConfig{Region: "us-east-1"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || !seen[0] || !seen[1] {
		t.Errorf("checked %v, want both members with --allow-block-public-access", seen)
	}
	if n := strings.Count(out.String(), "not checked again"); n != 1 {
		t.Errorf("the stale warning was printed %d times, want once:\n%s", n, out.String())
	}
	body, err := os.ReadFile("schedule.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`boot\.publicAccessOf = scheduleBlockPublicAccessCheck\(ctx, computeClient, `).Match(body) {
		t.Error("spawn schedule create does not set the BPA check on its members")
	}
}

// #1691 review, finding 2: a resume carries --allow-block-public-access to
// the pending members a detached sweep's orchestrator will launch, and
// re-checks those with a public IP, which the orchestrator does not.
func TestDetachedResumeRechecksBlockPublicAccess(t *testing.T) {
	var seen []aws.LaunchConfig
	prevFor := preflightBlockPublicAccessFor
	preflightBlockPublicAccessFor = func(_ context.Context, _ *aws.Client, cfg *aws.LaunchConfig, _ []string, _ io.Writer) (aws.BPACheck, error) {
		seen = append(seen, *cfg)
		return aws.BPACheck{}, nil
	}
	t.Cleanup(func() { preflightBlockPublicAccessFor = prevFor })

	settings := func(subnet string, private bool) map[string]interface{} {
		b, _ := json.Marshal(aws.NewLaunchSettings(aws.LaunchConfig{SubnetID: subnet, NoPublicIP: private}, "", 0))
		var m map[string]interface{}
		_ = json.Unmarshal(b, &m)
		return m
	}
	pf := &ParamFileFormat{Defaults: map[string]interface{}{"region": "us-east-1"}, Params: []map[string]interface{}{
		{detachedLaunchSettingsKey: settings("subnet-a", false)},
		{detachedLaunchSettingsKey: settings("subnet-a", false)}, // the same placement: one check
		{detachedLaunchSettingsKey: settings("subnet-p", true)},  // --no-public-ip: the subnet check's
		{}, // no settings: nothing says where it lands
	}}
	rec := &sweep.SweepRecord{TotalParams: 4}
	newClient := func(context.Context) (*aws.Client, error) { return nil, nil }
	if err := recheckDetachedBlockPublicAccess(context.Background(), rec, pf, true, newClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].SubnetID != "subnet-a" || seen[0].NoPublicIP || !seen[0].AllowBlockPublicAccess {
		t.Errorf("checked %+v, want subnet-a once, with the flag", seen)
	}
}

// #1691 re-review, finding 6: a detached resume honours the launch's own
// --allow-block-public-access, which the sweep record keeps, as well as
// resume's; the detached launch records it.
func TestDetachedResumeHonoursTheLaunchsOverride(t *testing.T) {
	var seen []bool
	prevFor := preflightBlockPublicAccessFor
	preflightBlockPublicAccessFor = func(_ context.Context, _ *aws.Client, cfg *aws.LaunchConfig, _ []string, _ io.Writer) (aws.BPACheck, error) {
		seen = append(seen, cfg.AllowBlockPublicAccess)
		return aws.BPACheck{}, nil
	}
	t.Cleanup(func() { preflightBlockPublicAccessFor = prevFor })
	b, _ := json.Marshal(aws.NewLaunchSettings(aws.LaunchConfig{SubnetID: "subnet-a"}, "", 0))
	var settings map[string]interface{}
	_ = json.Unmarshal(b, &settings)
	pf := &ParamFileFormat{Defaults: map[string]interface{}{"region": "us-east-1"}, Params: []map[string]interface{}{{detachedLaunchSettingsKey: settings}}}
	newClient := func(context.Context) (*aws.Client, error) { return nil, nil }
	for _, c := range []struct{ recorded, flag, want bool }{{true, false, true}, {false, true, true}, {false, false, false}} {
		seen = nil
		rec := &sweep.SweepRecord{TotalParams: 1, AllowBlockPublicAccess: c.recorded}
		if err := recheckDetachedBlockPublicAccess(context.Background(), rec, pf, c.flag, newClient, io.Discard); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 1 || seen[0] != c.want {
			t.Errorf("recorded=%v flag=%v: checked with %v, want %v", c.recorded, c.flag, seen, c.want)
		}
	}
	body, err := os.ReadFile("launch_sweep.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*AllowBlockPublicAccess:\s+baseConfig\.AllowBlockPublicAccess,`).Match(body) {
		t.Error("a detached sweep's record does not keep --allow-block-public-access")
	}
}

// #1691 re-review, finding 2: the commands that launch through Client.Launch
// check VPC Block Public Access before they create anything (a key pair, an
// instance profile, a security group, a bucket, a queue, a registry table, an
// ISO upload and import), not only inside Launch, after it. Each is run to the
// refusal against a recording fake: no mutating call is made.
func TestLaunchingCommandsCheckBPABeforeCreatingAnything(t *testing.T) {
	refused := fmt.Errorf("%w: the instance would land in a default subnet", aws.ErrBlockPublicAccess)
	cases := map[string]func(t *testing.T) error{
		"app launch": func(t *testing.T) error {
			prevR, prevT := appLaunchRegion, appLaunchInstanceType
			appLaunchRegion, appLaunchInstanceType = "us-east-1", "g5.xlarge"
			t.Cleanup(func() { appLaunchRegion, appLaunchInstanceType = prevR, prevT })
			return runAppLaunch(appLaunchCmd, []string{"paraview"})
		},
		"image import (warm seed)": func(t *testing.T) error {
			prevI, prevN, prevW, prevR := imageImportISO, imageImportName, imageImportNoWarm, imageImportRegion
			imageImportISO, imageImportName, imageImportNoWarm, imageImportRegion = "s3://iso-bucket/win11.ISO", "win11", false, "us-east-1"
			t.Cleanup(func() {
				imageImportISO, imageImportName, imageImportNoWarm, imageImportRegion = prevI, prevN, prevW, prevR
			})
			return imageImportCmd.RunE(imageImportCmd, nil)
		},
		"pool create": func(t *testing.T) error {
			prevID, prevT, prevW := poolRunID, poolInstanceType, poolWorkers
			poolRunID, poolInstanceType, poolWorkers = "run-1", "c7i.large", 2
			t.Cleanup(func() { poolRunID, poolInstanceType, poolWorkers = prevID, prevT, prevW })
			poolCreateCmd.SetContext(context.Background())
			return poolCreateCmd.RunE(poolCreateCmd, nil)
		},
		"service": func(t *testing.T) error {
			prevT, prevA, prevTTL := serviceInstanceType, serviceAMI, serviceTTL
			serviceInstanceType, serviceAMI, serviceTTL = "m7i.large", "ami-0123456789abcdef0", "1h"
			t.Cleanup(func() { serviceInstanceType, serviceAMI, serviceTTL = prevT, prevA, prevTTL })
			client, err := aws.NewClient(context.Background())
			if err != nil {
				return err
			}
			_, err = launchServiceInstance(context.Background(), io.Discard, client, "us-east-1")
			return err
		},
		"burst": func(t *testing.T) error {
			prevC, prevT, prevA, prevJ, prevTTL := burstCount, burstInstanceType, burstAMI, burstJobArrayID, burstTTL
			burstCount, burstInstanceType, burstAMI, burstJobArrayID, burstTTL = 1, "c7i.large", "ami-0123456789abcdef0", "arr-1", "1h"
			t.Cleanup(func() {
				burstCount, burstInstanceType, burstAMI, burstJobArrayID, burstTTL = prevC, prevT, prevA, prevJ, prevTTL
			})
			return runBurst(burstCmd, nil)
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			f := &efaSubnetAWS{}
			serveEFASubnetAWS(t, f)
			seen := stubBlockPublicAccess(t, refused)
			err := run(t)
			if !errors.Is(err, aws.ErrBlockPublicAccess) {
				t.Fatalf("err = %v, want the BPA refusal", err)
			}
			if len(*seen) != 1 || (*seen)[0].Region != "us-east-1" {
				t.Errorf("BPA check asked about %+v, want one config in us-east-1", *seen)
			}
			if m := f.mutating(); len(m) != 0 {
				t.Errorf("mutating AWS call(s) before the refusal: %v", m)
			}
		})
	}
}
