package engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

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
	block     string
}

type pyClassScope struct {
	name   string
	indent int
}

func extractPythonTest(filePath, content, target string) (string, error) {
	lines := strings.Split(content, "\n")
	inTriple := make([]bool, len(lines))
	tripleDelim := ""
	for i, line := range lines {
		inTriple[i] = tripleDelim != ""
		tripleDelim = advancePythonTripleQuote(line, tripleDelim)
	}
	if tripleDelim != "" {
		return "", fmt.Errorf("unterminated triple-quoted string in %s", filePath)
	}
	var blocks []pyBlock
	var classes []pyClassScope
	for i := 0; i < len(lines); i++ {
		if inTriple[i] {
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
		if m := pyClassLine.FindStringSubmatch(line); m != nil {
			classes = append(classes, pyClassScope{name: m[2], indent: indentWidth(m[1])})
			continue
		}
		m := pyDefLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		defIndent := indentWidth(m[1])
		funcName := m[2]
		start := i
		for start > 0 && !inTriple[start-1] {
			prev := lines[start-1]
			pt := strings.TrimSpace(prev)
			if strings.HasPrefix(pt, "@") && indentWidth(prev) == defIndent {
				start--
				continue
			}
			break
		}
		end := i + 1
		for end < len(lines) {
			if !inTriple[end] {
				nt := strings.TrimSpace(lines[end])
				if nt != "" && !strings.HasPrefix(nt, "#") && indentWidth(lines[end]) <= defIndent {
					break
				}
			}
			end++
		}
		for end > i+1 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		enclosing := ""
		if len(classes) > 0 && defIndent > classes[len(classes)-1].indent {
			enclosing = classes[len(classes)-1].name
		}
		blocks = append(blocks, pyBlock{
			className: enclosing,
			funcName:  funcName,
			block:     strings.Join(lines[start:end], "\n"),
		})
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

func advancePythonTripleQuote(line, tripleDelim string) string {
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
			return ""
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
			q := ch
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		i++
	}
	return tripleDelim
}

type jsCall struct {
	title     string
	fullTitle string
	block     string
}

type jsSuiteScope struct {
	title string
	end   int
}

func extractJSTest(filePath, content, target string) (string, error) {
	var calls []jsCall
	var suites []jsSuiteScope
	prevDot := false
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
				return "", fmt.Errorf("unterminated block comment in %s", filePath)
			}
			i = next
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			next, ok := skipJSString(content, i)
			if !ok {
				return "", fmt.Errorf("unterminated string literal in %s", filePath)
			}
			i = next
			prevDot = false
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
					return "", err
				}
				if matched {
					var parts []string
					for _, s := range suites {
						parts = append(parts, s.title)
					}
					parts = append(parts, title)
					calls = append(calls, jsCall{
						title:     title,
						fullTitle: strings.Join(parts, nodeIDSeparator),
						block:     content[start : callEnd+1],
					})
					if ident == "describe" || ident == "suite" {
						suites = append(suites, jsSuiteScope{title: title, end: callEnd})
						i = openParen + 1
					} else {
						i = callEnd + 1
					}
					prevDot = false
					continue
				}
			}
			prevDot = false
			continue
		}
		prevDot = ch == '.'
		i++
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

func findMatchingClose(content string, start int, openCh, closeCh byte) (int, bool) {
	depth := 0
	for i := start; i < len(content); {
		ch := content[i]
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
		if ch == '\'' || ch == '"' || ch == '`' {
			next, ok := skipJSString(content, i)
			if !ok {
				return 0, false
			}
			i = next
			continue
		}
		if ch == openCh {
			depth++
		} else if ch == closeCh {
			depth--
			if depth == 0 {
				return i, true
			}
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

func pickSingleMatch(filePath, target string, matches []string) (string, error) {
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("test %q not found in %s", target, filePath)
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
			if (runner == suiteType || runner == fmt.Sprintf("Test%s", suiteType)) && segs[i+1] == methodName {
				return true
			}
		}
		return false
	}
	return strings.Contains(clean, fmt.Sprintf(".%s/", owned))
}
