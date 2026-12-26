package tests

import (
	"net/http"
	"time"

	"github.com/sadensmol/autopilot/internal/repository"
)

// b1: a message stored before a failed keep made Meta's retry look like a known message, so it was never handed over.
func (s *WhatsAppTestSuite) TestWebhook_KeepFailsOnceThenMetaRetries_HandsTheMessageOverOnce() {
	_, err := s.DB.ExecContext(s.Ctx, `ALTER TABLE taken_message RENAME TO taken_message_off`)
	s.Require().NoError(err)
	msg := waText("wamid.B1", "Add a health endpoint")

	failed := s.deliver(msg)
	_, err = s.DB.ExecContext(s.Ctx, `ALTER TABLE taken_message_off RENAME TO taken_message`)
	s.Require().NoError(err)
	handedAfterFailure := len(s.handed())
	retried := s.deliver(msg)
	again := s.deliver(msg)

	s.Equal(http.StatusInternalServerError, failed, "Meta must send the message again")
	s.Zero(handedAfterFailure)
	s.Equal(http.StatusOK, retried)
	s.Equal(http.StatusOK, again)
	s.Len(s.handed(), 1, "the retry hands the message over once")
	kept, err := repository.NewIntakeRequest(s.DB).Kept(s.Ctx, time.Time{})
	s.Require().NoError(err)
	count := 0
	for _, k := range kept {
		if k.TS == "wamid.B1" {
			count++
		}
	}
	s.Equal(1, count, "the message is kept once for a restart: %+v", kept)
}
