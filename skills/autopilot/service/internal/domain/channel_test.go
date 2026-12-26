package domain_test

import (
	"testing"

	"github.com/sadensmol/autopilot/internal/domain"
)

// A Slack channel id must never read as a WhatsApp group: a send would go to the wrong transport.
func TestChannelID_KindAndGroupOfSlackAndWhatsAppIDs(t *testing.T) {
	cases := map[string]struct {
		id    domain.ChannelID
		kind  domain.ChannelKind
		group string
	}{
		"slack":              {id: "CWIDGETS", kind: domain.ChannelSlack, group: ""},
		"whatsapp":           {id: domain.WhatsAppChannel("G1"), kind: domain.ChannelWhatsApp, group: "G1"},
		"prefix only inside": {id: "Cwhatsapp:G1", kind: domain.ChannelSlack, group: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.id.Kind(); got != tc.kind {
				t.Errorf("Kind(%q) = %q, want %q", tc.id, got, tc.kind)
			}
			if got := tc.id.WhatsAppGroup(); got != tc.group {
				t.Errorf("WhatsAppGroup(%q) = %q, want %q", tc.id, got, tc.group)
			}
		})
	}
}
