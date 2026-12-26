package channel

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/sadensmol/autopilot/internal/slackpost"
)

// maxText is the longest text body WhatsApp takes in one message, in characters.
const maxText = 4096

var (
	labelledLink = regexp.MustCompile(`<((?:https?|mailto):[^<>|]+)\|([^<>]*)>`)
	bareLink     = regexp.MustCompile(`<((?:https?|mailto):[^<>|]+)>`)
	mention      = regexp.MustCompile(`<[@#!][^<>]*>`)
	bold         = regexp.MustCompile(`\*([^*\n]+)\*`)
	unescaper    = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
)

// plain turns a Slack line into plain text: a link shows its label and its URL, mentions and bold marks go.
func plain(text string) string {
	text = labelledLink.ReplaceAllString(text, "$2: $1")
	text = bareLink.ReplaceAllString(text, "$1")
	text = mention.ReplaceAllString(text, "")
	text = bold.ReplaceAllString(text, "$1")
	return strings.TrimSpace(unescaper.Replace(text))
}

// split cuts a text into parts of at most maxText characters, at a space when the part has one.
func split(text string) []string {
	var parts []string
	runes := []rune(text)
	for len(runes) > maxText {
		cut := maxText
		for i := maxText; i > maxText/2; i-- {
			if unicode.IsSpace(runes[i]) {
				cut = i
				break
			}
		}
		parts = append(parts, strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace))
		runes = []rune(strings.TrimLeftFunc(string(runes[cut:]), unicode.IsSpace))
	}
	if len(runes) > 0 {
		parts = append(parts, string(runes))
	}
	return parts
}

func cardText(c slackpost.Card) string {
	lines := []string{fmt.Sprintf("%s %s", c.IssueKey, c.Title)}
	if c.URL != "" {
		lines = append(lines, c.URL)
	}
	if c.State != "" {
		lines = append(lines, c.State)
	}
	return strings.Join(lines, "\n")
}

// boardText is the status board as text: links in place of the buttons, and the merge command for each ready PR.
func boardText(b slackpost.Board) string {
	lines := []string{fmt.Sprintf("📋 Autopilot status of #%s", b.Channel)}
	if b.Test.Repo == "" && len(b.PRs) == 0 && len(b.Work) == 0 {
		return strings.Join(append(lines, "Nothing runs: no test, no PR to merge, no work in progress."), "\n")
	}
	if b.Test.Repo != "" {
		lines = append(lines, fmt.Sprintf("🧪 Test running: %s", joinSet(b.Test.Label, b.Test.Detail, b.Test.AppURL)))
	}
	if len(b.PRs) > 0 {
		lines = append(lines, "✅ Ready to merge")
	}
	for _, pr := range b.PRs {
		row := joinSet(pr.IssueKey, pr.Title, pr.Repo, pr.Left, pr.PRURL, threadLink(pr.ThreadURL))
		if pr.State != "" {
			lines = append(lines, fmt.Sprintf("• %s · %s", row, pr.State))
			continue
		}
		lines = append(lines, fmt.Sprintf("• %s · reply: merge %s", row, pr.IssueKey))
	}
	if len(b.Work) > 0 {
		lines = append(lines, "⏳ In progress")
	}
	for _, w := range b.Work {
		lines = append(lines, fmt.Sprintf("• %s", joinSet(w.IssueKey, w.Title, w.Detail, threadLink(w.ThreadURL))))
	}
	return strings.Join(lines, "\n")
}

func threadLink(url string) string {
	if url == "" {
		return ""
	}
	return fmt.Sprintf("thread: %s", url)
}

// joinSet joins the parts that are not empty with a middle dot.
func joinSet(parts ...string) string {
	set := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			set = append(set, p)
		}
	}
	return strings.Join(set, " · ")
}
