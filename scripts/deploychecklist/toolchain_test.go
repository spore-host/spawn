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
          # Neither of these runs it: an echo's argument, and a trailing comment.
          echo "::notice::approve to run: go run ./deploylambdas --checklist checklist.json"
          echo planned # (cd scripts && go run ./deploylambdas)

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

// toolchainOf is deployToolchain over a tree of files: keys under
// .github/workflows/ unless they start with /.
func toolchainOf(t *testing.T, files map[string]string) (*Toolchain, error) {
	t.Helper()
	dir := t.TempDir()
	tree := map[string]string{}
	for p, c := range files {
		if strings.HasPrefix(p, "/") {
			tree[p[1:]] = c
		} else {
			tree[".github/workflows/"+p] = c
		}
	}
	writeFiles(t, dir, tree)
	tr, err := newTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	return deployToolchain(tr)
}

// deployerCode stands in for scripts/deploylambdas in a fixture tree.
const deployerCode = "package main\n\nfunc main() {}\n"

// deployJobWith is a deploy workflow whose deploy job runs script.
func deployJobWith(script string) string {
	return "jobs:\n  deploy:\n    steps:\n      - uses: actions/setup-go@v7\n        with:\n          go-version: '1.27.5'\n      - run: |\n" + script
}

// The layouts a deploy job may take, each read as the job that runs the
// deployer, with its pin (#1746 review: every one of these used to hide it).
func TestDeployJobLayoutsAreRead(t *testing.T) {
	setup := "      - uses: actions/setup-go@v7\n        with:\n          go-version: '1.27.5'\n"
	for name, wf := range map[string]string{
		"jobs: with a comment": "jobs: # the CI deploy\n  deploy:\n    steps:\n" + setup + "      - run: go run ./deploylambdas\n",
		"quoted job key":       "jobs:\n  \"deploy\":\n    steps:\n" + setup + "      - run: go run ./deploylambdas\n",
		"steps: and with: with comments": "jobs:\n  deploy:\n    steps: # in order\n      - uses: actions/setup-go@v7\n        with: # the pin\n" +
			"          go-version: '1.27.5'\n      - run: go run ./deploylambdas\n",
		"an env prefix and a continuation": deployJobWith("          (cd scripts && GOFLAGS=-trimpath go run ./deploylambdas \\\n            --tag \"$GITHUB_REF_NAME\")\n"),
		"exec":                             deployJobWith("          cd scripts\n          exec go run ./deploylambdas --tag x\n"),
		"a flag before the package":        deployJobWith("          go -C scripts run -trimpath ./deploylambdas\n"),
		"a flag with a value":              deployJobWith("          go -C scripts run -tags lambda.norpc ./deploylambdas\n"),
		"a trailing slash":                 deployJobWith("          go -C scripts run ./deploylambdas/ --tag x\n"),
		"if and an env wrapper":            deployJobWith("          if env DRY=1 go run ./scripts/deploylambdas; then echo ok; fi\n"),
		"inline, with -C":                  "jobs:\n  deploy:\n    steps:\n" + setup + "      - run: go -C scripts run ./deploylambdas --tag x\n",
		"folded":                           "jobs:\n  deploy:\n    steps:\n" + setup + "      - run: >\n          go -C scripts run\n          ./deploylambdas --tag x\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := toolchainOf(t, map[string]string{"deploy.yaml": wf, "/scripts/deploylambdas/main.go": deployerCode})
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.Go != "1.27.5" || got.Job != "deploy" {
				t.Fatalf("got %+v, want go-version 1.27.5 of job deploy", got)
			}
		})
	}
}

// Text that names the deployer without running it does not make a job a
// deploy job: with one real deploy job beside it, there is still one.
func TestADeployerMentionIsNotARun(t *testing.T) {
	for name, decoy := range map[string]string{
		"an echo's argument":   "          echo \"::notice::approve to run: go run ./deploylambdas --checklist c.json\"\n",
		"a trailing comment":   "          echo planned # (cd scripts && go run ./deploylambdas)\n",
		"printf":               "          printf '%s\\n' \"(cd scripts && go run ./deploylambdas --tag x)\"\n",
		"an unquoted echo":     "          echo then go run ./deploylambdas\n",
		"another go command":   "          go vet ./deploylambdas && go build ./deploylambdas && go run ./deploychecklist\n",
		"a step name, a with:": "",
	} {
		t.Run(name, func(t *testing.T) {
			plan := "  plan:\n    steps:\n      - name: go run ./deploylambdas\n        uses: actions/github-script@v7\n        with:\n          script: go run ./deploylambdas\n"
			if decoy != "" {
				plan += "      - run: |\n" + decoy
			}
			wf := deployJobWith("          go -C scripts run ./deploylambdas\n") + plan
			got, err := toolchainOf(t, map[string]string{"deploy.yaml": wf, "/scripts/deploylambdas/main.go": deployerCode})
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.Job != "deploy" {
				t.Fatalf("got %+v, want job deploy", got)
			}
		})
	}
}

// A tree holding the deployer with no job this tool can see running it
// refuses, at either ref: otherwise a layout the reader misses at both refs
// hides the toolchain at both and a bump reads as unchanged (#1746 review).
func TestADeployerNoJobIsSeenRunningRefuses(t *testing.T) {
	_, err := toolchainOf(t, map[string]string{"deploy.yaml": deployJobWith("          make deploy-lambdas\n"), "/scripts/deploylambdas/main.go": deployerCode})
	if err == nil || !strings.Contains(err.Error(), "no workflow job this tool can read runs it") {
		t.Errorf("want a refusal, got %v", err)
	}
	// Without the deployer (a tree from before #1445) there is nothing to read.
	if got, err := toolchainOf(t, map[string]string{"deploy.yaml": deployJobWith("          make deploy-lambdas\n")}); got != nil || err != nil {
		t.Errorf("no deployer: got %+v, %v; want nothing found", got, err)
	}

	// End to end: both refs carry the deployer and a deploy job in a form the
	// reader cannot see, and v2 bumps Go.
	hidden := func(goVersion string) string {
		return "jobs:\n  deploy:\n    steps:\n      - uses: actions/setup-go@v7\n        with:\n          go-version: '" + goVersion + "'\n      - run: make deploy-lambdas\n"
	}
	v1 := fixtureBase()
	v1[".github/workflows/deploy.yaml"] = hidden("1.27.4")
	v1["scripts/deploylambdas/main.go"] = deployerCode
	dir := newFixtureFrom(t, v1, map[string]string{".github/workflows/deploy.yaml": hidden("1.27.5")})
	if _, err := checklist(dir, "v1", "v2", goListCompile); err == nil || !strings.Contains(err.Error(), "no workflow job this tool can read runs it") {
		t.Errorf("want the checklist refused, got %v", err)
	}
}

// The review's reproduction, end to end: a deploy job in three layouts the
// first reader missed, at both refs, and a Go bump. It must mark every Lambda
// changed, not compare the toolchain as nothing.
func TestAToolchainBumpIsSeenThroughOtherLayouts(t *testing.T) {
	wf := func(goVersion string) string {
		return "jobs: # deploy\n  \"deploy\":\n    steps:\n      - uses: actions/setup-go@v7\n        with:\n          go-version: '" + goVersion + "'\n" +
			"      - run: |\n          (cd scripts && GOFLAGS=-trimpath go run ./deploylambdas \\\n            --tag \"$GITHUB_REF_NAME\")\n"
	}
	v1 := fixtureBase()
	v1[".github/workflows/deploy.yaml"] = wf("1.27.4")
	v1["scripts/deploylambdas/main.go"] = deployerCode
	dir := newFixtureFrom(t, v1, map[string]string{".github/workflows/deploy.yaml": wf("1.27.5")})
	r, err := checklist(dir, "v1", "v2", goListCompile)
	if err != nil {
		t.Fatal(err)
	}
	if r.Toolchain.Status != StatusChanged {
		t.Errorf("toolchain = %+v, want changed", r.Toolchain)
	}
	for _, l := range r.Lambdas {
		wantLambda(t, r, l.ID, StatusChanged, KindCodeOnly)
	}
}

// GOTOOLCHAIN set by the workflow, the deploy job or one of its steps can
// override the pin; it refuses. Set in another job it cannot, and does not.
func TestGOTOOLCHAINInTheDeployJobRefuses(t *testing.T) {
	setup := "      - uses: actions/setup-go@v7\n        with:\n          go-version: '1.27.5'\n"
	for name, wf := range map[string]string{
		"workflow env": "env:\n  GOTOOLCHAIN: go1.27.6\njobs:\n  deploy:\n    steps:\n" + setup + "      - run: go run ./deploylambdas\n",
		"job env":      "jobs:\n  deploy:\n    env:\n      GOTOOLCHAIN: go1.27.6\n    steps:\n" + setup + "      - run: go run ./deploylambdas\n",
		"step env":     "jobs:\n  deploy:\n    steps:\n" + setup + "      - run: go run ./deploylambdas\n        env:\n          GOTOOLCHAIN: go1.27.6\n",
		"an export":    deployJobWith("          export GOTOOLCHAIN=go1.27.6\n          go run ./deploylambdas\n"),
		"GITHUB_ENV":   deployJobWith("          echo \"GOTOOLCHAIN=go1.27.6\" >> \"$GITHUB_ENV\"\n          go run ./deploylambdas\n"),
		"a prefix":     deployJobWith("          GOTOOLCHAIN=go1.27.6 go run ./deploylambdas\n"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := toolchainOf(t, map[string]string{"deploy.yaml": wf})
			if err == nil || !strings.Contains(err.Error(), "sets GOTOOLCHAIN") {
				t.Fatalf("want a GOTOOLCHAIN refusal, got %v", err)
			}
		})
	}
	other := deployJobWith("          go run ./deploylambdas\n") + "  test:\n    env:\n      GOTOOLCHAIN: go1.27.6\n    steps:\n      - run: go test ./...\n"
	if got, err := toolchainOf(t, map[string]string{"deploy.yaml": other}); err != nil || got == nil || got.Go != "1.27.5" {
		t.Errorf("GOTOOLCHAIN in another job: got %+v, %v; want the deploy job's 1.27.5", got, err)
	}
}

// .tool-versions is read as setup-go reads it: its golang line.
func TestToolVersionsGoVersionFile(t *testing.T) {
	wf := "jobs:\n  deploy:\n    steps:\n      - uses: actions/setup-go@v7\n        with:\n          go-version-file: .tool-versions\n      - run: go run ./deploylambdas\n"
	got, err := toolchainOf(t, map[string]string{"deploy.yaml": wf, "/.tool-versions": "nodejs 22.1.0\ngolang 1.27.5 # pinned\n"})
	if err != nil || got == nil || got.Go != "1.27.5" || got.Source != ".tool-versions" {
		t.Errorf("got %+v, %v; want 1.27.5 from .tool-versions", got, err)
	}
	if _, err := toolchainOf(t, map[string]string{"deploy.yaml": wf, "/.tool-versions": "golang 1.27\n"}); err == nil || !strings.Contains(err.Error(), `pins Go "1.27"`) {
		t.Errorf("a floating golang line: want a refusal, got %v", err)
	}
	if _, err := toolchainOf(t, map[string]string{"deploy.yaml": wf, "/.tool-versions": "nodejs 22.1.0\n"}); err == nil || !strings.Contains(err.Error(), "no golang line") {
		t.Errorf("no golang line: want a refusal, got %v", err)
	}
}
