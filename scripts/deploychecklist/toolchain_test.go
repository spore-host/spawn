package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// deployWorkflow is the shape of .github/workflows/deploy-lambdas.yaml: a plan
// job that pins Go to run this tool, and a deploy job that pins Go and runs
// scripts/deploylambdas, which builds the Lambdas with it.
func deployWorkflow(planGo, deployGo string) string {
	return `name: Deploy Lambdas

# The deploy job runs go run ./deploylambdas; this comment must not count.
on:
  workflow_call:

jobs:
  plan:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@0000000000000000000000000000000000000000 # v7
      - name: Setup Go
        uses: actions/setup-go@1111111111111111111111111111111111111111 # v7
        with:
          go-version: '` + planGo + `'
      - name: Compute the deploy checklist
        run: |
          # Not the deployer, though it reads like it: (cd scripts && go run ./deploylambdas)
          (cd scripts && go run ./deploychecklist --from "$prev" --to "$GITHUB_REF_NAME")

  deploy:
    needs: plan
    runs-on: ubuntu-latest
    environment: production
    steps:
      - uses: actions/checkout@0000000000000000000000000000000000000000 # v7
        with:
          fetch-depth: 0
      - name: Setup Go
        uses: actions/setup-go@1111111111111111111111111111111111111111 # v7
        with:
          go-version: '` + deployGo + `'
      - name: Deploy
        env:
          DRY_RUN: true
        run: |
          set -euo pipefail
          # go run ./deploylambdas in a shell comment is not the run either
          (cd scripts && go run ./deploylambdas \
            --checklist "$out/checklist.json" \
            --tag "$GITHUB_REF_NAME")
`
}

// releaseWorkflow is release.yaml's shape: a job that pins Go to build the CLI,
// and the deploy reached through `uses:`, with no steps of its own.
func releaseWorkflow(goVersion string) string {
	return `name: Release
on:
  push:
    tags: ['v*']
jobs:
  goreleaser:
    runs-on: ubuntu-latest
    steps:
    - uses: actions/setup-go@1111111111111111111111111111111111111111
      with:
        go-version: "` + goVersion + `"
    - run: goreleaser release
  deploy-lambdas:
    needs: goreleaser
    uses: ./.github/workflows/deploy.yaml
`
}

func toolchainChanges(l LambdaResult) []Change {
	var out []Change
	for _, c := range l.Changes {
		if c.Class == ClassToolchain {
			out = append(out, c)
		}
	}
	return out
}

// TestAToolchainBumpChangesEveryLambda is #1717's test: two refs that differ
// only in the deploy job's go-version. Every Lambda's binary is different (the
// standard library is compiled in), so every one is changed, code-only, in the
// JSON #1445's deployer selects on and in the markdown checklist.
func TestAToolchainBumpChangesEveryLambda(t *testing.T) {
	dir := newFixture(t, map[string]string{".github/workflows/deploy.yaml": deployWorkflow("1.27.4", "1.27.5")})
	r, err := checklist(dir, "v1", "v2", goListCompile)
	if err != nil {
		t.Fatal(err)
	}
	if r.Toolchain.Status != StatusChanged || r.Toolchain.From == nil || r.Toolchain.To == nil ||
		r.Toolchain.From.Go != "1.27.4" || r.Toolchain.To.Go != "1.27.5" || r.Toolchain.To.Job != "deploy" ||
		r.Toolchain.To.Workflow != ".github/workflows/deploy.yaml" {
		t.Errorf("toolchain = %+v (from %+v, to %+v); want changed 1.27.4 -> 1.27.5 from job deploy of .github/workflows/deploy.yaml", r.Toolchain, r.Toolchain.From, r.Toolchain.To)
	}
	want := Change{Path: ".github/workflows/deploy.yaml", Class: ClassToolchain, Change: "modified", Detail: "1.27.4 -> 1.27.5"}
	if len(r.Lambdas) != 4 {
		t.Fatalf("want the fixture's 4 Lambdas, got %v", lambdaIDs(r))
	}
	for _, l := range r.Lambdas {
		wantLambda(t, r, l.ID, StatusChanged, KindCodeOnly)
		if len(l.Changes) != 1 || l.Changes[0] != want {
			t.Errorf("%s: changes %+v, want exactly [%+v]", l.ID, l.Changes, want)
		}
	}
	if in := input(r, ".github/workflows/deploy.yaml"); in != nil {
		t.Errorf("the deploy workflow is not a manual deploy input: %+v", in)
	}

	var js bytes.Buffer
	if err := run([]string{"--repo", dir, "--from", "v1", "--to", "v2", "--json"}, &js); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Toolchain struct {
			Status   string
			From, To struct{ Go string }
		} `json:"toolchain"`
		Lambdas []struct {
			ID         string `json:"id"`
			Status     string `json:"status"`
			DeployKind string `json:"deploy_kind"`
			Changes    []struct{ Class, Detail string }
		} `json:"lambdas"`
	}
	if err := json.Unmarshal(js.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Toolchain.Status != "changed" || doc.Toolchain.From.Go != "1.27.4" || doc.Toolchain.To.Go != "1.27.5" {
		t.Errorf("JSON toolchain = %+v", doc.Toolchain)
	}
	for _, l := range doc.Lambdas {
		if l.Status != "changed" || l.DeployKind != "code-only" || len(l.Changes) != 1 || l.Changes[0].Class != "toolchain" || l.Changes[0].Detail != "1.27.4 -> 1.27.5" {
			t.Errorf("JSON %s: %s/%s %+v; want changed/code-only with one toolchain change", l.ID, l.Status, l.DeployKind, l.Changes)
		}
	}

	var md bytes.Buffer
	if err := run([]string{"--repo", dir, "--from", "v1", "--to", "v2"}, &md); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"**Go toolchain: 1.27.4 -> 1.27.5** (`go-version` in job `deploy` of `.github/workflows/deploy.yaml`",
		"### Lambdas (4 of 4 need a deploy)",
		"- [ ] **lambda/reaper** (`fix-reaper`): changed, **code-only**\n  - built with Go 1.27.4 -> 1.27.5 (the CI deploy job's setup-go pin, .github/workflows/deploy.yaml)\n",
	} {
		if !strings.Contains(md.String(), s) {
			t.Errorf("markdown lacks %q:\n%s", s, md.String())
		}
	}
}

// A Lambda that something else makes manual stays manual when the toolchain
// moves too; the rest are code-only.
func TestAToolchainBumpKeepsAManualLambdaManual(t *testing.T) {
	dir := newFixture(t, map[string]string{
		".github/workflows/deploy.yaml": deployWorkflow("1.27.4", "1.27.5"),
		"lambda/dash/deploy.sh":         fixtureV1["lambda/dash/deploy.sh"] + "aws lambda update-function-configuration --function-name \"$FUNCTION_NAME\" --timeout 30\n",
	})
	r, err := checklist(dir, "v1", "v2", goListCompile)
	if err != nil {
		t.Fatal(err)
	}
	dash := wantLambda(t, r, "lambda/dash", StatusChanged, KindManual)
	if len(toolchainChanges(dash)) != 1 || !hasChange(dash, "lambda/dash/deploy.sh", ClassMechanism) {
		t.Errorf("dash: want the toolchain and its deploy script among its changes, got %+v", dash.Changes)
	}
	for _, id := range []string{"lambda/sweep", "lambda/pipeline", "lambda/reaper"} {
		wantLambda(t, r, id, StatusChanged, KindCodeOnly)
	}
}

// Only the deploy job's pin builds the deployed Lambdas. The plan job's (it
// runs this tool) and the release workflow's (it builds the CLI) do not, and a
// bump to them alone changes nothing.
func TestOnlyTheDeployJobsPinCounts(t *testing.T) {
	dir := newFixture(t, map[string]string{
		".github/workflows/deploy.yaml":  deployWorkflow("1.27.5", "1.27.4"),
		".github/workflows/release.yaml": releaseWorkflow("1.27.5"),
		".github/workflows/ci.yml":       "on: push\njobs:\n  test:\n    steps:\n      - uses: actions/setup-go@v7\n        with:\n          go-version: '1.28.0'\n",
	})
	r, err := checklist(dir, "v1", "v2", goListCompile)
	if err != nil {
		t.Fatal(err)
	}
	if r.Toolchain.Status != StatusUnchanged || r.Toolchain.To.Go != "1.27.4" {
		t.Errorf("toolchain = %+v, to %+v; want unchanged at the deploy job's 1.27.4", r.Toolchain, r.Toolchain.To)
	}
	for _, l := range r.Lambdas {
		wantLambda(t, r, l.ID, StatusUnchanged, KindNone)
	}
	var md bytes.Buffer
	writeMarkdown(&md, r)
	if !strings.Contains(md.String(), "Go toolchain: 1.27.4 at both refs (`go-version` in job `deploy` of `.github/workflows/deploy.yaml`).") {
		t.Errorf("markdown lacks the unchanged toolchain line:\n%s", md.String())
	}
}

// A deploy-job pin this tool cannot read, at either ref, refuses the checklist:
// reading it as unchanged is the #1717 bug.
func TestAnUnreadableToolchainPinRefuses(t *testing.T) {
	setupGo := "      - name: Setup Go\n        uses: actions/setup-go@1111111111111111111111111111111111111111 # v7\n        with:\n          go-version: '1.27.4'\n"
	base := deployWorkflow("1.27.4", "1.27.4")
	if !strings.Contains(base, setupGo) {
		t.Fatal("deployWorkflow's setup-go step moved; update this test")
	}
	// The deploy job's setup-go is the second; replace only that one.
	deployStep := func(with string) string {
		i := strings.LastIndex(base, setupGo)
		return base[:i] + with + base[i+len(setupGo):]
	}
	for _, tc := range []struct {
		name   string
		change map[string]string
		remove []string
		want   string
	}{
		{name: "workflow removed", remove: []string{".github/workflows/deploy.yaml"},
			want: "no workflow job at v2 runs scripts/deploylambdas"},
		{name: "floating minor", change: map[string]string{".github/workflows/deploy.yaml": deployWorkflow("1.27.4", "1.27")},
			want: `pins Go "1.27"`},
		{name: "stable", change: map[string]string{".github/workflows/deploy.yaml": deployWorkflow("1.27.4", "stable")},
			want: "not an exact X.Y.Z"},
		{name: "expression", change: map[string]string{".github/workflows/deploy.yaml": deployStep("      - uses: actions/setup-go@v7\n        with:\n          go-version: ${{ matrix.go }}\n")},
			want: "${{ matrix.go }}"},
		{name: "no setup-go", change: map[string]string{".github/workflows/deploy.yaml": deployStep("")},
			want: "has no actions/setup-go step"},
		{name: "two setup-go", change: map[string]string{".github/workflows/deploy.yaml": deployStep(setupGo + setupGo)},
			want: "2 actions/setup-go steps"},
		{name: "no version input", change: map[string]string{".github/workflows/deploy.yaml": deployStep("      - uses: actions/setup-go@v7\n        with:\n          cache: false\n")},
			want: "sets neither go-version nor go-version-file"},
		{name: "missing go-version-file", change: map[string]string{".github/workflows/deploy.yaml": deployStep("      - uses: actions/setup-go@v7\n        with:\n          go-version-file: lambda/nope/go.mod\n")},
			want: "lambda/nope/go.mod does not exist"},
		{name: "a second deploy job", change: map[string]string{".github/workflows/other.yml": "jobs:\n  ship:\n    steps:\n      - run: go -C scripts run ./deploylambdas --tag x\n"},
			want: "2 workflow jobs run scripts/deploylambdas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newFixture(t, tc.change, tc.remove...)
			_, err := checklist(dir, "v1", "v2", goListCompile)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a refusal containing %q, got %v", tc.want, err)
			}
		})
	}
}

// compareToolchains on its own: a deploy job at one ref and not the other
// refuses in either direction; at neither ref (history before #1445) the
// report says it was not compared, in the markdown too.
func TestCompareToolchainsNeedsADeployJobAtBothRefsOrNeither(t *testing.T) {
	tc := &Toolchain{Go: "1.27.5", Workflow: ".github/workflows/deploy-lambdas.yaml", Job: "deploy", Input: "go-version", Source: ".github/workflows/deploy-lambdas.yaml"}
	for _, pair := range [][2]*Toolchain{{tc, nil}, {nil, tc}} {
		if _, err := compareToolchains("v1", "v2", pair[0], pair[1]); err == nil || !strings.Contains(err.Error(), "whether the toolchain changed cannot be told") {
			t.Errorf("from %v to %v: want a refusal, got %v", pair[0], pair[1], err)
		}
	}
	r, err := compareToolchains("v1", "v2", nil, nil)
	if err != nil || r.Status != toolchainNotCompared || r.Note == "" || r.change() != nil {
		t.Errorf("neither ref: got %+v, %v; want not-compared with a note and no change", r, err)
	}
	var md bytes.Buffer
	writeMarkdown(&md, &Report{Toolchain: r})
	if !strings.Contains(md.String(), "Go toolchain: not compared: neither ref has a workflow job that runs scripts/deploylambdas") {
		t.Errorf("markdown lacks the not-compared line:\n%s", md.String())
	}
	same, err := compareToolchains("v1", "v2", tc, tc)
	if err != nil || same.Status != StatusUnchanged || same.change() != nil {
		t.Errorf("same toolchain: got %+v, %v", same, err)
	}
}

// Without a deploy workflow at either ref, the Lambdas compare as before.
func TestNoDeployJobAtEitherRefIsReportedNotRefused(t *testing.T) {
	v1 := fixtureBase()
	delete(v1, ".github/workflows/deploy.yaml")
	dir := newFixtureFrom(t, v1, map[string]string{"pkg/aws/aws.go": "package aws\n\nfunc F() int { return 2 }\n"})
	r, err := checklist(dir, "v1", "v2", goListCompile)
	if err != nil {
		t.Fatal(err)
	}
	if r.Toolchain.Status != toolchainNotCompared {
		t.Errorf("toolchain = %+v, want not-compared", r.Toolchain)
	}
	wantLambda(t, r, "lambda/sweep", StatusChanged, KindCodeOnly)
	wantLambda(t, r, "lambda/reaper", StatusUnchanged, KindNone)
}

// deployToolchain over one tree: the forms of setup-go pin it reads.
func TestDeployToolchainReadsTheSetupGoPin(t *testing.T) {
	setup := func(with string) string {
		return "jobs:\n  deploy:\n    steps:\n    - uses: 'actions/setup-go@v7'\n      with:\n" + with + "    - run: go run ./deploylambdas\n"
	}
	for _, tc := range []struct {
		name             string
		files            map[string]string
		version, in, src string
		wantErrSubstr    string
	}{
		{name: "go-version, unquoted, with a comment", files: map[string]string{"a.yml": setup("        go-version: 1.27.5 # pinned\n")},
			version: "1.27.5", in: "go-version", src: ".github/workflows/a.yml"},
		{name: "go-version-file go.mod, go directive", files: map[string]string{"a.yml": setup("        go-version-file: go.mod\n"), "/go.mod": "module x\n\ngo 1.26.0\n"},
			version: "1.26.0", in: "go-version-file", src: "go.mod"},
		{name: "go-version-file go.mod, toolchain directive first", files: map[string]string{"a.yml": setup("        go-version-file: ./go.mod\n"), "/go.mod": "module x\n\ngo 1.26.0\n\ntoolchain go1.27.5\n"},
			version: "1.27.5", in: "go-version-file", src: "go.mod"},
		{name: "go-version-file go.mod, a go directive with no patch floats", files: map[string]string{"a.yml": setup("        go-version-file: go.mod\n"), "/go.mod": "module x\n\ngo 1.26\n"},
			wantErrSubstr: `pins Go "1.26" in go.mod`},
		{name: "go-version-file .go-version", files: map[string]string{"a.yml": setup("        go-version-file: .go-version\n"), "/.go-version": "1.27.5\n"},
			version: "1.27.5", in: "go-version-file", src: ".go-version"},
		{name: "both inputs: go-version wins, as in setup-go", files: map[string]string{"a.yml": setup("        go-version-file: go.mod\n        go-version: '1.27.5'\n"), "/go.mod": "module x\n\ngo 1.26.0\n"},
			version: "1.27.5", in: "go-version", src: ".github/workflows/a.yml"},
		{name: "an empty go-version falls back to the file", files: map[string]string{"a.yml": setup("        go-version: ''\n        go-version-file: go.mod\n"), "/go.mod": "module x\n\ngo 1.26.0\n"},
			version: "1.26.0", in: "go-version-file", src: "go.mod"},
		{name: "a step name and a comment are not the run", files: map[string]string{"a.yml": "jobs:\n  deploy:\n    steps:\n      # (cd scripts && go run ./deploylambdas)\n      - name: go run ./deploylambdas\n        run: |\n          # (cd scripts && go run ./deploylambdas)\n          echo go-run-deploylambdas\n"}},
		{name: "a workflow outside .github/workflows is not read", files: map[string]string{"/docs/example.yml": setup("        go-version: '1.27.5'\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{}
			for p, c := range tc.files {
				if strings.HasPrefix(p, "/") {
					files[p[1:]] = c
				} else {
					files[".github/workflows/"+p] = c
				}
			}
			writeFiles(t, dir, files)
			tree, err := newTree(dir)
			if err != nil {
				t.Fatal(err)
			}
			got, err := deployToolchain(tree)
			switch {
			case tc.wantErrSubstr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("want an error containing %q, got %+v, %v", tc.wantErrSubstr, got, err)
				}
			case err != nil:
				t.Fatal(err)
			case tc.version == "":
				if got != nil {
					t.Errorf("want no deploy job found, got %+v", got)
				}
			case got == nil || got.Go != tc.version || got.Input != tc.in || got.Source != tc.src || got.Job != "deploy":
				t.Errorf("got %+v, want go %s from %s (%s) in job deploy", got, tc.version, tc.src, tc.in)
			}
		})
	}
}

// The real deploy job is found, by what it runs, and its pin is an exact
// release: deploy-lambdas.yaml's deploy job, not its plan job or release.yaml.
func TestSpawnDeployJobPinIsRead(t *testing.T) {
	tree, err := newTree(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	tc, err := deployToolchain(tree)
	if err != nil {
		t.Fatal(err)
	}
	if tc == nil || tc.Workflow != ".github/workflows/deploy-lambdas.yaml" || tc.Job != "deploy" || tc.Input != "go-version" {
		t.Fatalf("got %+v, want go-version of job deploy in .github/workflows/deploy-lambdas.yaml", tc)
	}
}
