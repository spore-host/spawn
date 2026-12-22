package launcher

import (
	"os"
	"testing"

	"github.com/spore-host/spawn/internal/tmpguard"
)

// TestMain fails the binary if a test wrote the bootstrap's own host paths in
// /tmp or $TMPDIR (#1771). The tests here run generated user data under bash,
// and each harness points those paths into its t.TempDir(): the sandboxes
// rewrite /tmp/, and a harness that runs the bootstrap unrewritten sets
// --completion-file. TestPluginsJSONExistsWhenSporedStarts did neither, and
// wrote the host's /tmp/SPAWN_COMPLETE on every run.
func TestMain(m *testing.M) {
	guard, err := tmpguard.Start("SPAWN_COMPLETE", "SPAWN_COMPLETE.*", "SPAWN_EXITCODE",
		"spawn-command.sh", "spawn-command.fifo", "spawn-awscli")
	if err != nil {
		panic(err.Error())
	}
	code := m.Run()
	if guard.Stop(os.Stderr) && code == 0 {
		code = 1
	}
	os.Exit(code)
}
