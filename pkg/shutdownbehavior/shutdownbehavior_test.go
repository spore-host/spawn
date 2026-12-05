package shutdownbehavior

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// declaredActions discovers every Action constant declared in this package's
// source, with its value, rather than trusting a list kept beside them.
func declaredActions(t *testing.T) map[string]Action {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[string]Action{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Action" {
					continue
				}
				for i, name := range vs.Names {
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatalf("Action constant %s is not a string literal; teach this test its form", name.Name)
					}
					v, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					out[name.Name] = Action(v)
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("found no Action constants: the discovery is broken, not the package empty")
	}
	return out
}

// TestEveryActionIsClassified is the exhaustiveness gate: an Action constant
// added to this package and not given a case in classify fails here, instead of
// being treated as an unknown action (stop) in silence.
func TestEveryActionIsClassified(t *testing.T) {
	for name, a := range declaredActions(t) {
		if !Known(a) {
			t.Errorf("%s (%q) has no case in classify: decide whether it stops the instance", name, a)
		}
	}
}

// The classification itself, written from the package doc's table (#1695): a
// stop or hibernate action keeps EC2's stop; terminate, exit and an unarmed
// trigger do not.
func TestClassify(t *testing.T) {
	for _, c := range []struct {
		a     Action
		stops bool
	}{
		{ActionNone, false}, {ActionTerminate, false}, {ActionExit, false},
		{ActionStop, true}, {ActionHibernate, true},
	} {
		stops, known := classify(c.a)
		if !known || stops != c.stops {
			t.Errorf("classify(%q) = %t, %t; want %t, true", c.a, stops, known, c.stops)
		}
	}
	// An action nobody taught this build keeps EC2's default rather than
	// terminating on a guess.
	if stops, known := classify("snapshot-and-go"); !stops || known {
		t.Errorf("an unknown action classifies as stops=%t known=%t, want true, false", stops, known)
	}
}

func TestParseAction(t *testing.T) {
	for in, want := range map[string]Action{
		"": ActionNone, "terminate": ActionTerminate, " Stop ": ActionStop, "HIBERNATE": ActionHibernate, "exit": ActionExit,
		"reboot": "reboot",
	} {
		if got := ParseAction(in); got != want {
			t.Errorf("ParseAction(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIdleAction(t *testing.T) {
	for _, c := range []struct {
		armed, terminate, hibernate bool
		want                        Action
	}{
		{false, true, true, ActionNone},
		{true, false, false, ActionStop},
		{true, false, true, ActionHibernate},
		// terminate-on-idle wins over hibernate, as in spored.
		{true, true, true, ActionTerminate},
		{true, true, false, ActionTerminate},
	} {
		if got := IdleAction(c.armed, c.terminate, c.hibernate); got != c.want {
			t.Errorf("IdleAction(%t, %t, %t) = %q, want %q", c.armed, c.terminate, c.hibernate, got, c.want)
		}
	}
}

// Every row of the package doc's table.
func TestLifecycleBehavior(t *testing.T) {
	for _, c := range []struct {
		name string
		l    Lifecycle
		want Behavior
	}{
		{"--on-complete terminate", Lifecycle{OnComplete: ActionTerminate}, Terminate},
		{"idle terminate (service, pools, burst)", Lifecycle{Idle: ActionTerminate}, Terminate},
		{"a --ttl alone, --no-timeout", Lifecycle{}, Terminate},
		{"on-complete terminate with idle terminate", Lifecycle{OnComplete: ActionTerminate, Idle: ActionTerminate}, Terminate},
		{"on-complete exit", Lifecycle{OnComplete: ActionExit}, Terminate},
		{"idle stop (the 1h default)", Lifecycle{Idle: ActionStop}, Stop},
		{"idle hibernate", Lifecycle{Idle: ActionHibernate, Hibernate: true}, Stop},
		{"--on-complete stop", Lifecycle{OnComplete: ActionStop}, Stop},
		{"--on-complete hibernate", Lifecycle{OnComplete: ActionHibernate, Hibernate: true}, Stop},
		{"--on-complete terminate with idle stop", Lifecycle{OnComplete: ActionTerminate, Idle: ActionStop}, Stop},
		{"--hibernate alone", Lifecycle{Hibernate: true}, Stop},
		{"--hibernate with on-complete terminate", Lifecycle{OnComplete: ActionTerminate, Hibernate: true}, Stop},
		{"an unknown on-complete action", Lifecycle{OnComplete: "snapshot"}, Stop},
	} {
		if got := c.l.Behavior(); got != c.want {
			t.Errorf("%s: Behavior() = %q, want %q", c.name, got, c.want)
		}
		if got := c.l.Stops(); got != (c.want == Stop) {
			t.Errorf("%s: Stops() = %t, want %t", c.name, got, c.want == Stop)
		}
	}
}

// FromTags reads a lifecycle as spored reads its tags: an idle timeout is
// armed when it parses to more than zero (day units included, #990), and the
// switches only when "true".
func TestFromTags(t *testing.T) {
	for _, c := range []struct {
		name string
		tags map[string]string
		want Lifecycle
	}{
		{"none", nil, Lifecycle{}},
		{"on-complete terminate", map[string]string{onCompleteTag: "terminate"}, Lifecycle{OnComplete: ActionTerminate}},
		{"on-complete, any case", map[string]string{onCompleteTag: "Stop"}, Lifecycle{OnComplete: ActionStop}},
		{"idle stop", map[string]string{idleTimeoutTag: "1h"}, Lifecycle{Idle: ActionStop}},
		{"idle in days", map[string]string{idleTimeoutTag: "1d"}, Lifecycle{Idle: ActionStop}},
		{"idle disabled", map[string]string{idleTimeoutTag: "0", terminateOnIdleTag: "true"}, Lifecycle{}},
		{"idle unparseable", map[string]string{idleTimeoutTag: "soon"}, Lifecycle{}},
		{"idle terminate", map[string]string{idleTimeoutTag: "30m", terminateOnIdleTag: "true"}, Lifecycle{Idle: ActionTerminate}},
		{"idle hibernate", map[string]string{idleTimeoutTag: "30m", hibernateOnIdleTag: "true"}, Lifecycle{Idle: ActionHibernate}},
		{"a switch that is not true", map[string]string{idleTimeoutTag: "30m", terminateOnIdleTag: "yes"}, Lifecycle{Idle: ActionStop}},
	} {
		if got := FromTags(c.tags); got != c.want {
			t.Errorf("%s: FromTags = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestLifecycleString(t *testing.T) {
	got := Lifecycle{OnComplete: ActionStop, Hibernate: true}.String()
	if want := "on-complete stop, idle none, hibernation true"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}
