package usecase

import (
	"context"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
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

func (g *WhatsAppGroups) Create(ctx context.Context, project string) (CreatedGroup, error) {
	return CreatedGroup{}, nil
}
