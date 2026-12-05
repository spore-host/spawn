package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	smithy "github.com/aws/smithy-go"

	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/progress"
	"github.com/spore-host/spawn/pkg/stuckhint"
)

// lockedBuffer is a bytes.Buffer the hint's timer goroutine may write.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// #1699 acceptance: `spawn list` against a blackholed endpoint (one that
// accepts the connection and never answers) prints the stuck hint, naming
// the call and pointing at spawn doctor. Through the same CLI API options
// Execute installs, with the threshold shortened.
func TestListAgainstABlackholedEndpointPrintsTheStuckHint(t *testing.T) {
	dir := isolateAWSEnv(t)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("HOME", dir)

	var hint lockedBuffer
	spawnconfig.SetCLIAPIOptions(stuckhint.New(&hint, 100*time.Millisecond).Middleware)
	t.Cleanup(func() { spawnconfig.SetCLIAPIOptions() })
	prevRegion, prevRegions := listRegion, listRegions
	listRegion, listRegions = "", nil
	t.Cleanup(func() { listRegion, listRegions = prevRegion, prevRegions })

	done := make(chan error, 1)
	go func() { done <- runList(listCmd, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(hint.String(), "still waiting on") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	close(release)
	<-done
	got := hint.String()
	for _, want := range []string{"still waiting on EC2 DescribeRegions in us-east-1", "if this hangs, run 'spawn doctor'"} {
		if !strings.Contains(got, want) {
			t.Errorf("stuck hint %q does not say %q", got, want)
		}
	}
}

// #1699: a credential, permission, network or endpoint failure ends with the
// pointer to spawn doctor; any other error, or one that already names
// doctor, does not.
func TestCommandErrorsPointAtDoctor(t *testing.T) {
	op := func(err error) error {
		return &smithy.OperationError{ServiceID: "EC2", OperationName: "DescribeInstances", Err: err}
	}
	denied := fmt.Errorf("list instances: %w", op(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "no"}))
	cases := []struct {
		err  error
		want bool
	}{
		{denied, true},
		{fmt.Errorf("x: %w", op(&smithy.GenericAPIError{Code: "ExpiredToken", Message: "expired"})), true},
		{op(errors.New("get credentials: failed to refresh cached credentials, no EC2 IMDS role found")), true},
		{errors.New("--ttl must be positive"), false},
		{fmt.Errorf("x: %w (run spawn doctor)", op(&smithy.GenericAPIError{Code: "AccessDenied"})), false},
	}
	for _, c := range cases {
		var out bytes.Buffer
		printCommandError(&out, c.err)
		if got := strings.Contains(out.String(), "run 'spawn doctor'"); got != c.want {
			t.Errorf("printCommandError(%v) = %q, pointer %v, want %v", c.err, out.String(), got, c.want)
		}
		if !strings.HasPrefix(out.String(), c.err.Error()) {
			t.Errorf("the error itself is no longer printed first: %q", out.String())
		}
	}
}

// Execute installs the hint on every AWS config the CLI builds: a call to
// spawnconfig.SetCLIAPIOptions passing stuckHints.Middleware, inside
// Execute's body, and stuckHints is stuckhint.New(os.Stderr,
// stuckhint.DefaultAfter). Matched on the AST, not the text (#1699 final
// review, CLAUDE.md gate rule 3).
func TestExecuteInstallsTheStuckHint(t *testing.T) {
	f := parseCmdFile(t, "root.go")
	installed := false
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "Execute" && fd.Recv == nil {
			installed = callsWithArg(fd.Body, "spawnconfig", "SetCLIAPIOptions", "stuckHints", "Middleware")
		}
	}
	if !installed {
		t.Error("Execute does not pass stuckHints.Middleware to spawnconfig.SetCLIAPIOptions")
	}
	var init ast.Expr
	for _, d := range f.Decls {
		if gd, ok := d.(*ast.GenDecl); ok {
			for _, sp := range gd.Specs {
				if vs, ok := sp.(*ast.ValueSpec); ok && len(vs.Names) == 1 && vs.Names[0].Name == "stuckHints" && len(vs.Values) == 1 {
					init = vs.Values[0]
				}
			}
		}
	}
	call, ok := init.(*ast.CallExpr)
	if !ok || !isSelector(call.Fun, "stuckhint", "New") || len(call.Args) != 2 ||
		!isSelector(call.Args[0], "os", "Stderr") || !isSelector(call.Args[1], "stuckhint", "DefaultAfter") || stuckhint.DefaultAfter != 15*time.Second {
		t.Error("stuckHints is not stuckhint.New(os.Stderr, stuckhint.DefaultAfter) at 15 s")
	}
}

// #1699 review, finding 11: an error a progress line already printed in full
// prints nothing more, but still ends with the pointer when it is an AWS
// credential, permission, network or endpoint failure.
func TestAPrintedErrorStillPointsAtDoctor(t *testing.T) {
	err := &smithy.OperationError{ServiceID: "IAM", OperationName: "GetRole", Err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "no"}}
	prog := progress.NewProgress()
	prog.SetErrorOutput(io.Discard)
	prog.Start("Setting up IAM role")
	prog.Error("Setting up IAM role", err)
	var out bytes.Buffer
	printCommandError(&out, err)
	if got := out.String(); strings.Contains(got, "GetRole") || !strings.Contains(got, "run 'spawn doctor'") {
		t.Errorf("printed %q, want only the pointer", got)
	}
}

// #1699 third review, finding 16: inside `spawn doctor` the stuck hint does
// not point at spawn doctor: doctorCmd's RunE calls
// stuckHints.SetAdvice(stuckhint.DoctorAdvice). Matched on the AST (#1699
// final review).
func TestDoctorRewordsTheStuckHint(t *testing.T) {
	f := parseCmdFile(t, "doctor.go")
	var runE *ast.FuncLit
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "doctorCmd" || len(vs.Values) != 1 {
			return true
		}
		if u, ok := vs.Values[0].(*ast.UnaryExpr); ok {
			if cl, ok := u.X.(*ast.CompositeLit); ok {
				for _, e := range cl.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "RunE" {
							runE, _ = kv.Value.(*ast.FuncLit)
						}
					}
				}
			}
		}
		return false
	})
	if runE == nil {
		t.Fatal("doctorCmd has no RunE func literal; the gate lost its target")
	}
	if !callsWithArg(runE.Body, "stuckHints", "SetAdvice", "stuckhint", "DoctorAdvice") {
		t.Error("spawn doctor's RunE does not call stuckHints.SetAdvice(stuckhint.DoctorAdvice)")
	}
	if strings.Contains(stuckhint.DoctorAdvice, "spawn doctor") {
		t.Errorf("the doctor advice %q points at spawn doctor", stuckhint.DoctorAdvice)
	}
}

// parseCmdFile parses one of this package's files.
func parseCmdFile(t *testing.T, name string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// isSelector reports whether e is pkg.name.
func isSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkg
}

// callsWithArg reports whether body calls fnPkg.fn with an argument
// argPkg.arg.
func callsWithArg(body ast.Node, fnPkg, fn, argPkg, arg string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isSelector(call.Fun, fnPkg, fn) {
			return true
		}
		for _, a := range call.Args {
			found = found || isSelector(a, argPkg, arg)
		}
		return true
	})
	return found
}
