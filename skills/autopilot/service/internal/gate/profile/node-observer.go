package profile

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

//go:embed observers/managed-intent.cjs
var managedIntentPreset []byte

var ErrObserverAuthorization = errors.New("managed-intent observer authorization refused")

const managedIntentPresetName = "managed-intent-v1"
const managedIntentManifestEnv = "AUTOPILOT_MANAGED_INTENT_MANIFEST"
const vitestMetadataMaxBytes = 64 * 1024

type ManagedIntentSource struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type ManagedIntentSite struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

type ManagedIntentAuthorization struct {
	Version       int                   `json:"version"`
	Preset        string                `json:"preset"`
	PresetSHA256  string                `json:"preset_sha256"`
	Run           string                `json:"run"`
	Repo          string                `json:"repo"`
	Head          string                `json:"head"`
	TestDir       string                `json:"test_dir"`
	Output        string                `json:"output"`
	Attempt       string                `json:"attempt"`
	ExpiresAt     time.Time             `json:"expires_at"`
	VitestVersion string                `json:"vitest_version"`
	Sources       []ManagedIntentSource `json:"sources"`
	Sites         []ManagedIntentSite   `json:"sites"`
}

type managedIntentWorker struct {
	Version             int                   `json:"version"`
	Preset              string                `json:"preset"`
	PresetSHA256        string                `json:"preset_sha256"`
	AuthorizationSHA256 string                `json:"authorization_sha256"`
	Head                string                `json:"head"`
	Checkout            string                `json:"checkout"`
	Capture             string                `json:"capture"`
	ExpiresAt           time.Time             `json:"expires_at"`
	VitestVersion       string                `json:"vitest_version"`
	Sources             []ManagedIntentSource `json:"sources"`
	Sites               []ManagedIntentSite   `json:"sites"`
}

var observerComponent = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,95}$`)
var observerDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var observerHead = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
var observerVersion = regexp.MustCompile(`^5\.[0-9]+\.[0-9]+$`)

func (p Profile) executeTests(ctx context.Context, d Dirs, command string) (int, error) {
	logPath := filepath.Join(d.Out, "test.log")
	repoDir := filepath.Dir(d.Out)
	gateDir := filepath.Dir(repoDir)
	runDir := filepath.Dir(gateDir)
	runBase := filepath.Dir(runDir)
	runsDir := filepath.Dir(runBase)
	if filepath.Base(d.Out) != "head-again" || filepath.Base(gateDir) != "gate" ||
		filepath.Base(runDir) != "run" || filepath.Base(runsDir) != ".autopilot-runs" {
		return execute(ctx, d.Repo, logPath, command)
	}
	key, repo := filepath.Base(runBase), filepath.Base(repoDir)
	if !observerComponent.MatchString(key) || !observerComponent.MatchString(repo) {
		return execute(ctx, d.Repo, logPath, command)
	}
	workspace := filepath.Dir(runsDir)
	authPath := filepath.Join(workspace, ".workspace", "autopilot", "diagnostic-releases", key, fmt.Sprintf("%s.json", repo))
	if _, err := os.Lstat(authPath); errors.Is(err, os.ErrNotExist) {
		return execute(ctx, d.Repo, logPath, command)
	} else if err != nil {
		return 0, observerRefused("authorization_unreadable")
	}
	if p.Language != LanguageNode || p.count != vitestRunner().count || p.test != vitestRunner().test ||
		command != expand(vitestRunner().count, map[string]string{"junit": filepath.Join(d.Out, "junit.xml")}) {
		return 0, observerRefused("native_full_vitest_repeat_required")
	}
	for _, name := range []string{"NODE_OPTIONS", managedIntentManifestEnv} {
		if os.Getenv(name) != "" {
			return 0, observerRefused("inherited_observer_options_refused")
		}
	}
	authDir, err := observerDirectory(filepath.Dir(authPath))
	if err != nil {
		return 0, observerRefused("authorization_directory_unsafe")
	}
	defer authDir.Close()
	info, err := authDir.Stat()
	if err != nil {
		return 0, observerRefused("authorization_directory_unreadable")
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode().Perm() != 0o700 || owner.Uid != uint32(os.Geteuid()) {
		return 0, observerRefused("authorization_directory_not_private_or_service_owned")
	}
	authFile, err := observerFile(authDir, filepath.Base(authPath), 65536)
	if err != nil {
		return 0, observerRefused("authorization_file_unsafe")
	}
	defer authFile.Close()
	body, err := io.ReadAll(io.LimitReader(authFile, 65537))
	if err != nil || len(body) > 65536 {
		return 0, observerRefused("authorization_unreadable")
	}
	var authorization ManagedIntentAuthorization
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&authorization); err != nil {
		return 0, observerRefused("authorization_invalid_json")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return 0, observerRefused("authorization_trailing_json")
	}
	checkout, err := p.validateObserver(ctx, d, authorization)
	if err != nil {
		return 0, fmt.Errorf("cannot authorize observer: %w", err)
	}
	if authorization.Run != key || authorization.Repo != repo || authorization.Output != d.Out {
		return 0, observerRefused("authorization_scope_mismatch")
	}
	sourceCheckout := filepath.Join(runBase, repo)
	sourceCommon, err := observerGit(ctx, sourceCheckout, "rev-parse", "--git-common-dir")
	if err != nil {
		return 0, observerRefused("run_checkout_unavailable")
	}
	cloneCommon, err := observerGit(ctx, checkout, "rev-parse", "--git-common-dir")
	if err != nil {
		return 0, observerRefused("clone_metadata_unavailable")
	}
	if !filepath.IsAbs(sourceCommon) {
		sourceCommon = filepath.Join(sourceCheckout, sourceCommon)
	}
	if !filepath.IsAbs(cloneCommon) {
		cloneCommon = filepath.Join(checkout, cloneCommon)
	}
	if filepath.Clean(sourceCommon) != filepath.Clean(cloneCommon) {
		return 0, observerRefused("clone_does_not_belong_to_run")
	}
	consumed := fmt.Sprintf("%s.%s.consumed", filepath.Base(authPath), authorization.Attempt)
	if err := unix.Linkat(int(authDir.Fd()), filepath.Base(authPath), int(authDir.Fd()), consumed, 0); err != nil {
		return 0, observerRefused("authorization_already_consumed_or_unclaimable")
	}
	var original, linked unix.Stat_t
	if unix.Fstat(int(authFile.Fd()), &original) != nil ||
		unix.Fstatat(int(authDir.Fd()), consumed, &linked, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		original.Ino != linked.Ino || original.Dev != linked.Dev {
		return 0, observerRefused("authorization_changed_during_consumption")
	}
	if _, err := authFile.Seek(0, io.SeekStart); err != nil {
		return 0, observerRefused("authorization_recheck_unavailable")
	}
	claimedBody, err := io.ReadAll(io.LimitReader(authFile, 65537))
	if err != nil || !bytes.Equal(body, claimedBody) {
		return 0, observerRefused("authorization_changed_during_consumption")
	}
	var named unix.Stat_t
	if unix.Fstatat(int(authDir.Fd()), filepath.Base(authPath), &named, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		named.Ino != original.Ino || named.Dev != original.Dev {
		return 0, observerRefused("authorization_replaced_during_consumption")
	}
	if err := unix.Unlinkat(int(authDir.Fd()), filepath.Base(authPath), 0); err != nil {
		return 0, observerRefused("authorization_consumption_incomplete")
	}
	if err := authDir.Sync(); err != nil {
		return 0, observerRefused("authorization_consumption_not_durable")
	}
	stage, worker, err := stageManagedIntent(observerStageData{
		Workspace: workspace, Authorization: authorization, Checkout: checkout, Body: body,
	})
	if err != nil {
		return 0, fmt.Errorf("cannot stage observer: %w", err)
	}
	defer stage.Close()
	if !time.Now().Before(authorization.ExpiresAt) {
		return 0, observerRefused("authorization_expired_after_consumption")
	}
	workerPath := filepath.Join(stage.Name(), "worker.json")
	recorderPath := filepath.Join(stage.Name(), "managed-intent.cjs")
	observed := fmt.Sprintf("%s=%s %s %s", managedIntentManifestEnv, quote(workerPath), command,
		quote(fmt.Sprintf("--execArgv=--require=%s", recorderPath)))
	code, runErr := execute(ctx, d.Repo, logPath, observed)
	complete, count := observerCaptureComplete(worker.Capture)
	complete = complete && ctx.Err() == nil && runErr == nil && !endedBySignal(code) &&
		observerRunnerComplete(filepath.Join(d.Out, "junit.xml"))
	outcome, marshalErr := json.Marshal(struct {
		ExitCode        int  `json:"exit_code"`
		Stopped         bool `json:"stopped"`
		CaptureComplete bool `json:"capture_complete"`
		CaptureFiles    int  `json:"capture_files"`
	}{ExitCode: code, Stopped: ctx.Err() != nil, CaptureComplete: complete, CaptureFiles: count})
	if marshalErr != nil {
		log.Warn().Ctx(ctx).Msg("observer completion status could not be encoded")
	} else if err := observerWrite(stage, "outcome.json", outcome); err != nil {
		log.Warn().Ctx(ctx).Msg("observer completion status could not be stored")
	}
	return code, runErr
}

func (p Profile) validateObserver(ctx context.Context, d Dirs, a ManagedIntentAuthorization) (string, error) {
	if a.Version != 1 || a.Preset != managedIntentPresetName ||
		a.PresetSHA256 != fmt.Sprintf("%x", sha256.Sum256(managedIntentPreset)) ||
		!observerHead.MatchString(a.Head) || !observerComponent.MatchString(a.Attempt) || len(a.Attempt) < 8 ||
		!observerVersion.MatchString(a.VitestVersion) || !time.Now().Before(a.ExpiresAt) ||
		a.ExpiresAt.After(time.Now().Add(time.Hour)) || len(a.Sources) == 0 || len(a.Sources) > 3 {
		return "", observerRefused("authorization_binding_invalid")
	}
	for _, path := range []string{d.Repo, d.Out} {
		dir, err := observerDirectory(path)
		if err != nil {
			return "", observerRefused("execution_path_not_canonical")
		}
		if err := dir.Close(); err != nil {
			return "", observerRefused("execution_directory_unavailable")
		}
	}
	checkout, err := observerGit(ctx, d.Repo, "rev-parse", "--show-toplevel")
	if err != nil || filepath.Base(checkout) != "head" ||
		!strings.HasPrefix(filepath.Base(filepath.Dir(checkout)), "autopilot-gate-") {
		return "", observerRefused("native_head_clone_required")
	}
	if head, err := observerGit(ctx, checkout, "rev-parse", "HEAD"); err != nil || head != a.Head {
		return "", observerRefused("head_mismatch")
	}
	if _, err := observerGit(ctx, checkout, "symbolic-ref", "-q", "HEAD"); err == nil {
		return "", observerRefused("detached_head_required")
	}
	testDir, err := filepath.Rel(checkout, d.Repo)
	if err != nil || a.TestDir != filepath.ToSlash(testDir) || !observerRelative(a.TestDir) {
		return "", observerRefused("test_directory_mismatch")
	}
	packagePath := filepath.Join(d.Repo, "node_modules", "vitest", "package.json")
	fd, err := unix.Open(packagePath, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", observerRefused("installed_vitest_unavailable")
	}
	packageFile := os.NewFile(uintptr(fd), packagePath)
	info, statErr := packageFile.Stat()
	if statErr != nil || !info.Mode().IsRegular() || info.Size() > vitestMetadataMaxBytes {
		packageFile.Close()
		return "", observerRefused("installed_vitest_metadata_unsafe")
	}
	packageBody, readErr := io.ReadAll(io.LimitReader(packageFile, vitestMetadataMaxBytes+1))
	closeErr := packageFile.Close()
	if readErr != nil || closeErr != nil || len(packageBody) > vitestMetadataMaxBytes {
		return "", observerRefused("installed_vitest_metadata_unsafe")
	}
	var installed struct { Version string `json:"version"` }
	if json.Unmarshal(packageBody, &installed) != nil || installed.Version != a.VitestVersion {
		return "", observerRefused("installed_vitest_version_mismatch")
	}
	sources := map[string]bool{}
	for _, source := range a.Sources {
		if !observerRelative(source.Path) || !observerDigest.MatchString(source.SHA256) || sources[source.Path] {
			return "", observerRefused("source_binding_invalid")
		}
		dir, err := observerDirectory(filepath.Dir(filepath.Join(checkout, source.Path)))
		if err != nil {
			return "", observerRefused("source_path_unsafe")
		}
		fd, err := unix.Openat(int(dir.Fd()), filepath.Base(source.Path), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		dir.Close()
		if err != nil {
			return "", observerRefused("source_unavailable")
		}
		file := os.NewFile(uintptr(fd), source.Path)
		info, statErr := file.Stat()
		content, readErr := io.ReadAll(io.LimitReader(file, 1048577))
		file.Close()
		if statErr != nil || !info.Mode().IsRegular() || readErr != nil || len(content) > 1048576 ||
			fmt.Sprintf("%x", sha256.Sum256(content)) != source.SHA256 {
			return "", observerRefused("source_hash_mismatch")
		}
		cmd := exec.CommandContext(ctx, "git", "--literal-pathspecs", "-C", checkout, "show", fmt.Sprintf("HEAD:%s", source.Path))
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
		committed, err := cmd.Output()
		if err != nil || !bytes.Equal(content, committed) {
			return "", observerRefused("source_differs_from_head")
		}
		sources[source.Path] = true
	}
	required := map[string]bool{"target": false, "action": false, "enqueued": false, "transmitted": false,
		"incoming-result": false, "queue": false, "request": false, "predicate": false,
		"resolved": false, "disconnect": false, "cleanup": false}
	if len(a.Sites) != len(required) {
		return "", observerRefused("required_sites_missing")
	}
	for _, site := range a.Sites {
		seen, known := required[site.Kind]
		if !known || seen || !sources[site.Source] || site.Line < 0 || site.Column < 0 {
			return "", observerRefused("site_binding_invalid")
		}
		required[site.Kind] = true
	}
	return checkout, nil
}

type observerStageData struct {
	Workspace     string
	Authorization ManagedIntentAuthorization
	Checkout      string
	Body          []byte
}

func stageManagedIntent(d observerStageData) (*os.File, managedIntentWorker, error) {
	a := d.Authorization
	parent, err := observerDirectory(filepath.Join(d.Workspace, ".workspace", "autopilot"))
	if err != nil {
		return nil, managedIntentWorker{}, observerRefused("staging_parent_unsafe")
	}
	for _, component := range []string{"diagnostic-captures", a.Run, a.Repo} {
		next, err := observerMkdir(parent, component)
		if err != nil {
			parent.Close()
			return nil, managedIntentWorker{}, observerRefused("staging_directory_unsafe")
		}
		parent.Close()
		parent = next
	}
	if err := unix.Mkdirat(int(parent.Fd()), a.Attempt, 0o700); err != nil {
		parent.Close()
		return nil, managedIntentWorker{}, observerRefused("attempt_directory_already_exists_or_unavailable")
	}
	stage, err := observerDirectory(filepath.Join(parent.Name(), a.Attempt))
	parent.Close()
	if err != nil {
		return nil, managedIntentWorker{}, observerRefused("attempt_directory_unsafe")
	}
	capture, err := observerMkdir(stage, "capture")
	if err != nil {
		stage.Close()
		return nil, managedIntentWorker{}, observerRefused("capture_directory_unsafe")
	}
	capture.Close()
	worker := managedIntentWorker{Version: 1, Preset: a.Preset, PresetSHA256: a.PresetSHA256,
		AuthorizationSHA256: fmt.Sprintf("%x", sha256.Sum256(d.Body)), Head: a.Head,
		Checkout: d.Checkout, Capture: filepath.Join(stage.Name(), "capture"), ExpiresAt: a.ExpiresAt,
		VitestVersion: a.VitestVersion, Sources: a.Sources, Sites: a.Sites}
	body, err := json.Marshal(worker)
	if err != nil {
		stage.Close()
		return nil, managedIntentWorker{}, observerRefused("worker_manifest_encoding_failed")
	}
	if len(body) > 65536 || len(managedIntentPreset) > 32768 {
		stage.Close()
		return nil, managedIntentWorker{}, observerRefused("staging_byte_limit")
	}
	if err := observerWrite(stage, "managed-intent.cjs", managedIntentPreset); err != nil {
		stage.Close()
		return nil, managedIntentWorker{}, observerRefused("preset_staging_failed")
	}
	if err := observerWrite(stage, "worker.json", body); err != nil {
		stage.Close()
		return nil, managedIntentWorker{}, observerRefused("worker_manifest_staging_failed")
	}
	return stage, worker, nil
}

func observerDirectory(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, observerRefused("noncanonical_directory")
	}
	fd, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open directory root: %w", err)
	}
	for _, component := range strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator)) {
		if component == "" {
			continue
		}
		next, openErr := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if openErr != nil {
			return nil, fmt.Errorf("cannot open canonical directory: %w", openErr)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}

func observerFile(dir *os.File, name string, limit int64) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open observer file: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot stat observer file: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 ||
		stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 || info.Size() > limit {
		file.Close()
		return nil, observerRefused("private_regular_service_owned_file_required")
	}
	return file, nil
}

func observerMkdir(parent *os.File, name string) (*os.File, error) {
	if err := unix.Mkdirat(int(parent.Fd()), name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("cannot create observer directory: %w", err)
	}
	dir, err := observerDirectory(filepath.Join(parent.Name(), name))
	if err != nil {
		return nil, fmt.Errorf("cannot open observer directory: %w", err)
	}
	info, err := dir.Stat()
	if err != nil {
		dir.Close()
		return nil, fmt.Errorf("cannot stat observer directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode().Perm() != 0o700 || stat.Uid != uint32(os.Geteuid()) {
		dir.Close()
		return nil, observerRefused("private_service_owned_directory_required")
	}
	return dir, nil
}

func observerWrite(dir *os.File, name string, body []byte) error {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot create observer artifact: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	if _, err := file.Write(body); err != nil {
		return fmt.Errorf("cannot write observer artifact: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("cannot sync observer artifact: %w", err)
	}
	return nil
}

func observerGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	body, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("cannot inspect observer checkout: %w", err)
	}
	return strings.TrimSpace(string(body)), nil
}

func observerRelative(path string) bool {
	return path != "" && !filepath.IsAbs(path) && filepath.ToSlash(filepath.Clean(path)) == path &&
		path != ".." && !strings.HasPrefix(path, "../") && !strings.ContainsAny(path, "\\:\x00")
}

func observerRefused(reason string) error {
	return fmt.Errorf("%w: %s", ErrObserverAuthorization, reason)
}

func observerRunnerComplete(path string) bool {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16*1024*1024 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(file, 16*1024*1024+1))
	if err != nil || len(body) > 16*1024*1024 {
		return false
	}
	var report struct {
		XMLName xml.Name `xml:"testsuites"`
		Tests   *int     `xml:"tests,attr"`
		Errors  *int     `xml:"errors,attr"`
		Suites  []struct {
			Errors *int `xml:"errors,attr"`
			Cases  []struct {
				Errors []struct{} `xml:"error"`
			} `xml:"testcase"`
		} `xml:"testsuite"`
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	if decoder.Decode(&report) != nil || report.Tests == nil || report.Errors == nil ||
		*report.Tests <= 0 || *report.Errors != 0 {
		return false
	}
	cases := 0
	for _, suite := range report.Suites {
		if suite.Errors == nil || *suite.Errors != 0 {
			return false
		}
		for _, test := range suite.Cases {
			if len(test.Errors) != 0 {
				return false
			}
			cases++
		}
	}
	if cases != *report.Tests {
		return false
	}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return true
		}
		text, ok := token.(xml.CharData)
		if err != nil || !ok || len(bytes.TrimSpace(text)) != 0 {
			return false
		}
	}
}

func observerCaptureComplete(path string) (bool, int) {
	dir, err := observerDirectory(path)
	if err != nil {
		return false, 0
	}
	defer dir.Close()
	count, targets := 0, 0
	complete := true
	for slot := 0; slot < 16; slot++ {
		file, err := observerFile(dir, fmt.Sprintf("worker-%d.json", slot), 56*1024)
		if err != nil {
			if !errors.Is(err, unix.ENOENT) {
				complete = false
			}
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(file, 56*1024+1))
		file.Close()
		count++
		var report struct {
			Health struct {
				Complete       bool `json:"complete"`
				TargetObserved bool `json:"target_observed"`
			} `json:"health"`
		}
		if readErr != nil || len(body) > 56*1024 || json.Unmarshal(body, &report) != nil {
			complete = false
		} else if report.Health.TargetObserved {
			targets++
			complete = complete && report.Health.Complete
		}
	}
	if _, err := os.Lstat(filepath.Join(path, "incomplete")); err == nil {
		complete = false
	}
	return complete && targets > 0, count
}
