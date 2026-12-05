package stuckhint

import "github.com/aws/smithy-go/middleware"

type middlewareStack = middleware.Stack

func newStack() *middleware.Stack { return middleware.NewStack("test", nil) }
