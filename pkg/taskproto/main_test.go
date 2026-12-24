package taskproto

import (
	"os"
	"testing"

	"github.com/spore-host/spawn/internal/tmpguard"
)

// TestMain redirects the generated scripts' LOCAL artifact paths into a
// per-binary temp directory (#642).
//
// Several tests here exec a generated script and then read the record it wrote.
// With the production default those reads all landed on one absolute path,
// /tmp/spawn-completion.json — which pkg/taskpool's exec tests also write, from
// a separate test binary running in parallel under `go test ./...`. Whichever
// script finished last decided what the other package's test read, so
// TestGenerateWrapper_RunIDKeepsCompletionJSONValid would fail having parsed
// pkg/taskpool's `nf-fail` record. It reproduced 3/3 and passed 3/3 on the same
// commit depending only on test-cache state, which is the worst kind of red:
// it reads as "your change broke the wrapper" on whatever PR happens to lose.
//
// The wrapper's other host paths go there too (#1771): the SPAWN_COMPLETE
// signal, the provenance directories and the Docker install log, which the
// exec tests otherwise left in /tmp and $TMPDIR on every run. The guard
// (internal/tmpguard) fails the binary if a test writes one of them in the
// temp directory or /tmp again.
func TestMain(m *testing.M) {
	guard, err := tmpguard.Start(hostGuardPatterns...)
	if err != nil {
		panic(err.Error())
	}
	dir, err := os.MkdirTemp("", "taskproto-records-")
	if err != nil {
		panic("create temp record dir: " + err.Error())
	}
	restore := SetLocalRecordDirForTest(dir)
	restoreHost := SetHostPathsForTest(dir)
	// Never ask the real IMDS from a test (spawn#1260): loopback is refused
	// at once and is outside the hermetic recorder's proxy (#968).
	restoreIMDS := SetIMDSBaseForTest("http://127.0.0.1:9/latest")
	code := m.Run()
	restoreIMDS()
	restoreHost()
	restore()
	_ = os.RemoveAll(dir)
	if guard.Stop(os.Stderr) && code == 0 {
		code = 1
	}
	os.Exit(code)
}

// hostGuardPatterns are the names this package's generated scripts write in
// /tmp or $TMPDIR with the production paths (#1771): the record files under
// localRecordDir and the three host paths in hostpaths.go.
var hostGuardPatterns = []string{
	completionFileName, terminalFileName, exitCodeFileName, startedAtName, instanceName,
	"SPAWN_COMPLETE", "spawn-provenance", "spawn-provenance/*", "spawn-docker-install.*.log",
}

// productionHostPaths gives one test the production host paths, for a test
// that reads the generated text and never runs it.
func productionHostPaths(t *testing.T) {
	t.Helper()
	t.Cleanup(setHostPaths(defaultSpawnCompletePath, defaultProvenanceRoot, defaultDockerInstallLogDir))
}

// productionRecordDir gives one test the production record directory, /tmp,
// on the same terms. It sets the value directly rather than through
// SetLocalRecordDirForTest, so nothing converts it on the way.
func productionRecordDir(t *testing.T) {
	t.Helper()
	prev := localRecordDir
	localRecordDir = defaultLocalRecordDir
	t.Cleanup(func() { localRecordDir = prev })
}

// legacyPrefix is the results prefix the generators used to DERIVE from a bucket
// name, before spawn#646 made it a caller-resolved parameter. The tests below
// keep naming a bucket because that is what their assertions read, so these three
// shims translate.
func legacyPrefix(bucket, taskID string) string {
	return "s3://" + bucket + "/" + defaultResultsSubPrefix + "/" + taskID
}

// The three shims also absorb the generators' error return (spawn#764). They
// panic rather than taking a *testing.T and calling Fatal, which would mean
// editing every one of their call sites: the only way these can fail is an empty
// ResultsPrefix or RunID, and every caller below passes both, so a failure here
// is a bug in the helper and not a condition under test. The validation itself is
// covered directly in wrapperoptions_test.go.
func mustScript(s string, err error) string {
	if err != nil {
		panic("test helper built invalid WrapperOptions: " + err.Error())
	}
	return s
}

func genWrapper(spec *TaskSpec, bucket, region string, gpu bool, runID string) string {
	return mustScript(GenerateWrapper(spec, legacyOpts(bucket, spec.TaskID, region, runID, gpu)))
}

func genPooled(spec *TaskSpec, bucket, region string, gpu bool, runID string) string {
	return mustScript(GeneratePooledJobScript(spec, legacyOpts(bucket, spec.TaskID, region, runID, gpu)))
}

func genFlush(spec *TaskSpec, bucket, region, runID string) string {
	return mustScript(GenerateFlushScript(spec, legacyOpts(bucket, spec.TaskID, region, runID, false)))
}

func legacyOpts(bucket, taskID, region, runID string, gpu bool) WrapperOptions {
	return WrapperOptions{
		ResultsPrefix: legacyPrefix(bucket, taskID),
		Region:        region,
		RunID:         runID,
		GPU:           gpu,
	}
}
