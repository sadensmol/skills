package socket

import (
	"context"
	"fmt"
)

// ITestReplies takes the control room's decision on a reply of a test thread.
type ITestReplies interface {
	AnswerTestReply(ctx context.Context, id int64, answer string) error
	FileTestBug(ctx context.Context, id int64, summary, why string) error
}

// NewTestAnswerHandler posts the answer to a question asked in a test thread.
func NewTestAnswerHandler(r ITestReplies) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.AnswerTestReply(ctx, req.ID, req.Text); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot answer: %v", err)}
		}
		return Response{}
	}
}

// NewTestBugHandler adds a reply of a test thread to the thread's bug issue: Text is its summary, Body the reason it is a bug.
func NewTestBugHandler(r ITestReplies) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.FileTestBug(ctx, req.ID, req.Text, req.Body); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot file the bug: %v", err)}
		}
		return Response{}
	}
}
