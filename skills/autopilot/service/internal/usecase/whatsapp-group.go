package usecase

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	// groupPoll is the pause between two reads of the group list while a new group is made.
	groupPoll = 10 * time.Second
	// groupWait is how long the new group may take to show in the list.
	groupWait = 2 * time.Minute
)

// IWhatsAppGroups is the part of the WhatsApp client that creates a group.
type IWhatsAppGroups interface {
	CreateGroup(ctx context.Context, subject string) error
	Groups(ctx context.Context) ([]domain.WhatsAppGroup, error)
	InviteLink(ctx context.Context, groupID string) (string, error)
}

type WhatsAppGroupsData struct {
	Client   IWhatsAppGroups
	Registry config.Registry
	// Sleep pauses between two polls of the group list; it returns the context's error when the context ends.
	Sleep func(ctx context.Context, d time.Duration) error
	Now   func() time.Time
}

// CreatedGroup is the WhatsApp group made for a project, named by the project.
type CreatedGroup struct {
	Subject    string
	ID         string
	InviteLink string
}

// WhatsAppGroups creates the WhatsApp group of a project through the official API: the owner's `whatsapp-group` command.
type WhatsAppGroups struct {
	d WhatsAppGroupsData
}

func NewWhatsAppGroups(d WhatsAppGroupsData) *WhatsAppGroups {
	return &WhatsAppGroups{d: d}
}

// Create makes the group, named by the project, and waits until the group list shows it: the API does not answer with
// its id. Two groups with the name are an error that names both, so the owner picks one.
func (g *WhatsAppGroups) Create(ctx context.Context, project string) (CreatedGroup, error) {
	p, ok := g.d.Registry.Project(strings.TrimPrefix(project, "#"))
	if !ok {
		return CreatedGroup{}, fmt.Errorf("project %s is not in the registry", project)
	}
	subject := p.SlackChannel
	if err := g.d.Client.CreateGroup(ctx, subject); err != nil {
		return CreatedGroup{}, err
	}
	start := g.d.Now()
	for {
		groups, err := g.d.Client.Groups(ctx)
		if err != nil {
			return CreatedGroup{}, err
		}
		var ids []string
		for _, group := range groups {
			if group.Subject == subject {
				ids = append(ids, group.ID)
			}
		}
		switch {
		case len(ids) == 1:
			link, err := g.d.Client.InviteLink(ctx, ids[0])
			if err != nil {
				return CreatedGroup{}, err
			}
			return CreatedGroup{Subject: subject, ID: ids[0], InviteLink: link}, nil
		case len(ids) > 1:
			return CreatedGroup{}, fmt.Errorf("WhatsApp has %d groups named %q: %s; put the right one in projects/%s.json as whatsapp.group_id",
				len(ids), subject, strings.Join(ids, ", "), subject)
		}
		if g.d.Now().Sub(start) >= groupWait {
			return CreatedGroup{}, fmt.Errorf("WhatsApp group %q was asked for, but it is not in the group list after %s", subject, groupWait)
		}
		if err := g.d.Sleep(ctx, groupPoll); err != nil {
			return CreatedGroup{}, fmt.Errorf("stopped waiting for WhatsApp group %q: %w", subject, err)
		}
	}
}
