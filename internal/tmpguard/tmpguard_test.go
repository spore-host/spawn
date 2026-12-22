package tmpguard

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startForTest is start against scratch directories: parent holds the private
// directory, shared stands in for /tmp. TMPDIR is put back when the test ends
// even if the test does not reach Stop.
func startForTest(t *testing.T, shared string, patterns ...string) *Guard {
	t.Helper()
	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", os.Getenv("TMP"))
		t.Setenv("TEMP", os.Getenv("TEMP"))
	}
	g, err := start(t.TempDir(), []string{shared}, patterns)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// What this binary writes through os.TempDir() lands in its own directory, so
// any match there is reported, a name that was already in the user's temp
// directory included; Stop removes the directory and puts TMPDIR back.
func TestTheBinaryGetsATempDirectoryOfItsOwn(t *testing.T) {
	was := os.TempDir()
	g := startForTest(t, t.TempDir(), "SPAWN_WARNING", "spored-e2e-*")
	write(t, filepath.Join(os.TempDir(), "SPAWN_WARNING"), "warned\n")
	if _, err := os.Stat(filepath.Join(g.private, "SPAWN_WARNING")); err != nil {
		t.Fatalf("a file written to os.TempDir() (%s) after Start is not in this binary's directory %s: %v", os.TempDir(), g.private, err)
	}
	if err := os.Mkdir(filepath.Join(os.TempDir(), "spored-e2e-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.TempDir(), "unrelated.log"), "x")

	var w bytes.Buffer
	if !g.Stop(&w) {
		t.Fatal("Stop found nothing")
	}
	for _, want := range []string{filepath.Join("$TMPDIR", "SPAWN_WARNING"), filepath.Join("$TMPDIR", "spored-e2e-1")} {
		if !strings.Contains(w.String(), want) {
			t.Errorf("the report does not name %s:\n%s", want, w.String())
		}
	}
	if strings.Contains(w.String(), "unrelated.log") {
		t.Errorf("the report names an entry no pattern matches:\n%s", w.String())
	}
	if os.TempDir() != was {
		t.Errorf("os.TempDir() = %s after Stop, want %s back", os.TempDir(), was)
	}
	if _, err := os.Stat(g.private); !os.IsNotExist(err) {
		t.Errorf("Stop left this binary's temp directory: %v", err)
	}
}

// In /tmp only a new match is this binary's to answer for: one already there
// may be another checkout's, rewritten while this binary ran.
func TestOnlyANewMatchInTmpIsReported(t *testing.T) {
	shared := t.TempDir()
	write(t, filepath.Join(shared, "SPAWN_COMPLETE"), "{}")
	if err := os.Mkdir(filepath.Join(shared, "spawn-provenance"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := startForTest(t, shared, "SPAWN_*", "spawn-provenance", "spawn-provenance/*")

	write(t, filepath.Join(shared, "SPAWN_COMPLETE"), `{"status": "failed"}`) // rewritten: not reported
	write(t, filepath.Join(shared, "SPAWN_EXITCODE"), "1")                    // new
	if err := os.Mkdir(filepath.Join(shared, "spawn-provenance", "run-1"), 0o755); err != nil {
		t.Fatal(err) // new, one level down
	}
	write(t, filepath.Join(shared, "someone-elses.log"), "x") // matches nothing

	got := strings.Join(g.Found(), "\n")
	want := strings.Join([]string{
		filepath.Join(shared, "SPAWN_EXITCODE"),
		filepath.Join(shared, "spawn-provenance", "run-1"),
	}, "\n")
	if got != want {
		t.Errorf("Found() =\n%s\nwant\n%s", got, want)
	}
	g.Stop(&bytes.Buffer{})
}

func TestAMatchRemovedDuringTheRunIsNotReported(t *testing.T) {
	shared := t.TempDir()
	g := startForTest(t, shared, "SPAWN_COMPLETE")
	write(t, filepath.Join(shared, "SPAWN_COMPLETE"), "{}")
	if err := os.Remove(filepath.Join(shared, "SPAWN_COMPLETE")); err != nil {
		t.Fatal(err)
	}
	var w bytes.Buffer
	if g.Stop(&w) {
		t.Errorf("an entry removed before Stop was reported:\n%s", w.String())
	}
}

func TestAMissingSharedDirectoryMatchesNothing(t *testing.T) {
	g := startForTest(t, filepath.Join(t.TempDir(), "absent"), "SPAWN_COMPLETE")
	if got := g.Found(); len(got) != 0 {
		t.Errorf("Found() = %v for a directory that does not exist", got)
	}
	g.Stop(&bytes.Buffer{})
}

func TestStartRestoresAnUnsetTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.TempDir() does not read TMPDIR on Windows")
	}
	t.Setenv("TMPDIR", "")
	if err := os.Unsetenv("TMPDIR"); err != nil {
		t.Fatal(err)
	}
	g, err := start(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	g.Stop(&bytes.Buffer{})
	if v, ok := os.LookupEnv("TMPDIR"); ok {
		t.Errorf("TMPDIR = %q after Stop, want it unset again", v)
	}
}
