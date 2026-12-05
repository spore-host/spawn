// Package stuckhint tells a user when an AWS call has been waiting long
// enough that something is probably wrong (#1699). A tester's `spawn list`
// sat silent against an account it could not reach until they pressed
// Ctrl-C, and nothing pointed them at `spawn doctor`.
//
// It is an aws.Config APIOptions entry (smithy middleware), so every client
// built from a config carrying it is covered, whatever command made the call.
// It changes nothing about the call: it starts a timer for each attempt at
// the end of the Finalize step, after the request is signed, so the
// credentials' retrieval (an SSO login, a credential_process asking for an
// MFA code) is not timed (#1699 final review), and prints one line, once
// per process, if the attempt is still running when the timer fires.
package stuckhint

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/smithy-go/middleware"
)

// DefaultAfter is how long an operation may run before the hint is printed.
// A single AWS API call returns in well under a second; one still running
// after 15 s is hanging on a network path, an endpoint, or credentials.
const DefaultAfter = 15 * time.Second

// middlewareID names the middleware on each client's stack.
const middlewareID = "spawn/stuckhint"

// DefaultAdvice is what the hint tells the user to do: run the command that
// checks credentials, network and endpoints.
const DefaultAdvice = "if this hangs, run 'spawn doctor'"

// DoctorAdvice is the hint's advice inside `spawn doctor` itself, which
// pointing at would be no help (#1699 review): what a hang there means.
const DoctorAdvice = "if this hangs, the network path to AWS, an endpoint setting (AWS_ENDPOINT_URL, a proxy) or the " +
	"credentials' source is the problem; press Ctrl-C and check them"

// Hint prints the stuck hint. The zero value is not ready: use New.
type Hint struct {
	after  time.Duration
	out    io.Writer
	once   sync.Once
	mu     sync.Mutex
	advice string
}

// New returns a Hint that writes to out once an operation has run for after.
func New(out io.Writer, after time.Duration) *Hint {
	return &Hint{out: out, after: after, advice: DefaultAdvice}
}

// SetAdvice replaces what the hint tells the user to do (DefaultAdvice):
// `spawn doctor` sets DoctorAdvice.
func (h *Hint) SetAdvice(advice string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.advice = advice
}

// Line is the hint for operation of service in region, with DefaultAdvice.
func Line(service, operation, region string) string {
	return lineWith(service, operation, region, DefaultAdvice)
}

func lineWith(service, operation, region, advice string) string {
	where := ""
	if region != "" {
		where = " in " + region
	}
	return fmt.Sprintf("still waiting on %s %s%s… %s", service, operation, where, advice)
}

// longRunning are the operations that last as long as the data they carry,
// by service ID and operation name (#1699 review): a long one is healthy,
// not stuck, so it gets no hint. S3's uploads stream a Body, and its copies
// and multipart completion take as long as the object; EBS's
// PutSnapshotBlock streams BlockData; Lambda's function and layer uploads
// carry a ZipFile.
var longRunning = map[string]map[string]bool{
	"S3": {"PutObject": true, "UploadPart": true, "UploadPartCopy": true, "CopyObject": true,
		"CompleteMultipartUpload": true, "WriteGetObjectResponse": true},
	"EBS":    {"PutSnapshotBlock": true},
	"Lambda": {"CreateFunction": true, "UpdateFunctionCode": true, "PublishLayerVersion": true},
}

// LongRunning reports whether operation of service (its SDK service ID, as
// "S3" or "EBS") lasts as long as the data it carries.
func LongRunning(service, operation string) bool { return longRunning[service][operation] }

// Middleware is an aws.Config APIOptions entry. It adds itself only once to
// a stack.
func (h *Hint) Middleware(stack *middleware.Stack) error {
	if _, ok := stack.Finalize.Get(middlewareID); ok {
		return nil
	}
	return stack.Finalize.Add(middleware.FinalizeMiddlewareFunc(middlewareID,
		func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
			service, op, region := awsmiddleware.GetServiceID(ctx), awsmiddleware.GetOperationName(ctx), awsmiddleware.GetRegion(ctx)
			// An upload lasts as long as its data, so a long one is
			// healthy, not stuck: no hint.
			if LongRunning(service, op) {
				return next.HandleFinalize(ctx, in)
			}
			timer := time.AfterFunc(h.after, func() { h.print(service, op, region) })
			defer timer.Stop()
			return next.HandleFinalize(ctx, in)
		}), middleware.After) // after signing, so the credentials' retrieval is not timed
}

// print writes the hint for the operation once for the life of h.
func (h *Hint) print(service, op, region string) {
	h.once.Do(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, _ = fmt.Fprintln(h.out, lineWith(service, op, region, h.advice))
	})
}
