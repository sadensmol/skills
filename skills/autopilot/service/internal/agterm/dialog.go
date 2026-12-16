package agterm

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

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
	inputMark    = "❯"
	inputRule    = "─"
	openCodeBar  = "┃"
	openCodeFoot = "╹▀"
)

var blockedInputMarkers = []string{"esc to interrupt", "esc interrupt", "esc to cancel", "enter to confirm"}

// openCodeQueuedCompaction is the rule OpenCode draws above its input box while a compaction waits; the compaction
// starts on its own, so that screen is not idle although no turn runs yet.
var openCodeQueuedCompaction = regexp.MustCompile(`^─+ ◇ Compaction queued ─+$`)

// openCodeUsage is the context size in the OpenCode footer, such as `45.2K (23%)`.
var openCodeUsage = regexp.MustCompile(`([\d.,]+)([KM]?) \(\d+%\)`)

var openCodeModelFooter = regexp.MustCompile(`^[\p{L}\p{N}_-]+(?: *auto)? *· *\S[^\n]*$`)
var openCodeFooterContinuation = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._/-]*(?: *· *(?:minimal|low|medium|high|xhigh|max|none))?$`)
var openCodeDeviceFooter = regexp.MustCompile(`^(?:[\p{L}\p{N}][\p{L}\p{N}._-]* +)?(?:cpu|gpu|mem|disk) *\d+%(?: *(?:cpu|gpu|mem|disk) *\d+%)*$`)

// Draft returns the text in the input box of a Claude Code or OpenCode screen: what a person types there and has not
// sent yet. It is empty for an empty box, and for a screen with no input box.
func Draft(screen string) string {
	text, _ := inputBox(screen)
	return text
}

// Idle reports whether the screen shows an empty input box and no work that runs.
func Idle(screen string) bool {
	if _, _, dialog := DialogAnswer(screen); dialog {
		return false
	}
	text, found := inputBox(screen)
	if !found || text != "" || slices.ContainsFunc(blockedInputMarkers, func(m string) bool { return strings.Contains(strings.ToLower(screen), m) }) {
		return false
	}
	return !strings.Contains(screen, openCodeFoot) ||
		!slices.ContainsFunc(strings.Split(screen, "\n"), func(line string) bool { return openCodeQueuedCompaction.MatchString(strings.TrimSpace(line)) })
}

// OpenCodeTokens reads the context size of the session from the footer of an OpenCode screen; false for another screen.
func OpenCodeTokens(screen string) (int, bool) {
	_, foot, found := openCodeBox(screen)
	if !found {
		return 0, false
	}
	m := openCodeUsage.FindStringSubmatch(foot)
	if m == nil {
		return 0, true
	}
	size, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", ""), 64)
	if err != nil {
		return 0, true
	}
	return int(size * map[string]float64{"": 1, "K": 1e3, "M": 1e6}[m[2]]), true
}

func inputBox(screen string) (string, bool) {
	if strings.Contains(screen, openCodeFoot) {
		text, _, found := openCodeBox(screen)
		return text, found
	}
	return claudeBox(screen)
}

// claudeBox finds the last prompt line right below a rule, up to the next rule; an earlier prompt in the history has
// no rule above it.
func claudeBox(screen string) (string, bool) {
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
		return "", false
	}
	var draft []string
	closed := false
	for _, line := range lines[start:] {
		if isRule(line) {
			closed = true
			break
		}
		draft = append(draft, line)
	}
	text := strings.TrimPrefix(strings.TrimSpace(strings.Join(draft, "\n")), inputMark)
	text = strings.TrimSpace(strings.ReplaceAll(text, "\u00a0", " "))
	if !closed {
		return text, false
	}
	return text, true
}

// a blank bar separates input from the native footer; footer-like text above it remains a draft.
func openCodeBox(screen string) (string, string, bool) {
	lines := strings.Split(screen, "\n")
	foot := -1
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), openCodeFoot) {
			foot = i
			break
		}
	}
	if foot < 0 {
		return "", "", false
	}
	width := 0
	for i, char := range []rune(lines[foot]) {
		if char == '▀' {
			width = i + 1
		} else if width > 0 {
			break
		}
	}
	var bars []string
	for i := foot - 1; i >= 0 && strings.HasPrefix(strings.TrimSpace(lines[i]), openCodeBar); i-- {
		line := []rune(lines[i])
		line = line[:min(len(line), width)]
		bar := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(line)), openCodeBar))
		// a row framed on both sides is the command popup over the box, not typed text
		if strings.HasSuffix(bar, openCodeBar) {
			continue
		}
		bars = append([]string{bar}, bars...)
	}
	if len(bars) == 0 {
		return "", "", false
	}
	separator := -1
	for i := len(bars) - 1; i >= 0; i-- {
		if bars[i] == "" {
			separator = i
			break
		}
	}
	footer := separator + 1
	if separator < 1 || footer >= len(bars) || !openCodeModelFooter.MatchString(bars[footer]) {
		return strings.TrimSpace(strings.Join(bars, "\n")), "", false
	}
	for i := footer + 1; i < len(bars); i++ {
		if !openCodeDeviceFooter.MatchString(bars[i]) && !(i == footer+1 && openCodeFooterContinuation.MatchString(bars[i])) {
			return strings.TrimSpace(strings.Join(bars, "\n")), "", false
		}
	}
	text := strings.TrimSpace(strings.Join(bars[:separator], "\n"))
	return text, strings.Join(lines[foot+1:], "\n"), true
}
