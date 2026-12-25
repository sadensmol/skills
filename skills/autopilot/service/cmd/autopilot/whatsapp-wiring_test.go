package main

import (
	"reflect"
	"sort"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
)

// With WhatsApp off a group id in the registry must not open a channel that intake takes messages from.
func TestWithWhatsApp_AddsTheGroupChannelOnlyWhenWhatsAppIsOn(t *testing.T) {
	widgets := config.Project{SlackChannel: "widgets", WhatsAppGroup: "G1"}
	plain := config.Project{SlackChannel: "plain"}
	served := map[string]config.Project{"CWIDGETS": widgets, "CPLAIN": plain}

	on := withWhatsApp(served, true)
	off := withWhatsApp(served, false)

	wantOn := map[string]config.Project{"CWIDGETS": widgets, "CPLAIN": plain, "whatsapp:G1": widgets}
	if !reflect.DeepEqual(on, wantOn) {
		t.Errorf("WhatsApp on: channels = %v, want %v", on, wantOn)
	}
	if !reflect.DeepEqual(off, served) {
		t.Errorf("WhatsApp off: channels = %v, want only the Slack channels %v", off, served)
	}
	if len(served) != 2 {
		t.Errorf("the served channels were changed: %v", served)
	}
}

// The webhook takes messages only from these groups, so each project group must be in the list and nothing else.
func TestWhatsAppGroups_ListsTheGroupOfEachProjectThatHasOne(t *testing.T) {
	var r config.Registry
	r.Projects = []config.Project{{SlackChannel: "widgets", WhatsAppGroup: "G1"}, {SlackChannel: "plain"}, {SlackChannel: "gizmos", WhatsAppGroup: "G2"}}

	got := whatsAppGroups(r)

	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"G1", "G2"}) {
		t.Errorf("groups = %v, want [G1 G2]", got)
	}
	if none := whatsAppGroups(config.Registry{}); len(none) != 0 {
		t.Errorf("groups of an empty registry = %v, want none", none)
	}
}
