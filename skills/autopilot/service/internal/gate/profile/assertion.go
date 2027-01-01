package profile

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type AssertionCase struct {
	File      string
	JUnitName string
}

type assertionBatch struct {
	args        []string
	node        []string
	vitest      string
	goToolchain string
}

//go:embed node-assertion-scope.cjs
var nodeAssertionScope string

//go:embed node-assertion-imports.cjs
var nodeAssertionImports []byte

//go:embed pytest-assertion-scope.py
var pytestAssertionScope []byte

//go:embed vitest-assertion-scope.cjs
var vitestAssertionScope []byte

func (p Profile) assertionTests(ctx context.Context, d Dirs) (TestRun, error) {
	if p.count == "" {
		return TestRun{}, &CouldNotRunError{Step: "scope assertion tests", Err: fmt.Errorf("the test override has no exact selector")}
	}
	batches, err := p.assertionBatches(ctx, d)
	if err != nil {
		return TestRun{}, &CouldNotRunError{Step: "scope assertion tests", Err: err}
	}
	if p.setup != "" {
		if err := p.runStep(ctx, d, "dependency install", "setup", p.setup); err != nil {
			return TestRun{}, err
		}
	}
	if p.Language == LanguageNode && p.count == vitestRunner().count {
		// install scripts can add files that match Vitest's substring filter.
		batches, err = p.assertionBatches(ctx, d)
		if err != nil {
			return TestRun{}, &CouldNotRunError{Step: "scope assertion tests after setup", Err: err}
		}
	} else if p.Language == LanguageNode {
		if err := p.runStep(ctx, d, "probe node >= 25", "probe-0", nodeJUnitProbe); err != nil {
			return TestRun{}, err
		}
		for i, batch := range batches {
			request, err := json.Marshal(batch.node)
			if err != nil {
				return TestRun{}, fmt.Errorf("cannot encode Node assertion scope: %w", err)
			}
			logName := fmt.Sprintf("node-scope-%d", i+1)
			command := fmt.Sprintf("NODE_OPTIONS= node --expose-internals -e %s -- %s", quote(nodeAssertionScope), quote(string(request)))
			if err := p.runStep(ctx, d, "validate exact Node assertions", logName, command); err != nil {
				return TestRun{}, err
			}
			if !logContains(filepath.Join(d.Out, fmt.Sprintf("%s.log", logName)), "assertion scope verified") {
				return TestRun{}, &CouldNotRunError{Step: "validate exact Node assertions", Err: fmt.Errorf("missing native scope validation")}
			}
		}
	}
	base := p.count
	switch p.Language {
	case LanguageGo:
		base = strings.TrimSuffix(base, " ./...")
	case LanguagePython:
		plugin := filepath.Join(d.Out, "autopilot_assertion_scope.py")
		if err := os.WriteFile(plugin, pytestAssertionScope, 0o600); err != nil {
			return TestRun{}, fmt.Errorf("cannot write pytest assertion scope plugin: %w", err)
		}
		base = fmt.Sprintf("PYTEST_ADDOPTS= PYTHONPATH=%s${PYTHONPATH:+:$PYTHONPATH} %s --max-worker-restart=0 -o addopts= -p autopilot_assertion_scope --",
			quote(d.Out), base)
	case LanguageNode:
		if p.count == vitestRunner().count {
			reporter := filepath.Join(d.Out, "vitest-assertion-scope.cjs")
			if err := os.WriteFile(reporter, vitestAssertionScope, 0o600); err != nil {
				return TestRun{}, fmt.Errorf("cannot write Vitest assertion scope reporter: %w", err)
			}
			base = fmt.Sprintf("%s %s", base, quote(fmt.Sprintf("--reporter=%s", reporter)))
		} else {
			preload := filepath.Join(d.Out, "node-assertion-imports.cjs")
			if err := os.WriteFile(preload, nodeAssertionImports, 0o600); err != nil {
				return TestRun{}, fmt.Errorf("cannot write Node assertion import guard: %w", err)
			}
			base = fmt.Sprintf("NODE_OPTIONS= %s", strings.Replace(base, "node --test ", fmt.Sprintf("node --require %s --test ", quote(preload)), 1))
		}
	}
	var combined TestRun
	for i, selection := range batches {
		batch := d
		if i > 0 {
			batch.Out = filepath.Join(d.Out, fmt.Sprintf("selection-%d", i+1))
			if err := os.MkdirAll(batch.Out, 0o755); err != nil {
				return TestRun{}, fmt.Errorf("cannot create assertion report folder: %w", err)
			}
		}
		junit := filepath.Join(batch.Out, "junit.xml")
		args := make([]string, len(selection.args))
		for i, arg := range selection.args {
			args[i] = quote(arg)
		}
		command := fmt.Sprintf("%s %s", expand(base, map[string]string{"junit": junit}), strings.Join(args, " "))
		if selection.goToolchain != "" {
			command = fmt.Sprintf("GOTOOLCHAIN=%s %s", quote(selection.goToolchain), command)
		} else if len(selection.node) > 0 {
			command = fmt.Sprintf("AUTOPILOT_NODE_ASSERTION_FILE=%s %s", quote(selection.node[0]), command)
		} else if selection.vitest != "" {
			command = fmt.Sprintf("AUTOPILOT_VITEST_ASSERTION_FILE=%s %s", quote(selection.vitest), command)
		}
		run, err := p.testCommand(ctx, batch, command)
		if err != nil {
			return TestRun{}, err
		}
		if i == 0 {
			combined = run
		} else {
			combined.AdditionalJUnit = append(combined.AdditionalJUnit, run.JUnit)
			combined.Duration += run.Duration
			if combined.ExitCode == 0 {
				combined.ExitCode = run.ExitCode
			}
		}
	}
	return combined, nil
}

func (p Profile) assertionBatches(ctx context.Context, d Dirs) ([]assertionBatch, error) {
	if len(d.Assertions) == 0 {
		return nil, fmt.Errorf("no assertion cases selected")
	}
	byID := map[string]string{}
	selection := make([]AssertionCase, 0, len(d.Assertions))
	for _, ref := range d.Assertions {
		rel, ok := repoPath(d.Repo, ref.File)
		if !ok || !p.testFile(rel) {
			return nil, fmt.Errorf("assertion file %q is not a test file in the %s profile", ref.File, p.Language)
		}
		info, err := os.Lstat(filepath.Join(d.Repo, rel))
		if err != nil {
			return nil, fmt.Errorf("cannot inspect assertion file %q: %w", rel, err)
		}
		if !info.Mode().IsRegular() || strings.ContainsAny(rel, "\x00\r\n\\") {
			return nil, fmt.Errorf("cannot scope assertion file %q", rel)
		}
		if ref.JUnitName == "" || strings.ContainsAny(ref.JUnitName, "\x00\r\n") {
			return nil, fmt.Errorf("invalid assertion identity %q", ref.JUnitName)
		}
		if other, seen := byID[ref.JUnitName]; seen {
			if rel != other {
				return nil, fmt.Errorf("assertion identity %q refers to both %q and %q", ref.JUnitName, other, rel)
			}
			continue
		}
		byID[ref.JUnitName] = rel
		selection = append(selection, AssertionCase{File: rel, JUnitName: ref.JUnitName})
	}
	switch p.Language {
	case LanguageGo:
		return goAssertionBatches(ctx, d, selection)
	case LanguagePython:
		return pythonAssertionBatches(selection)
	case LanguageNode:
		return nodeAssertionBatches(d.Repo, selection, p.count == vitestRunner().count)
	default:
		return nil, fmt.Errorf("the %s profile has no exact assertion selector", p.Language)
	}
}

var pythonTestAddress = regexp.MustCompile(`^[\pL_][\pL\pN_]*(?:\.[\pL_][\pL\pN_]*)*$`)

func pythonAssertionBatches(selection []AssertionCase) ([]assertionBatch, error) {
	nodes := make([]string, 0, len(selection))
	for _, ref := range selection {
		module := strings.ReplaceAll(strings.TrimSuffix(ref.File, ".py"), "/", ".")
		address, ok := strings.CutPrefix(ref.JUnitName, fmt.Sprintf("%s.", module))
		name, params, parameterized := strings.Cut(address, "[")
		if !ok || !pythonTestAddress.MatchString(name) || strings.Contains(ref.File, "::") ||
			(parameterized && !strings.HasSuffix(params, "]")) {
			return nil, fmt.Errorf("cannot map pytest identity %q to %q", ref.JUnitName, ref.File)
		}
		node := fmt.Sprintf("./%s::%s", ref.File, strings.ReplaceAll(name, ".", "::"))
		if parameterized {
			node = fmt.Sprintf("%s[%s", node, params)
		}
		nodes = append(nodes, node)
	}
	return []assertionBatch{{args: nodes}}, nil
}

func nodeAssertionBatches(repo string, selection []AssertionCase, vitest bool) ([]assertionBatch, error) {
	namesByFile := map[string][]string{}
	nativeNames := map[string]map[string]bool{}
	titlesByFile := map[string][]string{}
	var files []string
	for _, ref := range selection {
		file, title, ok := strings.Cut(ref.JUnitName, " > ")
		levels := strings.Split(title, " > ")
		if !ok || file != ref.File || strings.ContainsAny(file, ":*?[]{}()") || (!vitest && len(levels) > 2) {
			return nil, fmt.Errorf("cannot map Node identity %q to %q", ref.JUnitName, ref.File)
		}
		for _, level := range levels {
			if level == "" || strings.TrimSpace(level) != level {
				return nil, fmt.Errorf("ambiguous Node title in %q", ref.JUnitName)
			}
		}
		name := title
		if !vitest {
			name = strings.Join(levels, " ")
		}
		if nativeNames[file] == nil {
			nativeNames[file] = map[string]bool{}
			files = append(files, file)
		}
		if nativeNames[file][name] {
			return nil, fmt.Errorf("ambiguous Node title %q in %q", name, file)
		}
		nativeNames[file][name] = true
		namesByFile[file] = append(namesByFile[file], regexp.QuoteMeta(name))
		titlesByFile[file] = append(titlesByFile[file], title)
	}
	var batches []assertionBatch
	for _, file := range files {
		abs := filepath.Join(repo, file)
		pattern := fmt.Sprintf("^(?:%s)$", strings.Join(namesByFile[file], "|"))
		if !vitest {
			batches = append(batches, assertionBatch{
				args: []string{"--test-name-pattern", pattern, "--", abs},
				node: append([]string{abs, pattern}, titlesByFile[file]...),
			})
			continue
		}
		args := []string{"--no-coverage", "--dir", repo, "--testNamePattern", pattern,
			"--exclude=**/node_modules/**", "--exclude=**/.git/**"}
		exclude, err := vitestAssertionExcludes(repo, file)
		if err != nil {
			return nil, err
		}
		args = append(args, exclude...)
		batches = append(batches, assertionBatch{args: append(args, abs), vitest: abs})
	}
	return batches, nil
}

func vitestAssertionExcludes(repo, file string) ([]string, error) {
	var args []string
	filename := strings.ToLower(file)
	err := filepath.WalkDir(repo, func(abs string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if slices.Contains([]string{".git", "node_modules"}, entry.Name()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			info, err := os.Stat(abs)
			if err != nil || info.IsDir() {
				return fmt.Errorf("ambiguous Vitest discovery through symlink %q", abs)
			}
		}
		rel, err := filepath.Rel(repo, abs)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel != file && strings.Contains(strings.ToLower(rel), filename) {
			if strings.ContainsAny(abs, `\!*?[]{}()`) {
				return fmt.Errorf("ambiguous Vitest file filter: cannot exclude %q exactly", rel)
			}
			args = append(args, fmt.Sprintf("--exclude=%s", filepath.ToSlash(abs)))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot scope Vitest file %q: %w", file, err)
	}
	return args, nil
}
