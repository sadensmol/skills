package agterm

import "strings"

// Dialog is a Claude Code start dialog that the service answers.
type Dialog string

const (
	DialogBypass Dialog = "bypass"
	DialogTrust  Dialog = "trust"
)

const (
	bypassDialogHead = "Bypass Permissions mode"
	bypassDialogYes  = "Yes, I accept"
	trustDialogHead  = "Quick safety check"
	trustDialogYes   = "Yes, I trust this folder"
	// readyMarker is the footer of the Claude Code prompt in bypass mode: no start dialog is open any more.
	readyMarker = "bypass permissions on"
	keyDown     = "\x1b[B"
	keyEnter    = "\r"
)

// DialogAnswer returns the dialog on the screen and the bytes that accept it, and false for any other text.
// Only the exact text of a known dialog is answered, so a session that waits for anything else stays blocked for a person.
// Both dialogs show "No" first and "Yes" second.
func DialogAnswer(screen string) (Dialog, []string, bool) {
	switch {
	case strings.Contains(screen, bypassDialogHead) && strings.Contains(screen, bypassDialogYes):
		return DialogBypass, []string{keyDown, keyEnter}, true
	case strings.Contains(screen, trustDialogHead) && strings.Contains(screen, trustDialogYes):
		return DialogTrust, []string{keyDown, keyEnter}, true
	}
	return "", nil, false
}

// Ready reports whether the screen shows the Claude Code prompt in bypass mode, past every start dialog.
func Ready(screen string) bool {
	return strings.Contains(screen, readyMarker)
}

const (
	inputMark = "❯"
	inputRule = "─"
	// inputPlaceholder starts the dim example that Claude Code shows in an empty input box.
	inputPlaceholder = `Try "`
)

// Draft returns the text in the input box of a Claude Code screen: what a person types there and has not sent yet.
// It is empty for an empty box, and for a screen with no input box. The box is the last prompt line right below a
// rule, up to the next rule; an earlier prompt in the history has no rule above it.
func Draft(screen string) string {
	lines := strings.Split(screen, "\n")
	isRule := func(line string) bool {
		line = strings.TrimSpace(line)
		return line != "" && strings.Trim(line, inputRule) == ""
	}
	start := -1
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), inputMark) && isRule(lines[i-1]) {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var draft []string
	for _, line := range lines[start:] {
		if isRule(line) {
			break
		}
		draft = append(draft, line)
	}
	text := strings.TrimPrefix(strings.TrimSpace(strings.Join(draft, "\n")), inputMark)
	text = strings.TrimSpace(strings.ReplaceAll(text, " ", " "))
	if strings.HasPrefix(text, inputPlaceholder) {
		return ""
	}
	return text
}
