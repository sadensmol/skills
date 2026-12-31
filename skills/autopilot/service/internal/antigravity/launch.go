// Package antigravity starts unattended Antigravity CLI (agy) run sessions.
package antigravity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// DefaultModel is the agy baseline model of a run that records none (mirrors harness/model-policy.json).
	DefaultModel = "gemini-4-neon-high"
	// SessionFileEnv names the file that the agy hook writes the conversation id to.
	SessionFileEnv = "AGY_SESSION_FILE"
	// EnsureEnv overrides the path of the script that installs, updates and checks agy.
	EnsureEnv = "AUTOPILOT_ENSURE_AGY"
	// ensureScript is the script that installs, updates and checks agy, relative to the root of the skills repository.
	ensureScript = "skills/antigravity/scripts/ensure-agy.sh"
	// googleProvider is the OpenCode provider of the Google AI plan, whose models agy runs under its own names.
	googleProvider = "google-ai-plan"
)

// LineData is what the shell line of an agy run pane needs.
type LineData struct {
	// Ensure is the path of ensure-agy.sh.
	Ensure string
	// SessionFile is where the hook writes the conversation id.
	SessionFile string
	Model       string
	Prompt      string
	// Conversation is the conversation that the pane resumes; empty for a new one.
	Conversation string
	// Trusted are the paths of the pane's folder that agy trusts for this session only: agy trusts a folder by its
	// exact path, and asks for every new one.
	Trusted []string
}

// Line is the shell line of a pane that runs agy unattended in its current folder: agy has no folder flag. It first
// makes sure agy is installed, current and signed in, and runs the binary that the script prints.
func Line(d LineData) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, `AGY="$(sh %s --require-login)" && AUTOPILOT_HARNESS=antigravity %s=%s "$AGY"`, word(d.Ensure), SessionFileEnv, word(d.SessionFile))
	if len(d.Trusted) > 0 {
		settings, err := json.Marshal(map[string][]string{"trustedWorkspaces": d.Trusted})
		if err != nil {
			return "", fmt.Errorf("cannot write the agy session settings: %w", err)
		}
		fmt.Fprintf(&b, " --settings %s", word(string(settings)))
	}
	if d.Conversation != "" {
		fmt.Fprintf(&b, " --conversation %s", word(d.Conversation))
	}
	fmt.Fprintf(&b, " --dangerously-skip-permissions --model %s -i %s", word(d.Model), word(d.Prompt))
	return b.String(), nil
}

// Trusted are the logical folder and, when it differs, the physical folder of dir: agy keys trust by the logical
// path of the pane, and a symlinked folder has two.
func Trusted(dir string) []string {
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil || physical == dir {
		return []string{dir}
	}
	return []string{dir, physical}
}

// Model is the agy model of a run that recorded model: an agy name as it is, and a model of the Google AI plan in
// OpenCode's provider/model#variant form under its agy name; DefaultModel for none or another provider's model.
func Model(model string) string {
	if model == "" {
		return DefaultModel
	}
	name, ok := strings.CutPrefix(model, fmt.Sprintf("%s/", googleProvider))
	if !ok {
		if strings.Contains(model, "/") {
			return DefaultModel
		}
		return model
	}
	return strings.ReplaceAll(name, "#", "-")
}

// EnsureScript finds ensure-agy.sh: the file of EnsureEnv, else the script of the skills repository that holds this
// program.
func EnsureScript() (string, error) {
	if path := os.Getenv(EnsureEnv); path != "" {
		return path, nil
	}
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("cannot find the autopilot program: %w", err)
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", fmt.Errorf("cannot resolve the autopilot program: %w", err)
	}
	for dir := filepath.Dir(self); ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, ensureScript)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
		if filepath.Dir(dir) == dir {
			return "", fmt.Errorf("no folder above %s holds %s: set %s", self, ensureScript, EnsureEnv)
		}
	}
}

// bare holds no character that zsh expands
var bare = regexp.MustCompile(`^[A-Za-z0-9_./:@+,-]+$`)

// word quotes s as one word for a POSIX shell, and leaves a word bare that needs no quotes.
func word(s string) string {
	if bare.MatchString(s) {
		return s
	}
	return fmt.Sprintf("'%s'", strings.ReplaceAll(s, "'", `'\''`))
}
