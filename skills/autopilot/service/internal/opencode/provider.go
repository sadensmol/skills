package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// ProviderOpenAI is the provider of a run whose control room recorded none: the owner's own OpenCode config.
const ProviderOpenAI = "openai"

// ProviderGoogle is the provider of the Google AI plan. Its runs go to Antigravity unless the owner pins OpenCode.
const ProviderGoogle = "google-ai-plan"

const (
	// ProvidersEnv overrides the path of the per-role model table.
	ProvidersEnv = "AUTOPILOT_PROVIDER_MODELS"
	// providersFile is the per-role model table of every mode, relative to the root of the skills repository.
	providersFile = "harness/opencode/provider-models.json"
)

// ProviderModels is the model of each role on one provider, as provider/model#variant.
type ProviderModels struct {
	ProviderID string `json:"providerID"`
	// Inherit keeps the models of the owner's OpenCode config: the run gets no model of the table.
	Inherit bool `json:"inherit"`
	// Model is the model of the run session and of the control room, and of every agent that names none.
	Model string `json:"model"`
	// SmallModel is the small model of OpenCode: titles and summaries.
	SmallModel string `json:"small_model"`
	// Agents is the model of each agent role; only the provider-follow plugin of OpenCode reads it, to route the
	// subagents. The service parses it to keep one table shape.
	Agents map[string]string `json:"agents"`
}

// Providers is the per-role model table, by the name of its entry.
type Providers map[string]ProviderModels

// LoadProviders reads the per-role model table: the file of ProvidersEnv, else the table of the skills repository
// that holds this program.
func LoadProviders() (Providers, error) {
	if path := os.Getenv(ProvidersEnv); path != "" {
		return ReadProviders(path)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("cannot find the autopilot program: %w", err)
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return nil, fmt.Errorf("cannot resolve the autopilot program: %w", err)
	}
	for dir := filepath.Dir(self); ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, providersFile)
		if _, err := os.Stat(path); err == nil {
			return ReadProviders(path)
		}
		if filepath.Dir(dir) == dir {
			return nil, fmt.Errorf("no folder above %s holds %s: set %s", self, providersFile, ProvidersEnv)
		}
	}
}

// ReadProviders reads the per-role model table at path.
func ReadProviders(path string) (Providers, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the per-role model table %s is missing: %w", path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the per-role model table %s: %w", path, err)
	}
	var providers Providers
	if err := json.Unmarshal(data, &providers); err != nil {
		return nil, fmt.Errorf("cannot read the per-role model table %s: %w", path, err)
	}
	for name, models := range providers {
		if models.ProviderID == "" || (!models.Inherit && models.Model == "") {
			return nil, fmt.Errorf("the per-role model table %s: entry %s needs providerID, and model or inherit", path, name)
		}
		// the start lines of the service and of the control room scripts keep the owner's config for openai by name
		if models.Inherit != (models.ProviderID == ProviderOpenAI) {
			return nil, fmt.Errorf("the per-role model table %s: entry %s: only %s inherits the owner's config", path, name, ProviderOpenAI)
		}
	}
	return providers, nil
}

// Profile is the profile of a run on provider. OpenAI and every provider that inherits, and a run that predates the
// provider record, keep the owner's config: their lines are the lines of DefaultProfile. OpenAI needs no table, so
// an OpenAI run does not depend on it.
func (p Providers) Profile(provider string) (Profile, error) {
	if provider == "" || provider == ProviderOpenAI {
		return DefaultProfile(), nil
	}
	models, err := p.models(provider)
	if err != nil {
		return Profile{}, err
	}
	// unreachable today (ReadProviders lets only openai inherit, and openai returned above): a guard for the table
	if models.Inherit {
		return DefaultProfile(), nil
	}
	return Profile{Provider: provider, Overlay: AllowAll}, nil
}

// Check accepts OpenAI and a provider of the table.
func (p Providers) Check(provider string) error {
	if provider == ProviderOpenAI {
		return nil
	}
	_, err := p.models(provider)
	return err
}

func (p Providers) models(provider string) (ProviderModels, error) {
	for _, models := range p {
		if models.ProviderID == provider {
			return models, nil
		}
	}
	names := make([]string, 0, len(p))
	for _, models := range p {
		names = append(names, models.ProviderID)
	}
	sort.Strings(names)
	return ProviderModels{}, fmt.Errorf("autopilot has no models for the OpenCode provider %q: use %s", provider, strings.Join(names, " or "))
}

// overlay adds the default and the small model of the provider to the config overlay base; an explicit model
// overrides the table's default model. Agents get no entry: a subagent follows the provider of its parent session
// through the provider-follow plugin.
func (m ProviderModels) overlay(base, model string) (string, error) {
	doc := map[string]any{}
	if base != "" {
		if err := json.Unmarshal([]byte(base), &doc); err != nil {
			return "", fmt.Errorf("cannot read the config overlay OPENCODE_CONFIG_CONTENT: %w", err)
		}
	}
	if model == "" {
		model = m.Model
	}
	doc["model"] = model
	if m.SmallModel != "" {
		doc["small_model"] = m.SmallModel
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("cannot write the config overlay of %s: %w", m.ProviderID, err)
	}
	return string(data), nil
}

// SignedIn fails when OpenCode on this machine has no stored sign-in for provider.
func SignedIn(ctx context.Context, provider string) error {
	out, err := exec.CommandContext(ctx, "opencode", "auth", "list", "--format", "json").Output()
	if err != nil {
		return fmt.Errorf("cannot list the OpenCode sign-ins: %w", err)
	}
	var logins []struct {
		ID          string            `json:"id"`
		Connections []json.RawMessage `json:"connections"`
	}
	if err := json.Unmarshal(out, &logins); err != nil {
		return fmt.Errorf("cannot read the OpenCode sign-ins: %w", err)
	}
	for _, l := range logins {
		if l.ID == provider && len(l.Connections) > 0 {
			return nil
		}
	}
	return fmt.Errorf("OpenCode is not signed in to %s here: run `opencode auth login %s`", provider, provider)
}
