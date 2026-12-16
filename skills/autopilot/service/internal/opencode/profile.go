package opencode

import (
	"fmt"
	"regexp"
	"strings"
)

// AllowAll is the config overlay of the no permissions mode: autopilot runs unattended, so it overrides every
// permission rule of the owner's OpenCode config.
const AllowAll = `{"permissions":[{"action":"*","resource":"*","effect":"allow"}]}`

// Profile is what an unattended OpenCode session runs with. Agent and Model are the profile hook of design D6: no
// caller sets them today, and the provider of a run picks its models instead; they stay for a role that pins one.
type Profile struct {
	// Agent is empty for the default agent of the owner's config.
	Agent string
	// Model is provider/model#variant; empty for the model of the agent.
	Model string
	// Overlay is the config document that the private server reads on top of the owner's config.
	Overlay string
	// Provider is the provider whose per-role models the pane adds to the overlay; empty for the owner's config.
	Provider string
}

// DefaultProfile runs the owner's default agent on its model, with no permission prompt.
func DefaultProfile() Profile {
	return Profile{Overlay: AllowAll}
}

// StartLine is the shell line of a pane that starts a new session on a private server and sends it prompt.
func StartLine(p Profile, prompt string) string {
	var b strings.Builder
	b.WriteString(env(p))
	b.WriteString(" autopilot opencode")
	if p.Provider != "" {
		fmt.Fprintf(&b, " --provider %s", word(p.Provider))
	}
	if p.Agent != "" {
		fmt.Fprintf(&b, " --agent %s", word(p.Agent))
	}
	if p.Model != "" {
		fmt.Fprintf(&b, " --model %s", word(p.Model))
	}
	fmt.Fprintf(&b, " --prompt %s", word(prompt))
	return b.String()
}

// ResumeLine is the shell line of a pane that opens an existing session on a private server; the session keeps its
// own agent and model.
func ResumeLine(p Profile, session string) string {
	if p.Provider != "" {
		return fmt.Sprintf("%s autopilot opencode --provider %s --session %s", env(p), word(p.Provider), word(session))
	}
	return fmt.Sprintf("%s autopilot opencode --session %s", env(p), word(session))
}

func env(p Profile) string {
	if p.Overlay == "" {
		return "AUTOPILOT_HARNESS=opencode"
	}
	return fmt.Sprintf("AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT=%s", word(p.Overlay))
}

// bare holds no character that zsh expands: `#` is a glob operator with EXTENDED_GLOB
var bare = regexp.MustCompile(`^[A-Za-z0-9_./:@+,-]+$`)

// word quotes s as one word for a POSIX shell, and leaves a word bare that needs no quotes.
func word(s string) string {
	if bare.MatchString(s) {
		return s
	}
	return fmt.Sprintf("'%s'", strings.ReplaceAll(s, "'", `'\''`))
}
