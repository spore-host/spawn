package agent

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spore-host/spawn/pkg/provider"
	"github.com/spore-host/spawn/pkg/shutdownbehavior"
)

// shutdownStub is a provider whose shutdown behaviour spored can read and
// set: actual is the attribute as EC2 has it, which a successful set changes.
// Its facts and errors are the test's to choose, and every call is counted.
type shutdownStub struct {
	*stubProvider
	actual     shutdownbehavior.Behavior
	facts      provider.ShutdownFacts
	factsErr   error
	factsCalls int
	readErr    error
	reads      int
	setErr     error
	sets       []shutdownbehavior.Behavior
	// onFacts, when set, runs as ShutdownFacts is called, with its context.
	onFacts func(ctx context.Context) error
}

func (s *shutdownStub) ShutdownFacts(ctx context.Context) (provider.ShutdownFacts, error) {
	s.factsCalls++
	if s.onFacts != nil {
		if err := s.onFacts(ctx); err != nil {
			return provider.ShutdownFacts{}, err
		}
	}
	return s.facts, s.factsErr
}

func (s *shutdownStub) ShutdownBehavior(context.Context) (shutdownbehavior.Behavior, error) {
	s.reads++
	return s.actual, s.readErr
}

func (s *shutdownStub) SetShutdownBehavior(_ context.Context, b shutdownbehavior.Behavior) error {
	s.sets = append(s.sets, b)
	if s.setErr != nil {
		return s.setErr
	}
	s.actual = b
	return nil
}

// shutdownAgent is a test agent on a shutdownStub whose config is cfg and
// whose attribute is actual, with the sync run in line and a fixed clock.
func shutdownAgent(t *testing.T, cfg *provider.Config, actual shutdownbehavior.Behavior) (*Agent, *shutdownStub) {
	t.Helper()
	a := newTestAgent(t, cfg)
	s := &shutdownStub{stubProvider: a.provider.(*stubProvider), actual: actual}
	a.provider = s
	a.shutdownSync.run = func(f func()) { f() }
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	a.shutdownSync.now = func() time.Time { return now }
	return a, s
}

// advance moves the agent's sync clock on by d.
func advance(a *Agent, d time.Duration) {
	at := a.shutdownSync.now().Add(d)
	a.shutdownSync.now = func() time.Time { return at }
}

// lockedLog is the log, collected for a test's duration; String reads it
// under the lock the writer takes.
type lockedLog struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureShutdownLog(t *testing.T) *lockedLog {
	t.Helper()
	l := &lockedLog{}
	prev := log.Writer()
	log.SetOutput(&syncWriter{w: &l.buf, mu: &l.mu})
	t.Cleanup(func() { log.SetOutput(prev) })
	return l
}

func wantSets(t *testing.T, s *shutdownStub, want ...shutdownbehavior.Behavior) {
	t.Helper()
	if !reflect.DeepEqual(s.sets, want) && !(len(s.sets) == 0 && len(want) == 0) {
		t.Errorf("SetShutdownBehavior calls = %v, want %v", s.sets, want)
	}
}

// reloadWith handles a reload request with cfg as the tags, as the daemon
// does for `spored config set` (#1278).
func reloadWith(t *testing.T, a *Agent, s *shutdownStub, cfg *provider.Config) {
	t.Helper()
	s.config = cfg
	a.handleReloadRequest(context.Background())
}

// The first load decides from the attribute as EC2 has it: one that matches
// the lifecycle is left alone, and a load that finds the lifecycle unchanged
// decides nothing.
func TestSyncShutdownBehaviorLeavesAMatchingAttributeAlone(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Terminate)
	a.refreshConfigFromTags(context.Background())
	a.refreshConfigFromTags(context.Background())
	wantSets(t, s)
	if s.reads != 1 {
		t.Errorf("the attribute was read %d times, want once (first load only)", s.reads)
	}
}

// The first load sets an attribute that does not match: an instance launched
// before #1695, or by an orchestrator not yet redeployed, has EC2's stop under
// a lifecycle that ends in terminate. So does a restart after a set the last
// spored made: it reads what that set, and sets nothing.
func TestSyncShutdownBehaviorFixesAMismatchAtTheFirstLoad(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Stop)
	a.refreshConfigFromTags(context.Background())
	wantSets(t, s, shutdownbehavior.Terminate)

	// spored restarts (a stop and start, an upgrade): a new agent, nothing
	// in memory, the attribute as the last one left it.
	b, s2 := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, s.actual)
	b.refreshConfigFromTags(context.Background())
	wantSets(t, s2)
	if s2.reads != 1 {
		t.Errorf("after a restart the attribute was read %d times, want once", s2.reads)
	}
}

// `spored config set` changes a tag and asks the daemon to reload. A change
// that moves the lifecycle between one that stops and one that terminates
// moves the attribute with it, both ways; one that does not sets nothing.
func TestSyncShutdownBehaviorFollowsALifecycleChange(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Terminate)
	a.refreshConfigFromTags(context.Background())

	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "hibernate"}) // still stops
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate", IdleTimeout: time.Hour})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate", IdleTimeout: time.Hour, HibernateOnIdle: true})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"})
	wantSets(t, s, shutdownbehavior.Stop, shutdownbehavior.Terminate, shutdownbehavior.Stop, shutdownbehavior.Terminate)
	if !strings.Contains(logs.String(), "A shutdown from inside this instance now stops it (lifecycle: on-complete stop") {
		t.Errorf("the change is not logged with the lifecycle behind it:\n%s", logs)
	}
}

// A read is trusted for shutdownReadTTL and dropped after a set, so the
// decision after a set reads what EC2 now has.
func TestSyncShutdownBehaviorCachesTheReadBriefly(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Terminate)
	a.refreshConfigFromTags(context.Background())                                      // read 1
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"}) // cached: no read
	if s.reads != 1 {
		t.Fatalf("reads = %d within the cache's life, want 1", s.reads)
	}
	advance(a, shutdownReadTTL)
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour}) // expired: read 2
	if s.reads != 2 {
		t.Fatalf("reads = %d after the cache expired, want 2", s.reads)
	}
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"}) // cached terminate: set stop
	s.actual = shutdownbehavior.Terminate                                         // changed outside spored
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "hibernate"})
	if s.reads != 3 {
		t.Errorf("reads = %d, want 3: a set drops the cached read", s.reads)
	}
	wantSets(t, s, shutdownbehavior.Stop, shutdownbehavior.Stop)
}

// An instance configured for hibernation keeps EC2's stop, whatever its tags.
func TestSyncShutdownBehaviorKeepsStopForHibernation(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"}, shutdownbehavior.Stop)
	s.facts.Hibernation = true
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour})
	wantSets(t, s)
}

// EC2 refuses to change the attribute on a Spot instance, so spored neither
// reads nor sets it there, and says why once.
func TestSyncShutdownBehaviorLeavesSpotAlone(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Stop)
	s.facts.Spot = true
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour})
	wantSets(t, s)
	if s.reads != 0 {
		t.Errorf("a Spot instance's attribute was read %d times", s.reads)
	}
	if n := strings.Count(logs.String(), "Spot instance: EC2 does not let its shutdown behaviour change"); n != 1 {
		t.Errorf("the Spot reason was logged %d times, want once:\n%s", n, logs)
	}
}

// A set EC2 refuses is asked for once per value, said with the command, and
// asked again when the lifecycle calls for it anew, or by the next spored.
func TestSyncShutdownBehaviorRefusedAsksOncePerBehaviour(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Terminate)
	a.refreshConfigFromTags(context.Background())
	s.setErr = errors.New("UnauthorizedOperation")
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "hibernate"}) // stop again: not asked twice
	wantSets(t, s, shutdownbehavior.Stop)
	for _, want := range []string{
		"could not set this instance to stop on a shutdown from inside it",
		"so a shutdown still terminates it: UnauthorizedOperation",
		"aws ec2 modify-instance-attribute --region us-east-1 --instance-id i-test123 --instance-initiated-shutdown-behavior stop",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the refusal does not say %q:\n%s", want, logs)
		}
	}
	// Back to terminate, which the instance has; then stop again, granted now.
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour})
	s.setErr = nil
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	wantSets(t, s, shutdownbehavior.Stop, shutdownbehavior.Stop)

	// A restart asks again what the last spored was refused.
	b, s2 := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Stop)
	s2.setErr = errors.New("UnauthorizedOperation")
	b.refreshConfigFromTags(context.Background())
	wantSets(t, s2, shutdownbehavior.Terminate)
}

// A role that may not read the attribute (the spored baseline, #1706) takes
// the launch's value from the lifecycle spored booted with, says so once, and
// still sets a change the lifecycle calls for.
func TestSyncShutdownBehaviorWithoutTheReadDegradesToTheLaunch(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour}, shutdownbehavior.Terminate)
	s.readErr = errors.New("UnauthorizedOperation")
	a.refreshConfigFromTags(context.Background())
	wantSets(t, s)
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour})
	wantSets(t, s, shutdownbehavior.Stop, shutdownbehavior.Terminate)
	if n := strings.Count(logs.String(), "could not read this instance's shutdown behaviour"); n != 1 {
		t.Errorf("the read failure was logged %d times, want once:\n%s", n, logs)
	}
	for _, want := range []string{"taking it to be what the launch set", "(a shutdown terminates it)", "#1706"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the read failure does not say %q:\n%s", want, logs)
		}
	}
}

// Nothing is decided from a config that could not be read: its lifecycle is
// unknown, not unset. Nor when the instance's settings cannot be read, which
// is said once; the decision is made at the next load.
func TestSyncShutdownBehaviorNeedsAKnownLifecycle(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{ConfigLoadError: "DescribeTags: denied"}, shutdownbehavior.Stop)
	a.refreshConfigFromTags(context.Background())
	if s.factsCalls != 0 || s.reads != 0 || len(s.sets) != 0 {
		t.Errorf("an unreadable config was decided from: facts %d, reads %d, sets %v", s.factsCalls, s.reads, s.sets)
	}

	s.factsErr = errors.New("DescribeInstances: throttled")
	reloadWith(t, a, s, &provider.Config{TTL: time.Hour})
	reloadWith(t, a, s, &provider.Config{TTL: time.Hour})
	wantSets(t, s)
	if n := strings.Count(logs.String(), "could not read this instance's hibernation and Spot settings"); n != 1 {
		t.Errorf("the settings failure was logged %d times, want once:\n%s", n, logs)
	}
	s.factsErr = nil
	reloadWith(t, a, s, &provider.Config{TTL: time.Hour})
	wantSets(t, s, shutdownbehavior.Terminate)
}

// A sync cut short by its timeout records nothing and says so, so the next
// load decides again.
func TestSyncShutdownBehaviorTimeout(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: time.Hour}, shutdownbehavior.Stop)
	a.shutdownSync.timeout = 10 * time.Millisecond
	s.onFacts = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	a.refreshConfigFromTags(context.Background())
	wantSets(t, s)
	if !strings.Contains(logs.String(), "the shutdown-behaviour check ran out of its 10ms") {
		t.Errorf("the timeout is not logged:\n%s", logs)
	}
	if strings.Contains(logs.String(), "could not read this instance's hibernation") {
		t.Errorf("a timeout was reported as a failure to read:\n%s", logs)
	}
	s.onFacts = nil
	a.refreshConfigFromTags(context.Background())
	wantSets(t, s, shutdownbehavior.Terminate)
}

// The reload marker `spored config set` waits for is published before the
// sync's AWS calls, which run after it, off the monitor loop.
func TestReloadPublishesTheMarkerBeforeTheShutdownSync(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: time.Hour}, shutdownbehavior.Terminate)
	a.reloadMarkerPath = t.TempDir() + "/reload.json"
	var seqAtSync uint64
	s.onFacts = func(context.Context) error {
		m, err := ReadReloadMarker(a.reloadMarkerPath)
		if err != nil {
			t.Errorf("the sync ran before any marker was published: %v", err)
		}
		seqAtSync = m.Seq
		return nil
	}
	reloadWith(t, a, s, &provider.Config{TTL: time.Hour, OnComplete: "stop"})
	if seqAtSync != a.reloadSeq || seqAtSync == 0 {
		t.Errorf("the sync saw marker seq %d, want this reload's %d", seqAtSync, a.reloadSeq)
	}
}

// requestShutdownSync runs one sync at a time: requests made while one runs
// are served by one more run after it, not by a second goroutine.
func TestRequestShutdownSyncCoalesces(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: time.Hour}, shutdownbehavior.Terminate)
	var started []func()
	a.shutdownSync.run = func(f func()) { started = append(started, f) }
	a.requestShutdownSync(context.Background())
	a.requestShutdownSync(context.Background())
	a.requestShutdownSync(context.Background())
	if len(started) != 1 {
		t.Fatalf("%d syncs started, want 1 while one runs", len(started))
	}
	// The tags change while the first pass runs, so the second pass, for the
	// requests made during it, has a decision of its own to make.
	s.onFacts = func(context.Context) error {
		if s.factsCalls == 1 {
			a.setConfig(&provider.Config{TTL: time.Hour, OnComplete: "stop"})
		}
		return nil
	}
	started[0]()
	if s.factsCalls != 2 {
		t.Errorf("the run made %d passes, want 2: its own and one for the requests during it", s.factsCalls)
	}
	wantSets(t, s, shutdownbehavior.Stop)
	a.requestShutdownSync(context.Background())
	if len(started) != 2 {
		t.Errorf("a request after the run finished started %d syncs in all, want 2", len(started))
	}
}

// A provider without the capability (local) has nothing to keep.
func TestSyncShutdownBehaviorWithoutTheCapability(t *testing.T) {
	a := newTestAgent(t, &provider.Config{TTL: time.Hour})
	a.requestShutdownSync(context.Background()) // must not panic or start anything
	a.syncShutdownBehavior(context.Background())
	if _, ok := a.provider.(provider.ShutdownBehaviorSetter); ok {
		t.Fatal("fixture: the stub provider sets shutdown behaviour")
	}
}

func TestShutdownBehaviorCommand(t *testing.T) {
	if got := shutdownBehaviorCommand(nil, shutdownbehavior.Stop); got !=
		"aws ec2 modify-instance-attribute --region <region> --instance-id <instance-id> --instance-initiated-shutdown-behavior stop" {
		t.Errorf("command with no identity = %q", got)
	}
}

// TestEveryCompletionActionIsClassified is the other half of the exhaustive
// classification (pkg/shutdownbehavior TestEveryActionIsClassified): every
// on-complete action spored's checkCompletion acts on is one the shutdown
// classification knows. An action added to that switch and not classified
// would be treated as stopping, in silence. The cases are read from the
// source, so the gate cannot drift from the switch.
func TestEveryCompletionActionIsClassified(t *testing.T) {
	src, err := os.ReadFile("agent.go")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), "agent.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "checkCompletion" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			for _, st := range sw.Body.List {
				for _, e := range st.(*ast.CaseClause).List {
					if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatal(err)
						}
						actions = append(actions, v)
					}
				}
			}
			return true
		})
	}
	if len(actions) == 0 {
		t.Fatal("found no on-complete cases in checkCompletion: the discovery is broken, not the switch")
	}
	for _, act := range actions {
		if !shutdownbehavior.Known(shutdownbehavior.ParseAction(act)) {
			t.Errorf("checkCompletion acts on on-complete %q, which pkg/shutdownbehavior does not classify: "+
				"decide whether it stops the instance (#1695)", act)
		}
	}
}

// And every idle switch spored has: a Config field named *OnIdle, set with an
// armed idle timeout, must change the idle action from the default stop, or
// the classification has not been taught it.
func TestEveryIdleSwitchIsClassified(t *testing.T) {
	typ := reflect.TypeOf(provider.Config{})
	found := 0
	for i := 0; i < typ.NumField(); i++ {
		fld := typ.Field(i)
		if !strings.HasSuffix(fld.Name, "OnIdle") || fld.Type.Kind() != reflect.Bool {
			continue
		}
		found++
		cfg := provider.Config{IdleTimeout: time.Hour}
		reflect.ValueOf(&cfg).Elem().Field(i).SetBool(true)
		if got := cfg.Lifecycle().Idle; got == shutdownbehavior.ActionStop {
			t.Errorf("Config.%s does not reach the idle action the shutdown behaviour is decided from (#1695)", fld.Name)
		}
	}
	if found == 0 {
		t.Fatal("found no *OnIdle switches on provider.Config: the discovery is broken")
	}
}

// Without the test seam the sync runs on a goroutine of its own, and the
// request returns at once.
func TestRequestShutdownSyncRunsInTheBackground(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: time.Hour}, shutdownbehavior.Stop)
	a.shutdownSync.run = nil
	a.requestShutdownSync(context.Background())
	for i := 0; ; i++ {
		a.shutdownSync.runMu.Lock()
		running := a.shutdownSync.running
		a.shutdownSync.runMu.Unlock()
		if !running {
			break
		}
		if i > 1000 {
			t.Fatal("the background sync did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	wantSets(t, s, shutdownbehavior.Terminate)
}
