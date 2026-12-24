package taskproto

import (
	"path"
	"strings"
)

// The generated wrapper writes three host paths outside localRecordDir. Each
// is read by something on the instance, so the production values below are
// fixed, and the wrapper emits them byte for byte as it always has:
//
//   - defaultSpawnCompletePath is the signal spored watches (on_complete,
//     `spawn status --check-complete`). It is the --completion-file default
//     and spored's own.
//   - defaultProvenanceRoot holds one directory per run for `spored provenance`.
//   - defaultDockerInstallLogDir is where a container task's background Docker
//     install logs. It is a shell expression, expanded inside double quotes
//     when the wrapper runs, so it stays the instance's TMPDIR or /tmp.
//
// Like localRecordDir they are GENERATE-TIME values, and only tests change
// them (#1771). A test that ran the wrapper with the production values wrote
// /tmp/SPAWN_COMPLETE, /tmp/spawn-provenance and
// $TMPDIR/spawn-docker-install.<pid>.log on the developer's machine, where
// nothing removed them.
const (
	defaultSpawnCompletePath   = "/tmp/SPAWN_COMPLETE"
	defaultProvenanceRoot      = "/tmp/spawn-provenance"
	defaultDockerInstallLogDir = "${TMPDIR:-/tmp}"
)

var (
	spawnCompletePath   = defaultSpawnCompletePath
	provenanceRoot      = defaultProvenanceRoot
	dockerInstallLogDir = defaultDockerInstallLogDir
)

// SetHostPathsForTest points the wrapper's SPAWN_COMPLETE signal, its
// provenance directories and a container task's Docker install log into dir
// for the rest of this test binary's run, and returns a function restoring the
// previous values. Exported for pkg/taskpool's exec tests, as
// SetLocalRecordDirForTest is.
//
// Not safe for parallel use within one package, for the same reason as
// SetLocalRecordDirForTest.
//
// dir reaches the scripts through scriptDir, and the two paths under it are
// joined with path.Join, as localPath's are (spawn#1779).
func SetHostPathsForTest(dir string) (restore func()) {
	d := scriptDir(dir)
	return setHostPaths(path.Join(d, "SPAWN_COMPLETE"), path.Join(d, "spawn-provenance"), dqEscape(d))
}

// setHostPaths sets the three values as given; dockerLogDir is shell text for
// inside double quotes.
func setHostPaths(complete, provenance, dockerLogDir string) (restore func()) {
	prev := [...]string{spawnCompletePath, provenanceRoot, dockerInstallLogDir}
	spawnCompletePath, provenanceRoot, dockerInstallLogDir = complete, provenance, dockerLogDir
	return func() { spawnCompletePath, provenanceRoot, dockerInstallLogDir = prev[0], prev[1], prev[2] }
}

// dqEscape escapes s for use inside a double-quoted shell string.
func dqEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(s)
}

// shWord is s as one shell word: unchanged when every character is one the
// shell gives no meaning to, so /tmp/SPAWN_COMPLETE is emitted exactly as it
// always was, and single-quoted otherwise (a test directory with a space).
func shWord(s string) string {
	if s == "" {
		return shQuote(s)
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '/', r == '.', r == '_', r == '-':
		default:
			return shQuote(s)
		}
	}
	return s
}
