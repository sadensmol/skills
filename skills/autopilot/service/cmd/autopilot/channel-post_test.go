package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/tests"
)

const channelPostThread = "1700000000.000001"

type channelPostFixture struct {
	root string
	settings string
	file string
	fake *tests.FakeSlack
	data channelPostData
}

func newChannelPostFixture(t *testing.T) channelPostFixture {
	t.Helper()
	root, settings := newWorkspace(t, map[string]string{"docs": project("docs-site", "ABC", "")})
	file := filepath.Join(root, "delivery.md")
	writeTestFile(t, file, "LinkedIn template: Read the docs at https://docs.example/guide\n<X> & Ω\n")
	fake := tests.NewFakeSlack(t)
	fake.Channels = []tests.SlackChannel{{ID: "COTHER", Name: "other", IsMember: true}, {ID: "CDOCS", Name: "docs-site", IsMember: true}}
	return channelPostFixture{root: root, settings: settings, file: file, fake: fake, data: channelPostData{
		Getwd: func() (string, error) { return filepath.Join(root, "skills", "tool"), nil },
		NewPoster: func(token string) *slackpost.Poster {
			if token != "xoxb-secret" { t.Error("poster did not receive the normal configured bot token") }
			return slackpost.NewPoster(fake.API())
		},
	}}
}

func TestChannelPost_DiscoversNormalSettingsAndPostsWithoutRunOrService(t *testing.T) {
	t.Parallel()
	f := newChannelPostFixture(t)
	err := postChannelFile(t.Context(), []string{"docs-site", "--thread", channelPostThread, "--file", f.file}, f.data)
	if err != nil { t.Fatal(err) }
	posts := f.fake.Posts()
	if len(posts) != 1 || posts[0].Channel != "CDOCS" || posts[0].ThreadTS != channelPostThread || posts[0].Text != "LinkedIn template: Read the docs at https://docs.example/guide\n&lt;X&gt; &amp; Ω\n" {
		t.Fatalf("delivery lost its configured destination or escaped body: %v", posts)
	}
	if _, err := os.Stat(filepath.Join(f.settings, "autopilot.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delivery needed or created a service socket: %v", err)
	}
}

func TestChannelPost_ExplicitSettingsAndRelativeBody(t *testing.T) {
	t.Parallel()
	f := newChannelPostFixture(t)
	f.data.Getwd = func() (string, error) { return f.root, nil }
	err := postChannelFile(t.Context(), []string{"#docs-site", "--thread", channelPostThread, "--file", "delivery.md", "--settings", filepath.Join(".workspace", "autopilot")}, f.data)
	if err != nil || len(f.fake.Posts()) != 1 { t.Fatalf("relative delivery failed: %v", err) }
}

func TestChannelPost_RejectsRunContextBeforePosterFactory(t *testing.T) {
	t.Parallel()
	for _, path := range []string{".autopilot-runs", ".autopilot-runs/ABC-123/docs-site"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := newChannelPostFixture(t)
			called := false
			f.data.Getwd = func() (string, error) { return filepath.Join(f.root, path), nil }
			f.data.NewPoster = func(string) *slackpost.Poster { called = true; return nil }
			err := postChannelFile(t.Context(), []string{"docs-site", "--thread", channelPostThread, "--file", f.file, "--settings", f.settings}, f.data)
			if err == nil || !strings.Contains(err.Error(), "control room") || called || len(f.fake.Posts()) != 0 {
				t.Fatalf("run context reached delivery: %v, factory=%v", err, called)
			}
		})
	}
}

func TestChannelPost_AllowsSimilarlyNamedFolder(t *testing.T) {
	t.Parallel()
	f := newChannelPostFixture(t)
	f.data.Getwd = func() (string, error) { return filepath.Join(f.root, ".autopilot-runs-backup"), nil }
	if err := postChannelFile(t.Context(), []string{"docs-site", "--thread", channelPostThread, "--file", f.file}, f.data); err != nil { t.Fatal(err) }
}

func TestChannelPost_RefusesUnconfiguredOrNonmemberDestinations(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"unknown project", "channel id as project", "nonmember", "wrong channel", "empty channel id"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			f := newChannelPostFixture(t)
			name := "docs-site"
			switch scenario {
			case "unknown project": name = "unknown"
			case "channel id as project": name = "COTHER"
			case "nonmember": f.fake.Channels[1].IsMember = false
			case "wrong channel": f.fake.Channels[1].Name = "other-docs"
			case "empty channel id": f.fake.Channels[1].ID = ""
			}
			err := postChannelFile(t.Context(), []string{name, "--thread", channelPostThread, "--file", f.file}, f.data)
			if err == nil || len(f.fake.Posts()) != 0 { t.Fatalf("unsafe destination accepted: %v", err) }
		})
	}
}

func TestChannelPost_RejectsEmptyInvalidOrOversizedBodies(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"empty": "", "whitespace": " \n\t", "invalid UTF-8": string([]byte{0xff}), "oversized": strings.Repeat("x", 40001), "escaped oversized": strings.Repeat("&", 8001)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newChannelPostFixture(t)
			writeTestFile(t, f.file, body)
			called := false
			f.data.NewPoster = func(string) *slackpost.Poster { called = true; return nil }
			err := postChannelFile(t.Context(), []string{"docs-site", "--thread", channelPostThread, "--file", f.file}, f.data)
			if err == nil || called { t.Fatalf("invalid body reached the poster: %v", err) }
		})
	}
}

func TestChannelPost_AcceptsMaximumUnicodeTextWithoutTruncation(t *testing.T) {
	t.Parallel()
	f := newChannelPostFixture(t)
	writeTestFile(t, f.file, strings.Repeat("界", 40000))
	if err := postChannelFile(t.Context(), []string{"docs-site", "--thread", channelPostThread, "--file", f.file}, f.data); err != nil { t.Fatal(err) }
	if posts := f.fake.Posts(); len(posts) != 1 || utf8.RuneCountInString(posts[0].Text) != 40000 { t.Fatal("maximum Unicode body was truncated") }
}

func TestChannelPost_RejectsBadArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"docs-site"}, {"docs-site", "--thread", "bad", "--file", "x"}, {"docs-site", "--thread", "1.1", "--file", "x"},
		{"docs-site", "--thread", channelPostThread, "--file", "x", "--channel", "COTHER"}, {"docs-site", "--thread", channelPostThread, "--file", "x", "--endpoint", "https://other.example"}} {
		var out, errOut bytes.Buffer
		if got := channelPost(args, &out, &errOut); got != exitUsage || out.Len() != 0 { t.Fatalf("invalid args accepted: %v, code=%d", args, got) }
	}
}

func TestChannelPost_PropagatesSlackFailureWithoutPrintingBody(t *testing.T) {
	t.Parallel()
	f := newChannelPostFixture(t)
	f.fake.RejectWith = "not_in_channel"
	err := postChannelFile(t.Context(), []string{"docs-site", "--thread", channelPostThread, "--file", f.file}, f.data)
	if err == nil || slackpost.ErrorCode(err) != "not_in_channel" || len(f.fake.Posts()) != 0 { t.Fatalf("Slack failure was suppressed: %v", err) }
	for _, private := range []string{"LinkedIn template", "xoxb-secret", projectToken} {
		if strings.Contains(err.Error(), private) { t.Fatal("delivery error exposed body or credentials") }
	}
}

func TestRun_ChannelPostDispatchesLocally(t *testing.T) {
	if got := run([]string{"channel-post", "docs-site", "--thread", channelPostThread, "--file", "unused", "--settings", filepath.Join(t.TempDir(), "missing")}); got != exitError {
		t.Fatalf("local channel-post did not load settings: code=%d", got)
	}
}
