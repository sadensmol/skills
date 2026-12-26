package controllerwhatsapp_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	controllerwhatsapp "github.com/sadensmol/autopilot/internal/controller/whatsapp"
	"github.com/sadensmol/autopilot/internal/domain"
)

// keepingMessages takes a message and keeps it in one write, as the repository does; failOnce fails the first take of
// these message ids.
type keepingMessages struct {
	memoryMessages
	mu       sync.Mutex
	failOnce map[string]bool
}

func (k *keepingMessages) SaveAndKeep(ctx context.Context, m domain.ChannelMessage) (bool, error) {
	k.mu.Lock()
	fail := k.failOnce[m.TS]
	delete(k.failOnce, m.TS)
	k.mu.Unlock()
	if fail {
		return false, errors.New("the store is busy")
	}
	return k.memoryMessages.Save(ctx, m)
}

func (k *keepingMessages) Save(ctx context.Context, m domain.ChannelMessage) (bool, error) {
	return k.SaveAndKeep(ctx, m)
}

// b1: the 500 of a later item made Meta resend the batch, and the earlier item, stored already, was never handed over.
func TestHandler_BatchWhoseLaterItemFails_HandsTheEarlierItemOverOnce(t *testing.T) {
	w := newWebhook()
	store := &keepingMessages{failOnce: map[string]bool{"wamid.bad": true}}
	w.handler = controllerwhatsapp.NewHandler(context.Background(), controllerwhatsapp.HandlerData{
		AppSecret: appSecret, VerifyToken: verifyToken, PhoneNumberID: phoneID, BusinessAccountID: accountID,
		OwnerUserID: ownerUser, GroupIDs: []string{group}, Messages: store, Taken: w.kept, Intake: w.intake,
		Notices: w.notices, Now: func() time.Time { return handlerNow }})
	raw := body(t, ownChange(text(group, ownerUser, "wamid.good", "first"), text(group, ownerUser, "wamid.bad", "second")))

	failed := w.post(raw, sign(appSecret, raw))
	tookAfterFailure := w.intake.Took()
	retried := w.post(raw, sign(appSecret, raw))

	if failed != http.StatusInternalServerError {
		t.Errorf("first call: status %d, want %d so Meta sends the batch again", failed, http.StatusInternalServerError)
	}
	if len(tookAfterFailure) != 1 || tookAfterFailure[0].TS != "wamid.good" {
		t.Errorf("handed over after the failed call = %+v, want only wamid.good", tookAfterFailure)
	}
	if retried != http.StatusOK {
		t.Errorf("retry: status %d, want %d", retried, http.StatusOK)
	}
	counts := map[string]int{}
	for _, m := range w.intake.Took() {
		counts[m.TS]++
	}
	if counts["wamid.good"] != 1 || counts["wamid.bad"] != 1 || len(counts) != 2 {
		t.Errorf("handed over per message = %v, want each of wamid.good and wamid.bad once", counts)
	}
}
