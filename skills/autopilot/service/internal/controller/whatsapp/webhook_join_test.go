package controllerwhatsapp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	controllerwhatsapp "github.com/sadensmol/autopilot/internal/controller/whatsapp"
)

const (
	strangerUser = "US.99999999999999999999"
	otherGroup   = "G9"
)

type approval struct {
	GroupID, RequestID string
}

type recordedApprovals struct {
	mu       sync.Mutex
	approved []approval
}

func (r *recordedApprovals) ApproveJoinRequest(_ context.Context, groupID, requestID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.approved = append(r.approved, approval{GroupID: groupID, RequestID: requestID})
	return nil
}

func (r *recordedApprovals) Approved() []approval {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]approval(nil), r.approved...)
}

// joinWebhook is the webhook with an approver, so a test sees each approved join request.
func joinWebhook() (*webhook, *recordedApprovals) {
	w := &webhook{messages: &memoryMessages{}, kept: &keptMessages{}, intake: &takenRequests{}, notices: &toldNotices{}}
	joins := &recordedApprovals{}
	w.handler = controllerwhatsapp.NewHandler(context.Background(), controllerwhatsapp.HandlerData{
		AppSecret:         appSecret,
		VerifyToken:       verifyToken,
		PhoneNumberID:     phoneID,
		BusinessAccountID: accountID,
		OwnerUserID:       ownerUser,
		GroupIDs:          []string{group},
		Messages:          w.messages,
		Taken:             w.kept,
		Intake:            w.intake,
		Notices:           w.notices,
		Joins:             joins,
		Now:               func() time.Time { return handlerNow },
	})
	return w, joins
}

// joinChange is one group_participants_update change of the account and number, as Meta sends it.
type joinChange struct {
	entry, phone string
	groups       []map[string]any
}

func joinRequest(kind, groupID, requestID, userID string) map[string]any {
	return map[string]any{"group_id": groupID, "type": kind, "join_request_id": requestID, "user_id": userID,
		"timestamp": "1797724920"}
}

func joinBody(t *testing.T, changes ...joinChange) []byte {
	t.Helper()
	entries := make([]any, 0, len(changes))
	for _, c := range changes {
		entries = append(entries, map[string]any{"id": c.entry, "changes": []any{map[string]any{"field": "group_participants_update",
			"value": map[string]any{"messaging_product": "whatsapp", "metadata": map[string]any{"phone_number_id": c.phone},
				"groups": c.groups}}}})
	}
	raw, err := json.Marshal(map[string]any{"object": "whatsapp_business_account", "entry": entries})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// sec-join: a group needs approval for each join, so an approval of anyone but the owner leaks every run event.
func TestHandler_JoinRequests_OnlyTheOwnersRequestInAServedGroupIsApproved(t *testing.T) {
	w, joins := joinWebhook()
	raw := joinBody(t, joinChange{entry: accountID, phone: phoneID, groups: []map[string]any{
		joinRequest("group_join_request_created", group, "R-stranger", strangerUser),
		joinRequest("group_join_request_created", group, "R-owner", ownerUser),
		joinRequest("group_join_request_created", group, "R-nobody", ""),
		joinRequest("group_join_request_created", otherGroup, "R-owner-other-group", ownerUser),
		joinRequest("group_join_request_revoked", group, "R-owner-revoked", ownerUser),
	}})

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusOK {
		t.Fatalf("status = %d, want %d", code, http.StatusOK)
	}
	want := []approval{{GroupID: group, RequestID: "R-owner"}}
	if got := joins.Approved(); len(got) != 1 || got[0] != want[0] {
		t.Errorf("approved = %v, want only %v", got, want)
	}
}

func TestHandler_OwnersJoinRequestForAnotherAccountOrNumber_IsNotApproved(t *testing.T) {
	w, joins := joinWebhook()
	owner := []map[string]any{joinRequest("group_join_request_created", group, "R-owner", ownerUser)}
	raw := joinBody(t, joinChange{entry: "WABA-other", phone: phoneID, groups: owner},
		joinChange{entry: accountID, phone: "PHONE-other", groups: owner})

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusOK {
		t.Fatalf("status = %d, want %d", code, http.StatusOK)
	}
	if got := joins.Approved(); len(got) != 0 {
		t.Errorf("approved = %v, want none", got)
	}
}

func TestHandler_JoinRequestWithoutTheExactSignature_IsForbiddenAndApprovesNothing(t *testing.T) {
	w, joins := joinWebhook()
	raw := joinBody(t, joinChange{entry: accountID, phone: phoneID, groups: []map[string]any{
		joinRequest("group_join_request_created", group, "R-owner", ownerUser)}})

	code := w.post(raw, sign("another-secret", raw)) // pragma: allowlist secret

	if code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", code, http.StatusForbidden)
	}
	if got := joins.Approved(); len(got) != 0 {
		t.Errorf("approved = %v, want none", got)
	}
}

type failingApprovals struct{ recordedApprovals }

func (f *failingApprovals) ApproveJoinRequest(ctx context.Context, groupID, requestID string) error {
	_ = f.recordedApprovals.ApproveJoinRequest(ctx, groupID, requestID)
	return errors.New("graph is down")
}

// A service without an approver, or a refused approval, must still take the call: Meta retries a failed call for days.
func TestHandler_OwnersJoinRequestWithNoOrAFailingApprover_IsStillTakenWith200(t *testing.T) {
	raw := joinBody(t, joinChange{entry: accountID, phone: phoneID, groups: []map[string]any{
		joinRequest("group_join_request_created", group, "R-owner", ownerUser)}})
	failing := &failingApprovals{}
	for name, joins := range map[string]controllerwhatsapp.IJoinApprover{"no approver": nil, "failing approver": failing} {
		t.Run(name, func(t *testing.T) {
			w := newWebhook()
			w.handler = controllerwhatsapp.NewHandler(context.Background(), controllerwhatsapp.HandlerData{
				AppSecret: appSecret, VerifyToken: verifyToken, PhoneNumberID: phoneID, BusinessAccountID: accountID,
				OwnerUserID: ownerUser, GroupIDs: []string{group}, Messages: w.messages, Taken: w.kept, Intake: w.intake,
				Notices: w.notices, Joins: joins, Now: func() time.Time { return handlerNow }})

			if code := w.post(raw, sign(appSecret, raw)); code != http.StatusOK {
				t.Errorf("status = %d, want %d", code, http.StatusOK)
			}
		})
	}
	if got := failing.Approved(); len(got) != 1 || got[0] != (approval{GroupID: group, RequestID: "R-owner"}) {
		t.Errorf("failing approver was asked %v, want the owner's request once", got)
	}
}
