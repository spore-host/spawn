//go:build e2e_tier0

package e2e

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
)

// ec2ClientTokens gives RunInstances the ClientToken idempotency EC2 has and
// Substrate does not (spawn#1667). Every Tier 0 request reaches Substrate
// through it.
//
// EC2 makes RunInstances idempotent on its ClientToken: a request repeating a
// token that has already launched gets that launch's response back and
// launches nothing. The SDK counts on it. It fills ClientToken in, once per
// call, when the caller leaves it empty (spawn's launches do), and its
// standard retryer re-sends the request, token included, after a connection
// error. Substrate ignores the token, so there the retry launches a second
// instance.
//
// Tier 0 hit that retry for real: a RunInstances answered 200, its response
// cut off mid-body ("use of closed network connection"), the SDK's attempt 2
// with the same invocation id and token, and a second instance with tags
// identical to the first, which is the one spawn recorded. The first is an
// instance EC2 would not have launched. Every sweep test that finds a row by
// its instance type then failed with "two instances of type c5.xlarge".
//
// The connection error is the client's own, and a race. A RunInstances body
// carries the user data (about 17 KB for a sweep row), more than net/http's
// 4 KB write buffer, so all of it is on the socket before the transport's
// write loop has finished with the request. Substrate can answer in that
// window. smithy-go then closes the request body, the write loop's last
// check for extra body bytes calls the closed body's WriteTo, which returns
// io.EOF, and the transport takes that for a write error and closes the
// connection under the response being read. It needs the write loop to stall
// for about one localhost round trip, which a busy 2-vCPU runner provides.
// Real EC2 is open to the same race, and there the ClientToken makes the
// retry harmless.
//
// So here a RunInstances whose token has already launched is answered with
// that launch's response, and one that reuses a token with different
// parameters is refused with IdempotentParameterMismatch, as EC2 does. A
// request that failed is not remembered: it launched nothing, so its retry is
// a new attempt. Requests other than RunInstances, and a RunInstances with no
// token, pass through untouched.
type ec2ClientTokens struct {
	next http.Handler

	mu   sync.Mutex
	runs map[string]*clientTokenRun
}

// clientTokenRun is what one ClientToken launched.
type clientTokenRun struct {
	// mu is held while the token's request runs, so a retry that arrives
	// before the attempt it repeats has finished waits for it.
	mu       sync.Mutex
	launched bool
	body     []byte // the request that launched, to compare a repeat against
	status   int
	header   http.Header
	response []byte
}

func newEC2ClientTokens(next http.Handler) *ec2ClientTokens {
	return &ec2ClientTokens{next: next, runs: map[string]*clientTokenRun{}}
}

func (h *ec2ClientTokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, body, ok := runInstancesClientToken(r)
	if !ok {
		h.next.ServeHTTP(w, r)
		return
	}

	h.mu.Lock()
	run := h.runs[token]
	if run == nil {
		run = &clientTokenRun{}
		h.runs[token] = run
	}
	h.mu.Unlock()

	run.mu.Lock()
	defer run.mu.Unlock()
	if run.launched {
		if !bytes.Equal(run.body, body) {
			writeIdempotentParameterMismatch(w, token)
			return
		}
		writeRecorded(w, run.status, run.header, run.response)
		return
	}

	rec := httptest.NewRecorder()
	h.next.ServeHTTP(rec, r)
	if rec.Code >= 200 && rec.Code < 300 {
		run.launched = true
		run.body = body
		run.status = rec.Code
		run.header = rec.Header().Clone()
		run.response = rec.Body.Bytes()
	}
	writeRecorded(w, rec.Code, rec.Header(), rec.Body.Bytes())
}

// runInstancesClientToken returns the ClientToken and body of an EC2
// RunInstances request carrying one, leaving r.Body readable again. ok is
// false for any other request.
func runInstancesClientToken(r *http.Request) (token string, body []byte, ok bool) {
	// EC2 speaks the query protocol: a form-encoded POST naming its Action.
	if r.Method != http.MethodPost || r.Body == nil ||
		!strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return "", nil, false
	}
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return "", nil, false
	}
	form, err := url.ParseQuery(string(body))
	if err != nil || form.Get("Action") != "RunInstances" {
		return "", nil, false
	}
	token = form.Get("ClientToken")
	return token, body, token != ""
}

func writeRecorded(w http.ResponseWriter, status int, header http.Header, body []byte) {
	for k, vs := range header {
		w.Header()[k] = append([]string(nil), vs...)
	}
	w.WriteHeader(status)
	// nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter -- test fixture: replays Substrate's own EC2 Query API XML to the SDK, not HTML served to a browser
	_, _ = w.Write(body)
}

// writeIdempotentParameterMismatch is EC2's refusal of a ClientToken reused
// with different parameters.
func writeIdempotentParameterMismatch(w http.ResponseWriter, token string) {
	w.Header().Set("Content-Type", "text/xml;charset=UTF-8")
	w.WriteHeader(http.StatusBadRequest)
	// nosemgrep: go.lang.security.audit.xss.no-fprintf-to-responsewriter.no-fprintf-to-responsewriter -- test fixture: an EC2 Query API XML error for the SDK, not HTML served to a browser; the token is escaped
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<Response><Errors><Error><Code>IdempotentParameterMismatch</Code><Message>client token %s was already used by a RunInstances request with different parameters</Message></Error></Errors><RequestID>idempotent-parameter-mismatch</RequestID></Response>`,
		html.EscapeString(token))
}
