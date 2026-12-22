package taskproto

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The host paths are the production ones unless a test changes them, and the
// wrapper emits them exactly as before #1771: spored and the scripts on an
// instance read these, so the generated text must not move by a byte.
func TestHostPathsAreTheProductionPathsByDefault(t *testing.T) {
	productionHostPaths(t)
	spec := fullSpec()
	spec.Container = "quay.io/biocontainers/bwa:0.7.18"
	w := genWrapper(spec, "b", "us-east-1", false, testRunID)
	for _, line := range []string{
		"\ncat > /tmp/SPAWN_COMPLETE <<JSON\n",
		"\nPROV_DIR='/tmp/spawn-provenance/" + testRunID + "'\n",
		"\nDOCKER_INSTALL_LOG=\"${TMPDIR:-/tmp}/spawn-docker-install.$$.log\"\n",
	} {
		if !strings.Contains(w, line) {
			t.Errorf("the wrapper no longer emits %q", strings.TrimSpace(line))
		}
	}
	if pooled := genPooled(spec, "b", "us-east-1", false, testRunID); strings.Contains(pooled, "SPAWN_COMPLETE") {
		t.Error("the pooled job script writes SPAWN_COMPLETE")
	}
}

// Under TestMain every one of them is inside this binary's directory, so the
// exec tests never write the host's.
func TestHostPathsAreRedirectedForTests(t *testing.T) {
	spec := fullSpec()
	spec.Container = "quay.io/biocontainers/bwa:0.7.18"
	w := genWrapper(spec, "b", "us-east-1", false, testRunID)
	for _, host := range []string{"/tmp/SPAWN_COMPLETE", "/tmp/spawn-provenance", "${TMPDIR:-/tmp}/spawn-docker-install"} {
		if strings.Contains(w, host) {
			t.Errorf("under TestMain the wrapper still names %s", host)
		}
	}
}

// A test directory is the caller's, so it can hold what the shell would
// interpret: each path must still reach bash as the one path it is.
func TestSetHostPathsForTestQuotesTheDirectory(t *testing.T) {
	skipOnWindows(t, "runs the emitted assignments under bash")
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := filepath.Join(t.TempDir(), "a b", `it's "$HOME" \ and `+"`x`")
	t.Cleanup(SetHostPathsForTest(dir))
	spec := fullSpec()
	spec.Container = "quay.io/biocontainers/bwa:0.7.18"
	w := genWrapper(spec, "b", "us-east-1", false, testRunID)

	var lines []string
	for _, l := range strings.Split(w, "\n") {
		if strings.HasPrefix(l, "DOCKER_INSTALL_LOG=") || strings.HasPrefix(l, "PROV_DIR=") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("found %d of the DOCKER_INSTALL_LOG and PROV_DIR assignments, want 2", len(lines))
	}
	signal := "cat > " + shWord(spawnCompletePath) + " <<JSON"
	if !strings.Contains(w, "\n"+signal+"\n") {
		t.Fatalf("the wrapper does not write SPAWN_COMPLETE as %q", signal)
	}
	script := strings.Join(lines, "\n") + "\nS=" + shWord(spawnCompletePath) + "\n" +
		`printf '%s\n' "$DOCKER_INSTALL_LOG" "$PROV_DIR" "$S"` + "\n"
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the test's own generated assignments
	out, err := exec.Command("bash", "-c", script).Output() //nolint:gosec // see above
	if err != nil {
		t.Fatalf("bash: %v\n%s", err, script)
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	want := []string{
		filepath.Join(dir, "spawn-docker-install.$$.log"),
		filepath.Join(dir, "spawn-provenance", testRunID),
		filepath.Join(dir, "SPAWN_COMPLETE"),
	}
	if len(got) != 3 {
		t.Fatalf("bash printed %q", out)
	}
	// $$ is the shell's pid by the time it is printed.
	if prefix := strings.TrimSuffix(want[0], "$$.log"); !strings.HasPrefix(got[0], prefix) || !strings.HasSuffix(got[0], ".log") {
		t.Errorf("DOCKER_INSTALL_LOG = %q, want %s<pid>.log", got[0], prefix)
	}
	for i := 1; i < 3; i++ {
		if got[i] != want[i] {
			t.Errorf("bash read %q, want %q", got[i], want[i])
		}
	}
}
