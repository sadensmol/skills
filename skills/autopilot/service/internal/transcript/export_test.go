package transcript

import "context"

type OpenCodeCall = openCodeCall

type OpenCodeStoreMessage = openCodeStoreMessage

// OpenCodeSubagentCalls and OpenCodeNotices let the black-box tests read the recorded store through the reader.
func OpenCodeSubagentCalls(ctx context.Context, path, session string) ([]OpenCodeCall, error) {
	store, err := openOpenCodeStore(ctx, path)
	if err != nil {
		return nil, err
	}
	defer store.close()
	return store.missionCalls(ctx, session, "subagent")
}

func OpenCodeNotices(ctx context.Context, path, session string) ([]OpenCodeStoreMessage, error) {
	store, err := openOpenCodeStore(ctx, path)
	if err != nil {
		return nil, err
	}
	defer store.close()
	return store.messages(ctx, session, "synthetic", 0)
}

func (c openCodeCall) InputText(key string) (string, bool) {
	return c.inputText(key)
}
