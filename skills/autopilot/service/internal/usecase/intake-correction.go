package usecase

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

type BugCorrectionData struct {
	Key domain.IssueKey
	Source string
	Number int64
	Reason string
	Receipt string
}

type BugCorrectionResult struct {
	Receipt string `json:"receipt"`
	Applied bool `json:"applied"`
	Audit string `json:"audit,omitempty"`
}

func (i *Intake) CorrectEndedBug(ctx context.Context, d BugCorrectionData) (BugCorrectionResult, error) {
	if !issueKeyPattern.MatchString(string(d.Key)) || d.Number < 1 || strings.TrimSpace(d.Reason) == "" || i.d.FilesDir == "" {
		return BugCorrectionResult{}, errors.New("bug correction needs an issue key, positive bug number, explicit reason and private audit folder")
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
	u, err := url.Parse(d.Source)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return BugCorrectionResult{}, errors.New("bug correction needs an HTTPS Slack message URL")
	}
	match := messageLink.FindStringSubmatch(u.Path)
	if match == nil || match[0] != u.Path {
		return BugCorrectionResult{}, errors.New("bug correction needs one exact Slack message URL")
	}
	channel, ts := match[1], fmt.Sprintf("%s.%s", match[2], match[3])
	run, err := i.d.Runs.FindByKey(ctx, d.Key)
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot find correction run: %w", err) }
	if run.IssueKey != d.Key || run.EndedAt.IsZero() || run.ChannelID != channel || run.ThreadTS == "" {
		return BugCorrectionResult{}, errors.New("correction source must belong to this completed run and its channel")
	}
	if thread := u.Query().Get("thread_ts"); thread != "" && thread != run.ThreadTS {
		return BugCorrectionResult{}, errors.New("correction source names another thread")
	}
	if _, served := i.d.ChannelProducts[channel]; !served {
		return BugCorrectionResult{}, errors.New("correction source channel is not served")
	}
	canonical, err := i.d.Slack.Permalink(ctx, channel, ts)
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot verify correction source URL: %w", err) }
	canonicalURL, err := url.Parse(canonical)
	if err != nil || canonicalURL.Scheme != u.Scheme || canonicalURL.Host != u.Host || canonicalURL.Path != u.Path {
		return BugCorrectionResult{}, errors.New("correction URL does not match Slack's canonical source")
	}
	message, err := i.d.Slack.Reply(ctx, channel, run.ThreadTS, ts)
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot verify correction source in the completed thread: %w", err) }
	if strings.TrimSpace(message.Text) == "" || len(message.Files) != 0 {
		return BugCorrectionResult{}, errors.New("correction requires a text-only source; attached work cannot be removed")
	}
	issue, err := i.d.Linear.IssueByKey(ctx, string(d.Key))
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot read correction issue: %w", err) }
	if issue.Key != string(d.Key) || issue.ID == "" || issue.StateType != "completed" {
		return BugCorrectionResult{}, errors.New("correction issue must still be DONE")
	}
	headings := regexp.MustCompile(`(?m)^#{1,2} [^\n]+`).FindAllStringIndex(issue.Description, -1)
	bugHeader := regexp.MustCompile(`^## Bug [1-9][0-9]*$`)
	markdownSource := regexp.MustCompile(`^\[([^\]\r\n]+)\]\((?:<([^<>\r\n]+)>|([^<>\r\n]+))\)$`)
	start, end, sources, targets, selected := 0, 0, 0, 0, false
	for n, heading := range headings {
		header := strings.TrimSpace(issue.Description[heading[0]:heading[1]])
		wanted := header == fmt.Sprintf("## Bug %d", d.Number)
		if wanted { targets++ }
		if !bugHeader.MatchString(header) { continue }
		sectionEnd := len(issue.Description)
		if n+1 < len(headings) { sectionEnd = headings[n+1][0] }
		line, quoted, _ := strings.Cut(strings.TrimSpace(issue.Description[heading[1]:sectionEnd]), "\n")
		source, ok := strings.CutPrefix(line, "Slack: ")
		if !ok { continue }
		links := []string{source}
		if strings.HasPrefix(source, "[") {
			parts := markdownSource.FindStringSubmatch(source)
			if parts == nil { continue }
			target := parts[2]
			if target == "" { target = parts[3] }
			links = []string{parts[1], target}
		}
		matches := true
		for _, link := range links {
			parsed, err := url.Parse(link)
			if err != nil || parsed.User != nil || parsed.Scheme != canonicalURL.Scheme || parsed.Host != canonicalURL.Host || parsed.Path != canonicalURL.Path {
				matches = false
				break
			}
			if thread := parsed.Query().Get("thread_ts"); thread != "" && thread != run.ThreadTS { matches = false }
		}
		if !matches { continue }
		sources++
		if !wanted { continue }
		if strings.TrimSpace(quoted) != quoteOf(message.Text) {
			return BugCorrectionResult{}, errors.New("bug section contains different or additional work; correction refused")
		}
		start, end, selected = heading[0], sectionEnd, true
	}
	if sources != 1 || targets != 1 || !selected { return BugCorrectionResult{}, errors.New("correction source must identify exactly one matching bug section and heading") }
	after := fmt.Sprintf("%s%s", issue.Description[:start], issue.Description[end:])
	change := struct {
		Run domain.Run `json:"run"`
		Issue linear.Issue `json:"issue"`
		Source string `json:"source"`
		MessageTS string `json:"message_ts"`
		Bug int64 `json:"bug"`
		Reason string `json:"reason"`
		Removed string `json:"removed"`
		After string `json:"after"`
	}{Run: run, Issue: issue, Source: canonical, MessageTS: ts, Bug: d.Number, Reason: d.Reason, Removed: issue.Description[start:end], After: after}
	body, err := json.Marshal(change)
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot bind correction audit: %w", err) }
	receipt := fmt.Sprintf("%x", sha256.Sum256(body))
	result := BugCorrectionResult{Receipt: receipt}
	if d.Receipt == "" { return result, nil }
	if d.Receipt != receipt { return BugCorrectionResult{}, errors.New("stale correction receipt; source, issue, run, reason or description changed") }
	dir := filepath.Join(i.d.FilesDir, "bug-corrections")
	if err := os.MkdirAll(dir, 0o700); err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot create private correction audit folder: %w", err) }
	path := filepath.Join(dir, fmt.Sprintf("%s.json", receipt))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		existing, readErr := os.ReadFile(path)
		if readErr != nil { return BugCorrectionResult{}, fmt.Errorf("cannot read existing correction audit: %w", readErr) }
		if !bytes.Equal(existing, body) { return BugCorrectionResult{}, errors.New("correction audit contents differ") }
	} else if err != nil {
		return BugCorrectionResult{}, fmt.Errorf("cannot archive correction before mutation: %w", err)
	} else {
		if _, err := f.Write(body); err != nil {
			if closeErr := f.Close(); closeErr != nil { log.Error().Err(closeErr).Msg("cannot close failed correction audit") }
			return BugCorrectionResult{}, fmt.Errorf("cannot write correction audit: %w", err)
		}
		syncErr := f.Sync()
		closeErr := f.Close()
		if syncErr != nil { return BugCorrectionResult{}, fmt.Errorf("cannot sync correction audit: %w", syncErr) }
		if closeErr != nil { return BugCorrectionResult{}, fmt.Errorf("cannot close correction audit: %w", closeErr) }
	}
	current, err := i.d.Linear.IssueByKey(ctx, string(d.Key))
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot recheck correction issue: %w", err) }
	latestRun, err := i.d.Runs.FindByKey(ctx, d.Key)
	if err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot recheck correction run: %w", err) }
	if current.ID != issue.ID || current.StateType != "completed" || current.Description != issue.Description || !latestRun.EndedAt.Equal(run.EndedAt) || latestRun.ChannelID != run.ChannelID || latestRun.ThreadTS != run.ThreadTS {
		return BugCorrectionResult{}, errors.New("correction target changed before mutation")
	}
	if err := i.d.Linear.SetDescription(ctx, issue.ID, after); err != nil { return BugCorrectionResult{}, fmt.Errorf("cannot apply audited bug correction: %w", err) }
	result.Applied, result.Audit = true, path
	return result, nil
}
