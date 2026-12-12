package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

var errChannelPostUsage = errors.New("usage: autopilot channel-post <project> --thread <ts> --file <path> [--settings <dir>]")

func channelPost(args []string, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := postChannelFile(ctx, args, channelPostData{}); err != nil {
		fmt.Fprintf(stderr, "autopilot channel-post: %v\n", err)
		if errors.Is(err, errChannelPostUsage) {
			return exitUsage
		}
		return exitError
	}
	fmt.Fprintln(stdout, "posted to the configured project thread")
	return exitOK
}

type channelPostData struct {
	Getwd func() (string, error)
	NewPoster func(token string) *slackpost.Poster
}

func postChannelFile(ctx context.Context, args []string, d channelPostData) error {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" || strings.HasPrefix(args[0], "-") {
		return errChannelPostUsage
	}
	fs := flag.NewFlagSet("channel-post", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	thread := fs.String("thread", "", "existing Slack thread timestamp")
	file := fs.String("file", "", "text file to deliver")
	settingsDir := fs.String("settings", "", "normal settings folder; default: discover above cwd")
	if err := fs.Parse(args[1:]); err != nil {
		return errChannelPostUsage
	}
	if fs.NArg() != 0 || *file == "" || !regexp.MustCompile(`^\d{10}\.\d{6}$`).MatchString(*thread) {
		return errChannelPostUsage
	}
	if d.Getwd == nil {
		d.Getwd = os.Getwd
	}
	cwd, err := d.Getwd()
	if err != nil {
		return fmt.Errorf("cannot read the working folder: %w", err)
	}
	for _, part := range strings.Split(filepath.ToSlash(cwd), "/") {
		if part == domain.RunsFolder {
			return fmt.Errorf("refused in a run worktree (%s): only the owner runs channel-post, from the control room", domain.RunsFolder)
		}
	}
	if *settingsDir == "" {
		path, err := cli.SocketPath(cli.Env{Getenv: func(string) string { return "" }, Getwd: func() (string, error) { return cwd, nil }})
		if err != nil {
			return fmt.Errorf("cannot discover normal project settings: %w", err)
		}
		*settingsDir = filepath.Dir(path)
	} else if !filepath.IsAbs(*settingsDir) {
		*settingsDir = filepath.Join(cwd, *settingsDir)
	}
	settings, registry, err := loadConfig(*settingsDir)
	if err != nil {
		return fmt.Errorf("cannot load normal project settings: %w", err)
	}
	project, ok := registry.Project(strings.TrimPrefix(args[0], "#"))
	if !ok {
		return errors.New("project is not in the configured workspace registry")
	}
	if !filepath.IsAbs(*file) {
		*file = filepath.Join(cwd, *file)
	}
	body, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("cannot read the delivery text file: %w", err)
	}
	if !utf8.Valid(body) || strings.TrimSpace(string(body)) == "" || utf8.RuneCountInString(slackpost.Escape(string(body))) > 40000 {
		return errors.New("delivery text must be nonempty UTF-8 and at most 40000 characters after Slack escaping")
	}
	var poster *slackpost.Poster
	if d.NewPoster != nil {
		poster = d.NewPoster(settings.SlackBotToken)
	} else {
		poster = slackpost.NewPoster(slack.New(settings.SlackBotToken))
	}
	if poster == nil {
		return errors.New("configured project poster is unavailable")
	}
	channels, err := poster.Channels(ctx)
	if err != nil {
		return fmt.Errorf("cannot verify the configured project channel: %w", err)
	}
	for _, channel := range channels {
		if channel.Name != project.SlackChannel || !channel.IsMember || channel.ID == "" {
			continue
		}
		if err := poster.Thread(ctx, channel.ID, *thread, string(body)); err != nil {
			return fmt.Errorf("cannot deliver text to the configured project thread: %w", err)
		}
		return nil
	}
	return errors.New("bot is not a member of the configured project's matching Slack channel")
}
