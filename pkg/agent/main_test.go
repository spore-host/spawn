package agent

import (
	"os"
	"testing"

	"github.com/spore-host/spawn/internal/hermetic"
	"github.com/spore-host/spawn/internal/tmpguard"
)

// TestMain runs this package's tests hermetically: no ambient credentials, and
// any request that would leave the machine — AWS SDK, the spore.host DNS API,
// IMDS — fails the run and is named (#968).
//
// This package is where it matters most. NewAgent's activation and the monitor
// loop build real DNS, DynamoDB, EC2 and FSx clients from the ambient chain, so
// a test that forgets a fake does not fail on a laptop with a profile set: it
// writes to production. `make check` runs every package under the same
// environment (test/hermetic); this makes a plain `go test ./pkg/agent` safe too.
//
// The files spored leaves in the OS temp directory for external pickup go to a
// directory of this binary's instead (#1771): every test that reached
// warnUsers wrote $TMPDIR/SPAWN_WARNING. The guard fails the binary if one of
// them is written in /tmp or $TMPDIR again.
func TestMain(m *testing.M) {
	guard, err := tmpguard.Start("SPAWN_WARNING", "spawn-spot-interruption.json")
	if err != nil {
		panic(err.Error())
	}
	dir, err := os.MkdirTemp("", "agent-tmp-")
	if err != nil {
		panic("create temp dir: " + err.Error())
	}
	// Set once, before any test runs, and never put back: a goroutine a test
	// left running may still warn, and would race the reassignment under -race.
	tempDir = func() string { return dir }
	code := hermetic.Run(m)
	_ = os.RemoveAll(dir)
	if guard.Stop(os.Stderr) && code == 0 {
		code = 1
	}
	os.Exit(code)
}
