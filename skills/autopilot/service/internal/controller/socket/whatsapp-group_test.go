package socket_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type fakeGroups struct {
	group usecase.CreatedGroup
	err   error
	asked []string
}

func (f *fakeGroups) Create(_ context.Context, project string) (usecase.CreatedGroup, error) {
	f.asked = append(f.asked, project)
	return f.group, f.err
}

// The command output is the only place the owner reads the group id for the project file.
func TestWhatsAppGroupHandler_PrintsTheIDInviteAndTheProjectFileLine(t *testing.T) {
	groups := &fakeGroups{group: usecase.CreatedGroup{Subject: "widgets", ID: "G-new", InviteLink: "https://chat.whatsapp.com/LINK1"}}

	resp := socket.NewWhatsAppGroupHandler(groups)(context.Background(), socket.Request{Key: "widgets"})

	if resp.Code != 0 || resp.Error != "" {
		t.Fatalf("response = %+v, want success", resp)
	}
	for _, part := range []string{"id\tG-new", "invite\thttps://chat.whatsapp.com/LINK1", `projects/widgets.json: "whatsapp": {"group_id": "G-new"}`,
		"approves only the owner's join request"} {
		if !strings.Contains(resp.Output, part) {
			t.Errorf("output %q has no %q", resp.Output, part)
		}
	}
	if len(groups.asked) != 1 || groups.asked[0] != "widgets" {
		t.Errorf("created groups for %v, want [widgets]", groups.asked)
	}
}

func TestWhatsAppGroupHandler_RefusedCreateOrNoWhatsAppSettings_IsAnError(t *testing.T) {
	for name, tc := range map[string]struct {
		groups socket.IWhatsAppGroups
		want   string
	}{
		"refused create": {groups: &fakeGroups{err: errors.New("two groups named widgets")},
			want: "cannot create the WhatsApp group of widgets: two groups named widgets"},
		"no whatsapp block": {groups: nil, want: "the service settings have no whatsapp block"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := socket.NewWhatsAppGroupHandler(tc.groups)(context.Background(), socket.Request{Key: "widgets"})

			if resp.Code != socket.CodeError || !strings.Contains(resp.Error, tc.want) || resp.Output != "" {
				t.Errorf("response = %+v, want code %d and %q", resp, socket.CodeError, tc.want)
			}
		})
	}
}
