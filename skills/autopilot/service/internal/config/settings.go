package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	dirMode     = 0o700
	secretsMode = 0o600

	configFile  = "config.yaml"
	secretsFile = "secrets.env"
)

// requiredSecrets are the keys secrets.env must hold.
var requiredSecrets = []string{"SLACK_APP_TOKEN", "SLACK_BOT_TOKEN", "LINEAR_API_KEY"}

// whatsAppSecrets are the keys secrets.env must hold when the whatsapp block is set.
var whatsAppSecrets = []string{"WHATSAPP_ACCESS_TOKEN", "WHATSAPP_APP_SECRET", "WHATSAPP_VERIFY_TOKEN"}

// Settings is the local, never-committed configuration of one workspace folder.
type Settings struct {
	Owner struct {
		SlackUserID string `yaml:"slack_user_id"`
		// WhatsAppUserID is the owner's business-scoped WhatsApp user id, the from_user_id of the owner's messages.
		WhatsAppUserID string `yaml:"whatsapp_user_id"`
	} `yaml:"owner"`
	Service struct {
		SourceDir string `yaml:"source_dir"`
	} `yaml:"service"`
	// TestPage is the page a Test button of a PR card opens; it is required when a repo of the registry has a test.
	TestPage struct {
		// Listen is the address the service serves the page on, such as 0.0.0.0:18001.
		Listen string `yaml:"listen"`
		// URL is where the browser reaches Listen, such as http://box.local:18001.
		URL string `yaml:"url"`
		// Tunnel, in place of URL, opens public tunnels to the page and to each test app: "cloudflared" uses
		// cloudflared quick tunnels, for a device that no browser reaches on the network.
		Tunnel string `yaml:"tunnel"`
	} `yaml:"test_page"`
	// Resources are the limits of the resource watch, which pauses runs while the device is short of memory or CPU.
	Resources struct {
		// MemoryCriticalPercent of free memory: below it the newest working run freezes at once.
		MemoryCriticalPercent float64 `yaml:"memory_critical_percent"`
		// MemoryHighPercent of free memory: below it the newest working run pauses after its current step.
		MemoryHighPercent float64 `yaml:"memory_high_percent"`
		// MemoryResumePercent of free memory: above it, with the load below LoadResume, a paused run goes on.
		MemoryResumePercent float64 `yaml:"memory_resume_percent"`
		// LoadHigh is the one-minute load per CPU above which the newest working run pauses after its current step.
		LoadHigh   float64 `yaml:"load_high"`
		LoadResume float64 `yaml:"load_resume"`
		// ResumeTicks is how many calm minutes in a row let one paused run go on.
		ResumeTicks int `yaml:"resume_ticks"`
	} `yaml:"resources"`
	// Voice holds the speech commands; with both empty, voice messages are off.
	Voice Voice `yaml:"voice"`
	// Telegram is the Telegram text and voice channel; it is on with TELEGRAM_BOT_TOKEN in secrets.env.
	Telegram         Telegram          `yaml:"telegram"`
	WhatsApp         WhatsApp          `yaml:"whatsapp"`
	RepoPaths        map[string]string `yaml:"repo_paths"`
	HeartbeatMinutes int               `yaml:"heartbeat_minutes"`
	LoopCap          int               `yaml:"loop_cap"`
	// WaveTimeoutMinutes is ignored: config files of earlier versions hold it.
	WaveTimeoutMinutes  int    `yaml:"wave_timeout_minutes"`
	PRPollMinutes       int    `yaml:"pr_poll_minutes"`
	GateTimeoutMinutes  int    `yaml:"gate_timeout_minutes"`
	SlackAppToken       string `yaml:"-"`
	SlackBotToken       string `yaml:"-"`
	LinearAPIKey        string `yaml:"-"`
	TelegramBotToken    string `yaml:"-"`
	WhatsAppAccessToken string `yaml:"-"`
	WhatsAppAppSecret   string `yaml:"-"`
	WhatsAppVerifyToken string `yaml:"-"`
	WorkspaceFolder     string `yaml:"-"`
}

// Voice is the pair of speech commands, one argument per item and run without a shell.
type Voice struct {
	// Transcribe prints the text of the audio file that replaces {in}.
	Transcribe []string `yaml:"transcribe"`
	// Speak reads a text on stdin and writes its speech to the file that replaces {out}.
	Speak []string `yaml:"speak"`
}

// Telegram holds the Telegram user ids whose messages the service takes.
type Telegram struct {
	AllowedUserIDs []int64 `yaml:"allowed_user_ids"`
	// ConvertAudio turns the WAV file that replaces {in} into the Ogg/Opus file that replaces {out}, without a shell.
	ConvertAudio []string `yaml:"convert_audio"`
}

// Enabled reports whether the Telegram channel is on; LoadSettings allows an allow-list only with a token.
func (t Telegram) Enabled() bool {
	return len(t.AllowedUserIDs) > 0
}

// validate accepts no allow-list, or one of Telegram user ids, which are above zero; a chat id may be negative. A
// converter of voice answers is optional; when set, it needs both placeholders and a program that is found.
func (t Telegram) validate(path string) error {
	for _, id := range t.AllowedUserIDs {
		if id <= 0 {
			return fmt.Errorf("key telegram.allowed_user_ids holds %d in %s: a Telegram user id is above zero", id, path)
		}
	}
	if len(t.ConvertAudio) == 0 {
		return nil
	}
	for _, placeholder := range []string{"{in}", "{out}"} {
		if !slices.ContainsFunc(t.ConvertAudio, func(arg string) bool { return strings.Contains(arg, placeholder) }) {
			return fmt.Errorf("key telegram.convert_audio needs an argument with %s in %s", placeholder, path)
		}
	}
	if _, err := exec.LookPath(t.ConvertAudio[0]); err != nil {
		return fmt.Errorf("key telegram.convert_audio: program %s is not found in %s", t.ConvertAudio[0], path)
	}
	return nil
}

// WhatsApp is the official WhatsApp Business Cloud API channel; with the block absent, WhatsApp is off.
type WhatsApp struct {
	PhoneNumberID     string `yaml:"phone_number_id"`
	BusinessAccountID string `yaml:"business_account_id"`
	// Listen is the local address of the webhook; a public TLS address forwards to it.
	Listen string `yaml:"listen"`
	// GraphURL is the Cloud API base URL; empty means whatsapp.DefaultGraphURL.
	GraphURL string `yaml:"graph_url"`
	// ConvertAudio turns the WAV file that replaces {in} into the Ogg/Opus file that replaces {out}, without a shell.
	ConvertAudio  []string      `yaml:"convert_audio"`
	EventTemplate EventTemplate `yaml:"event_template"`
}

// EventTemplate is the approved message template for run events outside the group's service window.
type EventTemplate struct {
	Name     string `yaml:"name"`
	Language string `yaml:"language"`
}

func (w WhatsApp) Enabled() bool {
	return w.PhoneNumberID != "" || w.BusinessAccountID != "" || w.Listen != "" || w.GraphURL != "" || len(w.ConvertAudio) > 0 ||
		w.EventTemplate != (EventTemplate{})
}

// TunnelCloudflared is the one test_page.tunnel kind.
const TunnelCloudflared = "cloudflared"

// RepoPath returns the checkout folder of a repo: the repo_paths entry (relative to the workspace folder
// when not absolute), else <workspace folder>/<repo>.
func (s Settings) RepoPath(repo string) string {
	p, ok := s.RepoPaths[repo]
	if !ok {
		return filepath.Join(s.WorkspaceFolder, repo)
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(s.WorkspaceFolder, p)
}

// LoadSettings reads config.yaml and secrets.env from dir (<workspace folder>/.workspace/autopilot).
func LoadSettings(dir string) (Settings, error) {
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Settings{}, fmt.Errorf("folder %s is missing", dir)
		}
		return Settings{}, fmt.Errorf("cannot read folder %s: %w", dir, err)
	}
	if !info.IsDir() {
		return Settings{}, fmt.Errorf("%s is not a folder", dir)
	}
	if info.Mode().Perm() != dirMode {
		return Settings{}, fmt.Errorf("folder %s has mode %o, want %o", dir, info.Mode().Perm(), dirMode)
	}

	s := Settings{
		HeartbeatMinutes:   30,
		LoopCap:            3,
		PRPollMinutes:      5,
		GateTimeoutMinutes: 45,
	}
	s.Resources.MemoryCriticalPercent = 5
	s.Resources.MemoryHighPercent = 12
	s.Resources.MemoryResumePercent = 25
	s.Resources.LoadHigh = 1.5
	s.Resources.LoadResume = 0.9
	s.Resources.ResumeTicks = 3
	if err := decodeStrict(filepath.Join(dir, configFile), &s); err != nil {
		return Settings{}, err
	}
	if err := s.validate(filepath.Join(dir, configFile)); err != nil {
		return Settings{}, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Settings{}, fmt.Errorf("cannot resolve folder %s: %w", dir, err)
	}
	s.WorkspaceFolder = filepath.Dir(filepath.Dir(abs))
	for repo := range s.RepoPaths {
		rel, err := filepath.Rel(s.WorkspaceFolder, s.RepoPath(repo))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return Settings{}, fmt.Errorf("key repo_paths.%s in %s is outside the workspace folder %s: every project lives inside it",
				repo, filepath.Join(dir, configFile), s.WorkspaceFolder)
		}
	}

	secrets, err := loadSecrets(filepath.Join(dir, secretsFile))
	if err != nil {
		return Settings{}, err
	}
	s.SlackAppToken = secrets["SLACK_APP_TOKEN"]
	s.SlackBotToken = secrets["SLACK_BOT_TOKEN"]
	s.LinearAPIKey = secrets["LINEAR_API_KEY"]
	s.TelegramBotToken = secrets["TELEGRAM_BOT_TOKEN"]
	switch {
	case s.TelegramBotToken != "" && !s.Telegram.Enabled():
		return Settings{}, fmt.Errorf("key telegram.allowed_user_ids is missing in %s: TELEGRAM_BOT_TOKEN of secrets.env needs it",
			filepath.Join(dir, configFile))
	case s.TelegramBotToken == "" && s.Telegram.Enabled():
		return Settings{}, fmt.Errorf("key TELEGRAM_BOT_TOKEN is missing in %s: telegram.allowed_user_ids of config.yaml needs it",
			filepath.Join(dir, secretsFile))
	}
	if s.WhatsApp.Enabled() {
		for _, key := range whatsAppSecrets {
			if secrets[key] == "" {
				return Settings{}, fmt.Errorf("key %s is missing in %s: the whatsapp block needs it", key, filepath.Join(dir, secretsFile))
			}
		}
		s.WhatsAppAccessToken = secrets["WHATSAPP_ACCESS_TOKEN"]
		s.WhatsAppAppSecret = secrets["WHATSAPP_APP_SECRET"]
		s.WhatsAppVerifyToken = secrets["WHATSAPP_VERIFY_TOKEN"]
	}
	return s, nil
}

func (s Settings) validate(path string) error {
	if s.Owner.SlackUserID == "" {
		return fmt.Errorf("key owner.slack_user_id is missing in %s", path)
	}
	if s.Service.SourceDir == "" {
		return fmt.Errorf("key service.source_dir is missing in %s", path)
	}
	for _, n := range []struct {
		key string
		val int
	}{
		{"heartbeat_minutes", s.HeartbeatMinutes},
		{"loop_cap", s.LoopCap},
		{"pr_poll_minutes", s.PRPollMinutes},
		{"gate_timeout_minutes", s.GateTimeoutMinutes},
	} {
		if n.val <= 0 {
			return fmt.Errorf("key %s must be above zero in %s", n.key, path)
		}
	}
	r := s.Resources
	if r.MemoryCriticalPercent <= 0 || r.MemoryCriticalPercent >= r.MemoryHighPercent ||
		r.MemoryHighPercent >= r.MemoryResumePercent || r.MemoryResumePercent > 100 {
		return fmt.Errorf("keys resources.memory_critical_percent, memory_high_percent and memory_resume_percent "+
			"must rise from above 0 to at most 100 in %s", path)
	}
	if r.LoadResume <= 0 || r.LoadResume >= r.LoadHigh {
		return fmt.Errorf("key resources.load_resume must be above 0 and below resources.load_high in %s", path)
	}
	if r.ResumeTicks <= 0 {
		return fmt.Errorf("key resources.resume_ticks must be above zero in %s", path)
	}
	if s.TestPage.URL != "" && s.TestPage.Tunnel != "" {
		return fmt.Errorf("key test_page needs url or tunnel, not both, in %s", path)
	}
	if s.TestPage.Tunnel != "" && s.TestPage.Tunnel != TunnelCloudflared {
		return fmt.Errorf("key test_page.tunnel must be %s in %s", TunnelCloudflared, path)
	}
	if (s.TestPage.Listen == "") != (s.TestPage.URL == "" && s.TestPage.Tunnel == "") {
		return fmt.Errorf("key test_page needs both listen and url in %s", path)
	}
	if s.TestPage.URL != "" && !strings.HasPrefix(s.TestPage.URL, "http://") && !strings.HasPrefix(s.TestPage.URL, "https://") {
		return fmt.Errorf("key test_page.url must start with http:// or https:// in %s", path)
	}
	for repo, p := range s.RepoPaths {
		if p == "" {
			return fmt.Errorf("key repo_paths.%s is empty in %s", repo, path)
		}
	}
	if err := s.Telegram.validate(path); err != nil {
		return err
	}
	if err := s.Voice.validate(path); err != nil {
		return err
	}
	return s.validateWhatsApp(path)
}

// validateWhatsApp accepts no whatsapp block, or one with every key the channel needs.
func (s Settings) validateWhatsApp(path string) error {
	w := s.WhatsApp
	if !w.Enabled() {
		return nil
	}
	for _, k := range []struct{ key, val string }{
		{"whatsapp.phone_number_id", w.PhoneNumberID},
		{"whatsapp.business_account_id", w.BusinessAccountID},
		{"whatsapp.listen", w.Listen},
		{"owner.whatsapp_user_id", s.Owner.WhatsAppUserID},
	} {
		if k.val == "" {
			return fmt.Errorf("key %s is missing in %s: the whatsapp block needs it", k.key, path)
		}
	}
	if (w.EventTemplate.Name == "") != (w.EventTemplate.Language == "") {
		return fmt.Errorf("key whatsapp.event_template needs both name and language in %s", path)
	}
	if len(w.ConvertAudio) == 0 {
		if len(s.Voice.Speak) > 0 {
			return fmt.Errorf("key whatsapp.convert_audio is missing in %s: voice answers to WhatsApp need it", path)
		}
		return nil
	}
	for _, placeholder := range []string{"{in}", "{out}"} {
		if !slices.ContainsFunc(w.ConvertAudio, func(arg string) bool { return strings.Contains(arg, placeholder) }) {
			return fmt.Errorf("key whatsapp.convert_audio needs an argument with %s in %s", placeholder, path)
		}
	}
	if _, err := exec.LookPath(w.ConvertAudio[0]); err != nil {
		return fmt.Errorf("key whatsapp.convert_audio: program %s is not found in %s", w.ConvertAudio[0], path)
	}
	return nil
}

// validate accepts no voice settings, or both commands with their placeholder and a program that is found.
func (v Voice) validate(path string) error {
	if len(v.Transcribe) == 0 && len(v.Speak) == 0 {
		return nil
	}
	if len(v.Transcribe) == 0 || len(v.Speak) == 0 {
		return fmt.Errorf("key voice needs both transcribe and speak in %s", path)
	}
	for _, c := range []struct {
		key, placeholder string
		command          []string
	}{
		{"voice.transcribe", "{in}", v.Transcribe},
		{"voice.speak", "{out}", v.Speak},
	} {
		if !slices.ContainsFunc(c.command, func(arg string) bool { return strings.Contains(arg, c.placeholder) }) {
			return fmt.Errorf("key %s needs an argument with %s in %s", c.key, c.placeholder, path)
		}
		if _, err := exec.LookPath(c.command[0]); err != nil {
			return fmt.Errorf("key %s: program %s is not found in %s", c.key, c.command[0], path)
		}
	}
	return nil
}

func loadSecrets(path string) (map[string]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("file %s is missing", path)
		}
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if info.Mode().Perm() != secretsMode {
		return nil, fmt.Errorf("file %s has mode %o, want %o", path, info.Mode().Perm(), secretsMode)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	defer f.Close()

	values := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			return nil, fmt.Errorf("line %d of %s is not KEY=value", n, path)
		}
		values[strings.TrimSpace(key)] = unquote(strings.TrimSpace(val))
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	for _, key := range requiredSecrets {
		if values[key] == "" {
			return nil, fmt.Errorf("key %s is missing in %s", key, path)
		}
	}
	return values, nil
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}
