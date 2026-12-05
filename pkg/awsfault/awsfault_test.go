package awsfault

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// #1699: the classifier, on the errors the SDK returns for each kind of
// failure, wrapped as spawn wraps them.
func TestClassify(t *testing.T) {
	noEndpointEnv(t)
	// As the SDK returns them: every operation's error is an OperationError.
	op := func(err error) error {
		return fmt.Errorf("list: %w", &smithy.OperationError{ServiceID: "EC2", OperationName: "DescribeInstances", Err: err})
	}
	api := func(code string) error { return op(&smithy.GenericAPIError{Code: code, Message: "m"}) }
	cases := map[string]struct {
		err  error
		want Class
	}{
		"expired token":                    {api("ExpiredToken"), Credentials},
		"unknown key":                      {api("InvalidClientTokenId"), Credentials},
		"EC2 auth failure":                 {api("AuthFailure"), Credentials},
		"no credentials at all":            {op(errors.New("get identity: get credentials: failed to refresh cached credentials, no EC2 IMDS role found")), Credentials},
		"an expired SSO session":           {op(errors.New("refresh cached SSO token failed, unable to refresh SSO token")), Credentials},
		"access denied":                    {api("AccessDenied"), Permissions},
		"EC2 unauthorized":                 {api("UnauthorizedOperation"), Permissions},
		"a service's access denied":        {api("AccessDeniedException"), Permissions},
		"DNS error, a host outside AWS":    {op(&smithyhttp.RequestSendError{Err: &net.DNSError{Err: "no such host", Name: "ec2.internal.example"}}), Endpoint},
		"no endpoint":                      {op(errors.New("failed to resolve service endpoint, an AWS region is required")), Endpoint},
		"a request that never got through": {&smithyhttp.RequestSendError{Err: errors.New("dial tcp 10.0.0.1:443: i/o timeout")}, Network},
		"connection refused":               {op(&smithyhttp.RequestSendError{Err: syscall.ECONNREFUSED}), Network},
		"a timeout":                        {op(&net.OpError{Op: "dial", Err: errors.New("i/o timeout")}), Network},
		"the user pressed Ctrl-C":          {fmt.Errorf("list: %w", context.Canceled), None},
		"a capacity error":                 {api("InsufficientInstanceCapacity"), None},
		"a plain error":                    {errors.New("--ttl must be positive"), None},
		"nil":                              {nil, None},
		// #1699 review, finding 12: not an AWS call's, so doctor cannot
		// explain it.
		"a bare context deadline":                   {fmt.Errorf("wait: %w", context.DeadlineExceeded), None},
		"a webhook's connection refused":            {fmt.Errorf("notify: %w", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), None},
		"a DNS updater's DNS error":                 {fmt.Errorf("register: %w", &net.DNSError{Err: "no such host", Name: "dns.example.org"}), None},
		"an access-denied text outside an SDK call": {errors.New("AccessDenied by the proxy"), None},
	}
	for name, c := range cases {
		if got := Classify(c.err); got != c.want {
			t.Errorf("%s: Classify = %q, want %q", name, got, c.want)
		}
	}
}

func TestPointer(t *testing.T) {
	if Pointer(None) != "" {
		t.Error("an unclassed error got the pointer")
	}
	// #1699 final review, finding 3: the article fits the class.
	for c, phrase := range map[Class]string{Credentials: "a credentials problem", Permissions: "a permissions problem",
		Network: "a network problem", Endpoint: "an endpoint problem"} {
		if p := Pointer(c); !strings.Contains(p, "run 'spawn doctor'") || !strings.Contains(p, "This looks like "+phrase+" reaching AWS") {
			t.Errorf("Pointer(%s) = %q", c, p)
		}
	}
}

// noEndpointEnv clears the environment's AWS endpoint settings for t.
func noEndpointEnv(t *testing.T) {
	t.Helper()
	prevL, prevE := lookupEnv, environ
	lookupEnv = func(string) (string, bool) { return "", false }
	environ = func() []string { return nil }
	t.Cleanup(func() { lookupEnv, environ = prevL, prevE })
}

// #1699 final review, finding 4: a standard AWS host that does not resolve
// means the machine cannot reach DNS, so it is a network problem; it is an
// endpoint problem only with an endpoint configured, or a host outside AWS's
// domains.
func TestDNSErrorIsEndpointOnlyForACustomEndpoint(t *testing.T) {
	dns := func(host string) error {
		return &smithy.OperationError{ServiceID: "EC2", OperationName: "DescribeRegions",
			Err: &smithyhttp.RequestSendError{Err: &net.DNSError{Err: "no such host", Name: host}}}
	}
	noEndpointEnv(t)
	for host, want := range map[string]Class{
		"ec2.us-east-1.amazonaws.com":          Network,
		"sts.cn-north-1.amazonaws.com.cn":      Network,
		"EC2.US-EAST-1.AMAZONAWS.COM.":         Network,
		"ec2.us-east-1.api.aws":                Network,
		"localhost.localstack.cloud":           Endpoint,
		"vpce-1.ec2.us-east-1.vpce.internal.x": Endpoint,
	} {
		if got := Classify(dns(host)); got != want {
			t.Errorf("%s, no endpoint configured: %q, want %q", host, got, want)
		}
	}
	for _, env := range []map[string]string{{"AWS_ENDPOINT_URL": "http://localhost:4566"}, {"AWS_ENDPOINT_URL_EC2": "https://ec2.example"}} {
		lookupEnv = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
		environ = func() []string {
			var out []string
			for k, v := range env {
				out = append(out, k+"="+v)
			}
			return out
		}
		if got := Classify(dns("ec2.us-east-1.amazonaws.com")); got != Endpoint {
			t.Errorf("an endpoint configured (%v): %q, want endpoint", env, got)
		}
	}
}

// #1699 targeted check: context.DeadlineExceeded means the request
// context's own deadline passed, the caller's timeout, so it is not classed,
// whatever wraps it, a RequestSendError or a dial included. A network
// timeout of the network's own (os.ErrDeadlineExceeded, "i/o timeout")
// stays Network.
func TestDeadlineIsNotTheNetwork(t *testing.T) {
	op := func(err error) error {
		return &smithy.OperationError{ServiceID: "EC2", OperationName: "DescribeInstances", Err: err}
	}
	for name, err := range map[string]error{
		"inside an operation":     op(fmt.Errorf("wait: %w", context.DeadlineExceeded)),
		"in a RequestSendError":   op(&smithyhttp.RequestSendError{Err: context.DeadlineExceeded}),
		"in a dial":               op(&smithyhttp.RequestSendError{Err: &net.OpError{Op: "dial", Err: context.DeadlineExceeded}}),
		"in a credentials lookup": op(fmt.Errorf("failed to refresh cached credentials: %w", context.DeadlineExceeded)),
	} {
		if got := Classify(err); got != None {
			t.Errorf("the context's deadline %s: %q, want none", name, got)
		}
	}
	if got := Classify(op(&smithyhttp.RequestSendError{Err: &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}})); got != Network {
		t.Errorf("a read timeout of the network's own: %q, want network", got)
	}
}
