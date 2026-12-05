// Package awsfault classes an error by why AWS could not be reached or
// would not answer: the caller's credentials, its permissions, the network,
// or the endpoint (#1699). The CLI ends such an error with a pointer to
// `spawn doctor`, which checks all four. An error it cannot class is None:
// the pointer is for failures doctor can explain, not every error.
package awsfault

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"

	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// Class is what kind of failure an error is.
type Class string

// The classes.
const (
	None        Class = ""
	Credentials Class = "credentials"
	Permissions Class = "permissions"
	Network     Class = "network"
	Endpoint    Class = "endpoint"
)

// credentialCodes are AWS error codes for credentials AWS refused: expired,
// unknown, or badly signed.
var credentialCodes = map[string]bool{
	"ExpiredToken": true, "ExpiredTokenException": true, "InvalidClientTokenId": true,
	"UnrecognizedClientException": true, "SignatureDoesNotMatch": true, "InvalidAccessKeyId": true,
	"InvalidToken": true, "AuthFailure": true, "RequestExpired": true, "InvalidSignatureException": true,
	"IncompleteSignature": true, "MissingAuthenticationToken": true, "TokenRefreshRequired": true,
}

// permissionCodes are AWS error codes for a call the credentials may not make.
var permissionCodes = map[string]bool{
	"AccessDenied": true, "AccessDeniedException": true, "UnauthorizedOperation": true,
	"AuthorizationError": true, "UnauthorizedException": true, "Forbidden": true,
}

// credentialText is what the SDK's credential providers say when they find
// or refresh no credentials; they return plain wrapped errors, not API
// errors.
var credentialText = []string{
	"failed to refresh cached credentials", "failed to retrieve credentials", "no valid credential sources",
	"get credentials:", "refresh cached sso token failed", "the sso session", "token has expired",
	"no ec2 imds role found",
}

// endpointText is what the SDK says when it cannot find an endpoint to call.
var endpointText = []string{"failed to resolve service endpoint", "endpoint rule error", "resolve endpoint"}

// Classify is err's class, or None. Only an error from an AWS SDK call is
// classed: one wrapping a smithy OperationError (every SDK operation's) or a
// RequestSendError. A bare context deadline, or a network error from a
// connection that is not AWS's (a webhook, a DNS updater), is None: doctor
// cannot explain it.
func Classify(err error) Class {
	if err == nil {
		return None
	}
	var op *smithy.OperationError
	var sent *smithyhttp.RequestSendError
	if !errors.As(err, &op) && !errors.As(err, &sent) {
		return None
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		code := api.ErrorCode()
		switch {
		case credentialCodes[code]:
			return Credentials
		case permissionCodes[code], strings.Contains(code, "AccessDenied"):
			return Permissions
		}
	}
	// The request context's own deadline passed: the caller's timeout, not
	// the credentials, the network or an endpoint, whatever wraps it (a
	// RequestSendError included; #1699 targeted check). A dial or read
	// timeout of the network's own is os.ErrDeadlineExceeded ("i/o
	// timeout"), not this, and stays Network.
	if errors.Is(err, context.DeadlineExceeded) {
		return None
	}
	lower := strings.ToLower(err.Error())
	for _, s := range credentialText {
		if strings.Contains(lower, s) {
			return Credentials
		}
	}
	for _, s := range endpointText {
		if strings.Contains(lower, s) {
			return Endpoint
		}
	}
	// A name that does not resolve is an endpoint problem only when the
	// endpoint is not AWS's own (one configured, or a host outside AWS's
	// domains): a standard AWS host that does not resolve means the machine
	// cannot reach DNS, a network problem (#1699 final review).
	var dns *net.DNSError
	if errors.As(err, &dns) {
		if customEndpoint() || !awsHost(dns.Name) {
			return Endpoint
		}
		return Network
	}
	var netErr net.Error
	var send *smithyhttp.RequestSendError
	switch {
	case errors.Is(err, context.Canceled) && !errors.As(err, &send):
		return None // the user stopped it
	case errors.As(err, &netErr), errors.As(err, &send),
		errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EHOSTUNREACH),
		errors.Is(err, syscall.ENETUNREACH):
		return Network
	}
	return None
}

// Pointer is the sentence an error of class c ends with: what it looks like,
// and that `spawn doctor` checks it. "" for None.
func Pointer(c Class) string {
	if c == None {
		return ""
	}
	article := "a "
	if c == Endpoint {
		article = "an "
	}
	return "This looks like " + article + string(c) + " problem reaching AWS: run 'spawn doctor' to check your credentials, region, permissions and network."
}

// lookupEnv is os.LookupEnv; a seam for tests.
var lookupEnv = os.LookupEnv

// environ is os.Environ; a seam for tests.
var environ = os.Environ

// customEndpoint reports whether an AWS endpoint is configured in the
// environment (AWS_ENDPOINT_URL, or a service's AWS_ENDPOINT_URL_<SERVICE>).
func customEndpoint() bool {
	if v, ok := lookupEnv("AWS_ENDPOINT_URL"); ok && v != "" {
		return true
	}
	for _, kv := range environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AWS_ENDPOINT_URL_") && v != "" {
			return true
		}
	}
	return false
}

// awsDomains are the DNS suffixes of AWS's own service endpoints, in every
// partition.
var awsDomains = []string{".amazonaws.com", ".amazonaws.com.cn", ".api.aws", ".c2s.ic.gov", ".sc2s.sgov.gov", ".cloud.adc-e.uk", ".csp.hci.ic.gov"}

// awsHost reports whether host is an AWS service endpoint's.
func awsHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, d := range awsDomains {
		if strings.HasSuffix(host, d) {
			return true
		}
	}
	return false
}
