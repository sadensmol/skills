package agterm

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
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
	agyTipPrefix = "└ Tip:"
)

// agyFooter is the end of agy's footer: mode, model and effort, then the background tasks when there are some, such
// as `auto · Gemini 4 Neon · high · 1 task(s) · /tasks`.
var agyFooter = regexp.MustCompile(` · [^·]+ · (?:none|minimal|low|medium|high|xhigh|max)(?: · \d+ task\(s\) · /tasks)?$`)

// agyCustomFooter matches the custom statusline.py footer that replaces agy's built-in footer.
var agyCustomFooter = regexp.MustCompile(`^(?:Main|Planning|Review) · .+`)

var agyQuotaMarkers = []string{"individual quota reached", "model quota reached", "resource_exhausted", "code 429"}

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

// AntigravityReady reports whether the screen shows agy's empty input box with no turn, dialog or popup open.
func AntigravityReady(screen string) bool {
	foot, custom, ok := agyFoot(screen)
	if !ok {
		return false
	}
	lines := strings.Split(screen, "\n")
	text, start, boxed := agyBox(lines)
	if !boxed {
		return false
	}
	if !custom {
		return strings.HasPrefix(foot, agyReadyFoot)
	}
	if _, _, dialog := DialogAnswer(screen); dialog || text != "" {
		return false
	}
	if slices.ContainsFunc(blockedInputMarkers, func(m string) bool { return strings.Contains(strings.ToLower(screen), m) }) {
		return false
	}
	for i := start - 2; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, agyTipPrefix) {
			continue
		}
		r, _ := utf8.DecodeRuneInString(line)
		return r < '\u2801' || r > '\u28FF'
	}
	return true
}

// AntigravityLastTurn returns the last turn block above agy's input box, excluding the user prompt line and footer.
func AntigravityLastTurn(screen string) string {
	lines := strings.Split(screen, "\n")
	_, start, boxed := agyBox(lines)
	if !boxed || start < 2 {
		return ""
	}
	from := start - 1
	for i := start - 2; i >= 0; i-- {
		if isRule(lines[i]) {
			break
		}
		normalized := strings.ReplaceAll(lines[i], "\u00a0", " ")
		if strings.HasPrefix(normalized, "> ") || strings.TrimSpace(normalized) == ">" {
			break
		}
		from = i
	}
	return strings.TrimSpace(strings.Join(lines[from:start-1], "\n"))
}

// AntigravityQuotaExhausted reports whether an idle agy screen stopped on a quota-exhausted error in its last turn.
func AntigravityQuotaExhausted(screen string) bool {
	if !AntigravityReady(screen) {
		return false
	}
	last := strings.ToLower(AntigravityLastTurn(screen))
	return slices.ContainsFunc(agyQuotaMarkers, func(m string) bool { return strings.Contains(last, m) })
}

// QuotaLimit is the provider limit that the last turn of an idle session stopped on.
type QuotaLimit string

const (
	QuotaAntigravity QuotaLimit = "antigravity"
	// QuotaOpenAIUsage is the usage limit of a ChatGPT plan, which the ChatGPT usage API knows the reset of.
	QuotaOpenAIUsage QuotaLimit = "openai-usage"
	// QuotaGoogleMonthly is the monthly allowance of a Google AI plan in third-party apps.
	QuotaGoogleMonthly QuotaLimit = "google-monthly"
)

const openCodeOpenAIUsageMarker = "usage limit has been reached"

// openCodeErrorRow starts the row in which OpenCode shows the error that ended a turn.
const openCodeErrorRow = "Error:"

var openCodeGoogleMonthlyMarker = regexp.MustCompile(`monthly [\p{L}\p{N} ]*allowance`)

// QuotaExhausted reports the quota limit that the last turn of an idle agy or OpenCode screen stopped on.
func QuotaExhausted(screen string) (QuotaLimit, bool) {
	if AntigravityQuotaExhausted(screen) {
		return QuotaAntigravity, true
	}
	if !strings.Contains(screen, openCodeFoot) || !Idle(screen) {
		return "", false
	}
	// only the error row of the turn counts, so a reply that quotes a limit text stops nothing; its text wraps over
	// several rows
	turn := strings.Split(openCodeLastTurn(screen), "\n")
	at := len(turn) - 1
	for at >= 0 && !strings.HasPrefix(strings.TrimSpace(turn[at]), openCodeErrorRow) {
		at--
	}
	if at < 0 {
		return "", false
	}
	last := strings.Join(strings.Fields(strings.ToLower(strings.Join(turn[at:], " "))), " ")
	switch {
	case strings.Contains(last, openCodeOpenAIUsageMarker):
		return QuotaOpenAIUsage, true
	case openCodeGoogleMonthlyMarker.MatchString(last):
		return QuotaGoogleMonthly, true
	}
	return "", false
}

// openCodeLastTurn returns the rows between the last message of the person and the input box of an OpenCode screen;
// both are rows framed by the bar at the left edge.
func openCodeLastTurn(screen string) string {
	lines := strings.Split(screen, "\n")
	framed := func(line string) bool {
		at := strings.Index(line, openCodeBar)
		return at >= 0 && strings.TrimSpace(line[:at]) == "" && at <= openCodeBarIndent
	}
	end := len(lines) - 1
	for end >= 0 && !strings.HasPrefix(strings.TrimSpace(lines[end]), openCodeFoot) {
		end--
	}
	for end > 0 && framed(lines[end-1]) {
		end--
	}
	start := end
	for start > 0 && !framed(lines[start-1]) {
		start--
	}
	if start >= end {
		return ""
	}
	return strings.Join(lines[start:end], "\n")
}

// AntigravityScreen reports whether the screen is agy's.
func AntigravityScreen(screen string) bool {
	_, _, ok := agyFoot(screen)
	return ok
}

// agyFoot returns the last line of an agy screen and whether it uses the custom statusline.py footer.
func agyFoot(screen string) (string, bool, bool) {
	if strings.Contains(screen, openCodeFoot) {
		return "", false, false
	}
	lines := strings.Split(strings.TrimRight(screen, " \n"), "\n")
	foot := strings.TrimSpace(lines[len(lines)-1])
	if !strings.Contains(screen, readyMarker) && agyCustomFooter.MatchString(foot) {
		if _, _, closed := agyBox(lines); closed {
			return foot, true, true
		}
	}
	if agyFooter.MatchString(foot) {
		return foot, false, true
	}
	return "", false, false
}

const (
	inputMark    = "❯"
	inputRule    = "─"
	openCodeBar  = "┃"
	openCodeFoot = "╹▀"
	// openCodeBarIndent is the widest indent of the bar that frames a message or the input box; a popup or a toast
	// draws the same bar further right.
	openCodeBarIndent = 4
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
	if _, _, agy := agyFoot(screen); agy {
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
	if _, _, agy := agyFoot(screen); agy {
		text, _, found := agyBox(strings.Split(screen, "\n"))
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
func agyBox(lines []string) (string, int, bool) {
	for {
		text, start, closed := markedBox(lines, agyInputMark)
		if start < 0 || closed {
			return text, start, closed
		}
		lines = lines[:start]
	}
}

func isRule(line string) bool {
	line = strings.TrimSpace(line)
	return line != "" && strings.Trim(line, inputRule) == ""
}

// markedBox finds the last line that starts with mark right below a rule, and reads it up to the next rule; start is
// -1 when there is none, and closed is false when no rule follows it.
func markedBox(lines []string, mark string) (string, int, bool) {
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
