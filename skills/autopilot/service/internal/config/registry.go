package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// defaultDeployTimeout is how long after a merge the service waits for the deploy of a repo when its registry
// entry names no timeout_minutes.
const defaultDeployTimeout = 60 * time.Minute

// autoMergeKey, autoFixKey and autoTestKey turn an automatic step on or off, in settings.json for the workspace and in
// a project file for its project.
const (
	autoMergeKey = "auto_merge"
	autoFixKey   = "auto_fix"
	autoTestKey  = "auto_test"
)

// telegramChatKey maps a Telegram chat to a project in a project file.
const telegramChatKey = "telegram_chat_id"

// phases are the run phases that need a Linear status name.
var phases = []string{"todo", "planning", "implementing", "qa", "review", "pr", "blocked", "done", "canceled"}

// Registry is the workspace registry in <workspace folder>/.workspace/: settings.json holds the workspace data,
// projects/<project>.json one project each. A project file may hold other keys, tokens and secrets among them;
// they are never read.
type Registry struct {
	Company         string
	AgtermWorkspace string
	Slack           struct {
		Workspace string
	}
	Linear struct {
		Workspace string
		// Team is optional: the shared team of the workspace, when it has one.
		Team         string
		Statuses     map[string]string
		DefaultLabel string
	}
	Projects []Project
	// AutoMerge, AutoFix and AutoTest are the workspace defaults of the project keys of the same names.
	AutoMerge bool
	AutoFix   bool
	AutoTest  bool
	// Timezone is the owner's timezone, the IANA name of the key timezone; UTC when the key is missing. Every time
	// the service writes to the owner is in it.
	Timezone *time.Location
}

// Project is one project autopilot serves: its Slack channel, its Linear team and its repos.
type Project struct {
	SlackChannel string
	// TelegramChat is the Telegram chat of the project, from the key telegram_chat_id; zero when it has none.
	TelegramChat domain.TelegramChat
	// WhatsAppGroup is the id of the project's WhatsApp group, from whatsapp.group_id; empty when it has none.
	WhatsAppGroup string
	LinearTeam    string
	// LinearProject is the Linear project of LinearTeam that new issues go to; it is required only when
	// several projects share LinearTeam. Empty: new issues get no Linear project.
	LinearProject string
	Repos         []Repo
	// Priority orders the projects when the device is short of memory; normal by default.
	Priority domain.ProjectPriority
	// AutoFix starts the fix run as soon as the control room files a bug of a test thread, with no Fix click.
	AutoFix bool
	// AutoTest starts the owner's test of the default branch as soon as a run's merge is live, with no Test click.
	AutoTest bool
	// AutoMerge merges a ready PR of the project at once, with no merge or review buttons.
	AutoMerge bool
	// File is the project file the project comes from; the service writes the measured memory figures there.
	File   string
	policy *projectPriorityPolicy
}

// Repo is one repository of a project.
type Repo struct {
	Name          string
	DefaultBranch string
	// ProfileOverrides come from a JSON object of strings, numbers and booleans, each kept as text.
	ProfileOverrides map[string]string
	Deploy           RepoDeploy
	Test             RepoTest
	Review           RepoReview
	PostDeploy       RepoPostDeploy
	// QAMemoryMB includes agents and tools under the run folder.
	QAMemoryMB int
	// TestMemoryMB is the legacy mixed budget, used until scoped startup measurements exist.
	TestMemoryMB        int
	TestStartupMemoryMB int `json:",omitempty"`
	TestRuntimeMemoryMB int `json:",omitempty"`
}

// RepoTest says how the owner tries a PR of the repo before the merge. It is empty when the repo has no test key.
type RepoTest struct {
	// Start is a shell command run in a checkout of the PR head; it builds and starts the app.
	Start string
	// Stop is a shell command run in the same checkout; it stops what Start started.
	Stop string
	// URL is where the browser opens the started app; the service waits until it answers, unless CheckURL is set.
	URL string
	// CheckURL is where the service reaches the started app when the browser's URL does not route from the service.
	CheckURL string
}

type RepoReview struct {
	Paths     []string
	Port      int
	Mode      string
	AssetRoot string
}

type RepoPostDeploy struct {
	Handoff string
}

func (r RepoReview) Enabled() bool {
	return len(r.Paths) > 0
}

func (r RepoReview) Includes(file string) bool {
	for _, prefix := range r.Paths {
		if file == prefix || strings.HasSuffix(prefix, "/") && strings.HasPrefix(file, prefix) {
			switch strings.ToLower(filepath.Ext(file)) {
			case ".md", ".mdx", ".txt", ".html", ".htm":
				return true
			}
		}
	}
	return false
}

// Probe is where the service checks that the started app answers.
func (t RepoTest) Probe() string {
	if t.CheckURL != "" {
		return t.CheckURL
	}
	return t.URL
}

// Enabled reports whether the repo can be tried before the merge.
func (t RepoTest) Enabled() bool {
	return t.Start != ""
}

// RepoDeploy says how a merge of the repo goes live: Manual alone, or Job and Check (one of them at least).
type RepoDeploy struct {
	// Job is the CI job on the merge commit that publishes the artifact.
	Job string
	// Check is a shell command that exits 0 when the merge commit is live; {sha} and {short_sha} are replaced first.
	Check string
	// Manual says how a person deploys the repo; the service deploys nothing then.
	Manual string
	// Timeout is how long after the merge the service waits for Job and Check.
	Timeout time.Duration
}

// Project returns the project of a Slack channel name.
func (r Registry) Project(channel string) (Project, bool) {
	for _, p := range r.Projects {
		if p.SlackChannel == channel {
			return p, true
		}
	}
	return Project{}, false
}

// Repo returns the repo of the project with the name.
func (p Project) Repo(name string) (Repo, bool) {
	for _, r := range p.Repos {
		if r.Name == name {
			return r, true
		}
	}
	return Repo{}, false
}

// HasRepo reports whether the project has a repo with the name.
func (p Project) HasRepo(name string) bool {
	for _, r := range p.Repos {
		if r.Name == name {
			return true
		}
	}
	return false
}

// LoadRegistry reads the registry of a workspace folder. registry.py of the project skill owns the schema: the
// loader asks for the same keys, by their exact names, and also needs a string where it reads one.
func LoadRegistry(workspaceFolder string) (Registry, error) {
	path := filepath.Join(workspaceFolder, ".workspace", "settings.json")
	settings, err := readObject(path)
	if err != nil {
		return Registry{}, err
	}
	r, err := registryOf(settings)
	if err != nil {
		return Registry{}, err
	}
	dir := filepath.Join(workspaceFolder, ".workspace", "projects")
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return Registry{}, fmt.Errorf("cannot list %s: %w", dir, err)
	}
	if len(files) == 0 {
		return Registry{}, fmt.Errorf("no project file in %s", dir)
	}
	fileOf := make(map[string]string, len(files))
	chatFileOf := map[domain.TelegramChat]string{}
	groupFile := map[string]string{}
	for _, file := range files {
		obj, err := readObject(file)
		if err != nil {
			return Registry{}, err
		}
		p, err := projectOf(obj, r)
		if err != nil {
			return Registry{}, err
		}
		if other, ok := fileOf[p.SlackChannel]; ok {
			return Registry{}, fmt.Errorf("slack_channel %s is in both %s and %s", p.SlackChannel, other, file)
		}
		fileOf[p.SlackChannel] = file
		if p.TelegramChat != 0 {
			if other, ok := chatFileOf[p.TelegramChat]; ok {
				return Registry{}, fmt.Errorf("key %s %d is in both %s and %s: a chat maps to one project", telegramChatKey, p.TelegramChat, other, file)
			}
			chatFileOf[p.TelegramChat] = file
		}
		if p.WhatsAppGroup != "" {
			if other, ok := groupFile[p.WhatsAppGroup]; ok {
				return Registry{}, fmt.Errorf("whatsapp.group_id %s is in both %s and %s", p.WhatsAppGroup, other, file)
			}
			groupFile[p.WhatsAppGroup] = file
		}
		p.File = file
		r.Projects = append(r.Projects, p)
	}
	if err := r.validateSharedTeams(fileOf); err != nil {
		return Registry{}, err
	}
	return r, nil
}

// validateSharedTeams requires linear_project of each project whose team another project uses too: the project
// is what tells their issues apart.
func (r Registry) validateSharedTeams(fileOf map[string]string) error {
	users := map[string]int{}
	for _, p := range r.Projects {
		users[p.LinearTeam]++
	}
	for _, p := range r.Projects {
		if users[p.LinearTeam] > 1 && p.LinearProject == "" {
			return fmt.Errorf("key linear_project is missing in %s: team %s is shared, so linear_project is required", fileOf[p.SlackChannel], p.LinearTeam)
		}
	}
	return nil
}

func registryOf(o jsonObject) (Registry, error) {
	var r Registry
	if _, ok := o.keys["products"]; ok {
		return Registry{}, fmt.Errorf("key products is not read in %s: move each project to projects/<project>.json", o.path)
	}
	slack, err := o.object("slack")
	if err != nil {
		return Registry{}, err
	}
	lin, err := o.object("linear")
	if err != nil {
		return Registry{}, err
	}
	for _, k := range []struct {
		obj  jsonObject
		name string
		out  *string
	}{
		{obj: o, name: "company", out: &r.Company},
		{obj: o, name: "agterm_workspace", out: &r.AgtermWorkspace},
		{obj: slack, name: "workspace", out: &r.Slack.Workspace},
		{obj: lin, name: "workspace", out: &r.Linear.Workspace},
		{obj: lin, name: "default_label", out: &r.Linear.DefaultLabel},
	} {
		if *k.out, err = k.obj.required(k.name); err != nil {
			return Registry{}, err
		}
	}
	if r.Linear.Team, err = lin.str("team"); err != nil {
		return Registry{}, err
	}
	r.Timezone = time.UTC
	if zone, err := o.str("timezone"); err != nil {
		return Registry{}, err
	} else if zone != "" {
		if r.Timezone, err = time.LoadLocation(zone); err != nil {
			return Registry{}, fmt.Errorf("key timezone of %s is not an IANA timezone name: %q", o.path, zone)
		}
	}
	if r.AutoMerge, err = o.boolean(autoMergeKey, false); err != nil {
		return Registry{}, err
	}
	if r.AutoFix, err = o.boolean(autoFixKey, false); err != nil {
		return Registry{}, err
	}
	if r.AutoTest, err = o.boolean(autoTestKey, false); err != nil {
		return Registry{}, err
	}
	statuses, err := lin.object("statuses")
	if err != nil {
		return Registry{}, err
	}
	if r.Linear.Statuses, err = statusesOf(statuses); err != nil {
		return Registry{}, err
	}
	return r, nil
}

func statusesOf(o jsonObject) (map[string]string, error) {
	known := map[string]bool{}
	for _, ph := range phases {
		known[ph] = true
	}
	var unknown []string
	for ph := range o.keys {
		if !known[ph] {
			unknown = append(unknown, ph)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("key linear.statuses.%s is not a phase in %s", strings.Join(unknown, ", "), o.path)
	}
	out := make(map[string]string, len(phases))
	for _, ph := range phases {
		name, err := o.required(ph)
		if err != nil {
			return nil, err
		}
		out[ph] = name
	}
	return out, nil
}

// projectOf reads one project file; workspace gives the defaults of the keys a project file may leave out.
func projectOf(o jsonObject, workspace Registry) (Project, error) {
	var p Project
	var err error
	if p.AutoMerge, err = o.boolean(autoMergeKey, workspace.AutoMerge); err != nil {
		return Project{}, err
	}
	if p.AutoFix, err = o.boolean(autoFixKey, workspace.AutoFix); err != nil {
		return Project{}, err
	}
	if p.AutoTest, err = o.boolean(autoTestKey, workspace.AutoTest); err != nil {
		return Project{}, err
	}
	if p.SlackChannel, err = o.required("slack_channel"); err != nil {
		return Project{}, err
	}
	if p.TelegramChat, err = telegramChatOf(o); err != nil {
		return Project{}, err
	}
	if p.LinearTeam, err = o.required("linear_team"); err != nil {
		return Project{}, err
	}
	if p.LinearProject, err = o.str("linear_project"); err != nil {
		return Project{}, err
	}
	wa, err := o.object("whatsapp")
	if err != nil {
		return Project{}, err
	}
	if wa.keys != nil {
		if p.WhatsAppGroup, err = wa.required("group_id"); err != nil {
			return Project{}, err
		}
	}
	level, err := o.str(ProjectPriorityKey)
	if err != nil {
		return Project{}, err
	}
	if p.Priority, err = domain.ParseProjectPriority(level); err != nil {
		return Project{}, fmt.Errorf("key %s in %s: %w", ProjectPriorityKey, o.path, err)
	}
	repos, err := o.list("repos")
	if err != nil {
		return Project{}, err
	}
	if len(repos) == 0 {
		return Project{}, fmt.Errorf("key repos has no repo in %s", o.path)
	}
	for _, ro := range repos {
		r, err := repoOf(ro)
		if err != nil {
			return Project{}, err
		}
		p.Repos = append(p.Repos, r)
	}
	return p, nil
}

// telegramChatOf reads telegram_chat_id: text that holds a whole number other than zero; a missing key is no chat.
func telegramChatOf(o jsonObject) (domain.TelegramChat, error) {
	text, err := o.str(telegramChatKey)
	if err != nil || text == "" {
		return 0, err
	}
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id == 0 || strings.HasPrefix(text, "+") {
		return 0, fmt.Errorf("key %s must be the text of a whole number other than zero, such as \"-1001234567890\", in %s", o.key(telegramChatKey), o.path)
	}
	return domain.TelegramChat(id), nil
}

func repoOf(o jsonObject) (Repo, error) {
	var r Repo
	var err error
	if r.Name, err = o.required("name"); err != nil {
		return Repo{}, err
	}
	if r.DefaultBranch, err = o.required("default_branch"); err != nil {
		return Repo{}, err
	}
	if r.Deploy, err = deployOf(o); err != nil {
		return Repo{}, fmt.Errorf("repo %s: %w", r.Name, err)
	}
	if r.Test, err = testOf(o); err != nil {
		return Repo{}, fmt.Errorf("repo %s: %w", r.Name, err)
	}
	if post, err := o.object("post_deploy"); err != nil {
		return Repo{}, err
	} else if post.keys != nil {
		if r.PostDeploy.Handoff, err = post.required("handoff"); err != nil {
			return Repo{}, err
		}
		if r.Deploy.Manual != "" || strings.TrimSpace(r.PostDeploy.Handoff) == "" || strings.ContainsAny(r.PostDeploy.Handoff, "\n\r") {
			return Repo{}, fmt.Errorf("key %s requires an automatic verified deploy and a single-line handoff name in %s", post.prefix, o.path)
		}
	}
	if review, err := o.object("review"); err != nil {
		return Repo{}, err
	} else if review.keys != nil {
		if r.Review.Mode, err = review.str("mode"); err != nil {
			return Repo{}, err
		}
		if r.Review.Mode != "" && r.Review.Mode != "pr" && r.Review.Mode != "local" {
			return Repo{}, fmt.Errorf("key %s must be pr or local in %s", review.key("mode"), o.path)
		}
		if r.Review.AssetRoot, err = review.str("asset_root"); err != nil {
			return Repo{}, err
		}
		if root := r.Review.AssetRoot; root != "" && (filepath.IsAbs(root) || filepath.ToSlash(filepath.Clean(root)) != root || root == ".." || strings.HasPrefix(root, "../") || strings.ContainsAny(root, "\\\n\r")) {
			return Repo{}, fmt.Errorf("key %s needs a clean repo-relative directory in %s", review.key("asset_root"), o.path)
		}
		if err := json.Unmarshal(review.keys["paths"], &r.Review.Paths); err != nil || len(r.Review.Paths) == 0 {
			return Repo{}, fmt.Errorf("key %s needs nonempty repo-relative file paths or directory prefixes in %s", review.key("paths"), o.path)
		}
		for _, prefix := range r.Review.Paths {
			clean := strings.TrimSuffix(prefix, "/")
			if clean == "" || clean == "." || filepath.IsAbs(clean) || filepath.ToSlash(filepath.Clean(clean)) != clean || strings.ContainsAny(clean, "\\\n\r*?[]") || clean == ".." || strings.HasPrefix(clean, "../") {
				return Repo{}, fmt.Errorf("key %s needs clean repo-relative paths in %s", review.key("paths"), o.path)
			}
		}
		if r.Review.Port, err = review.wholeNumber("port", 1); err != nil {
			return Repo{}, err
		}
		if r.Review.Port < 1 || r.Review.Port > 65535 || r.Review.Mode != "local" && !r.Test.Enabled() {
			return Repo{}, fmt.Errorf("key %s needs a port from 1 to 65535 and a configured repo test in %s", review.prefix, o.path)
		}
	}
	if r.QAMemoryMB, err = o.wholeNumber(QAMemoryKey, 1); err != nil {
		return Repo{}, err
	}
	if r.TestMemoryMB, err = o.wholeNumber(TestMemoryKey, 1); err != nil {
		return Repo{}, err
	}
	if value, err := o.wholeNumber(TestStartupMemoryKey, 1); err == nil {
		r.TestStartupMemoryMB = value
	}
	if value, err := o.wholeNumber(TestRuntimeMemoryKey, 1); err == nil {
		r.TestRuntimeMemoryMB = value
	}
	overrides, err := o.object("profile_overrides")
	if err != nil || overrides.keys == nil {
		return r, err
	}
	r.ProfileOverrides = make(map[string]string, len(overrides.keys))
	for k, raw := range overrides.keys {
		v, ok := scalarText(raw)
		if !ok {
			return Repo{}, fmt.Errorf("key %s must be a string, number or boolean in %s", overrides.key(k), o.path)
		}
		r.ProfileOverrides[k] = v
	}
	return r, nil
}

// deployOf reads the required deploy object of a repo.
func deployOf(repo jsonObject) (RepoDeploy, error) {
	if raw, ok := repo.keys["deploy"]; !ok || isNull(raw) {
		return RepoDeploy{}, fmt.Errorf("key %s is missing in %s", repo.key("deploy"), repo.path)
	}
	o, err := repo.object("deploy")
	if err != nil {
		return RepoDeploy{}, err
	}
	d := RepoDeploy{Timeout: defaultDeployTimeout}
	for _, k := range []struct {
		name string
		out  *string
	}{
		{name: "job", out: &d.Job},
		{name: "check", out: &d.Check},
		{name: "manual", out: &d.Manual},
	} {
		if *k.out, err = o.str(k.name); err != nil {
			return RepoDeploy{}, err
		}
	}
	if (d.Manual != "") == (d.Job != "" || d.Check != "") {
		return RepoDeploy{}, fmt.Errorf("key %s needs manual alone, or job or check (without manual) in %s", o.prefix, o.path)
	}
	if raw, ok := o.keys["timeout_minutes"]; ok && !isNull(raw) {
		var minutes int
		if err := json.Unmarshal(raw, &minutes); err != nil || minutes <= 0 {
			return RepoDeploy{}, fmt.Errorf("key %s must be a whole number above zero in %s", o.key("timeout_minutes"), o.path)
		}
		d.Timeout = time.Duration(minutes) * time.Minute
	}
	return d, nil
}

// testOf reads the optional test object of a repo; when it is there, it needs start, stop and an http(s) url, and
// takes an optional http(s) check_url.
func testOf(repo jsonObject) (RepoTest, error) {
	o, err := repo.object("test")
	if err != nil || o.keys == nil {
		return RepoTest{}, err
	}
	var t RepoTest
	for _, k := range []struct {
		name string
		out  *string
	}{
		{name: "start", out: &t.Start},
		{name: "stop", out: &t.Stop},
		{name: "url", out: &t.URL},
	} {
		if *k.out, err = o.required(k.name); err != nil {
			return RepoTest{}, err
		}
	}
	if t.CheckURL, err = o.str("check_url"); err != nil {
		return RepoTest{}, err
	}
	for name, url := range map[string]string{"url": t.URL, "check_url": t.CheckURL} {
		if url != "" && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			return RepoTest{}, fmt.Errorf("key %s must start with http:// or https:// in %s", o.key(name), o.path)
		}
	}
	return t, nil
}

// scalarText is the text of a JSON string, number or boolean; a number keeps its JSON spelling.
func scalarText(raw json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	switch t := v.(type) {
	case string:
		return t, true
	case json.Number:
		return t.String(), true
	case bool:
		return strconv.FormatBool(t), true
	default:
		return "", false
	}
}

// jsonObject is one JSON object of a registry file. It reads keys by their exact names, as registry.py does
// (encoding/json would match a struct field case-insensitively), and never keeps a key it is not asked for.
// Error text names the file and the key, never a value.
type jsonObject struct {
	path string
	// prefix is the key path of the object in its file, empty at the top.
	prefix string
	keys   map[string]json.RawMessage
}

// readObject reads a JSON file whose top level is an object.
func readObject(path string) (jsonObject, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return jsonObject{}, fmt.Errorf("file %s is missing", path)
		}
		return jsonObject{}, fmt.Errorf("cannot read %s: %w", path, err)
	}
	o := jsonObject{path: path}
	err = json.Unmarshal(raw, &o.keys)
	var syntaxErr *json.SyntaxError
	switch {
	case err == nil && o.keys != nil:
		return o, nil
	case errors.As(err, &syntaxErr):
		return jsonObject{}, fmt.Errorf("%s is not valid JSON at byte %d", path, syntaxErr.Offset)
	default:
		return jsonObject{}, fmt.Errorf("%s is not a JSON object", path)
	}
}

func (o jsonObject) key(name string) string {
	if o.prefix == "" {
		return name
	}
	return fmt.Sprintf("%s.%s", o.prefix, name)
}

func isNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// str reads a string key; a missing key and JSON null are "".
func (o jsonObject) str(name string) (string, error) {
	raw, ok := o.keys[name]
	if !ok || isNull(raw) {
		return "", nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("key %s must be a string in %s", o.key(name), o.path)
	}
	return v, nil
}

// required reads a string key that must not be empty.
func (o jsonObject) required(name string) (string, error) {
	v, err := o.str(name)
	if err == nil && v == "" {
		return "", fmt.Errorf("key %s is missing in %s", o.key(name), o.path)
	}
	return v, err
}

// wholeNumber reads an optional whole number key of at least least; a missing key and JSON null are zero.
func (o jsonObject) wholeNumber(name string, least int) (int, error) {
	raw, ok := o.keys[name]
	if !ok || isNull(raw) {
		return 0, nil
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil || v < least {
		return 0, fmt.Errorf("key %s must be a whole number of at least %d in %s", o.key(name), least, o.path)
	}
	return v, nil
}

// boolean reads an optional true or false key; a missing key and JSON null are otherwise.
func (o jsonObject) boolean(name string, otherwise bool) (bool, error) {
	raw, ok := o.keys[name]
	if !ok || isNull(raw) {
		return otherwise, nil
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, fmt.Errorf("key %s must be true or false in %s", o.key(name), o.path)
	}
	return v, nil
}

// object reads an object key; a missing key and JSON null are an object with no keys.
func (o jsonObject) object(name string) (jsonObject, error) {
	child := jsonObject{path: o.path, prefix: o.key(name)}
	raw, ok := o.keys[name]
	if !ok || isNull(raw) {
		return child, nil
	}
	if err := json.Unmarshal(raw, &child.keys); err != nil {
		return jsonObject{}, fmt.Errorf("key %s must be an object in %s", child.prefix, o.path)
	}
	return child, nil
}

// list reads a list of objects; a missing key and JSON null are an empty list.
func (o jsonObject) list(name string) ([]jsonObject, error) {
	raw, ok := o.keys[name]
	if !ok || isNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("key %s must be a list in %s", o.key(name), o.path)
	}
	out := make([]jsonObject, 0, len(items))
	for i, item := range items {
		child := jsonObject{path: o.path, prefix: fmt.Sprintf("%s[%d]", o.key(name), i)}
		if err := json.Unmarshal(item, &child.keys); err != nil || child.keys == nil {
			return nil, fmt.Errorf("key %s must be an object in %s", child.prefix, o.path)
		}
		out = append(out, child)
	}
	return out, nil
}
