package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fixtureDeployWorkflow is a CI deploy job pinning Go, the shape of
// .github/workflows/deploy-lambdas.yaml's deploy job.
func fixtureDeployWorkflow(goVersion string) string {
	return "jobs:\n  deploy:\n    steps:\n" +
		"      - uses: actions/setup-go@1111111111111111111111111111111111111111 # v7\n" +
		"        with:\n          go-version: '" + goVersion + "'\n" +
		"      - name: Deploy\n        run: |\n          (cd scripts && go run ./deploylambdas --checklist c.json --tag \"$GITHUB_REF_NAME\")\n"
}

func gitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=fixture", "-c", "user.email=fixture@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestAToolchainOnlyReleaseDeploysEveryLambda is #1717 end to end: a release
// whose only change is the CI deploy job's go-version, run through the real
// scripts/deploychecklist, must reach update-function-code for every function.
// Before #1717 the checklist read both Lambdas unchanged and this deployer,
// which ships only what the checklist marks changed and code-only, deployed
// nothing, so binaries built by the old toolchain stayed live.
func TestAToolchainOnlyReleaseDeploysEveryLambda(t *testing.T) {
	f := newFixture(t)
	repo := t.TempDir()
	for p, body := range map[string]string{
		"go.mod":                        "module example.com/fix\n\ngo 1.24\n",
		"lambda/a/main.go":              "package main\n\nfunc main() {}\n",
		"lambda/a/deploy.sh":            shellMechanism,
		"lambda/b/main.go":              "package main\n\nfunc main() {}\n",
		"lambda/b/template.yaml":        samMechanism,
		"lambda/b/Makefile":             "build:\n\tGOOS=linux GOARCH=arm64 go build -tags lambda.norpc -o build/bootstrap .\n",
		".github/workflows/deploy.yaml": fixtureDeployWorkflow("1.27.4"),
	} {
		full := filepath.Join(repo, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitFixture(t, repo, "init", "-q")
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "v0.150.0")
	gitFixture(t, repo, "tag", "v0.150.0")
	if err := os.WriteFile(filepath.Join(repo, ".github/workflows/deploy.yaml"), []byte(fixtureDeployWorkflow("1.27.5")), 0o644); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "commit", "-qam", "v0.151.0: Go 1.27.5")
	gitFixture(t, repo, "tag", "v0.151.0")
	head := gitFixture(t, repo, "rev-parse", "HEAD")

	out := filepath.Join(t.TempDir(), "checklist.json")
	cmd := exec.Command("go", "run", "./deploychecklist", "--repo", repo, "--from", "v0.150.0", "--to", "v0.151.0", "--json-out", out)
	cmd.Dir = filepath.Join(repoRoot(t), "scripts")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("deploychecklist: %v\n%s", err, b)
	}
	c, err := readChecklist(out)
	if err != nil {
		t.Fatal(err)
	}

	d := f.deployer(false)
	d.repo = repo
	d.git = func(_ context.Context, args ...string) (string, error) {
		switch args[0] {
		case "describe":
			return "v0.151.0", nil
		case "status":
			return "", nil
		case "rev-parse":
			return head, nil
		}
		return "", fmt.Errorf("unexpected git %v", args)
	}
	rec, err := d.run(context.Background(), c)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, f.log.String())
	}
	for _, fn := range []string{"fn-a", "fn-b"} {
		if r := outcome(t, rec, fn); r.Outcome != outcomeDeployed || f.aws.count("update-function-code", fn) != 1 {
			t.Errorf("%s: outcome %s, %d code updates; want deployed once. Checklist: %+v", fn, r.Outcome, f.aws.count("update-function-code", fn), c.Lambdas)
		}
	}
	if len(rec.Skipped) != 0 {
		t.Errorf("skipped %+v; a toolchain-only release skips nothing", rec.Skipped)
	}
}
