package awsfault

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"

	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// #1699: the classifier, on the errors the SDK returns for each kind of
// failure, wrapped as spawn wraps them.
func TestClassify(t *testing.T) {
	api := func(code string) error {
		return fmt.Errorf("operation error EC2: DescribeInstances, %w", &smithy.GenericAPIError{Code: code, Message: "m"})
	}
	cases := map[string]struct {
		err  error
		want Class
	}{
		"expired token":                    {api("ExpiredToken"), Credentials},
		"unknown key":                      {api("InvalidClientTokenId"), Credentials},
		"EC2 auth failure":                 {api("AuthFailure"), Credentials},
		"no credentials at all":            {errors.New("operation error STS: GetCallerIdentity, get identity: get credentials: failed to refresh cached credentials, no EC2 IMDS role found"), Credentials},
		"an expired SSO session":           {errors.New("refresh cached SSO token failed, unable to refresh SSO token"), Credentials},
		"access denied":                    {api("AccessDenied"), Permissions},
		"EC2 unauthorized":                 {api("UnauthorizedOperation"), Permissions},
		"a service's access denied":        {api("AccessDeniedException"), Permissions},
		"DNS error":                        {fmt.Errorf("send: %w", &net.DNSError{Err: "no such host", Name: "ec2.us-east-1.amazonaws.com"}), Endpoint},
		"no endpoint":                      {errors.New("failed to resolve service endpoint, an AWS region is required"), Endpoint},
		"a request that never got through": {&smithyhttp.RequestSendError{Err: errors.New("dial tcp 10.0.0.1:443: i/o timeout")}, Network},
		"connection refused":               {fmt.Errorf("x: %w", syscall.ECONNREFUSED), Network},
		"a timeout":                        {&net.OpError{Op: "dial", Err: errors.New("i/o timeout")}, Network},
		"the user pressed Ctrl-C":          {fmt.Errorf("list: %w", context.Canceled), None},
		"a capacity error":                 {api("InsufficientInstanceCapacity"), None},
		"a plain error":                    {errors.New("--ttl must be positive"), None},
		"nil":                              {nil, None},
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
	for _, c := range []Class{Credentials, Permissions, Network, Endpoint} {
		if p := Pointer(c); !strings.Contains(p, "run 'spawn doctor'") || !strings.Contains(p, string(c)) {
			t.Errorf("Pointer(%s) = %q", c, p)
		}
	}
}
