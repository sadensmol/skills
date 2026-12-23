package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/usecase"
)

// IWhatsAppGroups creates the WhatsApp group of a project.
type IWhatsAppGroups interface {
	Create(ctx context.Context, project string) (usecase.CreatedGroup, error)
}

// NewWhatsAppGroupHandler creates the WhatsApp group of project Key and prints its name, id and invite link, with the
// registry line that serves it. A nil groups means the service has no whatsapp settings.
func NewWhatsAppGroupHandler(groups IWhatsAppGroups) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if groups == nil {
			return Response{Code: CodeError, Error: "cannot create a WhatsApp group: the service settings have no whatsapp block"}
		}
		g, err := groups.Create(ctx, req.Key)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot create the WhatsApp group of %s: %v", req.Key, err)}
		}
		return Response{Output: fmt.Sprintf("group\t%s\nid\t%s\ninvite\t%s\nadd to projects/%s.json: \"whatsapp\": {\"group_id\": %q}\nthen restart the service and join the group with the invite link: the service approves only the owner's join request\n",
			g.Subject, g.ID, g.InviteLink, g.Subject, g.ID)}
	}
}
