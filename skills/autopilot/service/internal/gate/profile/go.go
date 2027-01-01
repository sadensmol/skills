package profile

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"golang.org/x/mod/modfile"
)

// goMutantCap is the most mutants one gate mutates: with --integration each mutant runs the whole suite, so a
// large diff outlasts any time box. A larger diff mutates a sample of its changed files.
const goMutantCap = 30

// goRunnable is a line of a gremlins dry run that names a mutant it would run.
var goRunnable = regexp.MustCompile(`^\s*RUNNABLE\s+\S+\s+at\s+(.+?):\d+:\d+\s*$`)

const (
	gotestsumVersion        = "v1.13.0"
	gocoverCoberturaVersion = "v1.5.0"
	gremlinsVersion         = "v0.6.0"
)

var (
	gotestsum        = fmt.Sprintf("go run gotest.tools/gotestsum@%s", gotestsumVersion)
	gocoverCobertura = fmt.Sprintf("go run github.com/boumenot/gocover-cobertura@%s", gocoverCoberturaVersion)
	gremlins         = fmt.Sprintf("go run github.com/go-gremlins/gremlins/cmd/gremlins@%s", gremlinsVersion)
)

func goProfile() Profile {
	return Profile{
		Language:    LanguageGo,
		SkipMarkers: []*regexp.Regexp{regexp.MustCompile(`\.Skip(f|Now)?\(`)},
		runtime:     []string{"go"},
		probes: []probe{
			{tool: fmt.Sprintf("gotestsum %s", gotestsumVersion), command: fmt.Sprintf("%s --version", gotestsum)},
			{tool: fmt.Sprintf("gocover-cobertura %s", gocoverCoberturaVersion), command: fmt.Sprintf("%s -h", gocoverCobertura)},
		},
		mutationProbes: []probe{
			{tool: fmt.Sprintf("gremlins %s", gremlinsVersion), command: fmt.Sprintf("%s --version", gremlins)},
		},
		// -coverpkg lets tests in another package, such as an integration tests folder, count for the code they run;
		// -count=1 keeps the gate's second run, which looks for flaky tests, from reading the test cache;
		// -timeout=0 leaves the deadline to the gate time box rather than Go's hardcoded 10m default.
		test:          fmt.Sprintf("%s --format testname --junitfile {junit} -- -count=1 -timeout=0 -coverpkg=./... -coverprofile={coverage} ./...", gotestsum),
		count:         fmt.Sprintf("%s --format testname --junitfile {junit} -- -count=1 -timeout=0 ./...", gotestsum),
		rawCoverage:   "cover.out",
		convert:       fmt.Sprintf("%s < {coverage} > {coverage_report}", gocoverCobertura),
		mutateCommand: goMutateCommand,
		mutable: func(path string) bool {
			return strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
		},
		reportPath: func(d Dirs) string { return filepath.Join(d.Out, "gremlins.json") },
		readReport: readGremlins,
		testID: func(_ string, c JUnitCase) string {
			return fmt.Sprintf("%s.%s", c.Classname, c.Name)
		},
		assertion: func(f Failure) bool {
			return !goCrash.MatchString(f.Body)
		},
		// a subtest's panic is written only into its top-level test's output
		parent: func(c JUnitCase) (JUnitCase, bool) {
			i := strings.LastIndex(c.Name, "/")
			if i <= 0 {
				return JUnitCase{}, false
			}
			return JUnitCase{Classname: c.Classname, Name: c.Name[:i]}, true
		},
	}
}

// goCrash is the output of a test that panicked or crashed the runtime; t.Error and testify failures are assertions.
var goCrash = regexp.MustCompile(`(?m)^(panic: |fatal error: )`)

var goTestRoot = regexp.MustCompile(`^(?:Test|Example|Fuzz)[\pL\pN_]*$`)
var goToolchainVersion = regexp.MustCompile(`^go[0-9]+\.[0-9]+(?:\.[0-9]+|(?:rc|beta)[0-9]+)?$`)

func goAssertionBatches(ctx context.Context, d Dirs, selection []AssertionCase) ([]assertionBatch, error) {
	body, err := os.ReadFile(filepath.Join(d.Repo, "go.mod"))
	if err != nil {
		return nil, fmt.Errorf("cannot read the module for assertion tests: %w", err)
	}
	module := modfile.ModulePath(body)
	if module == "" {
		return nil, fmt.Errorf("cannot scope assertion tests without a Go module path")
	}
	patterns := map[string][]string{}
	rootsByPackage := map[string]map[string]string{}
	var packages []string
	for _, ref := range selection {
		folder := path.Dir(ref.File)
		pkg, class := ".", module
		if folder != "." {
			pkg, class = fmt.Sprintf("./%s", folder), path.Join(module, folder)
		}
		name, ok := strings.CutPrefix(ref.JUnitName, fmt.Sprintf("%s.", class))
		segments := strings.Split(name, "/")
		if !ok || !goTestRoot.MatchString(segments[0]) || strings.Contains(pkg, "...") {
			return nil, fmt.Errorf("cannot map Go identity %q to package %q of %q", ref.JUnitName, class, ref.File)
		}
		root := segments[0]
		for i, segment := range segments {
			if segment == "" {
				return nil, fmt.Errorf("empty Go test path segment in %q", ref.JUnitName)
			}
			segments[i] = fmt.Sprintf("^%s$", regexp.QuoteMeta(segment))
		}
		if _, ok := patterns[pkg]; !ok {
			packages = append(packages, pkg)
			rootsByPackage[pkg] = map[string]string{}
		}
		if prior, ok := rootsByPackage[pkg][root]; ok && prior != ref.File {
			return nil, fmt.Errorf("Go test root %s refers to both %q and %q", root, prior, ref.File)
		}
		rootsByPackage[pkg][root] = ref.File
		patterns[pkg] = append(patterns[pkg], strings.Join(segments, "/"))
	}
	active, toolchain, err := goActiveAssertionFiles(ctx, d, packages)
	if err != nil {
		return nil, err
	}
	batches := make([]assertionBatch, 0, len(packages))
	for _, pkg := range packages {
		if err := verifyGoAssertionRoots(d.Repo, pkg, rootsByPackage[pkg], active[path.Join(module, pkg)]); err != nil {
			return nil, err
		}
		batches = append(batches, assertionBatch{
			args: []string{"-run", strings.Join(patterns[pkg], "|"), pkg}, goToolchain: toolchain,
		})
	}
	return batches, nil
}

func goActiveAssertionFiles(ctx context.Context, d Dirs, packages []string) (map[string][]string, string, error) {
	args := make([]string, len(packages))
	for i, pkg := range packages {
		args[i] = quote(pkg)
	}
	logPath := filepath.Join(d.Out, "go-assertion-files.log")
	command := fmt.Sprintf(`flags=$(go env GOFLAGS) || exit
case "$flags" in *-overlay*) echo "Cannot verify owned Go test sources with an overlay"; exit 2;; esac
toolchain=$(go env GOVERSION) || exit
printf '%%s\n' "$toolchain"
GOTOOLCHAIN="$toolchain" go list -e -json=ImportPath,TestGoFiles,XTestGoFiles %s`, strings.Join(args, " "))
	code, err := execute(ctx, d.Repo, logPath, command)
	if err != nil || code != 0 {
		return nil, "", &CouldNotRunError{Step: "discover active Go assertion files", Log: logPath, ExitCode: code, Err: err}
	}
	body, err := os.ReadFile(logPath)
	if err != nil {
		return nil, "", fmt.Errorf("cannot read Go assertion discovery: %w", err)
	}
	toolchain, data, hasVersion := bytes.Cut(body, []byte("\n"))
	if !hasVersion || !goToolchainVersion.Match(toolchain) {
		return nil, "", fmt.Errorf("Go assertion discovery did not identify a supported native toolchain; see %s", logPath)
	}
	byPackage := map[string][]string{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	for {
		var pkg struct {
			ImportPath   string
			TestGoFiles  []string
			XTestGoFiles []string
		}
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, "", fmt.Errorf("cannot decode Go assertion discovery: %w", err)
		}
		byPackage[pkg.ImportPath] = append(pkg.TestGoFiles, pkg.XTestGoFiles...)
	}
	return byPackage, string(toolchain), nil
}

func verifyGoAssertionRoots(repo, pkg string, roots map[string]string, files []string) error {
	found := map[string]string{}
	for _, name := range files {
		if path.Base(name) != name || !strings.HasSuffix(name, "_test.go") {
			return fmt.Errorf("unexpected active Go test file %q in %s", name, pkg)
		}
		file := path.Join(pkg, name)
		source, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repo, file), nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("cannot inspect Go test roots in %q: %w", file, err)
		}
		for _, decl := range source.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			root := fn.Name.Name
			owner, wanted := roots[root]
			if !wanted {
				continue
			}
			if found[root] != "" || file != owner {
				return fmt.Errorf("cannot scope Go test root %s: found in %q, expected uniquely in %q", root, file, owner)
			}
			found[root] = file
		}
	}
	for root, owner := range roots {
		if found[root] == "" {
			return fmt.Errorf("Go test root %s is missing from %q", root, owner)
		}
	}
	return nil
}

// gitRelativeBin writes a git wrapper that turns diff.relative on, into a folder under out, and returns the folder.
// The wrapper runs git by its full path: go run puts folders in front of it on PATH, and a lookup would find the
// wrapper again, without end.
func gitRelativeBin(out string) (string, error) {
	dir := filepath.Join(out, "git-relative")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create %s: %w", dir, err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("cannot find git: %w", err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %s -c diff.relative=true \"$@\"\n", quote(git))
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		return "", fmt.Errorf("cannot write the git wrapper: %w", err)
	}
	return dir, nil
}

// goMutateCommand limits gremlins to files: it takes no file list, so every
// other Go source file of the module is excluded by an exact-path pattern.
func goMutateCommand(ctx context.Context, d Dirs, files []string) (string, error) {
	keep := map[string]bool{}
	for _, f := range files {
		keep[f] = true
	}
	var cmd strings.Builder
	// --integration runs the whole suite per mutant, so tests in another package can kill it. GOFLAGS=-count=1
	// keeps the baseline run out of the test cache: gremlins sets each mutant's time limit from it, and a cached
	// baseline makes every mutant time out
	cmd.WriteString("GOFLAGS=-count=1 ")
	diff := ""
	if d.Base != "" {
		// --diff mutates only the changed lines: a whole file of mutants, each running the whole suite, outlasts any
		// time box. gremlins matches the paths of `git diff` against the module folder, so diff.relative makes git
		// print them from there when the module is a subfolder of the repo. Only git gets it, through a wrapper on
		// PATH: in the environment every test that gremlins runs inherits it, and a test of git paths fails.
		bin, err := gitRelativeBin(d.Out)
		if err != nil {
			return "", &CouldNotRunError{Step: "mutation", Log: filepath.Join(d.Out, "mutation.log"), Err: err}
		}
		cmd.WriteString("PATH=" + quote(bin) + `:"$PATH" `)
		diff = " --diff " + quote(d.Base)
	}
	if d.Base != "" {
		sample, err := goSample(ctx, d, cmd.String()+fmt.Sprintf("%s unleash --dry-run --integration --coverpkg ./...%s", gremlins, diff), files)
		if err != nil {
			return "", err
		}
		keep = sample
	}
	cmd.WriteString(fmt.Sprintf("%s unleash --silent --integration --coverpkg ./...%s --output %s", gremlins, diff, quote(filepath.Join(d.Out, "gremlins.json"))))
	err := filepath.WalkDir(d.Repo, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			name := e.Name()
			if path != d.Repo && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(d.Repo, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") && !keep[rel] {
			cmd.WriteString(fmt.Sprintf(" -E %s", quote(fmt.Sprintf("^%s$", regexp.QuoteMeta(rel)))))
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("cannot list Go files in %s: %w", d.Repo, err)
	}
	cmd.WriteString(" .")
	return cmd.String(), nil
}

// goSample counts the runnable mutants of each changed file with a gremlins dry run. When they are more than
// goMutantCap, it keeps a sample of the files whose mutants fit the cap; the order comes from the file names and the
// base, so a gate at the same change samples the same files. With no file that fits, it keeps the smallest one.
func goSample(ctx context.Context, d Dirs, dryRun string, files []string) (map[string]bool, error) {
	logPath := filepath.Join(d.Out, "mutation-dry-run.log")
	if _, err := execute(ctx, d.Repo, logPath, dryRun); err != nil {
		return nil, &CouldNotRunError{Step: "mutation dry run", Log: logPath, Err: err}
	}
	counts, err := goRunnableCounts(logPath)
	if err != nil {
		return nil, &CouldNotRunError{Step: "mutation dry run", Log: logPath, Err: err}
	}
	keep := map[string]bool{}
	total := 0
	for _, f := range files {
		keep[f] = true
		total += counts[f]
	}
	if total <= goMutantCap {
		return keep, nil
	}
	order := slices.Clone(files)
	rank := func(f string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(d.Base+"\x00"+f))) }
	slices.SortFunc(order, func(a, b string) int { return strings.Compare(rank(a), rank(b)) })
	sample := map[string]bool{}
	sum := 0
	for _, f := range order {
		if counts[f] > 0 && sum+counts[f] <= goMutantCap {
			sample[f] = true
			sum += counts[f]
		}
	}
	if len(sample) == 0 {
		smallest := ""
		for _, f := range order {
			if counts[f] > 0 && (smallest == "" || counts[f] < counts[smallest]) {
				smallest = f
			}
		}
		sample[smallest] = true
		sum = counts[smallest]
	}
	log.Info().Ctx(ctx).Msgf("mutation samples %d of %d mutants in %s: %d of %d changed files", sum, total, d.Repo, len(sample), len(files))
	return sample, nil
}

func goRunnableCounts(logPath string) (map[string]int, error) {
	f, err := os.Open(logPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	counts := map[string]int{}
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		if m := goRunnable.FindStringSubmatch(lines.Text()); m != nil {
			counts[filepath.ToSlash(m[1])]++
		}
	}
	return counts, lines.Err()
}

func readGremlins(path string) (Mutation, error) {
	var report struct {
		Files []struct {
			Mutations []struct {
				Status string `json:"status"`
			} `json:"mutations"`
		} `json:"files"`
	}
	if err := readJSONReport(path, &report); err != nil {
		return Mutation{}, err
	}
	var m Mutation
	for _, f := range report.Files {
		for _, mu := range f.Mutations {
			switch mu.Status {
			case "KILLED":
				m.Killed++
			case "LIVED":
				m.Survived++
			case "TIMED OUT":
				m.TimedOut++
			case "NOT COVERED":
				m.NoCoverage++
			case "NOT VIABLE":
				m.Invalid++
			default:
				m.Ignored++
			}
		}
	}
	return m, nil
}
