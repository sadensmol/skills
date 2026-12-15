package domain

type TestAttemptState string

const (
	TestAttemptStarting TestAttemptState = "STARTING"
	TestAttemptReady TestAttemptState = "READY"
	TestAttemptFailed TestAttemptState = "FAILED"
	TestAttemptUserStopped TestAttemptState = "USER_STOPPED"
	TestAttemptExpired TestAttemptState = "EXPIRED"
)

type TestAttempt struct {
	Slot TestSlot
	State TestAttemptState
	Retried bool `json:",omitempty"`
}
