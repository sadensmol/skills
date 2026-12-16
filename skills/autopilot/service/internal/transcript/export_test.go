package transcript

import (
	"context"
	"errors"
)

type OpenCodeCall = openCodeCall

type OpenCodeStoreMessage = openCodeStoreMessage

// OpenCodeSubagentCalls and OpenCodeNotices let the black-box tests read the recorded store through the reader.
func OpenCodeSubagentCalls(ctx context.Context, path, session string) (calls []OpenCodeCall, err error) {
	store, err := openOpenCodeStore(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, store.close()) }()
	return store.missionCalls(ctx, session, "subagent", invocationLimit)
}

func OpenCodeNotices(ctx context.Context, path, session string) (notices []OpenCodeStoreMessage, err error) {
	store, err := openOpenCodeStore(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, store.close()) }()
	return store.messages(ctx, session, "synthetic", 0, noticeLimit)
}

func (c openCodeCall) InputText(key string) (string, bool) {
	return c.inputText(key)
}
