// Package stuckhint tells a user when an AWS call has been waiting long
// enough that something is probably wrong (#1699). A tester's `spawn list`
// sat silent against an account it could not reach until they pressed
// Ctrl-C, and nothing pointed them at `spawn doctor`.
//
// It is an aws.Config APIOptions entry (smithy middleware), so every client
// built from a config carrying it is covered, whatever command made the call.
// It changes nothing about the call: it starts a timer when the operation
// begins (before the retry loop, so retries count), and prints one line, once
// per process, if the operation is still running when the timer fires.
package stuckhint

import (
	"context"
	"fmt"
	"io"
	"reflect"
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

// Hint prints the stuck hint. The zero value is not ready: use New.
type Hint struct {
	after time.Duration
	out   io.Writer
	once  sync.Once
	mu    sync.Mutex
}

// New returns a Hint that writes to out once an operation has run for after.
func New(out io.Writer, after time.Duration) *Hint {
	return &Hint{out: out, after: after}
}

// Line is the hint for operation of service in region.
func Line(service, operation, region string) string {
	where := ""
	if region != "" {
		where = " in " + region
	}
	return fmt.Sprintf("still waiting on %s %s%s… if this hangs, run 'spawn doctor'", service, operation, where)
}

// Middleware is an aws.Config APIOptions entry. It adds itself only once to
// a stack.
func (h *Hint) Middleware(stack *middleware.Stack) error {
	if _, ok := stack.Initialize.Get(middlewareID); ok {
		return nil
	}
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc(middlewareID,
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			// An upload (S3 PutObject, UploadPart) streams its body while
			// the call runs, so a long one is healthy, not stuck: no hint.
			if StreamsBody(in.Parameters) {
				return next.HandleInitialize(ctx, in)
			}
			service, op, region := awsmiddleware.GetServiceID(ctx), awsmiddleware.GetOperationName(ctx), awsmiddleware.GetRegion(ctx)
			timer := time.AfterFunc(h.after, func() { h.print(Line(service, op, region)) })
			defer timer.Stop()
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
}

// readerType is io.Reader's type, for StreamsBody.
var readerType = reflect.TypeOf((*io.Reader)(nil)).Elem()

// StreamsBody reports whether params, an SDK operation's input, carries a
// streaming body: a non-nil io.Reader field named Body (S3 PutObject,
// UploadPart, and their like in other services). Such a call takes as long
// as its upload.
func StreamsBody(params any) bool {
	v := reflect.ValueOf(params)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}
	f := v.FieldByName("Body")
	return f.IsValid() && f.Type().Implements(readerType) && !f.IsNil()
}

// print writes line once for the life of h.
func (h *Hint) print(line string) {
	h.once.Do(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, _ = fmt.Fprintln(h.out, line)
	})
}
