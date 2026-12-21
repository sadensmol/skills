package usecase

import "context"

// IBroadcast sends a general run event of a project, named by its Slack channel, to the project's other channels.
// The Slack post stays the Slack copy; a nil IBroadcast means Slack only.
type IBroadcast interface {
	Broadcast(ctx context.Context, product, text string)
}
