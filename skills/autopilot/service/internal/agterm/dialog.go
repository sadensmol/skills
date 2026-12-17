package agterm

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Dialog is a Claude Code or Antigravity start dialog that the service answers.
type Dialog string

const (
	DialogBypass Dialog = "bypass"
	DialogTrust  Dialog = "trust"
	// DialogAntigravityTrust is the folder trust dialog of agy, which every new run folder shows.
	DialogAntigravityTrust Dialog = "antigravity-trust"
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
	// agy's trust dialog shows "Yes" first and marks the selected row with ">"
	agyTrustHead = "Do you trust the contents of this project?"
	agyTrustYes  = "> Yes, I trust this folder"
	// agyReadyFoot starts the footer of agy while its input box is empty and no turn runs
	agyReadyFoot = "? for shortcuts"
	agyInputMark = ">"
)

// agyFooter is the end of agy's footer: mode, model and effort, then the background tasks when there are some, such
// as `auto · Gemini 4 Neon · high · 1 task(s) · /tasks`.
var agyFooter = regexp.MustCompile(` · [^·]+ · (?:none|minimal|low|medium|high|xhigh|max)(?: · \d+ task\(s\) · /tasks)?$`)

// DialogAnswer returns the dialog on the screen and the bytes that accept it, and false for any other text.
// Only the exact text of a known dialog is answered, so a session that waits for anything else stays blocked for a person.
// Both dialogs show "No" first and "Yes" second.
func DialogAnswer(screen string) (Dialog, []string, bool) {
	switch {
	case strings.Contains(screen, bypassDialogHead) && strings.Contains(screen, bypassDialogYes):
		return DialogBypass, []string{keyDown, keyEnter}, true
	case strings.Contains(screen, trustDialogHead) && strings.Contains(screen, trustDialogYes):
		return DialogTrust, []string{keyDown, keyEnter}, true
	case strings.Contains(screen, agyTrustHead) && slices.ContainsFunc(strings.Split(screen, "\n"), func(line string) bool {
		return strings.TrimSpace(line) == agyTrustYes
	}):
		return DialogAntigravityTrust, []string{keyEnter}, true
	}
	return "", nil, false
}

// Ready reports whether the screen shows the Claude Code prompt in bypass mode, past every start dialog.
func Ready(screen string) bool {
	return strings.Contains(screen, readyMarker)
}

// AntigravityReady reports whether the screen shows agy's empty input box with no turn, dialog or popup open: its
// footer then starts with the shortcuts hint, which a draft, a running turn and a popup all replace.
func AntigravityReady(screen string) bool {
	foot, ok := agyFoot(screen)
	if !ok {
		return false
	}
	_, boxed := agyBox(screen)
	return boxed && strings.HasPrefix(foot, agyReadyFoot)
}

// AntigravityScreen reports whether the screen is agy's.
func AntigravityScreen(screen string) bool {
	_, ok := agyFoot(screen)
	return ok
}

// agyFoot is the last line of an agy screen; false for another screen.
func agyFoot(screen string) (string, bool) {
	if strings.Contains(screen, openCodeFoot) {
		return "", false
	}
	lines := strings.Split(strings.TrimRight(screen, " \n"), "\n")
	foot := strings.TrimSpace(lines[len(lines)-1])
	return foot, agyFooter.MatchString(foot)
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
	if _, agy := agyFoot(screen); agy {
		return AntigravityReady(screen)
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
	if _, agy := agyFoot(screen); agy {
		text, found := agyBox(screen)
		// an empty box of agy shows a hint as its text: the footer tells it from a draft
		if AntigravityReady(screen) {
			text = ""
		}
		return text, found
	}
	return claudeBox(screen)
}

// claudeBox finds the last prompt line right below a rule, up to the next rule; an earlier prompt in the history has
// no rule above it.
func claudeBox(screen string) (string, bool) {
	text, _, closed := markedBox(strings.Split(screen, "\n"), inputMark)
	return text, closed
}

// agyBox finds agy's input box: the last prompt line right below a rule that a rule closes. A popup under the box
// marks its selected row with the same ">", but no rule closes it.
func agyBox(screen string) (string, bool) {
	lines := strings.Split(screen, "\n")
	for {
		text, start, closed := markedBox(lines, agyInputMark)
		if start < 0 || closed {
			return text, closed
		}
		lines = lines[:start]
	}
}

// markedBox finds the last line that starts with mark right below a rule, and reads it up to the next rule; start is
// -1 when there is none, and closed is false when no rule follows it.
func markedBox(lines []string, mark string) (string, int, bool) {
	isRule := func(line string) bool {
		line = strings.TrimSpace(line)
		return line != "" && strings.Trim(line, inputRule) == ""
	}
	start := -1
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), mark) && isRule(lines[i-1]) {
			start = i
			break
		}
	}
	if start < 0 {
		return "", -1, false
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
	text := strings.TrimPrefix(strings.TrimSpace(strings.Join(draft, "\n")), mark)
	return strings.TrimSpace(strings.ReplaceAll(text, "\u00a0", " ")), start, closed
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
