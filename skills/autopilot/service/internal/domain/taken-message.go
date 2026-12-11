package domain

// TakenMessage is an owner's Slack message that is read now or waits for the control room. ThreadTS is empty for a
// top-level message.
type TakenMessage struct {
	ChannelID string
	TS        string
	ThreadTS  string
}
