package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/tests"
)

func TestRun_TestStopUpgradeLoadsSettingsWithoutTheLiveService(t *testing.T) {
	if got := run([]string{"test-stop-upgrade", "--settings", filepath.Join(t.TempDir(), "missing")}); got != exitError {
		t.Fatalf("upgrade stop returned %d, want a settings error without calling the live service", got)
	}
}

func TestTestStopUpgrade_RefusesRunWorktreesBeforeReadingSlot(t *testing.T) {
	for _, path := range []string{".autopilot-runs", ".autopilot-runs/ABC-1/web/internal"} {
		t.Run(path, func(t *testing.T) {
			root, settings := newWorkspace(t, map[string]string{"web": project("web", "ABC", "")})
			home := t.TempDir()
			t.Setenv("HOME", home)
			cwd := filepath.Join(root, path)
			if err := os.MkdirAll(cwd, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(cwd)
			var out, errOut bytes.Buffer
			got := testStopUpgrade([]string{"--settings", settings}, &out, &errOut)
			if got != exitError || out.Len() != 0 || !strings.Contains(errOut.String(), "control room") || !strings.Contains(errOut.String(), ".autopilot-runs") {
				t.Fatalf("run checkout reached upgrade stop: code=%d, out=%q, err=%q", got, out.String(), errOut.String())
			}
			if _, err := os.Stat(filepath.Join(home, testSlotFolder)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("run checkout accessed the device slot folder: %v", err)
			}
		})
	}
}

func TestTestStopUpgrade_AllowsSimilarlyNamedControlRoomFolder(t *testing.T) {
	root, settings := newWorkspace(t, map[string]string{"web": project("web", "ABC", "")})
	t.Setenv("HOME", t.TempDir())
	cwd := filepath.Join(root, ".autopilot-runs-backup")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	var out, errOut bytes.Buffer
	if got := testStopUpgrade([]string{"--settings", settings}, &out, &errOut); got != exitOK || !strings.Contains(out.String(), "no test holds") || errOut.Len() != 0 {
		t.Fatalf("control room refused: code=%d, out=%q, err=%q", got, out.String(), errOut.String())
	}
}

func TestTestStopUpgrade_RejectsBadArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"--unknown"}, {"--settings", "somewhere", "extra"}, {"--settings", "somewhere", "--force"}} {
		var out, errOut bytes.Buffer
		if got := testStopUpgrade(args, &out, &errOut); got != exitUsage || out.Len() != 0 {
			t.Fatalf("args %v: code %d, output %q, error %q", args, got, out.String(), errOut.String())
		}
	}
}

type upgradeFixture struct {
	settings string
	slot     domain.TestSlot
	slots    *testslot.Store
	slack    *tests.FakeSlack
	data     testStopUpgradeData
}

func newUpgradeFixture(t *testing.T, stop string) upgradeFixture {
	t.Helper()
	root, settings := newWorkspace(t, map[string]string{"web": fmt.Sprintf(`{
		"slack_channel":"web", "linear_team":"ABC", "repos":[{
		"name":"web", "default_branch":"main", "deploy":{"manual":"make deploy"},
		"test":{"start":"make start", "stop":%q, "url":"http://localhost:18000"}}]}`, stop)})
	writeTestFile(t, filepath.Join(settings, "config.yaml"), "owner:\n  slack_user_id: U0ABC\nservice:\n  source_dir: /src\ntest_page:\n  listen: 127.0.0.1:18001\n  url: http://localhost:18001\n")
	repo := filepath.Join(root, "web")
	gitUpgradeFixture(t, root, "init", "-q", repo)
	writeTestFile(t, filepath.Join(repo, "README.md"), "fixture\n")
	gitUpgradeFixture(t, repo, "add", "README.md")
	gitUpgradeFixture(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture")
	dir := filepath.Join(root, ".autopilot-tests", "web-test")
	gitUpgradeFixture(t, repo, "worktree", "add", "--detach", dir, "HEAD")
	slot := domain.TestSlot{
		Workspace: "acme", Repo: "web", Dir: dir, Stop: stop, At: time.Now().UTC(),
		ThreadTS: "1700000000.000001", CardChannel: "CWEB", CardTS: "1700000000.000002",
		SHA: gitUpgradeFixture(t, dir, "rev-parse", "HEAD"),
		Repeats: []domain.TestCardRef{{ChannelID: "CWEB", ThreadTS: "1700000000.000003", TS: "1700000000.000004"}},
	}
	slots := testslot.New(t.TempDir())
	if _, claimed, err := slots.Claim(slot); err != nil || !claimed {
		t.Fatalf("claim fixture: %v, %v", claimed, err)
	}
	fake := tests.NewFakeSlack(t)
	fake.Channels = []tests.SlackChannel{{ID: "CWEB", Name: "web", IsMember: true}}
	return upgradeFixture{settings: settings, slot: slot, slots: slots, slack: fake,
		data: testStopUpgradeData{Slots: slots, Slack: slackpost.NewPoster(fake.API())}}
}

func gitUpgradeFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestTestStopUpgrade_StopsAndClosesPersistedCards(t *testing.T) {
	t.Parallel()
	f := newUpgradeFixture(t, "touch stopped")
	stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
	if err != nil || !stopped {
		t.Fatalf("stop: %v, %v", stopped, err)
	}
	if _, err := os.Stat(filepath.Join(f.slot.Dir, "stopped")); err != nil {
		t.Fatalf("registry stop command did not run: %v", err)
	}
	if _, held, err := f.slots.Current(); err != nil || held {
		t.Fatalf("slot after stop: held=%v, %v", held, err)
	}
	updates := f.slack.Updates()
	if len(updates) != 2 {
		t.Fatalf("updates=%v, want the original and repeated cards", updates)
	}
	for _, ts := range []string{f.slot.CardTS, f.slot.Repeats[0].TS} {
		found := false
		for _, update := range updates {
			if update.TS == ts && update.Channel == f.slot.CardChannel && strings.Contains(update.Blocks, "Stopped the test") && !strings.Contains(update.Blocks, "stop-main-test") {
				found = true
			}
		}
		if !found {
			t.Fatalf("card %s still has no closed update: %v", ts, updates)
		}
	}
	stopped, err = stopTestForUpgrade(t.Context(), f.settings, f.data)
	if err != nil || stopped || len(f.slack.Updates()) != 2 {
		t.Fatalf("free slot should do nothing: stopped=%v, %v", stopped, err)
	}
}

func TestTestStopUpgrade_AcceptsTheWorkspaceCanonicalPathAlias(t *testing.T) {
	t.Parallel()
	f := newUpgradeFixture(t, "touch stopped")
	alias := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(filepath.Dir(filepath.Dir(f.settings)), alias); err != nil {
		t.Fatal(err)
	}
	stopped, err := stopTestForUpgrade(t.Context(), filepath.Join(alias, ".workspace", "autopilot"), f.data)
	if err != nil || !stopped {
		t.Fatalf("workspace alias refused: %v, %v", stopped, err)
	}
}

func TestTestStopUpgrade_RefusesUntrustedOrStartingSlots(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*domain.TestSlot){
		"foreign workspace": func(s *domain.TestSlot) { s.Workspace = "other" },
		"PR test lacks persisted ready proof": func(s *domain.TestSlot) { s.IssueKey = "ABC-1" },
		"unknown repo": func(s *domain.TestSlot) { s.Repo = "unknown" },
		"recorded command changed": func(s *domain.TestSlot) { s.Stop = "touch unauthorized" },
		"wrong checkout": func(s *domain.TestSlot) { s.Dir = filepath.Dir(s.Dir) },
		"missing ready card": func(s *domain.TestSlot) { s.CardTS = "" },
		"missing ready SHA": func(s *domain.TestSlot) { s.SHA = "" },
		"wrong SHA": func(s *domain.TestSlot) { s.SHA = strings.Repeat("0", 40) },
		"wrong channel": func(s *domain.TestSlot) { s.CardChannel = "COTHER" },
		"wrong repeat channel": func(s *domain.TestSlot) { s.Repeats[0].ChannelID = "COTHER" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newUpgradeFixture(t, "touch stopped")
			if err := f.slots.Release(f.slot.Workspace, f.slot.IssueKey, f.slot.Repo); err != nil {
				t.Fatal(err)
			}
			change(&f.slot)
			if _, claimed, err := f.slots.Claim(f.slot); err != nil || !claimed {
				t.Fatalf("claim changed fixture: %v, %v", claimed, err)
			}
			stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
			if err == nil || stopped {
				t.Fatalf("unsafe slot accepted: stopped=%v, %v", stopped, err)
			}
			current, held, readErr := f.slots.Current()
			if readErr != nil || !held || !reflect.DeepEqual(current, f.slot) {
				t.Fatalf("refusal changed slot: %v, %v", current, readErr)
			}
			if _, err := os.Stat(filepath.Join(f.slot.Dir, "stopped")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal ran stop: %v", err)
			}
			if len(f.slack.Updates()) != 0 || len(f.slack.Posts()) != 0 {
				t.Fatal("refusal changed cards")
			}
		})
	}
}

func TestTestStopUpgrade_FailedStopKeepsSlotAndCards(t *testing.T) {
	t.Parallel()
	f := newUpgradeFixture(t, "printf '%s' 'private-command-output'; exit 23")
	stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
	if err == nil || stopped {
		t.Fatalf("failed command reported success: %v, %v", stopped, err)
	}
	current, held, readErr := f.slots.Current()
	if readErr != nil || !held || !reflect.DeepEqual(current, f.slot) || len(f.slack.Updates()) != 0 {
		t.Fatalf("failed stop changed slot or cards: %v, %v", current, readErr)
	}
	for _, secret := range []string{"private-command-output", "xoxb-secret", "lin-secret", projectToken} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("stop failure exposed private output or credentials")
		}
	}
}

func TestTestStopUpgrade_CardFailureReportsReleasedSlot(t *testing.T) {
	t.Parallel()
	f := newUpgradeFixture(t, "touch stopped")
	f.slack.RejectWith = "not_in_channel"
	stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
	if err == nil || !stopped || !strings.Contains(err.Error(), "slot released") {
		t.Fatalf("card failure must distinguish the successful stop: %v, %v", stopped, err)
	}
	if _, held, err := f.slots.Current(); err != nil || held {
		t.Fatalf("successful stop kept slot: %v, %v", held, err)
	}
}

func TestTestStopUpgrade_RepeatFailureDoesNotReportAllCardsClosed(t *testing.T) {
	t.Parallel()
	f := newUpgradeFixture(t, "touch stopped")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.list":
			fmt.Fprint(w, `{"ok":true,"channels":[{"id":"CWEB","name":"web","is_member":true}]}`)
		case "/chat.update":
			if r.Form.Get("ts") == f.slot.CardTS {
				fmt.Fprint(w, `{"ok":true}`)
			} else {
				fmt.Fprint(w, `{"ok":false,"error":"not_in_channel"}`)
			}
		default:
			t.Errorf("unexpected poster request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	f.data.Slack = slackpost.NewPoster(slack.New("fixture-token", slack.OptionAPIURL(fmt.Sprintf("%s/", server.URL))))
	stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
	if err == nil || !stopped || !strings.Contains(err.Error(), "repeated card") {
		t.Fatalf("repeat failure reported success: %v, %v", stopped, err)
	}
}

func TestTestStopUpgrade_RefusesChangedOrUnrelatedCheckouts(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"tracked changes", "unrelated git store", "checkout symlink"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f := newUpgradeFixture(t, "touch stopped")
			switch change {
			case "tracked changes":
				writeTestFile(t, filepath.Join(f.slot.Dir, "README.md"), "changed\n")
			case "unrelated git store":
				root := filepath.Dir(filepath.Dir(f.settings))
				gitUpgradeFixture(t, root, "init", "-q", filepath.Join(root, "other"))
				writeTestFile(t, filepath.Join(f.settings, "config.yaml"), "owner:\n  slack_user_id: U0ABC\nservice:\n  source_dir: /src\ntest_page:\n  listen: 127.0.0.1:18001\n  url: http://localhost:18001\nrepo_paths:\n  web: other\n")
			case "checkout symlink":
				moved := filepath.Join(t.TempDir(), "moved")
				if err := os.Rename(f.slot.Dir, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, f.slot.Dir); err != nil {
					t.Fatal(err)
				}
			}
			stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
			if err == nil || stopped {
				t.Fatalf("unsafe checkout accepted: %v, %v", stopped, err)
			}
			if _, held, err := f.slots.Current(); err != nil || !held || len(f.slack.Updates()) != 0 {
				t.Fatalf("unsafe checkout changed slot or cards: %v, %v", held, err)
			}
		})
	}
}

type upgradeChangingShell struct {
	slots *testslot.Store
	slot  domain.TestSlot
}

func (s upgradeChangingShell) RunIn(context.Context, string, string, string) error {
	changed := s.slot
	changed.At = changed.At.Add(time.Second)
	if err := s.slots.Release(s.slot.Workspace, s.slot.IssueKey, s.slot.Repo); err != nil {
		return err
	}
	_, claimed, err := s.slots.Claim(changed)
	if err != nil {
		return err
	}
	if !claimed {
		return errors.New("cannot replace the fixture slot during the stop")
	}
	return nil
}

func TestTestStopUpgrade_DoesNotReleaseAChangedSlot(t *testing.T) {
	t.Parallel()
	f := newUpgradeFixture(t, "touch stopped")
	f.data.Shell = upgradeChangingShell{slots: f.slots, slot: f.slot}
	stopped, err := stopTestForUpgrade(t.Context(), f.settings, f.data)
	if err == nil || stopped {
		t.Fatalf("changed slot accepted: %v, %v", stopped, err)
	}
	current, held, readErr := f.slots.Current()
	if readErr != nil || !held || current.At.Equal(f.slot.At) || len(f.slack.Updates()) != 0 {
		t.Fatalf("changed slot was released or cards closed: %v, %v", current, readErr)
	}
}
