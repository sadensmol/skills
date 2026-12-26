package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	pytestVersion    = "9.2.0"
	pytestCovVersion = "7.1.0"
	pytestXdistVersion = "3.8.0"
	mutmutVersion    = "3.8.1"
)

// mutmut fails with this text when no mutant matches the given names.
const mutmutNoMutants = "Filtered for specific mutants, but nothing matches"

func pythonProfile(dir string) Profile {
	uvRun := pythonRun(dir)
	pytest := fmt.Sprintf("%s --with pytest==%s --with pytest-xdist==%s", uvRun, pytestVersion, pytestXdistVersion)
	mutmut := fmt.Sprintf("%s --with pytest==%s --with mutmut==%s mutmut", uvRun, pytestVersion, mutmutVersion)
	return Profile{
		Language: LanguagePython,
		SkipMarkers: []*regexp.Regexp{
			regexp.MustCompile(`\bmark\.(skip|skipif|xfail)\b`),
			regexp.MustCompile(`\bpytest\.(skip|xfail|importorskip)\(`),
			regexp.MustCompile(`\bunittest\.(skip|skipIf|skipUnless|expectedFailure)\b`),
			regexp.MustCompile(`@(skip|skipIf|skipUnless|expectedFailure)\b`),
			regexp.MustCompile(`\.skipTest\(`),
		},
		runtime: []string{"uv"},
		probes: []probe{
			{tool: fmt.Sprintf("pytest %s with pytest-cov %s and pytest-xdist %s", pytestVersion, pytestCovVersion, pytestXdistVersion), command: fmt.Sprintf("%s --with pytest-cov==%s pytest --version", pytest, pytestCovVersion)},
		},
		mutationProbes: []probe{
			{tool: fmt.Sprintf("mutmut %s", mutmutVersion), command: fmt.Sprintf("%s --with mutmut==%s python -c 'import mutmut'", uvRun, mutmutVersion)},
		},
		test:        fmt.Sprintf("%s --with pytest-cov==%s pytest -n 4 --junitxml={junit} --cov=. --cov-report=xml:{coverage}", pytest, pytestCovVersion),
		count:       fmt.Sprintf("%s pytest -n 4 --junitxml={junit}", pytest),
		// no bytecode and no cache folder, so the check leaves the candidate tree as it found it
		compile:     fmt.Sprintf("PYTHONDONTWRITEBYTECODE=1 %s pytest --collect-only -q -p no:cacheprovider", pytest),
		rawCoverage: "coverage.xml",
		mutateCommand: func(ctx context.Context, d Dirs, files []string) (string, error) {
			if d.Base == "" {
				if err := nameMutmutSourcePaths(d.Repo, files); err != nil {
					return "", fmt.Errorf("cannot name the source paths for mutmut: %w", err)
				}
				names := make([]string, len(files))
				for i, f := range files {
					names[i] = quote(mutmutModuleGlob(f))
				}
				// unbuffered, so mutation.log shows the phase a time box stopped
				return fmt.Sprintf("PYTHONUNBUFFERED=1 %s run -- %s", mutmut, strings.Join(names, " ")), nil
			}
			return mutmutOnChangedLines(ctx, d, uvRun, files)
		},
		// mutmut runs the selected tests once to map them to functions, then once clean, before its first mutant
		baselineRuns:    2,
		mutable:         pythonMutable,
		collect:         fmt.Sprintf("%s export-cicd-stats", mutmut),
		noMutantsOutput: mutmutNoMutants,
		reportPath:      func(d Dirs) string { return filepath.Join(d.Repo, "mutants", "mutmut-cicd-stats.json") },
		readReport:      readMutmut,
		testID: func(_ string, c JUnitCase) string {
			return fmt.Sprintf("%s.%s", c.Classname, c.Name)
		},
		assertion: func(f Failure) bool {
			return f.Type == "AssertionError" || pythonAssertion.MatchString(f.Message)
		},
	}
}

// pythonAssertion starts the message pytest writes for an assert, an AssertionError (unittest too) or pytest.fail;
// every other exception, such as ImportError, AttributeError or NotImplementedError, is an error.
var pythonAssertion = regexp.MustCompile(`^(assert\b|AssertionError\b|Failed: )`)

// pythonRun is `uv run` with the repo's own dependencies: a pyproject.toml
// project brings them itself, an older layout names them in requirements.txt or setup.py.
func pythonRun(dir string) string {
	if exists(filepath.Join(dir, "pyproject.toml")) {
		return "uv run"
	}
	var run strings.Builder
	run.WriteString("uv run")
	if exists(filepath.Join(dir, "requirements.txt")) {
		run.WriteString(" --with-requirements requirements.txt")
	}
	if exists(filepath.Join(dir, "setup.py")) {
		run.WriteString(" --with-editable .")
	}
	return run.String()
}

func pythonMutable(file string) bool {
	if !strings.HasSuffix(file, ".py") {
		return false
	}
	base := path.Base(file)
	if base == "conftest.py" || strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") {
		return false
	}
	for _, dir := range strings.Split(path.Dir(file), "/") {
		if dir == "tests" || dir == "test" {
			return false
		}
	}
	return true
}

// mutmutModuleGlob matches the mutants of one file: mutmut names a mutant
// <module>.x_<function>… or <module>.xǁ<class>…, with the src. prefix and
// __init__ dropped from the module.
func mutmutModuleGlob(file string) string {
	module := strings.ReplaceAll(strings.TrimSuffix(file, ".py"), "/", ".")
	module = strings.TrimPrefix(module, "src.")
	module = strings.TrimSuffix(module, ".__init__")
	return fmt.Sprintf("%s.x*", module)
}

// mutmutOnChangedLines is the mutmut command that mutates only the lines the change since d.Base adds or modifies.
// mutmut fills its "covered lines" filter from coverage; the wrapper fills it with the changed lines instead. The
// mutant globs name the changed functions: mutmut names a mutant <module>.x_<function>__mutmut_<n> or
// <module>.xǁ<class>ǁ<method>__mutmut_<n> and keys the tests of a function by the name before __mutmut_, so
// <module>.x_<function>* selects both, and its clean run takes only the tests of those functions.
func mutmutOnChangedLines(ctx context.Context, d Dirs, uvRun string, files []string) (string, error) {
	lines, err := changedLines(ctx, d.Repo, d.Base, files)
	if err != nil {
		return "", err
	}
	functions, err := changedFunctions(ctx, d.Repo, uvRun, lines)
	if err != nil {
		return "", err
	}
	var names []string
	for _, f := range files {
		module := strings.TrimSuffix(mutmutModuleGlob(f), "x*")
		for _, function := range functions[f] {
			names = append(names, quote(fmt.Sprintf("%s%s*", module, function)))
		}
	}
	if len(names) == 0 {
		return "", errNoMutants
	}
	if err := nameMutmutSourcePaths(d.Repo, files); err != nil {
		return "", fmt.Errorf("cannot name the source paths for mutmut: %w", err)
	}
	body, err := json.Marshal(lines)
	if err != nil {
		return "", fmt.Errorf("cannot encode the changed lines: %w", err)
	}
	linesFile := filepath.Join(d.Out, "mutmut-lines.json")
	if err := os.WriteFile(linesFile, body, 0o644); err != nil {
		return "", fmt.Errorf("cannot write %s: %w", linesFile, err)
	}
	return fmt.Sprintf("%s --with pytest==%s --with mutmut==%s python -u -c %s %s %s", uvRun, pytestVersion, mutmutVersion,
		quote(mutmutChangedLinesRun), quote(linesFile), strings.Join(names, " ")), nil
}

// mutmutChangedLinesRun is `mutmut run -- <names>` (argv 2 on) with the lines of the JSON file argv 1 as the only
// lines to mutate. -c puts the folder on sys.path, which the mutmut script does not.
const mutmutChangedLinesRun = `
import json, pathlib, sys
if sys.path and sys.path[0] == "":
    sys.path.pop(0)
import mutmut.__main__ as mutmut
with open(sys.argv[1], encoding="utf-8") as f:
    changed = json.load(f)
def only_changed_lines():
    mutmut.state()._covered_lines = {str((pathlib.Path("mutants") / path).absolute()): set(lines) for path, lines in changed.items()}
mutmut.store_lines_covered_by_tests = only_changed_lines
sys.argv = ["mutmut", "run", "--", *sys.argv[2:]]
mutmut.cli()
`

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// changedLines lists, per file, the lines the change since its merge base with base adds or modifies, and the line
// before each deletion.
func changedLines(ctx context.Context, repo, base string, files []string) (map[string][]int, error) {
	args := append([]string{"--literal-pathspecs", "-c", "core.quotePath=false", "-C", repo, "diff", "-U0", "--no-color",
		"--no-ext-diff", "--no-renames", fmt.Sprintf("%s...HEAD", base), "--"}, files...)
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("cannot diff the changed files against %s: %w", base, err)
	}
	lines := map[string][]int{}
	file := ""
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "+++ "); ok {
			file = strings.TrimPrefix(name, "b/")
			continue
		}
		hunk := hunkHeader.FindStringSubmatch(line)
		if hunk == nil {
			continue
		}
		start, err := strconv.Atoi(hunk[1])
		if err != nil {
			return nil, fmt.Errorf("cannot read the hunk header %q: %w", line, err)
		}
		count := 1
		if hunk[2] != "" {
			if count, err = strconv.Atoi(hunk[2]); err != nil {
				return nil, fmt.Errorf("cannot read the hunk header %q: %w", line, err)
			}
		}
		if count == 0 {
			lines[file] = append(lines[file], max(start, 1))
		}
		for l := start; l < start+count; l++ {
			lines[file] = append(lines[file], l)
		}
	}
	return lines, nil
}

// pythonChangedFunctions reads {file: [line, …]} on stdin and writes {file: [mutmut function name, …]}: the top-level
// functions and the methods of top-level classes that hold one of the lines, the code mutmut mutates.
const pythonChangedFunctions = `
import ast, json, sys
found = {}
for path, lines in json.load(sys.stdin).items():
    with open(path, encoding="utf-8") as f:
        tree = ast.parse(f.read(), path)
    def touched(node):
        return any(node.lineno <= line <= node.end_lineno for line in lines)
    functions = (ast.FunctionDef, ast.AsyncFunctionDef)
    names = []
    for node in tree.body:
        if isinstance(node, functions) and touched(node):
            names.append("x_" + node.name)
        elif isinstance(node, ast.ClassDef):
            names += ["x\u01c1%s\u01c1%s" % (node.name, item.name) for item in node.body if isinstance(item, functions) and touched(item)]
    found[path] = names
json.dump(found, sys.stdout)
`

func changedFunctions(ctx context.Context, repo, uvRun string, lines map[string][]int) (map[string][]string, error) {
	input, err := json.Marshal(lines)
	if err != nil {
		return nil, fmt.Errorf("cannot encode the changed lines: %w", err)
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", fmt.Sprintf("%s python -I -c %s", uvRun, quote(pythonChangedFunctions)))
	cmd.Dir = repo
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("cannot find the changed functions (%s): %w", strings.TrimSpace(stderr.String()), err)
	}
	var functions map[string][]string
	if err := json.Unmarshal(out, &functions); err != nil {
		return nil, fmt.Errorf("cannot read the changed functions: %w", err)
	}
	return functions, nil
}

func readMutmut(path string) (Mutation, error) {
	var stats struct {
		Killed     int `json:"killed"`
		Survived   int `json:"survived"`
		Total      int `json:"total"`
		NoTests    int `json:"no_tests"`
		Skipped    int `json:"skipped"`
		Suspicious int `json:"suspicious"`
		Timeout    int `json:"timeout"`
		Segfault   int `json:"segfault"`
	}
	if err := readJSONReport(path, &stats); err != nil {
		return Mutation{}, err
	}
	m := Mutation{
		Killed:     stats.Killed,
		Survived:   stats.Survived,
		TimedOut:   stats.Timeout,
		NoCoverage: stats.NoTests,
		Invalid:    stats.Suspicious + stats.Segfault,
	}
	m.Ignored = stats.Total - m.total()
	return m, nil
}

// nameMutmutSourcePaths writes a [mutmut] section to setup.cfg of the gate's own checkout when the repo names no
// source paths and mutmut cannot guess them (a flat layout: no lib/, src/ or a folder named like the checkout).
// It names every top-level package and module, copies every other top-level file and folder (data the tests read),
// mutates only the changed files and runs only the test files that import a changed module (all tests when none does).
func nameMutmutSourcePaths(repo string, files []string) error {
	if hasMutmutConfig(repo) || isDir(filepath.Join(repo, "lib")) || isDir(filepath.Join(repo, "src")) ||
		isDir(filepath.Join(repo, filepath.Base(repo))) {
		return nil
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		return fmt.Errorf("cannot list %s: %w", repo, err)
	}
	var paths, others []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, ".") || slices.Contains([]string{"tests", "test", "mutants", "venv", "node_modules"}, name):
		case e.IsDir() && hasPython(filepath.Join(repo, name)):
			paths = append(paths, name)
		case !e.IsDir() && pythonMutable(name) && name != "setup.py":
			paths = append(paths, name)
		default:
			others = append(others, name)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	var section strings.Builder
	section.WriteString("\n[mutmut]\nsource_paths =\n")
	for _, p := range paths {
		fmt.Fprintf(&section, "    %s\n", p)
	}
	if len(others) > 0 {
		section.WriteString("also_copy =\n")
		for _, o := range others {
			fmt.Fprintf(&section, "    %s\n", o)
		}
	}
	section.WriteString("only_mutate =\n")
	for _, f := range files {
		fmt.Fprintf(&section, "    %s\n", strings.TrimPrefix(f, "./"))
	}
	selected, err := testsImporting(repo, files)
	if err != nil {
		return err
	}
	if len(selected) > 0 {
		section.WriteString("pytest_add_cli_args_test_selection =\n")
		for _, t := range selected {
			fmt.Fprintf(&section, "    %s\n", t)
		}
	}
	f, err := os.OpenFile(filepath.Join(repo, "setup.cfg"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("cannot open setup.cfg: %w", err)
	}
	if _, err := f.WriteString(section.String()); err != nil {
		f.Close()
		return fmt.Errorf("cannot write setup.cfg: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cannot close setup.cfg: %w", err)
	}
	return nil
}

func hasMutmutConfig(repo string) bool {
	if pyproject, err := os.ReadFile(filepath.Join(repo, "pyproject.toml")); err == nil && strings.Contains(string(pyproject), "[tool.mutmut]") {
		return true
	}
	setupCfg, err := os.ReadFile(filepath.Join(repo, "setup.cfg"))
	return err == nil && strings.Contains(string(setupCfg), "[mutmut]")
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func hasPython(dir string) bool {
	found := false
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".py") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return err == nil && found
}

// testsImporting lists the test files under tests/ and test/ that import one of the changed modules, by
// `import a.b`, `from a.b import …` or `from a import b`.
func testsImporting(repo string, files []string) ([]string, error) {
	var patterns []*regexp.Regexp
	for _, f := range files {
		module := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(f, "./"), ".py"), "/", ".")
		module = strings.TrimSuffix(module, ".__init__")
		patterns = append(patterns, regexp.MustCompile(fmt.Sprintf(`(?m)^\s*(import|from)\s+%s\b`, regexp.QuoteMeta(module))))
		if i := strings.LastIndex(module, "."); i >= 0 {
			parent, name := module[:i], module[i+1:]
			patterns = append(patterns, regexp.MustCompile(fmt.Sprintf(`(?m)^\s*from\s+%s\s+import\s+[^\n]*\b%s\b`, regexp.QuoteMeta(parent), regexp.QuoteMeta(name))))
		}
	}
	var selected []string
	for _, dir := range []string{"tests", "test"} {
		err := filepath.WalkDir(filepath.Join(repo, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return filepath.SkipDir
				}
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".py") {
				return nil
			}
			body, err := os.ReadFile(p)
			if err != nil {
				return fmt.Errorf("cannot read %s: %w", p, err)
			}
			for _, pattern := range patterns {
				if pattern.Match(body) {
					rel, err := filepath.Rel(repo, p)
					if err != nil {
						return fmt.Errorf("cannot make %s relative: %w", p, err)
					}
					selected = append(selected, filepath.ToSlash(rel))
					break
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("cannot list the tests that import the changed modules: %w", err)
		}
	}
	return selected, nil
}
