//go:build e2e_tier0

package e2e

import (
	"sort"
	"strings"
	"testing"
)

// TestTier0_CommandCoverageGate enforces a deliberate Tier 0 coverage decision
// for EVERY top-level command: each must be either exercised by the Tier 0
// suite or explicitly deferred with a reason (Tier 2/3 surface that needs a
// real instance, SSH, spored, or SQS — which Substrate can't emulate). A new
// command added without a classification fails this gate, so coverage decisions
// can't be silently skipped (mirrors the repo's "no untested source" rule, #23).
//
// The gate compares the binary's actual top-level command list against the
// union of the two maps below — it fails on BOTH directions: an unclassified
// command, and a stale classification for a command that no longer exists.
func TestTier0_CommandCoverageGate(t *testing.T) {
	// Commands with at least one Tier 0 behavioral test (this directory).
	covered := map[string]string{
		"launch":       "tier0_lifecycle_test.go",
		"list":         "tier0_lifecycle_test.go / output matrix",
		"stop":         "tier0_lifecycle_test.go (StateTransitions)",
		"start":        "tier0_lifecycle_test.go (StateTransitions)",
		"terminate":    "tier0_lifecycle_test.go / output matrix",
		"hibernate":    "tier0_lifecycle_test.go",
		"defaults":     "tier0_statecmds_test.go",
		"team":         "tier0_statecmds_test.go",
		"sweep":        "tier0_sweeps_test.go (list-sweeps query path)",
		"status":       "output matrix (negative) + tier0_status_json_test.go (JSON/table via keyless SSM path, #540) + Tier 2 for SSH path",
		"version":      "output matrix / smoke",
		"schedule":     "tier0_statecmds2_test.go (list query path; create/cancel need EventBridge → Tier 3)",
		"resources":    "tier0_cleanup_test.go (lists a launched instance via the tagging API)",
		"orphans":      "tier0_cleanup_test.go (runs clean against a fresh account)",
		"footprint":    "tier0_footprint_test.go (runs against a fresh account: must print the explicit \"does NOT mean the account is empty\" wording rather than a bare zero, which is the #708 lesson it exists to honour). The name-matching half — which resources are claimed as spore.host's and, more importantly, which are NOT — is unit-tested in pkg/aws/footprint_test.go, including that an over-broad matcher fails.",
		"results":      "tier0_results_test.go (retention: empty-bucket wording, untracked vs run-tagged, not-opted-in reported unprovable, and read-only: objects and tags unchanged). Annotation reads and input re-checks are unit-tested against a fake in pkg/provenance and were verified against real S3 (#1076)",
		"egress-proxy": "tier0_egress_proxy_test.go (status, text and -o json, and delete --all --dry-run against a fresh account; creating, upgrading and deleting a real proxy needs a booted instance answering an SSM readiness probe, live-tested on #1525)",
		"teardown":     "unit-tested in pkg/teardown and cmd (report mode deletes nothing; reap deletes in dependency order against fakes; the guard refuses user data, the boundary, service and foreign resources, a spawn:managed-only or name-only one among them). A real-account reap needs the lifecycle lease (#1654) and is a LIVE check, not Tier 0.",
		"cleanup":      "tier0_cleanup_test.go (--dry-run previews, deletes nothing; default execute needs real resources → Tier 2/3)",
	}

	// Commands deliberately deferred to Tier 2/3 (real instance / SSH / spored /
	// SQS / external integration that Substrate's control-plane emulation can't
	// faithfully serve), each with a reason.
	//
	// `notify` is not here: chat notifications are experimental and hidden
	// from `spawn --help` unless SPAWN_EXPERIMENTAL_CHAT=1 (cmd/chat_gate.go,
	// spore-host/spore-host#611), so it is not in the live set this reads.
	deferred := map[string]string{
		"connect":         "Tier 2: real SSH to a booted instance",
		"extend":          "Tier 2: SSH → spored reload on a live instance",
		"upgrade-spored":  "Tier 2: SSM binary swap + restart on a live instance; script/version logic unit-tested in cmd",
		"app":             "Tier 2: app streaming on a live instance",
		"service":         "Tier 2: the whole verb is a booted instance + SSH session + port-forward, none of which Substrate serves (instances never boot, no SSH). The contract it exists for IS fully tested at $0 in pkg/service — real child, real readiness line, real loopback forward, driven through the forward, including the forgery cases — and the launch config / cost-bound / exit-classification logic is unit-tested in cmd (#409)",
		"instance-config": "Tier 2: config get/set over SSH",
		"queue":           "Tier 3: SQS-backed; SDK v2 SQS protocol mismatch in Substrate",
		"pool":            "Tier 2/3: provisions real worker instances (cohort). The library (queue+worker+submitter) IS Substrate-tested in pkg/taskpool (incl. end-to-end SQS+S3); the CLI's launch path needs real EC2. (#70)",
		"pipeline":        "Tier 3: multi-stage orchestration over the queue",
		"slurm":           "Tier 3: real Slurm submit/cluster",
		"burst":           "Tier 3: cross-account burst needs real dev-account identity",
		"onboard":         "Tier 2/3: real IAM CreateRole + SigV4 phone-home POST to the AuthType:AWS_IAM Function URL; role-creation + verified-caller flow needs a real account (validate/signing logic unit-tested)",
		"setup-account":   "Tier 1/2: provisions the spawn-instance permissions boundary and the spore-host/spawn-user-lifecycle policy with CreatePolicy/CreatePolicyVersion, and --remove/--offboard deletes them and the spore-portal-onboard role, all of which needs admin IAM on a real account; the boundary document, versioning, five-version cap and the launch-time create/retrofit are unit-tested in pkg/aws (iam_boundary_test.go), the user policy, the removal plan, its refusals (boundary in use, infra account, a foreign or stack-made onboard role) and its deletion order in pkg/aws (iam_account_setup_test.go) against pkg/testutil.IAMAccount, and the command's report/--yes paths in cmd/setup_account_test.go",
		"dns":             "Tier 2: Route53 + live instance public IP",
		"fsx":             "Tier 2/3: FSx lifecycle against a real filesystem",
		"capacity-block":  "Tier 1/3: real DescribeCapacityBlockOfferings; purchase is a non-refundable write never run in CI (typed-gate logic unit-tested in cmd)",
		"plugin":          "Tier 2: plugin install/status on a live instance",
		"task":            "Tier 1/2: diagnose aggregates a live instance's state/cost/logs; pure cost/heuristic helpers unit-tested in cmd",
		"array":           "Tier 2/3: status/collect/cancel group live job-array instances by tag; pure missingIndexes logic unit-tested in cmd",
		"logs":            "Tier 2: BOTH paths are outside Substrate's surface. The live path is an SSH/SSM tail of /var/log/spawn-command.log on a booted instance; the terminated path is ec2:GetConsoleOutput, which Substrate does not model at all (no reference to the action anywhere in the emulator), so it can only answer with an unimplemented-action error — and even a stub would return no serial console, which is the entire thing being read. Verified for real instead (#736/#758): spored's framed tail surfaced in the console ~4.5 min after termination and was still readable 12h later. Pure logic unit-tested — cache path/TTL/pruning and the recently-gone selection in cmd/logs_test.go, the marker framing and extraction in pkg/taskproto/consolemarkers_test.go",
		"cost":            "Tier 1: real Cost Explorer / pricing data",
		"availability":    "Tier 1: real instance-type offerings / quotas",
		"ami":             "Tier 1/2: real AMI build/copy",
		"image":           "Tier 1/2: real EC2 Image Builder ISO→AMI import (verify is local; pkg/winiso unit-tested)",
		"snapshot":        "Tier 1/2: EBS direct APIs (StartSnapshot/PutSnapshotBlock) not modeled by Substrate; block/checksum core unit-tested in pkg/aws",
		"validate":        "covered by pkg/infrastructure substrate tests (not CLI Tier 0)",
		"doctor":          "Tier 1: read-only preflight (STS/EC2/IAM/SSM/Route53 probes) against real APIs; check/report logic unit-tested in pkg/doctor",
		"reaper":          "Tier 1/2: deploy/arm/teardown converge IAM + Lambda + EventBridge. Substrate doesn't route Lambda tag ops (substrate#1142) and the whole value is a scheduled function that actually terminates, which no emulator can show. Verified end-to-end against a real account instead (#625): doctor 'not covered' → deploy → doctor 'covered' → dry-run scan (FSxScanned:3, reaped nothing) → arm → a 1-minute-TTL instance reclaimed with 'REAPED i-… — ttl-deadline' in the reaper's own log → teardown → 'not covered' again. Pure logic (artifact URL/key, env vars, trust policy, arm/teardown behaviour incl. not disarming an armed reaper) unit-tested in pkg/reaperdeploy",

		// cobra built-ins — no spawn behavior to cover.
		"help":       "cobra built-in",
		"completion": "cobra built-in (shell completion script)",
	}

	live := liveTopLevelCommands(t)

	var unclassified []string
	for _, cmd := range live {
		_, inCovered := covered[cmd]
		_, inDeferred := deferred[cmd]
		if !inCovered && !inDeferred {
			unclassified = append(unclassified, cmd)
		}
	}
	if len(unclassified) > 0 {
		sort.Strings(unclassified)
		t.Errorf("commands with no Tier 0 coverage decision: %v\n"+
			"Add each to either `covered` (with a Tier 0 test) or `deferred` "+
			"(with a reason) in tier0_coverage_test.go.", unclassified)
	}

	// Reverse direction: a classification for a command the binary no longer
	// exposes is stale and should be removed.
	liveSet := map[string]bool{}
	for _, c := range live {
		liveSet[c] = true
	}
	var stale []string
	for c := range covered {
		if !liveSet[c] {
			stale = append(stale, "covered:"+c)
		}
	}
	for c := range deferred {
		if !liveSet[c] {
			stale = append(stale, "deferred:"+c)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("stale coverage classifications for commands no longer in the binary: %v", stale)
	}
}

// liveTopLevelCommands parses `spawn --help` and returns the top-level command
// names the binary actually exposes.
func liveTopLevelCommands(t *testing.T) []string {
	env := startSpawnSubstrate(t)
	out, _, _ := env.run("--help")

	var cmds []string
	inSection := false
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Available Commands:") {
			inSection = true
			continue
		}
		if inSection {
			if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "Flags:") {
				break
			}
			fields := strings.Fields(line)
			if len(fields) > 0 {
				cmds = append(cmds, fields[0])
			}
		}
	}
	if len(cmds) == 0 {
		t.Fatalf("could not parse any commands from --help:\n%s", out)
	}
	return cmds
}
