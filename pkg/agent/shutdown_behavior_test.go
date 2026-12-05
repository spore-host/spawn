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

// shutdownStub is a provider that can set the instance's shutdown behaviour:
// it records each set, and its facts and errors are the test's to choose.
type shutdownStub struct {
	*stubProvider
	facts      provider.ShutdownFacts
	factsErr   error
	factsCalls int
	setErr     error
	sets       []shutdownbehavior.Behavior
}

func (s *shutdownStub) ShutdownFacts(context.Context) (provider.ShutdownFacts, error) {
	s.factsCalls++
	return s.facts, s.factsErr
}

func (s *shutdownStub) SetShutdownBehavior(_ context.Context, b shutdownbehavior.Behavior) error {
	s.sets = append(s.sets, b)
	return s.setErr
}

// shutdownAgent is a test agent on a shutdownStub whose config is cfg.
func shutdownAgent(t *testing.T, cfg *provider.Config) (*Agent, *shutdownStub) {
	t.Helper()
	a := newTestAgent(t, cfg)
	base := a.provider.(*stubProvider)
	s := &shutdownStub{stubProvider: base}
	a.provider = s
	return a, s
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

// reloadWith reloads the agent with cfg, as `spored config set` does (#1278).
func reloadWith(t *testing.T, a *Agent, s *shutdownStub, cfg *provider.Config) {
	t.Helper()
	s.config = cfg
	if err := a.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The launch set the behaviour from the lifecycle spored first loads, so that
// load costs no AWS call, and nor does one that finds the lifecycle unchanged.
func TestSyncShutdownBehaviorTrustsTheLaunchForItsLifecycle(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour})
	a.refreshConfigFromTags(context.Background())
	a.refreshConfigFromTags(context.Background())
	if s.factsCalls != 0 {
		t.Errorf("an unchanged lifecycle read the instance's settings %d times", s.factsCalls)
	}
	wantSets(t, s)
}

// `spored config set` changes a tag and asks the daemon to reload. A change
// that moves the lifecycle between one that stops and one that terminates
// moves the behaviour with it, both ways; one that does not move it sets
// nothing.
func TestSyncShutdownBehaviorFollowsALifecycleChange(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour})
	a.refreshConfigFromTags(context.Background()) // launched to terminate

	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})                              // config set on-complete stop
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "hibernate"})                         // still stops: nothing to set
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"})                         // config set on-complete terminate
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate", IdleTimeout: time.Hour}) // idle-timeout 1h: idle stops
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate", IdleTimeout: time.Hour, HibernateOnIdle: true})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"}) // idle-timeout 0
	wantSets(t, s, shutdownbehavior.Stop, shutdownbehavior.Terminate, shutdownbehavior.Stop, shutdownbehavior.Terminate)
	if !strings.Contains(logs.String(), "A shutdown from inside this instance now stops it (lifecycle: on-complete stop") {
		t.Errorf("the change is not logged with the lifecycle behind it:\n%s", logs)
	}
	if s.factsCalls == 0 {
		t.Error("the changes were decided without the instance's hibernation and Spot settings")
	}
}

// The other way round: launched to stop (the 1h idle default), and then told
// to terminate.
func TestSyncShutdownBehaviorFromAStopLaunch(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{IdleTimeout: time.Hour})
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{IdleTimeout: time.Hour, TerminateOnIdle: true})
	wantSets(t, s, shutdownbehavior.Terminate)
}

// An instance configured for hibernation keeps EC2's stop, whatever its tags
// change to.
func TestSyncShutdownBehaviorKeepsStopForHibernation(t *testing.T) {
	captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	s.facts.Hibernation = true
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"})
	wantSets(t, s)
	// And a launch configured for hibernation was set to stop, whatever its
	// first tags: a change to them that is still terminate-only sets stop.
	a, s = shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour})
	s.facts.Hibernation = true
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "terminate"})
	wantSets(t, s)
}

// EC2 refuses to change the attribute on a Spot instance, so spored never
// asks, and says why once.
func TestSyncShutdownBehaviorLeavesSpotAlone(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour})
	s.facts.Spot = true
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour})
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	wantSets(t, s)
	if n := strings.Count(logs.String(), "Spot instance: EC2 does not let its shutdown behaviour change"); n != 1 {
		t.Errorf("the Spot reason was logged %d times, want once:\n%s", n, logs)
	}
}

// A role without the grant (the spored baseline, #1706, or an older
// spored-instance-role) is refused. spored asks once per behaviour, says what
// a shutdown still does and gives the command, and asks again only when the
// lifecycle calls for another behaviour.
func TestSyncShutdownBehaviorRefusedAsksOncePerBehaviour(t *testing.T) {
	logs := captureShutdownLog(t)
	a, s := shutdownAgent(t, &provider.Config{TTL: 2 * time.Hour})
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

	// Back to a lifecycle that terminates, which is what the instance does:
	// nothing to set. Then the grant arrives (a later launch rewrote the role)
	// and stop is asked for again, and set.
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour})
	s.setErr = nil
	reloadWith(t, a, s, &provider.Config{TTL: 2 * time.Hour, OnComplete: "stop"})
	wantSets(t, s, shutdownbehavior.Stop, shutdownbehavior.Stop)
}

// Nothing is decided from a config that could not be read: its lifecycle is
// unknown, not unset. Nor when the instance's settings cannot be read, which
// is said once, and the change is looked at again on the next load.
func TestSyncShutdownBehaviorNeedsAKnownLifecycle(t *testing.T) {
	logs := captureShutdownLog(t)
	// An unreadable config's zero lifecycle (terminate) must not become the
	// launch's: the first one read (stop) is.
	a, s := shutdownAgent(t, &provider.Config{ConfigLoadError: "DescribeTags: denied"})
	a.refreshConfigFromTags(context.Background())
	reloadWith(t, a, s, &provider.Config{TTL: time.Hour, OnComplete: "stop"})
	if s.factsCalls != 0 || len(s.sets) != 0 {
		t.Errorf("an unreadable config was taken as a lifecycle: facts %d, sets %v", s.factsCalls, s.sets)
	}
	// Nor is one read in between taken as a change.
	reloadWith(t, a, s, &provider.Config{ConfigLoadError: "DescribeTags: denied"})
	reloadWith(t, a, s, &provider.Config{TTL: time.Hour, OnComplete: "stop"})
	if s.factsCalls != 0 || len(s.sets) != 0 {
		t.Errorf("an unreadable config in between was taken as a change: facts %d, sets %v", s.factsCalls, s.sets)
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

// A provider without the capability (local) has nothing to keep.
func TestSyncShutdownBehaviorWithoutTheCapability(t *testing.T) {
	a := newTestAgent(t, &provider.Config{TTL: time.Hour})
	a.syncShutdownBehavior(context.Background()) // must not panic or call anything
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
