package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/slack-go/slack"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/shell"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

func testStopUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("test-stop-upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	settingsDir := fs.String("settings", "", "settings folder (.workspace/autopilot); upgrade-only stop of a completed main test")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *settingsDir == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: autopilot test-stop-upgrade --settings <dir>")
		return exitUsage
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "autopilot test-stop-upgrade: cannot read the working folder: %v\n", err)
		return exitError
	}
	for _, part := range strings.Split(filepath.ToSlash(cwd), "/") {
		if part == domain.RunsFolder {
			fmt.Fprintf(stderr, "autopilot test-stop-upgrade: refused in a run worktree (%s): only the owner runs test-stop-upgrade, from the control room\n", domain.RunsFolder)
			return exitError
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	stopped, err := stopTestForUpgrade(ctx, *settingsDir, testStopUpgradeData{})
	if err != nil {
		fmt.Fprintf(stderr, "autopilot test-stop-upgrade: %v\n", err)
		return exitError
	}
	if stopped {
		fmt.Fprintln(stdout, "stopped the completed main test; device slot released; persisted cards closed")
	} else {
		fmt.Fprintln(stdout, "no test holds the device slot")
	}
	return exitOK
}

type testStopUpgradeData struct {
	Slots usecase.ITestSlots
	Shell usecase.ITestShell
	Slack *slackpost.Poster
}

func stopTestForUpgrade(ctx context.Context, settingsDir string, d testStopUpgradeData) (bool, error) {
	settings, registry, err := loadConfig(settingsDir)
	if err != nil {
		return false, fmt.Errorf("cannot load upgrade settings: %w", err)
	}
	if d.Slots == nil {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, fmt.Errorf("cannot find the test slot folder: %w", err)
		}
		d.Slots = testslot.New(filepath.Join(home, testSlotFolder))
	}
	slot, held, err := d.Slots.Current()
	if err != nil {
		return false, fmt.Errorf("cannot read the upgrade test slot: %w", err)
	}
	if !held {
		return false, nil
	}
	if slot.Workspace != registry.AgtermWorkspace {
		return false, fmt.Errorf("the test slot belongs to another workspace")
	}
	if slot.IssueKey != "" || slot.ThreadTS == "" || slot.CardChannel == "" || slot.CardTS == "" || slot.SHA == "" || slot.At.IsZero() {
		return false, fmt.Errorf("upgrade stop needs a completed main test with persisted card and SHA; starting or PR tests require the live lifecycle")
	}
	var channelName string
	found := 0
	for _, project := range registry.Projects {
		if repo, ok := project.Repo(slot.Repo); ok {
			if !repo.Test.Enabled() || slot.Stop != repo.Test.Stop {
				return false, fmt.Errorf("the recorded test command does not match the trusted registry test")
			}
			channelName = project.SlackChannel
			found++
		}
	}
	if found != 1 || filepath.Base(slot.Repo) != slot.Repo || slot.Repo == "." || slot.Repo == ".." {
		return false, fmt.Errorf("the test repo must have one trusted registry project")
	}
	root, err := filepath.EvalSymlinks(settings.WorkspaceFolder)
	if err != nil {
		return false, fmt.Errorf("cannot resolve the workspace checkout: %w", err)
	}
	dir, err := filepath.EvalSymlinks(slot.Dir)
	if err != nil {
		return false, fmt.Errorf("cannot resolve the recorded test checkout: %w", err)
	}
	if dir != filepath.Join(root, ".autopilot-tests", fmt.Sprintf("%s-test", slot.Repo)) {
		return false, fmt.Errorf("the recorded checkout is not the trusted workspace test checkout")
	}
	var common string
	for _, checkout := range []string{settings.RepoPath(slot.Repo), dir} {
		out, err := exec.CommandContext(ctx, "git", "-C", checkout, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
		if err != nil {
			return false, fmt.Errorf("cannot verify the test checkout git store: %w", err)
		}
		gitDir, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
		if err != nil {
			return false, fmt.Errorf("cannot resolve the test checkout git store: %w", err)
		}
		if common != "" && common != gitDir {
			return false, fmt.Errorf("the test checkout does not belong to the trusted registry repo")
		}
		common = gitDir
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return false, fmt.Errorf("cannot locate the test checkout root: %w", err)
	}
	checkoutRoot, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		return false, fmt.Errorf("cannot resolve the test checkout root: %w", err)
	}
	if checkoutRoot != dir {
		return false, fmt.Errorf("the recorded test folder is not a checkout root")
	}
	out, err = exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return false, fmt.Errorf("cannot verify the test checkout commit: %w", err)
	}
	if strings.TrimSpace(string(out)) != slot.SHA {
		return false, fmt.Errorf("the test checkout commit does not match the completed test")
	}
	if err := exec.CommandContext(ctx, "git", "-C", dir, "diff", "--quiet", "HEAD", "--").Run(); err != nil {
		return false, fmt.Errorf("cannot stop from a changed test checkout: %w", err)
	}
	if d.Slack == nil {
		d.Slack = slackpost.NewPoster(slack.New(settings.SlackBotToken))
	}
	channels, err := d.Slack.Channels(ctx)
	if err != nil {
		return false, fmt.Errorf("cannot verify the persisted test channel: %w", err)
	}
	served := false
	for _, channel := range channels {
		if channel.Name == channelName && channel.ID == slot.CardChannel && channel.IsMember {
			served = true
		}
	}
	if !served {
		return false, fmt.Errorf("the persisted test card is outside the trusted project channel")
	}
	for _, ref := range slot.Repeats {
		if ref.ChannelID != slot.CardChannel || ref.TS == "" || ref.ThreadTS == "" {
			return false, fmt.Errorf("a repeated test card is outside the trusted project channel or incomplete")
		}
	}
	if d.Shell == nil {
		d.Shell = shell.New()
	}
	guard := &upgradeTestGuard{ITestSlots: d.Slots, shell: d.Shell, slot: slot}
	poster := &upgradeTestPoster{Poster: d.Slack, primaryTS: slot.CardTS}
	tests := usecase.NewPRTest(usecase.PRTestData{Workspace: registry.AgtermWorkspace, Slots: guard, Shell: guard, Slack: poster})
	stopped, err := tests.StopCurrent(ctx)
	if err != nil {
		return false, fmt.Errorf("cannot stop the upgrade test: %w", err)
	}
	if !stopped {
		return false, fmt.Errorf("the test slot changed before the upgrade stop")
	}
	if _, held, err := d.Slots.Current(); err != nil {
		return true, fmt.Errorf("stop command completed, but cannot verify the released slot: %w", err)
	} else if held {
		return true, fmt.Errorf("stop command completed, but the device slot is not free")
	}
	if poster.primaryErr != nil {
		return true, fmt.Errorf("test stopped and slot released, but cannot close the persisted card: %w", poster.primaryErr)
	}
	if poster.err != nil {
		return true, fmt.Errorf("test stopped and slot released, but cannot close a repeated card: %w", poster.err)
	}
	return true, nil
}

type upgradeTestPoster struct {
	*slackpost.Poster
	primaryTS  string
	primaryErr error
	err        error
}

func (p *upgradeTestPoster) UpdateTestCard(ctx context.Context, channelID, ts string, card slackpost.TestCard) error {
	if err := p.Poster.UpdateTestCard(ctx, channelID, ts, card); err != nil {
		if ts == p.primaryTS && p.primaryErr == nil {
			p.primaryErr = err
		} else if ts != p.primaryTS && p.err == nil {
			p.err = err
		}
		return fmt.Errorf("cannot close the persisted test card: %w", err)
	}
	return nil
}

type upgradeTestGuard struct {
	usecase.ITestSlots
	shell usecase.ITestShell
	slot  domain.TestSlot
}

func (g *upgradeTestGuard) Current() (domain.TestSlot, bool, error) {
	slot, held, err := g.ITestSlots.Current()
	if err != nil {
		return domain.TestSlot{}, false, fmt.Errorf("cannot recheck the upgrade test slot: %w", err)
	}
	if !held || !reflect.DeepEqual(slot, g.slot) {
		return domain.TestSlot{}, false, fmt.Errorf("the test slot changed during the upgrade stop")
	}
	return slot, true, nil
}

func (g *upgradeTestGuard) RunIn(ctx context.Context, dir, logPath, command string) error {
	if _, _, err := g.Current(); err != nil {
		return fmt.Errorf("cannot run the upgrade stop: %w", err)
	}
	if err := g.shell.RunIn(ctx, dir, logPath, command); err != nil {
		return fmt.Errorf("the registered stop command failed: %w", err)
	}
	return nil
}

func (g *upgradeTestGuard) Release(workspace string, key domain.IssueKey, repo string) error {
	if _, _, err := g.Current(); err != nil {
		return fmt.Errorf("cannot release the upgrade test slot: %w", err)
	}
	if err := g.ITestSlots.Release(workspace, key, repo); err != nil {
		return fmt.Errorf("cannot release the stopped test slot: %w", err)
	}
	return nil
}
