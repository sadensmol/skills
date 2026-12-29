package engine

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var errTestNotFound = errors.New("test not found")

var (
	pyDefLine   = regexp.MustCompile(`^([ \t]*)(?:async[ \t]+)?def[ \t]+([A-Za-z_][A-Za-z0-9_]*)[ \t]*\(`)
	pyClassLine = regexp.MustCompile(`^([ \t]*)class[ \t]+([A-Za-z_][A-Za-z0-9_]*)\b`)
)

func ExtractTest(filePath, content, name string) (string, error) {
	target := strings.TrimSpace(name)
	if target == "" {
		return "", fmt.Errorf("empty test name for %s", filePath)
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return extractGoTest(filePath, content, target)
	case ".py":
		return extractPythonTest(filePath, content, target)
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		return extractJSTest(filePath, content, target)
	case ".stub":
		return extractStubTest(filePath, content, target)
	default:
		return "", fmt.Errorf("per-test ownership is not supported for %s; use files or supplementary_files", filePath)
	}
}

func extractGoTest(filePath, content, target string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, content, parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("cannot parse Go file %s: %w", filePath, err)
	}
	recvWanted, methodWanted, hasRecv := strings.Cut(target, ".")
	var topMatches, methodMatches []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		start := fset.Position(fn.Pos()).Offset
		end := fset.Position(fn.End()).Offset
		if start < 0 || end > len(content) || start > end {
			continue
		}
		block := content[start:end]
		if hasRecv {
			if fn.Recv != nil && fn.Name.Name == methodWanted && goReceiverType(fn.Recv) == recvWanted {
				methodMatches = append(methodMatches, block)
			}
			continue
		}
		if fn.Recv == nil && fn.Name.Name == target {
			topMatches = append(topMatches, block)
		} else if fn.Recv != nil && fn.Name.Name == target {
			methodMatches = append(methodMatches, block)
		}
	}
	matches := topMatches
	if hasRecv || len(matches) == 0 {
		matches = methodMatches
	}
	return pickSingleMatch(filePath, target, matches)
}

func goReceiverType(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	expr := recv.List[0].Type
	for {
		switch t := expr.(type) {
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
}

type pyBlock struct {
	className string
	funcName  string
	startLine int
	endLine   int
	block     string
}

type pyClassScope struct {
	name   string
	indent int
	header string
}

type pyLineState struct {
	inTripleBefore     bool
	inTripleAfter      bool
	bracketDepthBefore int
	bracketDepthAfter  int
	continuedAfter     bool
}

func scanPythonLines(filePath string, lines []string) ([]pyLineState, error) {
	states := make([]pyLineState, len(lines))
	tripleDelim := ""
	depth := 0
	for i, line := range lines {
		states[i].inTripleBefore = tripleDelim != ""
		states[i].bracketDepthBefore = depth
		nextTriple, nextDepth, continued, err := advancePythonLine(filePath, line, tripleDelim, depth)
		if err != nil {
			return nil, err
		}
		tripleDelim = nextTriple
		depth = nextDepth
		states[i].inTripleAfter = tripleDelim != ""
		states[i].bracketDepthAfter = depth
		states[i].continuedAfter = continued
	}
	if tripleDelim != "" {
		return nil, fmt.Errorf("unterminated triple-quoted string in %s", filePath)
	}
	if depth != 0 {
		return nil, fmt.Errorf("unbalanced brackets in %s", filePath)
	}
	return states, nil
}

func parsePythonBlocks(filePath, content string) ([]pyBlock, []string, error) {
	lines := strings.Split(content, "\n")
	states, err := scanPythonLines(filePath, lines)
	if err != nil {
		return nil, nil, err
	}
	var blocks []pyBlock
	var classes []pyClassScope
	pendingDec := map[int]int{}
	for i := 0; i < len(lines); i++ {
		if states[i].inTripleBefore || states[i].bracketDepthBefore > 0 {
			continue
		}
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := indentWidth(line)
		for len(classes) > 0 && indent <= classes[len(classes)-1].indent {
			classes = classes[:len(classes)-1]
		}
		for decIndent := range pendingDec {
			if decIndent > indent {
				delete(pendingDec, decIndent)
			}
		}
		if strings.HasPrefix(trimmed, "@") {
			if _, exists := pendingDec[indent]; !exists {
				pendingDec[indent] = i
			}
			for i+1 < len(lines) && (states[i].inTripleAfter || states[i].bracketDepthAfter > 0 || states[i].continuedAfter) {
				i++
			}
			continue
		}
		if m := pyClassLine.FindStringSubmatch(line); m != nil {
			classIndent := indentWidth(m[1])
			decStart := i
			if ds, ok := pendingDec[classIndent]; ok {
				decStart = ds
				delete(pendingDec, classIndent)
			}
			headerEnd, _, err := findPythonHeaderEnd(filePath, lines, i)
			if err != nil {
				return nil, nil, err
			}
			classes = append(classes, pyClassScope{
				name:   m[2],
				indent: classIndent,
				header: strings.Join(lines[decStart:headerEnd+1], "\n"),
			})
			i = headerEnd
			continue
		}
		m := pyDefLine.FindStringSubmatch(line)
		if m == nil {
			delete(pendingDec, indent)
			for i+1 < len(lines) && (states[i].inTripleAfter || states[i].bracketDepthAfter > 0 || states[i].continuedAfter) {
				i++
			}
			continue
		}
		defIndent := indentWidth(m[1])
		funcName := m[2]
		start := i
		if ds, ok := pendingDec[defIndent]; ok {
			start = ds
			delete(pendingDec, defIndent)
		}
		headerEnd, inlineBody, err := findPythonHeaderEnd(filePath, lines, i)
		if err != nil {
			return nil, nil, err
		}
		end := headerEnd + 1
		if !inlineBody {
			for end < len(lines) {
				if !states[end].inTripleBefore && states[end].bracketDepthBefore == 0 {
					nt := strings.TrimSpace(lines[end])
					if nt != "" && !strings.HasPrefix(nt, "#") && indentWidth(lines[end]) <= defIndent {
						break
					}
				}
				end++
			}
			for end > headerEnd+1 && strings.TrimSpace(lines[end-1]) == "" {
				end--
			}
		}
		block := strings.Join(lines[start:end], "\n")
		enclosing := ""
		if len(classes) > 0 && defIndent > classes[len(classes)-1].indent {
			enclosing = classes[len(classes)-1].name
			var prefix []string
			for _, cls := range classes {
				if defIndent > cls.indent {
					prefix = append(prefix, cls.header)
				}
			}
			if len(prefix) > 0 {
				block = strings.Join(prefix, "\n") + "\n" + block
			}
		}
		blocks = append(blocks, pyBlock{
			className: enclosing,
			funcName:  funcName,
			startLine: start,
			endLine:   end,
			block:     block,
		})
		i = end - 1
	}
	return blocks, lines, nil
}

func extractPythonTest(filePath, content, target string) (string, error) {
	blocks, _, err := parsePythonBlocks(filePath, content)
	if err != nil {
		return "", err
	}
	clsWanted, fnWanted, hasCls := strings.Cut(target, ".")
	var topMatches, methodMatches []string
	for _, b := range blocks {
		if hasCls {
			if b.className == clsWanted && b.funcName == fnWanted {
				methodMatches = append(methodMatches, b.block)
			}
			continue
		}
		if b.className == "" && b.funcName == target {
			topMatches = append(topMatches, b.block)
		} else if b.className != "" && b.funcName == target {
			methodMatches = append(methodMatches, b.block)
		}
	}
	matches := topMatches
	if hasCls || len(matches) == 0 {
		matches = methodMatches
	}
	return pickSingleMatch(filePath, target, matches)
}

func findPythonHeaderEnd(filePath string, lines []string, startLine int) (int, bool, error) {
	tripleDelim := ""
	depth := 0
	for ln := startLine; ln < len(lines); ln++ {
		line := lines[ln]
		i := 0
		for i < len(line) {
			if tripleDelim != "" {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if strings.HasPrefix(line[i:], tripleDelim) {
					tripleDelim = ""
					i += 3
					continue
				}
				i++
				continue
			}
			ch := line[i]
			if ch == '#' {
				break
			}
			if strings.HasPrefix(line[i:], `"""`) {
				tripleDelim = `"""`
				i += 3
				continue
			}
			if strings.HasPrefix(line[i:], `'''`) {
				tripleDelim = `'''`
				i += 3
				continue
			}
			if ch == '"' || ch == '\'' {
				next, ok := skipPythonSingleLineString(line, i)
				if !ok {
					return 0, false, fmt.Errorf("unterminated string in header of %s", filePath)
				}
				i = next
				continue
			}
			switch ch {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				depth--
				if depth < 0 {
					return 0, false, fmt.Errorf("unbalanced brackets in header of %s", filePath)
				}
			case ':':
				if depth == 0 {
					rest := strings.TrimSpace(line[i+1:])
					inlineBody := rest != "" && !strings.HasPrefix(rest, "#")
					return ln, inlineBody, nil
				}
			}
			i++
		}
	}
	return 0, false, fmt.Errorf("unterminated Python block header in %s", filePath)
}

func indentWidth(line string) int {
	w := 0
	for _, r := range line {
		switch r {
		case ' ':
			w++
		case '\t':
			w += 4
		default:
			return w
		}
	}
	return w
}

func skipPythonSingleLineString(line string, start int) (int, bool) {
	q := line[start]
	i := start + 1
	for i < len(line) {
		if line[i] == '\\' && i+1 < len(line) {
			i += 2
			continue
		}
		if line[i] == q {
			return i + 1, true
		}
		i++
	}
	return len(line), false
}

func advancePythonLine(filePath, line, tripleDelim string, depth int) (string, int, bool, error) {
	i := 0
	lastNonSpace := byte(0)
	for i < len(line) {
		if tripleDelim != "" {
			if line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], tripleDelim) {
				tripleDelim = ""
				lastNonSpace = '"'
				i += 3
				continue
			}
			i++
			continue
		}
		ch := line[i]
		if ch == '#' {
			break
		}
		if strings.HasPrefix(line[i:], `"""`) {
			tripleDelim = `"""`
			lastNonSpace = '"'
			i += 3
			continue
		}
		if strings.HasPrefix(line[i:], `'''`) {
			tripleDelim = `'''`
			lastNonSpace = '\''
			i += 3
			continue
		}
		if ch == '"' || ch == '\'' {
			next, ok := skipPythonSingleLineString(line, i)
			if !ok {
				return "", 0, false, fmt.Errorf("unterminated string in %s", filePath)
			}
			lastNonSpace = ch
			i = next
			continue
		}
		switch ch {
		case '(', '[', '{':
			depth++
			lastNonSpace = ch
		case ')', ']', '}':
			depth--
			if depth < 0 {
				return "", 0, false, fmt.Errorf("unbalanced brackets in %s", filePath)
			}
			lastNonSpace = ch
		case ' ', '\t', '\r':
		default:
			lastNonSpace = ch
		}
		i++
	}
	return tripleDelim, depth, tripleDelim == "" && lastNonSpace == '\\', nil
}

type jsCall struct {
	title     string
	fullTitle string
	block     string
	start     int
	end       int
	isSuite   bool
}

type jsSuiteScope struct {
	title string
	end   int
}

func parseJSCalls(filePath, content string) ([]jsCall, error) {
	var calls []jsCall
	var suites []jsSuiteScope
	prevDot := false
	allowRegex := true
	for i := 0; i < len(content); {
		for len(suites) > 0 && i > suites[len(suites)-1].end {
			suites = suites[:len(suites)-1]
		}
		ch := content[i]
		if isSpace(ch) {
			i++
			continue
		}
		if ch == '/' && i+1 < len(content) && content[i+1] == '/' {
			i = skipLineComment(content, i)
			continue
		}
		if ch == '/' && i+1 < len(content) && content[i+1] == '*' {
			next, ok := skipBlockComment(content, i)
			if !ok {
				return nil, fmt.Errorf("unterminated block comment in %s", filePath)
			}
			i = next
			continue
		}
		if ch == '/' && allowRegex {
			next, ok := skipJSRegex(content, i)
			if !ok {
				return nil, fmt.Errorf("unterminated regex literal in %s", filePath)
			}
			i = next
			prevDot = false
			allowRegex = false
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			next, ok := skipJSString(content, i)
			if !ok {
				return nil, fmt.Errorf("unterminated string literal in %s", filePath)
			}
			i = next
			prevDot = false
			allowRegex = false
			continue
		}
		if isIdentStart(ch) {
			start := i
			for i < len(content) && isIdentPart(content[i]) {
				i++
			}
			ident := content[start:i]
			if !prevDot && (ident == "test" || ident == "it" || ident == "describe" || ident == "suite") {
				title, openParen, callEnd, matched, err := parseJSTestCall(filePath, content, i)
				if err != nil {
					return nil, err
				}
				if matched {
					var parts []string
					for _, s := range suites {
						parts = append(parts, s.title)
					}
					parts = append(parts, title)
					isSuite := ident == "describe" || ident == "suite"
					calls = append(calls, jsCall{
						title:     title,
						fullTitle: strings.Join(parts, nodeIDSeparator),
						block:     content[start : callEnd+1],
						start:     start,
						end:       callEnd + 1,
						isSuite:   isSuite,
					})
					if isSuite {
						suites = append(suites, jsSuiteScope{title: title, end: callEnd})
						i = openParen + 1
						allowRegex = true
					} else {
						i = callEnd + 1
						allowRegex = false
					}
					prevDot = false
					continue
				}
			}
			prevDot = false
			allowRegex = jsRegexKeywords[ident]
			continue
		}
		if ch >= '0' && ch <= '9' {
			for i < len(content) && (isIdentPart(content[i]) || content[i] == '.') {
				i++
			}
			prevDot = false
			allowRegex = false
			continue
		}
		prevDot = ch == '.'
		allowRegex = jsAllowsRegexAfter(ch)
		i++
	}
	return calls, nil
}

func extractJSTest(filePath, content, target string) (string, error) {
	calls, err := parseJSCalls(filePath, content)
	if err != nil {
		return "", err
	}
	hasSep := strings.Contains(target, nodeIDSeparator)
	var matches []string
	for _, c := range calls {
		if hasSep {
			if c.fullTitle == target || strings.HasSuffix(c.fullTitle, nodeIDSeparator+target) {
				matches = append(matches, c.block)
			}
		} else if c.title == target {
			matches = append(matches, c.block)
		}
	}
	return pickSingleMatch(filePath, target, matches)
}

func parseJSTestCall(filePath, content string, pos int) (title string, openParen int, callEnd int, matched bool, err error) {
	i, err := skipJSWhitespaceAndComments(filePath, content, pos)
	if err != nil {
		return "", 0, 0, false, err
	}
	for i < len(content) && content[i] == '.' {
		i++
		i, err = skipJSWhitespaceAndComments(filePath, content, i)
		if err != nil {
			return "", 0, 0, false, err
		}
		if i >= len(content) || !isIdentStart(content[i]) {
			return "", 0, 0, false, nil
		}
		modStart := i
		for i < len(content) && isIdentPart(content[i]) {
			i++
		}
		mod := content[modStart:i]
		i, err = skipJSWhitespaceAndComments(filePath, content, i)
		if err != nil {
			return "", 0, 0, false, err
		}
		if mod == "each" || mod == "for" {
			if i >= len(content) || content[i] != '(' {
				return "", 0, 0, false, nil
			}
			end, ok := findMatchingClose(content, i, '(', ')')
			if !ok {
				return "", 0, 0, false, fmt.Errorf("unclosed modifier call in %s", filePath)
			}
			i, err = skipJSWhitespaceAndComments(filePath, content, end+1)
			if err != nil {
				return "", 0, 0, false, err
			}
		} else if mod != "concurrent" && mod != "sequential" {
			return "", 0, 0, false, nil
		}
	}
	if i >= len(content) || content[i] != '(' {
		return "", 0, 0, false, nil
	}
	openParen = i
	argPos, err := skipJSWhitespaceAndComments(filePath, content, openParen+1)
	if err != nil {
		return "", 0, 0, false, err
	}
	if argPos >= len(content) || (content[argPos] != '\'' && content[argPos] != '"' && content[argPos] != '`') {
		return "", 0, 0, false, nil
	}
	lit, _, ok := readJSStringLiteral(content, argPos)
	if !ok {
		return "", 0, 0, false, nil
	}
	end, ok := findMatchingClose(content, openParen, '(', ')')
	if !ok {
		return "", 0, 0, false, fmt.Errorf("unclosed call for test %q in %s", lit, filePath)
	}
	return lit, openParen, end, true, nil
}

func skipJSWhitespaceAndComments(filePath, content string, i int) (int, error) {
	for i < len(content) {
		if isSpace(content[i]) {
			i++
			continue
		}
		if content[i] == '/' && i+1 < len(content) && content[i+1] == '/' {
			i = skipLineComment(content, i)
			continue
		}
		if content[i] == '/' && i+1 < len(content) && content[i+1] == '*' {
			next, ok := skipBlockComment(content, i)
			if !ok {
				return 0, fmt.Errorf("unterminated block comment in %s", filePath)
			}
			i = next
			continue
		}
		break
	}
	return i, nil
}

func readJSStringLiteral(content string, start int) (string, int, bool) {
	quote := content[start]
	i := start + 1
	var b strings.Builder
	for i < len(content) {
		ch := content[i]
		if ch == '\\' && i+1 < len(content) {
			next := content[i+1]
			switch next {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(next)
			}
			i += 2
			continue
		}
		if quote == '`' && ch == '$' && i+1 < len(content) && content[i+1] == '{' {
			return "", 0, false
		}
		if ch == quote {
			if quote == '"' {
				if unq, err := strconv.Unquote(content[start : i+1]); err == nil {
					return unq, i + 1, true
				}
			}
			return b.String(), i + 1, true
		}
		b.WriteByte(ch)
		i++
	}
	return "", 0, false
}

func skipJSString(content string, start int) (int, bool) {
	quote := content[start]
	i := start + 1
	for i < len(content) {
		ch := content[i]
		if ch == '\\' && i+1 < len(content) {
			i += 2
			continue
		}
		if quote == '`' && ch == '$' && i+1 < len(content) && content[i+1] == '{' {
			end, ok := findMatchingClose(content, i+1, '{', '}')
			if !ok {
				return 0, false
			}
			i = end + 1
			continue
		}
		if ch == quote {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

var jsRegexKeywords = map[string]bool{
	"await": true, "case": true, "delete": true, "do": true, "else": true,
	"in": true, "instanceof": true, "new": true, "of": true, "return": true,
	"throw": true, "typeof": true, "void": true, "yield": true,
}

func jsAllowsRegexAfter(ch byte) bool {
	switch ch {
	case '(', '[', '{', ',', ';', ':', '?', '=', '!', '&', '|', '^', '~', '+', '-', '*', '%', '<', '>':
		return true
	default:
		return false
	}
}

func skipJSRegex(content string, start int) (int, bool) {
	inClass := false
	for i := start + 1; i < len(content); i++ {
		ch := content[i]
		if ch == '\n' || ch == '\r' {
			return 0, false
		}
		if ch == '\\' {
			if i+1 >= len(content) || content[i+1] == '\n' || content[i+1] == '\r' {
				return 0, false
			}
			i++
			continue
		}
		if inClass {
			if ch == ']' {
				inClass = false
			}
			continue
		}
		if ch == '[' {
			inClass = true
			continue
		}
		if ch == '/' {
			i++
			for i < len(content) && isIdentPart(content[i]) {
				i++
			}
			return i, true
		}
	}
	return 0, false
}

func findMatchingClose(content string, start int, openCh, closeCh byte) (int, bool) {
	depth := 0
	allowRegex := true
	for i := start; i < len(content); {
		ch := content[i]
		if isSpace(ch) {
			i++
			continue
		}
		if ch == '/' && i+1 < len(content) && content[i+1] == '/' {
			i = skipLineComment(content, i)
			continue
		}
		if ch == '/' && i+1 < len(content) && content[i+1] == '*' {
			next, ok := skipBlockComment(content, i)
			if !ok {
				return 0, false
			}
			i = next
			continue
		}
		if ch == '/' && allowRegex {
			next, ok := skipJSRegex(content, i)
			if !ok {
				return 0, false
			}
			i = next
			allowRegex = false
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			next, ok := skipJSString(content, i)
			if !ok {
				return 0, false
			}
			i = next
			allowRegex = false
			continue
		}
		if isIdentStart(ch) {
			idStart := i
			for i < len(content) && isIdentPart(content[i]) {
				i++
			}
			allowRegex = jsRegexKeywords[content[idStart:i]]
			continue
		}
		if ch >= '0' && ch <= '9' {
			for i < len(content) && (isIdentPart(content[i]) || content[i] == '.') {
				i++
			}
			allowRegex = false
			continue
		}
		if ch == openCh {
			depth++
			allowRegex = true
		} else if ch == closeCh {
			depth--
			if depth == 0 {
				return i, true
			}
			allowRegex = false
		} else {
			allowRegex = jsAllowsRegexAfter(ch)
		}
		i++
	}
	return 0, false
}

func skipLineComment(content string, start int) int {
	i := start + 2
	for i < len(content) && content[i] != '\n' {
		i++
	}
	return i
}

func skipBlockComment(content string, start int) (int, bool) {
	idx := strings.Index(content[start+2:], "*/")
	if idx == -1 {
		return 0, false
	}
	return start + 2 + idx + 2, true
}

func isSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n'
}

func isIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || ch == '$'
}

func isIdentPart(ch byte) bool {
	return isIdentStart(ch) || (ch >= '0' && ch <= '9')
}

func extractStubTest(filePath, content, target string) (string, error) {
	var matches []string
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		if fields[1] == target || fmt.Sprintf("%s.%s", fields[0], fields[1]) == target {
			matches = append(matches, strings.TrimSpace(line))
		}
	}
	return pickSingleMatch(filePath, target, matches)
}

// FileEnvelope returns the normalized non-test envelope of a shared feature test file (imports, helpers,
// fixtures, hooks, suite runners, and enclosing scopes), stripping independent test definitions so changes
// outside independent tests are detected.
func FileEnvelope(filePath, content string) (string, error) {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return goFileEnvelope(filePath, content)
	case ".py":
		return pythonFileEnvelope(filePath, content)
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		return jsFileEnvelope(filePath, content)
	case ".stub":
		return stubFileEnvelope(content), nil
	default:
		return "", fmt.Errorf("per-test ownership is not supported for %s; use files or supplementary_files", filePath)
	}
}

// VerifyOwnedTestUnchanged checks that both the owned test block and the enclosing non-test file envelope
// are unchanged between beforeContent and afterContent.
func VerifyOwnedTestUnchanged(filePath, beforeContent, afterContent, name string) error {
	beforeBlock, err := ExtractTest(filePath, beforeContent, name)
	if err != nil {
		return err
	}
	afterBlock, err := ExtractTest(filePath, afterContent, name)
	if err != nil {
		return err
	}
	if beforeBlock != afterBlock {
		return fmt.Errorf("test body changed")
	}
	beforeEnv, err := FileEnvelope(filePath, beforeContent)
	if err != nil {
		return err
	}
	afterEnv, err := FileEnvelope(filePath, afterContent)
	if err != nil {
		return err
	}
	if beforeEnv != afterEnv {
		return fmt.Errorf("shared test file envelope changed")
	}
	return nil
}

type byteSpan struct {
	start int
	end   int
}

func stripByteSpans(content string, spans []byteSpan) string {
	var b strings.Builder
	cursor := 0
	for _, sp := range spans {
		if sp.start < cursor || sp.end > len(content) || sp.start > sp.end {
			continue
		}
		b.WriteString(content[cursor:sp.start])
		cursor = sp.end
	}
	b.WriteString(content[cursor:])
	return normalizeEnvelope(b.String())
}

func normalizeEnvelope(raw string) string {
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		lines = append(lines, trimmed)
	}
	return strings.Join(lines, "\n")
}

func goFileEnvelope(filePath, content string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, content, parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("cannot parse Go file %s: %w", filePath, err)
	}
	suiteAliases := goTestifySuiteAliases(file)
	var spans []byteSpan
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || !isGoIndependentTest(fn, suiteAliases) {
			continue
		}
		pos := fn.Pos()
		if fn.Doc != nil && fn.Doc.Pos() < pos {
			pos = fn.Doc.Pos()
		}
		start := fset.Position(pos).Offset
		end := fset.Position(fn.End()).Offset
		if start >= 0 && end <= len(content) && start <= end {
			spans = append(spans, byteSpan{start: start, end: end})
		}
	}
	return stripByteSpans(content, spans), nil
}

func goTestifySuiteAliases(file *ast.File) map[string]bool {
	aliases := map[string]bool{}
	for _, imp := range file.Imports {
		pathVal, err := strconv.Unquote(imp.Path.Value)
		if err != nil || pathVal != "github.com/stretchr/testify/suite" {
			continue
		}
		if imp.Name != nil {
			aliases[imp.Name.Name] = true
		} else {
			aliases["suite"] = true
		}
	}
	return aliases
}

func isGoIndependentTest(fn *ast.FuncDecl, suiteAliases map[string]bool) bool {
	if fn.Name == nil {
		return false
	}
	name := fn.Name.Name
	if name == "TestMain" {
		return false
	}
	if fn.Recv != nil {
		return strings.HasPrefix(name, "Test")
	}
	if !strings.HasPrefix(name, "Test") && !strings.HasPrefix(name, "Benchmark") && !strings.HasPrefix(name, "Fuzz") && !strings.HasPrefix(name, "Example") {
		return false
	}
	if len(suiteAliases) > 0 && fn.Body != nil {
		runsSuite := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if runsSuite {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				if ident, ok := fun.X.(*ast.Ident); ok && suiteAliases[ident.Name] && fun.Sel.Name == "Run" {
					runsSuite = true
				}
			case *ast.Ident:
				if suiteAliases["."] && fun.Name == "Run" {
					runsSuite = true
				}
			}
			return !runsSuite
		})
		if runsSuite {
			return false
		}
	}
	return true
}

func pythonFileEnvelope(filePath, content string) (string, error) {
	blocks, lines, err := parsePythonBlocks(filePath, content)
	if err != nil {
		return "", err
	}
	stripped := make([]bool, len(lines))
	for _, b := range blocks {
		if !strings.HasPrefix(b.funcName, "test_") || isPythonFixtureBlock(lines, b.startLine, b.endLine) {
			continue
		}
		for ln := b.startLine; ln < b.endLine && ln < len(lines); ln++ {
			stripped[ln] = true
		}
	}
	var kept []string
	for i, line := range lines {
		if !stripped[i] {
			kept = append(kept, line)
		}
	}
	return normalizeEnvelope(strings.Join(kept, "\n")), nil
}

func isPythonFixtureBlock(lines []string, startLine, endLine int) bool {
	for ln := startLine; ln < endLine && ln < len(lines); ln++ {
		trimmed := strings.TrimSpace(lines[ln])
		if pyDefLine.MatchString(lines[ln]) {
			break
		}
		if strings.HasPrefix(trimmed, "@") && strings.Contains(trimmed, "fixture") {
			return true
		}
	}
	return false
}

func jsFileEnvelope(filePath, content string) (string, error) {
	calls, err := parseJSCalls(filePath, content)
	if err != nil {
		return "", err
	}
	var spans []byteSpan
	for _, c := range calls {
		if c.isSuite {
			continue
		}
		end := c.end
		for end < len(content) && (content[end] == ' ' || content[end] == '\t') {
			end++
		}
		if end < len(content) && content[end] == ';' {
			end++
		}
		spans = append(spans, byteSpan{start: c.start, end: end})
	}
	return stripByteSpans(content, spans), nil
}

func stubFileEnvelope(content string) string {
	var kept []string
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] != "declare" {
			continue
		}
		kept = append(kept, line)
	}
	return normalizeEnvelope(strings.Join(kept, "\n"))
}

func pickSingleMatch(filePath, target string, matches []string) (string, error) {
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q in %s", errTestNotFound, target, filePath)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("test %q is ambiguous (%d matches) in %s", target, len(matches), filePath)
	}
}

func TestMatchesJUnit(ownedName, junitName string) bool {
	owned := strings.TrimSpace(ownedName)
	junit := strings.TrimSpace(junitName)
	if owned == "" || junit == "" {
		return false
	}
	if owned == junit {
		return true
	}
	if strings.Contains(junit, nodeIDSeparator) {
		parts := strings.Split(junit, nodeIDSeparator)
		if strings.Contains(owned, nodeIDSeparator) {
			want := strings.Split(owned, nodeIDSeparator)
			if len(want) > len(parts) {
				return false
			}
			tail := parts[len(parts)-len(want):]
			for i := range want {
				if tail[i] != want[i] {
					return false
				}
			}
			return true
		}
		return parts[len(parts)-1] == owned
	}
	clean := junit
	if idx := strings.IndexByte(clean, '['); idx > 0 {
		clean = clean[:idx]
	}
	if clean == owned || strings.HasSuffix(clean, fmt.Sprintf(".%s", owned)) {
		return true
	}
	if suiteType, methodName, hasDot := strings.Cut(owned, "."); hasDot {
		segs := strings.Split(clean, "/")
		for i := 0; i+1 < len(segs); i++ {
			dot := strings.LastIndexByte(segs[i], '.')
			if dot < 0 {
				continue
			}
			runner := segs[i][dot+1:]
			if (runner == suiteType || strings.HasPrefix(runner, "Test")) && strings.HasPrefix(methodName, "Test") && segs[i+1] == methodName {
				return true
			}
		}
		return false
	}
	if strings.Contains(clean, fmt.Sprintf(".%s/", owned)) {
		return true
	}
	if strings.HasPrefix(owned, "Test") {
		segs := strings.Split(clean, "/")
		for i := 0; i+1 < len(segs); i++ {
			dot := strings.LastIndexByte(segs[i], '.')
			if dot < 0 {
				continue
			}
			runner := segs[i][dot+1:]
			if strings.HasPrefix(runner, "Test") && segs[i+1] == owned {
				return true
			}
		}
	}
	return false
}
