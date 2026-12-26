package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
)

const validConfig = `owner:
  slack_user_id: U0ABC
service:
  source_dir: /src/autopilot
`

const validSecrets = "SLACK_APP_TOKEN=xapp-secret-one\nSLACK_BOT_TOKEN=xoxb-secret-two\nLINEAR_API_KEY=lin-secret-three\n" // pragma: allowlist secret

// secretValues must never appear in an error.
var secretValues = []string{"xapp-secret-one", "xoxb-secret-two", "lin-secret-three", "U0ABC"} // pragma: allowlist secret

func newDir(t *testing.T, cfg, secrets string, dirMode, secretsMode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), ".workspace", "autopilot")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg != "" {
		writeFile(t, filepath.Join(dir, "config.yaml"), cfg, 0o600)
	}
	if secrets != "" {
		writeFile(t, filepath.Join(dir, "secrets.env"), secrets, secretsMode)
	}
	if err := os.Chmod(dir, dirMode); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestLoadSettings(t *testing.T) {
	tests := map[string]struct {
		cfg, secrets string
		dirMode      os.FileMode
		secretsMode  os.FileMode
		wantErr      string
	}{
		"valid":                    {cfg: validConfig, secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600},
		"folder mode 755":          {cfg: validConfig, secrets: validSecrets, dirMode: 0o755, secretsMode: 0o600, wantErr: "mode 755"},
		"secrets mode 644":         {cfg: validConfig, secrets: validSecrets, dirMode: 0o700, secretsMode: 0o644, wantErr: "secrets.env has mode 644"},
		"missing config":           {secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "config.yaml is missing"},
		"missing secrets file":     {cfg: validConfig, dirMode: 0o700, wantErr: "secrets.env is missing"},
		"missing owner":            {cfg: "service:\n  source_dir: /x\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "owner.slack_user_id"},
		"missing source dir":       {cfg: "owner:\n  slack_user_id: U0ABC\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "service.source_dir"},
		"unknown key":              {cfg: validConfig + "permission_mode: x\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "permission_mode"},
		"zero loop cap":            {cfg: validConfig + "loop_cap: 0\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "loop_cap"},
		"wrong type hides value":   {cfg: validConfig + "loop_cap: hunter2\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "invalid"},
		"missing slack bot token":  {cfg: validConfig, secrets: "SLACK_APP_TOKEN=a\nLINEAR_API_KEY=c\n", dirMode: 0o700, secretsMode: 0o600, wantErr: "SLACK_BOT_TOKEN"},
		"empty linear key":         {cfg: validConfig, secrets: "SLACK_APP_TOKEN=a\nSLACK_BOT_TOKEN=b\nLINEAR_API_KEY=\n", dirMode: 0o700, secretsMode: 0o600, wantErr: "LINEAR_API_KEY"},
		"bad secrets line":         {cfg: validConfig, secrets: "justtext\n", dirMode: 0o700, secretsMode: 0o600, wantErr: "line 1"},
		"test page":                {cfg: validConfig + "test_page:\n  listen: 0.0.0.0:18001\n  url: http://box.local:18001\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600},
		"test page tunnel":         {cfg: validConfig + "test_page:\n  listen: 0.0.0.0:18001\n  tunnel: cloudflared\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600},
		"test page tunnel and url": {cfg: validConfig + "test_page:\n  listen: 0.0.0.0:18001\n  url: http://box.local:18001\n  tunnel: cloudflared\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "test_page needs url or tunnel, not both"},
		"test page tunnel unknown": {cfg: validConfig + "test_page:\n  listen: 0.0.0.0:18001\n  tunnel: ngrok\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "test_page.tunnel must be cloudflared"},
		"test page without url":    {cfg: validConfig + "test_page:\n  listen: 0.0.0.0:18001\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "test_page needs both listen and url"},
		"test page url not http":   {cfg: validConfig + "test_page:\n  listen: 0.0.0.0:18001\n  url: box.local:18001\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "test_page.url must start with http"},
		"products override":        {cfg: validConfig + "products:\n  blog:\n    linear_project: blog\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "products"},
		"resources override":       {cfg: validConfig + "resources:\n  memory_high_percent: 20\n  load_high: 2\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600},
		"resources memory order":   {cfg: validConfig + "resources:\n  memory_high_percent: 30\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "memory_resume_percent"},
		"resources load order":     {cfg: validConfig + "resources:\n  load_resume: 2\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "load_resume"},
		"resources zero ticks":     {cfg: validConfig + "resources:\n  resume_ticks: 0\n", secrets: validSecrets, dirMode: 0o700, secretsMode: 0o600, wantErr: "resume_ticks"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := newDir(t, tc.cfg, tc.secrets, tc.dirMode, tc.secretsMode)
			_, err := config.LoadSettings(dir)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			for _, v := range append(secretValues, "hunter2") {
				if strings.Contains(err.Error(), v) {
					t.Fatalf("error leaks a value: %v", err)
				}
			}
		})
	}
}

func TestLoadSettings_MissingFolder(t *testing.T) {
	_, err := config.LoadSettings(filepath.Join(t.TempDir(), "nope"))
	if err == nil || !strings.Contains(err.Error(), "is missing") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoadSettings_ValuesAndDefaults(t *testing.T) {
	cfg := validConfig + "repo_paths:\n  api: services/api\nloop_cap: 5\n"
	dir := newDir(t, cfg, "# note\nexport SLACK_APP_TOKEN=\"a\"\nSLACK_BOT_TOKEN='b'\nLINEAR_API_KEY=c\n", 0o700, 0o600)
	s, err := config.LoadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.LoopCap != 5 || s.HeartbeatMinutes != 30 || s.PRPollMinutes != 5 || s.GateTimeoutMinutes != 45 {
		t.Fatalf("limits = %+v", s)
	}
	if s.SlackAppToken != "a" || s.SlackBotToken != "b" || s.LinearAPIKey != "c" {
		t.Fatal("secrets not read")
	}
	folder := filepath.Dir(filepath.Dir(dir))
	if got, want := s.RepoPath("api"), filepath.Join(folder, "services", "api"); got != want {
		t.Fatalf("RepoPath(api) = %s, want %s", got, want)
	}
	want := filepath.Join(folder, "web")
	if got := s.RepoPath("web"); got != want {
		t.Fatalf("RepoPath(web) = %s, want %s", got, want)
	}
}

func TestLoadSettings_RepoPathsMustStayInsideTheWorkspaceFolder(t *testing.T) {
	tests := map[string]struct {
		path    func(folder string) string
		wantErr bool
	}{
		"absolute inside":   {path: func(folder string) string { return filepath.Join(folder, "nested", "api") }},
		"relative inside":   {path: func(string) string { return "nested/api" }},
		"absolute outside":  {path: func(string) string { return "/custom/api" }, wantErr: true},
		"relative escape":   {path: func(string) string { return "../api" }, wantErr: true},
		"the folder itself": {path: func(folder string) string { return folder }, wantErr: true},
		"sibling prefix":    {path: func(folder string) string { return folder + "-other/api" }, wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := newDir(t, "", validSecrets, 0o700, 0o600)
			folder := filepath.Dir(filepath.Dir(dir))
			writeFile(t, filepath.Join(dir, "config.yaml"), validConfig+"repo_paths:\n  api: \""+tc.path(folder)+"\"\n", 0o600)
			_, err := config.LoadSettings(dir)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "repo_paths.api") || !strings.Contains(err.Error(), "outside the workspace folder") {
					t.Fatalf("error = %v, want a repo_paths.api outside error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestLoadSettings_Telegram_ReadsTheTokenAndTheAllowList(t *testing.T) {
	const (
		telegramToken  = "qa-telegram-secret-token-5" // pragma: allowlist secret
		telegramConfig = "telegram:\n  allowed_user_ids: [123456789, 987654321]\n"
	)
	on := newDir(t, validConfig+telegramConfig, validSecrets+"TELEGRAM_BOT_TOKEN="+telegramToken+"\n", 0o700, 0o600)
	off := newDir(t, validConfig, validSecrets, 0o700, 0o600)

	s, err := config.LoadSettings(on)
	plain, plainErr := config.LoadSettings(off)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.TelegramBotToken != telegramToken {
		t.Fatal("TELEGRAM_BOT_TOKEN is not read from secrets.env")
	}
	if ids := s.Telegram.AllowedUserIDs; len(ids) != 2 || ids[0] != 123456789 || ids[1] != 987654321 {
		t.Fatalf("allowed_user_ids = %v", ids)
	}
	if !s.Telegram.Enabled() {
		t.Fatal("Telegram is off with a token and an allow-list")
	}
	if plainErr != nil {
		t.Fatalf("settings without telegram keys: %v", plainErr)
	}
	if plain.Telegram.Enabled() || plain.TelegramBotToken != "" {
		t.Fatal("Telegram is on without telegram keys")
	}
}

func TestLoadSettings_Telegram_RefusesAHalfOrInvalidSetupAndNamesTheKeyAndFile(t *testing.T) {
	const (
		telegramToken  = "qa-telegram-secret-token-5" // pragma: allowlist secret
		telegramConfig = "telegram:\n  allowed_user_ids: [123456789, 987654321]\n"
	)
	withToken := validSecrets + "TELEGRAM_BOT_TOKEN=" + telegramToken + "\n"
	tests := map[string]struct {
		cfg, secrets      string
		wantKey, wantFile string
	}{
		"allow_list_without_token": {cfg: validConfig + telegramConfig, secrets: validSecrets, wantKey: "TELEGRAM_BOT_TOKEN", wantFile: "secrets.env"},
		"allow_list_empty_token":   {cfg: validConfig + telegramConfig, secrets: validSecrets + "TELEGRAM_BOT_TOKEN=\n", wantKey: "TELEGRAM_BOT_TOKEN", wantFile: "secrets.env"},
		"token_without_allow_list": {cfg: validConfig, secrets: withToken, wantKey: "telegram.allowed_user_ids", wantFile: "config.yaml"},
		"token_empty_allow_list":   {cfg: validConfig + "telegram:\n  allowed_user_ids: []\n", secrets: withToken, wantKey: "telegram.allowed_user_ids", wantFile: "config.yaml"},
		"zero_user_id":             {cfg: validConfig + "telegram:\n  allowed_user_ids: [0]\n", secrets: withToken, wantKey: "telegram.allowed_user_ids", wantFile: "config.yaml"},
		"negative_user_id":         {cfg: validConfig + "telegram:\n  allowed_user_ids: [123456789, -1001234567890]\n", secrets: withToken, wantKey: "telegram.allowed_user_ids", wantFile: "config.yaml"},
		"convert_audio_without_in": {cfg: validConfig + telegramConfig + "  convert_audio: [/bin/sh, convert.sh, in.wav, \"{out}\"]\n", secrets: withToken,
			wantKey: "telegram.convert_audio", wantFile: "config.yaml"},
		"convert_audio_without_out": {cfg: validConfig + telegramConfig + "  convert_audio: [/bin/sh, convert.sh, \"{in}\", out.ogg]\n", secrets: withToken,
			wantKey: "telegram.convert_audio", wantFile: "config.yaml"},
		"convert_audio_unknown_program": {cfg: validConfig + telegramConfig + "  convert_audio: [no-such-converter-qa, \"{in}\", \"{out}\"]\n", secrets: withToken,
			wantKey: "telegram.convert_audio", wantFile: "config.yaml"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := newDir(t, tc.cfg, tc.secrets, 0o700, 0o600)

			_, err := config.LoadSettings(dir)

			if err == nil || !strings.Contains(err.Error(), tc.wantKey) || !strings.Contains(err.Error(), tc.wantFile) {
				t.Fatalf("error = %v, want it to name %q and %q", err, tc.wantKey, tc.wantFile)
			}
			for _, v := range append(secretValues, telegramToken) {
				if strings.Contains(err.Error(), v) {
					t.Fatalf("error leaks a value: %v", err)
				}
			}
		})
	}
}

func TestLoadSettings_Telegram_ConvertAudio_IsOptionalAndReadWhenSet(t *testing.T) {
	const (
		telegramToken  = "qa-telegram-secret-token-5" // pragma: allowlist secret
		telegramVoice  = "voice:\n  transcribe: [/bin/sh, transcribe.sh, \"{in}\"]\n  speak: [/bin/sh, speak.sh, \"{out}\"]\n"
		telegramConfig = "telegram:\n  allowed_user_ids: [123456789]\n"
	)
	tests := map[string]struct {
		convert string
		want    []string
	}{
		"not_set_with_voice_on": {},
		"set": {
			convert: "  convert_audio: [/bin/sh, convert.sh, \"{in}\", \"{out}\"]\n",
			want:    []string{"/bin/sh", "convert.sh", "{in}", "{out}"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := newDir(t, validConfig+telegramVoice+telegramConfig+tc.convert, validSecrets+"TELEGRAM_BOT_TOKEN="+telegramToken+"\n", 0o700, 0o600)

			s, err := config.LoadSettings(dir)

			if err != nil {
				t.Fatalf("unexpected error: %v; a missing converter must not stop the service, and with it Slack", err)
			}
			if !slices.Equal(s.Telegram.ConvertAudio, tc.want) {
				t.Fatalf("telegram.convert_audio = %q, want %q", s.Telegram.ConvertAudio, tc.want)
			}
		})
	}
}

func TestLoadSettings_WhatsApp_ReadsTheBlockAndItsSecrets(t *testing.T) {
	const whatsAppConfig = `owner:
  slack_user_id: U0ABC
  whatsapp_user_id: US.13491208655302741918
service:
  source_dir: /src/autopilot
whatsapp:
  phone_number_id: "106540352242922"
  business_account_id: "102290129340398"
  listen: 127.0.0.1:18002
`
	const whatsAppSecrets = validSecrets + "WHATSAPP_ACCESS_TOKEN=wa-secret-four\nWHATSAPP_APP_SECRET=wa-secret-five\nWHATSAPP_VERIFY_TOKEN=wa-secret-six\n" // pragma: allowlist secret
	const whatsAppVoice = "voice:\n  transcribe: [/bin/sh, transcribe.sh, \"{in}\"]\n  speak: [/bin/sh, speak.sh, \"{out}\"]\n"
	cfg := whatsAppVoice + whatsAppConfig + "  convert_audio: [/bin/sh, convert.sh, \"{in}\", \"{out}\"]\n" +
		"  event_template: {name: project_run_update, language: en}\n"
	dir := newDir(t, cfg, whatsAppSecrets, 0o700, 0o600)

	s, err := config.LoadSettings(dir)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	w := s.WhatsApp
	if !w.Enabled() || w.PhoneNumberID != "106540352242922" || w.BusinessAccountID != "102290129340398" || w.Listen != "127.0.0.1:18002" {
		t.Fatalf("whatsapp = %+v, enabled %v", w, w.Enabled())
	}
	if w.EventTemplate != (config.EventTemplate{Name: "project_run_update", Language: "en"}) || len(w.ConvertAudio) != 4 {
		t.Fatalf("whatsapp = %+v", w)
	}
	if s.Owner.WhatsAppUserID != "US.13491208655302741918" {
		t.Fatalf("owner whatsapp user = %q", s.Owner.WhatsAppUserID)
	}
	if s.WhatsAppAccessToken != "wa-secret-four" || s.WhatsAppAppSecret != "wa-secret-five" || s.WhatsAppVerifyToken != "wa-secret-six" {
		t.Fatal("the WhatsApp secrets are not read")
	}
}

func TestLoadSettings_WhatsApp_RefusesAMissingOrInvalidKey(t *testing.T) {
	const whatsAppConfig = `owner:
  slack_user_id: U0ABC
  whatsapp_user_id: US.13491208655302741918
service:
  source_dir: /src/autopilot
whatsapp:
  phone_number_id: "106540352242922"
  business_account_id: "102290129340398"
  listen: 127.0.0.1:18002
`
	const whatsAppSecrets = validSecrets + "WHATSAPP_ACCESS_TOKEN=wa-secret-four\nWHATSAPP_APP_SECRET=wa-secret-five\nWHATSAPP_VERIFY_TOKEN=wa-secret-six\n" // pragma: allowlist secret
	const whatsAppVoice = "voice:\n  transcribe: [/bin/sh, transcribe.sh, \"{in}\"]\n  speak: [/bin/sh, speak.sh, \"{out}\"]\n"
	without := func(key string) string {
		var kept []string
		for _, line := range strings.Split(whatsAppConfig, "\n") {
			if !strings.Contains(line, key+":") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}
	secretsWithout := func(key string) string {
		var kept []string
		for _, line := range strings.Split(whatsAppSecrets, "\n") {
			if !strings.HasPrefix(line, key+"=") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}
	tests := map[string]struct {
		cfg, secrets, wantErr string
	}{
		"no phone number id":          {cfg: without("phone_number_id"), wantErr: "whatsapp.phone_number_id"},
		"no business account id":      {cfg: without("business_account_id"), wantErr: "whatsapp.business_account_id"},
		"no listen":                   {cfg: without("listen"), wantErr: "whatsapp.listen"},
		"no owner whatsapp user":      {cfg: without("whatsapp_user_id"), wantErr: "owner.whatsapp_user_id"},
		"no access token":             {secrets: secretsWithout("WHATSAPP_ACCESS_TOKEN"), wantErr: "WHATSAPP_ACCESS_TOKEN"},
		"no app secret":               {secrets: secretsWithout("WHATSAPP_APP_SECRET"), wantErr: "WHATSAPP_APP_SECRET"},
		"no verify token":             {secrets: secretsWithout("WHATSAPP_VERIFY_TOKEN"), wantErr: "WHATSAPP_VERIFY_TOKEN"},
		"template without language":   {cfg: whatsAppConfig + "  event_template: {name: project_run_update}\n", wantErr: "whatsapp.event_template"},
		"template without name":       {cfg: whatsAppConfig + "  event_template: {language: en}\n", wantErr: "whatsapp.event_template"},
		"voice without convert_audio": {cfg: whatsAppVoice + whatsAppConfig, wantErr: "whatsapp.convert_audio"},
		"convert_audio without {in}":  {cfg: whatsAppVoice + whatsAppConfig + "  convert_audio: [/bin/sh, convert.sh, in.wav, \"{out}\"]\n", wantErr: "whatsapp.convert_audio"},
		"convert_audio without {out}": {cfg: whatsAppVoice + whatsAppConfig + "  convert_audio: [/bin/sh, convert.sh, \"{in}\", out.ogg]\n", wantErr: "whatsapp.convert_audio"},
		"convert_audio unknown program": {cfg: whatsAppVoice + whatsAppConfig + "  convert_audio: [no-such-converter-qa, \"{in}\", \"{out}\"]\n",
			wantErr: "whatsapp.convert_audio"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, secrets := tc.cfg, tc.secrets
			if cfg == "" {
				cfg = whatsAppConfig
			}
			if secrets == "" {
				secrets = whatsAppSecrets
			}
			dir := newDir(t, cfg, secrets, 0o700, 0o600)

			_, err := config.LoadSettings(dir)

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			for _, v := range append(secretValues, "wa-secret-four", "wa-secret-five", "wa-secret-six") {
				if strings.Contains(err.Error(), v) {
					t.Fatalf("error leaks a value: %v", err)
				}
			}
		})
	}
}
