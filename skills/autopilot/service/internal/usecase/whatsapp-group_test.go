package usecase_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type groupClient struct {
	listed   [][]domain.WhatsAppGroup
	listErr  error
	linkErr  error
	creates  int
	listCall int
}

func (c *groupClient) CreateGroup(context.Context, string) error {
	c.creates++
	return nil
}

func (c *groupClient) Groups(context.Context) ([]domain.WhatsAppGroup, error) {
	if c.listErr != nil {
		return nil, c.listErr
	}
	i := min(c.listCall, len(c.listed)-1)
	c.listCall++
	return c.listed[i], nil
}

func (c *groupClient) InviteLink(context.Context, string) (string, error) {
	if c.linkErr != nil {
		return "", c.linkErr
	}
	return "https://chat.whatsapp.com/LINK1", nil
}

func groupsOf(c *groupClient, sleep func(context.Context, time.Duration) error) *usecase.WhatsAppGroups {
	var r config.Registry
	r.Projects = []config.Project{{SlackChannel: "widgets"}}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	return usecase.NewWhatsAppGroups(usecase.WhatsAppGroupsData{Client: c, Registry: r, Sleep: sleep, Now: func() time.Time { return now }})
}

func noSleep(context.Context, time.Duration) error { return nil }

// A failed read after the create must be an error, never a group without an id or link.
func TestWhatsAppGroups_FailedListLinkOrStoppedWait_IsAnErrorWithNoGroup(t *testing.T) {
	newGroup := []domain.WhatsAppGroup{{ID: "G-new", Subject: "widgets"}}
	cases := map[string]struct {
		client *groupClient
		sleep  func(context.Context, time.Duration) error
		want   string
	}{
		"list fails": {client: &groupClient{listErr: errors.New("graph list is down")}, sleep: noSleep, want: "graph list is down"},
		"link fails": {client: &groupClient{listed: [][]domain.WhatsAppGroup{newGroup}, linkErr: errors.New("no invite link")}, sleep: noSleep, want: "no invite link"},
		"wait stops": {client: &groupClient{listed: [][]domain.WhatsAppGroup{nil}}, sleep: func(ctx context.Context, _ time.Duration) error { return context.Canceled }, want: `stopped waiting for WhatsApp group "widgets"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := groupsOf(tc.client, tc.sleep).Create(context.Background(), "widgets")

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if got != (usecase.CreatedGroup{}) {
				t.Errorf("group = %+v, want none", got)
			}
			if tc.client.creates != 1 {
				t.Errorf("creates = %d, want 1", tc.client.creates)
			}
		})
	}
}
