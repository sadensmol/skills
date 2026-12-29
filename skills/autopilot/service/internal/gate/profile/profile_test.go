package profile_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/gate/profile"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

func repoWith(t *testing.T, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range files {
		body := ""
		if f == "package.json" {
			body = "{}"
		}
		writeFile(t, filepath.Join(dir, f), body)
	}
	return dir
}

// fakePath puts only the named fake tools on PATH; each one runs script.
func fakePath(t *testing.T, tools map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, script := range tools {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("#!/bin/sh\n%s\n", script)), 0o755))
	}
	t.Setenv("PATH", dir)
	return dir
}

// fakePathWithSystem is fakePath plus the system folders, for commands that need coreutils.
func fakePathWithSystem(t *testing.T, tools map[string]string) {
	t.Helper()
	dir := fakePath(t, tools)
	t.Setenv("PATH", fmt.Sprintf("%s:/bin:/usr/bin", dir))
}

func dirs(t *testing.T, repo string) profile.Dirs {
	return profile.Dirs{Repo: repo, Out: t.TempDir()}
}

func TestDetect(t *testing.T) {
	tests := map[string]struct {
		files []string
		want  profile.Language
	}{
		"go.mod":               {files: []string{"go.mod"}, want: profile.LanguageGo},
		"pyproject.toml":       {files: []string{"pyproject.toml"}, want: profile.LanguagePython},
		"setup.py":             {files: []string{"setup.py"}, want: profile.LanguagePython},
		"requirements-dev.txt": {files: []string{"requirements-dev.txt"}, want: profile.LanguagePython},
		"package.json":         {files: []string{"package.json"}, want: profile.LanguageNode},
		"go.mod beats package": {files: []string{"package.json", "go.mod"}, want: profile.LanguageGo},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p, err := profile.Detect(repoWith(t, tc.files...), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, p.Language)
			assert.Equal(t, profile.DefaultFloors, p.Floors)
		})
	}
}

func TestDetect_NoMarker(t *testing.T) {
	_, err := profile.Detect(repoWith(t, "README.md", "src/main.rs"), nil)
	require.ErrorIs(t, err, profile.ErrNoProfile)
}

func TestValidateGoProject(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("unimported package invalid=%t", broken), func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			writeFile(t, filepath.Join(repo, "go.mod"), "module example.test/model\n\ngo 1.27\n")
			writeFile(t, filepath.Join(repo, "model.go"), "package model\n\nvar Value int = 12\n")
			if broken {
				writeFile(t, filepath.Join(repo, "other/model.go"), "package other\n\nvar Value int = \"invalid\"\n")
			}
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			err = p.Validate(ctx, dirs(t, repo))

			if broken {
				require.ErrorIs(t, err, profile.ErrCouldNotRun)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// a merge re-proof of a Python repo refused: no baseline compiler for python
func TestValidatePythonProjectImportsEveryTestWithoutTouchingTheTree(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("collection fails=%t", broken), func(t *testing.T) {
			repo := repoWith(t, "pyproject.toml")
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)
			exit := 0
			if broken {
				exit = 2
			}
			fakePathWithSystem(t, map[string]string{
				"uv": fmt.Sprintf("printf '%%s %%s\\n' \"$PYTHONDONTWRITEBYTECODE\" \"$*\"; exit %d", exit),
			})
			d := dirs(t, repo)

			err = p.Validate(context.Background(), d)

			if broken {
				require.ErrorIs(t, err, profile.ErrCouldNotRun)
			} else {
				require.NoError(t, err)
			}
			body, readErr := os.ReadFile(filepath.Join(d.Out, "compile.log"))
			require.NoError(t, readErr)
			assert.Equal(t, "1 run --with pytest==9.2.0 --with pytest-xdist==3.8.0 pytest --collect-only -q -p no:cacheprovider\n", string(body))
		})
	}
}

func TestValidateTypeScriptProjectUsesNativeCompiler(t *testing.T) {
	for _, failure := range []string{"", "missing configuration", "compiler fails"} {
		t.Run(failure, func(t *testing.T) {
			repo := repoWith(t, "package.json")
			if failure != "missing configuration" {
				writeFile(t, filepath.Join(repo, "tsconfig.json"), `{"include":["src"]}`)
			}
			p, err := profile.Detect(repo, map[string]string{"test": "false"})
			require.NoError(t, err)
			exit := 0
			if failure == "compiler fails" {
				exit = 2
			}
			fakePathWithSystem(t, map[string]string{
				"npm": `printf '%s\n' "$*"`,
				"npx": fmt.Sprintf("printf '%%s\\n' \"$*\"; exit %d", exit),
			})
			d := dirs(t, repo)

			err = p.Validate(context.Background(), d)

			if failure != "" {
				require.ErrorIs(t, err, profile.ErrCouldNotRun)
			} else {
				require.NoError(t, err)
			}
			if failure == "missing configuration" {
				assert.NoFileExists(t, filepath.Join(d.Out, "compile.log"))
				return
			}
			body, readErr := os.ReadFile(filepath.Join(d.Out, "compile.log"))
			require.NoError(t, readErr)
			assert.Equal(t, "--no-install tsc --noEmit --incremental false\n", string(body))
		})
	}
}

func TestUsable(t *testing.T) {
	tests := map[string]struct {
		marker  string
		onPath  []string
		missing string
	}{
		"go ready":           {marker: "go.mod", onPath: []string{"go", "uvx"}},
		"go without go":      {marker: "go.mod", onPath: []string{"uvx"}, missing: "go"},
		"go without uvx":     {marker: "go.mod", onPath: []string{"go"}, missing: "uvx"},
		"python ready":       {marker: "pyproject.toml", onPath: []string{"uv", "uvx"}},
		"python without uv":  {marker: "pyproject.toml", onPath: []string{"uvx", "python3"}, missing: "uv"},
		"node ready":         {marker: "package.json", onPath: []string{"node", "npm", "npx", "uvx"}},
		"node without npx":   {marker: "package.json", onPath: []string{"node", "npm", "uvx"}, missing: "npx"},
		"node without node":  {marker: "package.json", onPath: []string{"npm", "npx", "uvx"}, missing: "node"},
		"python without uvx": {marker: "requirements.txt", onPath: []string{"uv"}, missing: "uvx"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tools := map[string]string{}
			for _, bin := range tc.onPath {
				tools[bin] = "exit 0"
			}
			fakePath(t, tools)
			_, err := profile.Usable(repoWith(t, tc.marker), nil)
			if tc.missing == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, profile.ErrNoProfile)
			assert.Contains(t, err.Error(), fmt.Sprintf("%q", tc.missing))
		})
	}
}

func TestUsable_NoMarker(t *testing.T) {
	fakePath(t, map[string]string{"go": "exit 0", "uvx": "exit 0"})
	_, err := profile.Usable(repoWith(t, "Makefile"), nil)
	require.ErrorIs(t, err, profile.ErrNoProfile)
}

func TestUsable_DoesNotRunTools(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	fakePath(t, map[string]string{
		"go":  fmt.Sprintf("touch %s; exit 1", marker),
		"uvx": fmt.Sprintf("touch %s; exit 1", marker),
	})
	_, err := profile.Usable(repoWith(t, "go.mod"), nil)
	require.NoError(t, err)
	assert.NoFileExists(t, marker)
}

func TestTestDir(t *testing.T) {
	tests := map[string]struct {
		overrides map[string]string
		want      string
		wantErr   string
	}{
		"no override is the repo":   {want: "/r"},
		"a subfolder":               {overrides: map[string]string{"dir": "svc/api"}, want: "/r/svc/api"},
		"a subfolder in other form": {overrides: map[string]string{"dir": "./svc/../api/"}, want: "/r/api"},
		"outside the repo":          {overrides: map[string]string{"dir": "svc/../../x"}, wantErr: `profile override dir is "svc/../../x", want a subfolder of the repo`},
		"absolute":                  {overrides: map[string]string{"dir": "/r/svc"}, wantErr: "want a subfolder of the repo"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := profile.TestDir("/r", tc.overrides)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestUsable_FindsTheMarkerInTheTestDir(t *testing.T) {
	fakePath(t, map[string]string{"go": "exit 0", "uvx": "exit 0"})
	repo := repoWith(t, "README.md", "svc/go.mod")

	p, err := profile.Usable(repo, map[string]string{"dir": "svc"})

	require.NoError(t, err)
	assert.Equal(t, profile.LanguageGo, p.Language)
}

func TestUsable_NoMarkerInTheTestDir(t *testing.T) {
	fakePath(t, map[string]string{"go": "exit 0", "uvx": "exit 0"})
	repo := repoWith(t, "go.mod", "docs/README.md")

	_, err := profile.Usable(repo, map[string]string{"dir": "docs"})

	require.ErrorIs(t, err, profile.ErrNoProfile)
	assert.Contains(t, err.Error(), filepath.Join(repo, "docs"))
}

func TestDetect_Overrides(t *testing.T) {
	p, err := profile.Detect(repoWith(t, "go.mod"), map[string]string{
		"diff_coverage_min":        "90",
		"mutation_min":             "72.5",
		"mutation_timeout_minutes": "5",
	})
	require.NoError(t, err)
	assert.Equal(t, profile.Floors{DiffCoverageMin: 80, MutationMin: 72.5, MutationTimeout: 5 * time.Minute}, p.Floors)
}

func TestDetect_BadOverride(t *testing.T) {
	tests := map[string]map[string]string{
		"unknown key":            {"lint": "make lint"},
		"floor not a number":     {"diff_coverage_min": "high"},
		"floor over 100":         {"mutation_min": "101"},
		"floor below 0":          {"diff_coverage_min": "-1"},
		"floor NaN":              {"mutation_min": "NaN"},
		"floor Inf":              {"diff_coverage_min": "+Inf"},
		"timeout zero":           {"mutation_timeout_minutes": "0"},
		"timeout not integer":    {"mutation_timeout_minutes": "1.5"},
		"empty test command":     {"test": " "},
		"empty mutation command": {"mutation": ""},
		"dir outside the repo":   {"dir": "../other"},
		"dir absolute":           {"dir": "/srv/app"},
		"dir empty":              {"dir": " "},
		"dir is the repo":        {"dir": "./"},
	}
	for name, overrides := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := profile.Detect(repoWith(t, "go.mod"), overrides)
			require.Error(t, err)
			assert.NotErrorIs(t, err, profile.ErrNoProfile)
			for key := range overrides {
				assert.Contains(t, err.Error(), key)
			}
		})
	}
}

func TestTests_OverrideReplacesCommand(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	p, err := profile.Detect(repo, map[string]string{
		"test": "printf '<testsuites/>' > {junit}; printf 'cov' > {coverage}",
	})
	require.NoError(t, err)
	fakePath(t, nil)

	run, err := p.Tests(context.Background(), dirs(t, repo))

	require.NoError(t, err)
	assert.Equal(t, 0, run.ExitCode)
	junit, err := os.ReadFile(run.JUnit)
	require.NoError(t, err)
	assert.Equal(t, "<testsuites/>", string(junit))
	cov, err := os.ReadFile(run.Coverage)
	require.NoError(t, err)
	assert.Equal(t, "cov", string(cov))
}

func TestTests_FailingTestsKeepTheirReport(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	p, err := profile.Detect(repo, map[string]string{
		"test": "printf '<testsuites/>' > {junit}; exit 1",
	})
	require.NoError(t, err)
	fakePath(t, nil)

	run, err := p.Tests(context.Background(), dirs(t, repo))

	require.NoError(t, err)
	assert.Equal(t, 1, run.ExitCode)
	assert.FileExists(t, run.JUnit)
}

func TestTests_NoJUnitMeansCouldNotRun(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	p, err := profile.Detect(repo, map[string]string{"test": "exit 2"})
	require.NoError(t, err)
	fakePath(t, nil)

	_, err = p.Tests(context.Background(), dirs(t, repo))

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
}

func TestTests_NodeRunnerFromPackage(t *testing.T) {
	tests := map[string]struct {
		pkg  string
		want string
	}{
		"vitest":    {pkg: `{"devDependencies":{"vitest":"5.1.0"}}`, want: "vitest run"},
		"node test": {pkg: `{"scripts":{"test":"node --test"}}`, want: "node --test"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			writeFile(t, filepath.Join(repo, "package.json"), tc.pkg)
			args := filepath.Join(t.TempDir(), "args")
			fakePath(t, map[string]string{
				"npx": fmt.Sprintf(`echo "$@" >> %s; for a in "$@"; do case "$a" in --test-reporter-destination=*) printf x > "${a#*=}";; --outputFile.junit=*) printf x > "${a#*=}";; esac; done`, args),
				"npm": "exit 0",
			})
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)

			_, err = p.Tests(context.Background(), dirs(t, repo))

			require.NoError(t, err)
			got, err := os.ReadFile(args)
			require.NoError(t, err)
			assert.Contains(t, string(got), tc.want)
		})
	}
}

func TestCountTests_VitestRunsWithoutCoverage(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "package.json"), `{"devDependencies":{"vitest":"5.1.0"}}`)
	args := filepath.Join(t.TempDir(), "args")
	fakePath(t, map[string]string{
		"npx": fmt.Sprintf(`echo "$@" >> %s; for a in "$@"; do case "$a" in --outputFile.junit=*) printf x > "${a#*=}";; esac; done`, args),
		"npm": "exit 0",
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	run, err := p.CountTests(context.Background(), dirs(t, repo))

	require.NoError(t, err)
	got, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Contains(t, string(got), "--outputFile.junit=")
	// the merge base may not have the coverage provider yet
	assert.NotContains(t, string(got), "coverage")
	assert.Empty(t, run.Coverage)
}

// fails when the observer changes an unauthorized native count command or its failing result.
func TestCountTests_ObserverDefaultPreservesNativeCommand(t *testing.T) {
	for _, output := range []string{"ordinary output", "native output without authorization"} {
		t.Run(output, func(t *testing.T) {
			repo := repoWith(t, "package.json")
			writeFile(t, filepath.Join(repo, "package.json"), `{"devDependencies":{"vitest":"5.1.2"}}`)
			fakePath(t, map[string]string{
				"npm": `printf '%s\n' "$@"`,
				"npx": `printf '%s\n' "$@"; for arg in "$@"; do case "$arg" in --outputFile.junit=*) printf '<testsuites tests="1" failures="1"><testsuite><testcase name="deliberate"><failure type="AssertionError"/></testcase></testsuite></testsuites>' > "${arg#*=}";; esac; done; exit 1`,
			})
			d := dirs(t, repo)
			if output == "native output without authorization" {
				d.Out = filepath.Join(t.TempDir(), ".autopilot-runs", "RUN-1", "run", "gate", "widget", "head-again")
			}
			require.NoError(t, os.MkdirAll(d.Out, 0o700))
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)

			run, err := p.CountTests(t.Context(), d)

			require.NoError(t, err)
			require.Equal(t, 1, run.ExitCode)
			require.Empty(t, run.Coverage)
			body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("--no-install\nvitest\nrun\n--reporter=default\n--reporter=junit\n--outputFile.junit=%s\n", run.JUnit), string(body))
			setup, err := os.ReadFile(filepath.Join(d.Out, "setup.log"))
			require.NoError(t, err)
			require.Equal(t, "install\n--no-package-lock\n--no-audit\n--no-fund\n", string(setup))
		})
	}
}

func TestPythonTestsUseParallelWorkersAndCountWithoutCoverage(t *testing.T) {
	for _, count := range []bool{false, true} {
		t.Run(fmt.Sprintf("count=%t", count), func(t *testing.T) {
			repo := repoWith(t, "pyproject.toml")
			fakePath(t, map[string]string{"uv": `printf '%s\n' "$*"; for a in "$@"; do case "$a" in --junitxml=*) printf '<testsuites/>' > "${a#*=}";; esac; done`})
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)
			d := dirs(t, repo)
			if count {
				_, err = p.CountTests(context.Background(), d)
			} else {
				_, err = p.Tests(context.Background(), d)
			}
			require.NoError(t, err)
			body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
			require.NoError(t, err)
			assert.Contains(t, string(body), "--with pytest-xdist==3.8.0")
			assert.Contains(t, string(body), "pytest -n 4")
			if count {
				assert.NotContains(t, string(body), "--cov")
				assert.NotContains(t, string(body), "pytest-cov")
			} else {
				assert.Contains(t, string(body), "--cov=.")
				assert.Contains(t, string(body), "--cov-report=xml:")
			}
		})
	}
}

func TestPythonStabilityRepeatsCriterionFilesWithoutCoverage(t *testing.T) {
	for _, selection := range []string{"criterion files", "empty", "helper only", "missing", "custom command"} {
		t.Run(selection, func(t *testing.T) {
			repo := repoWith(t, "pyproject.toml", "tests/test_quote's case.py", "tests/conftest.py")
			fakePath(t, map[string]string{"uv": `printf '%s\n' "$@"; for a in "$@"; do case "$a" in --junitxml=*) printf '<testsuites/>' > "${a#*=}";; esac; done`})
			var overrides map[string]string
			if selection == "custom command" {
				overrides = map[string]string{"test": "printf 'custom suite'; printf '<testsuites/>' > {junit}"}
			}
			p, err := profile.Detect(repo, overrides)
			require.NoError(t, err)
			files := []string{"tests/test_quote's case.py", "tests/conftest.py", "tests/test_quote's case.py"}
			switch selection {
			case "empty":
				files = nil
			case "helper only":
				files = []string{"tests/conftest.py"}
			case "missing":
				files = []string{"tests/missing.py"}
			}
			d := dirs(t, repo)

			run, err := p.StabilityTests(context.Background(), d, files)

			require.NoError(t, err)
			body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
			require.NoError(t, err)
			assert.Empty(t, run.Coverage)
			assert.NotContains(t, string(body), "--cov")
			if selection == "criterion files" {
				assert.Equal(t, 1, strings.Count(string(body), "./tests/test_quote's case.py\n"))
				assert.NotContains(t, string(body), "conftest.py")
			} else if selection == "custom command" {
				assert.Equal(t, "custom suite", string(body))
			} else {
				assert.NotContains(t, string(body), "./tests/")
				assert.Contains(t, string(body), "pytest\n-n\n4\n")
			}
		})
	}
}

func TestCountTests_ATestOverrideCountsWithTheOwnersCommand(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "package.json"), `{"devDependencies":{"vitest":"5.1.0"}}`)
	junitArgs := filepath.Join(t.TempDir(), "args")
	fakePath(t, map[string]string{"npm": "exit 0", "sh": "exit 0"})
	p, err := profile.Detect(repo, map[string]string{"test": fmt.Sprintf("echo own > %s; printf x > {junit}", junitArgs)})
	require.NoError(t, err)

	_, err = p.CountTests(context.Background(), dirs(t, repo))

	require.NoError(t, err)
	got, err := os.ReadFile(junitArgs)
	require.NoError(t, err)
	assert.Equal(t, "own\n", string(got))
}

func TestProbe(t *testing.T) {
	fakePath(t, map[string]string{"go": "exit 0", "uvx": "exit 0"})
	p, err := profile.Detect(repoWith(t, "go.mod"), nil)
	require.NoError(t, err)

	require.NoError(t, p.Probe(context.Background(), dirs(t, t.TempDir())))
}

func TestProbe_FailingToolMeansCouldNotRun(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fakePath(t, map[string]string{
		"go":  `case "$*" in *gotestsum*) echo "download failed" >&2; exit 1;; esac`,
		"uvx": "exit 0",
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	err = p.Probe(context.Background(), dirs(t, repo))

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
	assert.Contains(t, err.Error(), "gotestsum")
}

func TestMutation_ProbesOnlyInsideMutationNotInProbe(t *testing.T) {
	repo := repoWith(t, "go.mod", "calc.go")
	fakePath(t, map[string]string{
		"go":  `case "$*" in *gremlins*) echo "missing gremlins" >&2; exit 1;; esac`,
		"uvx": "exit 0",
	})
	p, err := profile.Detect(repo, map[string]string{"critical_modules": "*"})
	require.NoError(t, err)

	// Probe succeeds even when critical_modules is configured and gremlins is missing.
	require.NoError(t, p.Probe(context.Background(), dirs(t, repo)))

	// Mutation probes gremlins lazily and returns ErrCouldNotRun (which mutationCheck turns into non-blocking diagnostic).
	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go"})
	require.ErrorIs(t, err, profile.ErrCouldNotRun)
	assert.Contains(t, err.Error(), "gremlins")
}

func TestNode_StabilityTestsStandardPathsAndFallback(t *testing.T) {
	const fakeNodeScript = `printf '%s\n' "$@"
for a in "$@"; do
	case "$a" in --test-reporter-destination=*.xml) printf '<testsuites/>' > "${a#*=}";; esac
done`

	t.Run("includes standard node --test file conventions", func(t *testing.T) {
		files := []string{"src/a.test.js", "test/b.js", "tests/c.mjs", "src/__tests__/d.cjs", "test-e.js", "src/f_test.js", "src/g-test.js"}
		repo := repoWith(t, append([]string{"package.json"}, files...)...)
		fakePath(t, map[string]string{"npm": "exit 0", "node": fakeNodeScript})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)
		d := dirs(t, repo)

		_, err = p.StabilityTests(context.Background(), d, files)
		require.NoError(t, err)
		body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
		require.NoError(t, err)
		for _, f := range files {
			assert.Contains(t, string(body), f+"\n")
		}
	})

	t.Run("unrecognized file mixed with test file falls back to full suite", func(t *testing.T) {
		repo := repoWith(t, "package.json", "src/a.test.js", "src/custom_runner.js")
		fakePath(t, map[string]string{"npm": "exit 0", "node": fakeNodeScript})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)
		d := dirs(t, repo)

		_, err = p.StabilityTests(context.Background(), d, []string{"src/a.test.js", "src/custom_runner.js"})
		require.NoError(t, err)
		body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
		require.NoError(t, err)
		assert.NotContains(t, string(body), "src/a.test.js\n")
		assert.NotContains(t, string(body), "src/custom_runner.js\n")
	})
}

func TestDiffCoverage(t *testing.T) {
	tests := map[string]struct {
		report string
		want   profile.DiffCoverage
	}{
		"measured": {
			report: `{"total_num_lines": 4, "total_num_violations": 1, "total_percent_covered": 75, "src_stats": {"calc.go": {"covered_lines": [1, 2, 3], "violation_lines": [4]}}}`,
			want:   profile.DiffCoverage{Status: profile.StatusMeasured, Lines: 4, Missing: 1, Percent: 75},
		},
		"no changed lines": {
			report: `{"total_num_lines": 0, "total_num_violations": 0, "total_percent_covered": 100, "src_stats": {}}`,
			want:   profile.DiffCoverage{Status: profile.StatusNotApplicable},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repo := repoWith(t, "go.mod")
			args := filepath.Join(t.TempDir(), "args")
			fakePath(t, map[string]string{
				"uvx": fmt.Sprintf(`echo "$@" > %s; for a in "$@"; do case "$a" in json:*) printf '%%s' '%s' > "${a#json:}";; esac; done`, args, tc.report),
			})
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)

			got, err := p.DiffCoverage(context.Background(), dirs(t, repo), "/cov/coverage.xml", "origin/main")

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			call, err := os.ReadFile(args)
			require.NoError(t, err)
			assert.Contains(t, string(call), "/cov/coverage.xml --compare-branch=origin/main")
		})
	}
}

func TestDiffCoverage_ReadsTheGitPathsFromTheRepoRoot(t *testing.T) {
	repo := repoWith(t, "package.json")
	args := filepath.Join(t.TempDir(), "args")
	fakePath(t, map[string]string{
		"uvx": fmt.Sprintf(`echo "git:$GIT_CONFIG_KEY_0=$GIT_CONFIG_VALUE_0" > %s; for a in "$@"; do case "$a" in json:*) printf '%%s' '{"src_stats": {}}' > "${a#json:}";; esac; done`, args),
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.DiffCoverage(context.Background(), dirs(t, repo), "/cov/lcov.info", "origin/main")

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	// diff-cover maps root paths to the test folder itself; relative paths match no file of the report
	assert.NotContains(t, string(call), "diff.relative")
}

func TestDiffCoverage_ToolFailsMeansCouldNotRun(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fakePath(t, map[string]string{"uvx": "exit 1"})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.DiffCoverage(context.Background(), dirs(t, repo), "/cov/coverage.xml", "origin/main")

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
}

const (
	gremlinsReport = `{"files":[{"file_name":"calc.go","mutations":[
{"status":"KILLED"},{"status":"KILLED"},{"status":"LIVED"},{"status":"TIMED OUT"},
{"status":"NOT COVERED"},{"status":"NOT VIABLE"},{"status":"SKIPPED"}]}]}`
	strykerReport = `{"files":{"src/calc.js":{"mutants":[
{"status":"Killed"},{"status":"Killed"},{"status":"Survived"},{"status":"Timeout"},
{"status":"NoCoverage"},{"status":"CompileError"},{"status":"RuntimeError"},{"status":"Ignored"}]}}}`
	mutmutStats = `{"killed": 2, "survived": 1, "total": 9, "no_tests": 1, "skipped": 1,
"suspicious": 1, "timeout": 1, "check_was_interrupted_by_user": 0, "segfault": 1}`
)

func TestMutation_ReadsReport(t *testing.T) {
	tests := map[string]struct {
		marker  string
		changed string
		report  string
		tools   map[string]string
		want    profile.Mutation
	}{
		"go gremlins": {
			marker: "go.mod", changed: "calc.go", report: gremlinsReport,
			want: profile.Mutation{Status: profile.StatusMeasured, Killed: 2, Survived: 1, TimedOut: 1, NoCoverage: 1, Invalid: 1, Ignored: 1},
		},
		"node stryker": {
			marker: "package.json", changed: "src/calc.js", report: strykerReport,
			tools: map[string]string{"npm": "exit 0"},
			want:  profile.Mutation{Status: profile.StatusMeasured, Killed: 2, Survived: 1, TimedOut: 1, NoCoverage: 1, Invalid: 2, Ignored: 1},
		},
		"python mutmut": {
			marker: "pyproject.toml", changed: "calc/core.py", report: mutmutStats,
			tools: map[string]string{"uv": "exit 0"},
			want:  profile.Mutation{Status: profile.StatusMeasured, Killed: 2, Survived: 1, TimedOut: 1, NoCoverage: 1, Invalid: 2, Ignored: 2},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repo := repoWith(t, tc.marker)
			fixture := filepath.Join(t.TempDir(), "report.json")
			writeFile(t, fixture, tc.report)
			fakePathWithSystem(t, tc.tools)
			p, err := profile.Detect(repo, map[string]string{
				"mutation": fmt.Sprintf("mkdir -p \"$(dirname {report})\" && cp %s {report}", fixture),
			})
			require.NoError(t, err)

			got, err := p.Mutation(context.Background(), dirs(t, repo), []string{tc.changed})

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMutation_GetsOnlyChangedFiles(t *testing.T) {
	repo := repoWith(t, "go.mod")
	writeFile(t, filepath.Join(repo, "calc.go"), "package calc\n")
	writeFile(t, filepath.Join(repo, "other.go"), "package calc\n")
	writeFile(t, filepath.Join(repo, "sub", "deep.go"), "package sub\n")
	args := filepath.Join(t.TempDir(), "args")
	fakePath(t, map[string]string{"go": fmt.Sprintf(`echo "$@" > %s`, args)})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go", "README.md"})

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Contains(t, string(call), `other\.go`)
	assert.Contains(t, string(call), `sub/deep\.go`)
	assert.NotContains(t, string(call), `calc\.go`)
}

func TestMutation_GoMutatesOnlyTheChangedLinesSinceTheBase(t *testing.T) {
	repo := repoWith(t, "go.mod")
	writeFile(t, filepath.Join(repo, "calc.go"), "package calc\n")
	args := filepath.Join(t.TempDir(), "args")
	fakePath(t, map[string]string{
		// go run puts its own folder first on PATH
		"go":  fmt.Sprintf(`PATH=/go-run-bin:"$PATH"; echo "$@ env:$GIT_CONFIG_KEY_0 git:$(git diff & p=$!; (/bin/sleep 3; kill $p) >/dev/null 2>&1 & k=$!; wait $p; kill $k)" > %s`, args),
		"git": `echo "$@"`,
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)
	d := dirs(t, repo)
	d.Base = "abc123"

	_, err = p.Mutation(context.Background(), d, []string{"calc.go"})

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Contains(t, string(call), "--diff abc123")
	// gremlins reads `git diff` paths against the module folder, which can be a subfolder of the repo
	assert.Contains(t, string(call), "git:-c diff.relative=true diff")
	// the tests that gremlins runs must not inherit diff.relative: a test of git paths fails on it
	assert.NotContains(t, string(call), "env:diff.relative")
}

func TestMutation_KeepsChangedFilesGivenInAnyPathForm(t *testing.T) {
	repo := repoWith(t, "go.mod")
	writeFile(t, filepath.Join(repo, "calc.go"), "package calc\n")
	writeFile(t, filepath.Join(repo, "sub", "deep.go"), "package sub\n")
	writeFile(t, filepath.Join(repo, "other.go"), "package calc\n")
	args := filepath.Join(t.TempDir(), "args")
	fakePath(t, map[string]string{"go": fmt.Sprintf(`echo "$@" > %s`, args)})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"./calc.go", filepath.Join(repo, "sub", "deep.go")})

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Contains(t, string(call), `other\.go`)
	assert.NotContains(t, string(call), `calc\.go`)
	assert.NotContains(t, string(call), `deep\.go`)
}

func TestMutation_FileNamedLikeAnOptionStaysAFile(t *testing.T) {
	t.Run("mutmut", func(t *testing.T) {
		repo := repoWith(t, "pyproject.toml")
		args := filepath.Join(t.TempDir(), "args")
		fakePath(t, map[string]string{"uv": fmt.Sprintf(`echo "$@" >> %s`, args)})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)

		_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"-x.py"})

		require.NoError(t, err)
		call, err := os.ReadFile(args)
		require.NoError(t, err)
		assert.Contains(t, string(call), "mutmut run -- -x.x*")
	})
	t.Run("override", func(t *testing.T) {
		repo := repoWith(t, "go.mod")
		out := filepath.Join(t.TempDir(), "files")
		fakePathWithSystem(t, nil)
		p, err := profile.Detect(repo, map[string]string{"mutation": fmt.Sprintf("printf '%%s\\n' {files} > %s", out)})
		require.NoError(t, err)

		_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"-x.go", "calc.go"})

		require.NoError(t, err)
		got, err := os.ReadFile(out)
		require.NoError(t, err)
		assert.Equal(t, "./-x.go\ncalc.go\n", string(got))
	})
}

func TestMutation_NothingMutableIsNotApplicable(t *testing.T) {
	tests := map[string]struct {
		marker  string
		changed []string
	}{
		"go tests and docs":     {marker: "go.mod", changed: []string{"calc_test.go", "README.md"}},
		"python tests and data": {marker: "pyproject.toml", changed: []string{"tests/test_core.py", "data.json"}},
		"node tests and config": {marker: "package.json", changed: []string{"src/calc.test.ts", "tsconfig.json"}},
		"no changed files":      {marker: "go.mod"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repo := repoWith(t, tc.marker)
			fakePath(t, nil)
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)

			got, err := p.Mutation(context.Background(), dirs(t, repo), tc.changed)

			require.NoError(t, err)
			assert.Equal(t, profile.Mutation{Status: profile.StatusNotApplicable}, got)
		})
	}
}

func TestMutation_NoMutantsIsNotApplicable(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fakePath(t, nil)
	p, err := profile.Detect(repo, map[string]string{"mutation": "true"})
	require.NoError(t, err)

	got, err := p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go"})

	require.NoError(t, err)
	assert.Equal(t, profile.Mutation{Status: profile.StatusNotApplicable}, got)
}

func TestMutation_TimeBoxHit(t *testing.T) {
	repo := repoWith(t, "go.mod")
	t.Setenv("PATH", "/bin:/usr/bin")
	p, err := profile.Detect(repo, map[string]string{"mutation": "sleep 30"})
	require.NoError(t, err)
	p.Floors.MutationTimeout = 200 * time.Millisecond

	start := time.Now()
	got, err := p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go"})

	require.NoError(t, err)
	assert.Equal(t, profile.Mutation{Status: profile.StatusTimeBoxHit, TimeBox: 200 * time.Millisecond}, got)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestMutation_ToolFailsMeansCouldNotRun(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fakePath(t, nil)
	p, err := profile.Detect(repo, map[string]string{"mutation": "exit 1"})
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go"})

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
}

func TestMutation_RunsAgainWhenASignalEndedTheTool(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fixture := filepath.Join(t.TempDir(), "report.json")
	writeFile(t, fixture, gremlinsReport)
	first := filepath.Join(t.TempDir(), "first")
	fakePathWithSystem(t, nil)
	p, err := profile.Detect(repo, map[string]string{
		"mutation": fmt.Sprintf("if [ ! -e %[1]s ]; then touch %[1]s; kill -TERM $$; fi; mkdir -p \"$(dirname {report})\" && cp %[2]s {report}", first, fixture),
	})
	require.NoError(t, err)

	got, err := p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go"})

	require.NoError(t, err)
	assert.Equal(t, profile.StatusMeasured, got.Status)
	assert.Equal(t, 2, got.Killed)
}

func TestMutation_ASignalInEveryRunMeansCouldNotRun(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fakePath(t, nil)
	p, err := profile.Detect(repo, map[string]string{"mutation": "kill -TERM $$"})
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"calc.go"})

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
}

func TestTestID(t *testing.T) {
	const repo = "/work/acme-api"
	tests := map[string]struct {
		marker string
		c      profile.JUnitCase
		want   string
	}{
		"go subtest": {
			marker: "go.mod",
			c:      profile.JUnitCase{Classname: "example.com/calc", Name: "TestMax/first"},
			want:   "example.com/calc.TestMax/first",
		},
		"python class method": {
			marker: "pyproject.toml",
			c:      profile.JUnitCase{Classname: "tests.test_core.TestBiggest", Name: "test_first[2-1]"},
			want:   "tests.test_core.TestBiggest.test_first[2-1]",
		},
		"vitest": {
			marker: "package.json",
			c:      profile.JUnitCase{Classname: "test/calc.test.js", Name: "biggest > first"},
			want:   "test/calc.test.js > biggest > first",
		},
		"node test in a suite": {
			marker: "package.json",
			c:      profile.JUnitCase{Classname: "biggest", Name: "first", File: "/work/acme-api/test/calc.test.js"},
			want:   "test/calc.test.js > biggest > first",
		},
		"node test at top level": {
			marker: "package.json",
			c:      profile.JUnitCase{Classname: "test", Name: "add", File: "/work/acme-api/test/calc.test.js"},
			want:   "test/calc.test.js > add",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p, err := profile.Detect(repoWith(t, tc.marker), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, p.TestID(repo, tc.c))
		})
	}
}

func TestSkipMarkers(t *testing.T) {
	tests := map[string]struct {
		marker string
		skip   []string
		keep   []string
	}{
		"go": {
			marker: "go.mod",
			skip:   []string{`	t.Skip("later")`, `t.Skipf("no %s", x)`, `t.SkipNow()`},
			keep:   []string{`skipped := 0`, `t.Run("skip", f)`},
		},
		"python": {
			marker: "pyproject.toml",
			skip: []string{`@pytest.mark.skip(reason="x")`, `@pytest.mark.skipif(True, reason="x")`,
				`@pytest.mark.xfail`, `    pytest.skip("x")`, `@unittest.skip("x")`,
				`pytestmark = pytest.mark.skip(reason="x")`, `pytestmark = [pytest.mark.skipif(True, reason="x")]`,
				`    pytest.param(1, marks=pytest.mark.xfail),`, `@mark.skip`, `np = pytest.importorskip("numpy")`,
				`@skip("x")`},
			keep: []string{`def skip_header(lines):`, `assert skipped == 1`, `@pytest.mark.parametrize("a", [1])`},
		},
		"node": {
			marker: "package.json",
			skip: []string{`it.skip('x', () => {})`, `describe.skip('x', () => {})`, `test.todo('x')`,
				`xit('x', () => {})`, `xdescribe('x', () => {})`, `test('x', { skip: true }, () => {})`, `it.only('x', f)`,
				`it.skipIf(isCI)('x', f)`, `describe.skipIf(isCI)('x', f)`, `test.runIf(isCI)('x', f)`,
				`it.concurrent.skip('x', f)`, `test.sequential.only('x', f)`, `    this.skip();`, `  ctx.skip()`,
				`test.fixme('x', f)`},
			keep: []string{`const skipped = 0`, `it('skips nothing', f)`, `it.concurrent('x', f)`, `const skipIfs = 1`},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p, err := profile.Detect(repoWith(t, tc.marker), nil)
			require.NoError(t, err)
			for _, line := range tc.skip {
				assert.True(t, matchesAny(p, line), line)
			}
			for _, line := range tc.keep {
				assert.False(t, matchesAny(p, line), line)
			}
		})
	}
}

func matchesAny(p profile.Profile, line string) bool {
	for _, re := range p.SkipMarkers {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

// failures of the real tools: gotestsum 1.13.0, pytest 9.2.0, the Node test runner's junit reporter, vitest's junit reporter.
func TestAssertionFailure(t *testing.T) {
	nodeBody := func(cause string) string {
		return fmt.Sprintf("\n[Error [ERR_TEST_FAILURE]: x] {\n  code: 'ERR_TEST_FAILURE',\n  failureType: 'testCodeFailure',\n  cause: %s\n}", cause)
	}
	tests := map[string]struct {
		marker  string
		failure profile.Failure
		want    bool
	}{
		"go t.Errorf":                {"go.mod", profile.Failure{Message: "Failed", Body: "=== RUN   TestAssert\n    x_test.go:5: got 2, want 3\n--- FAIL: TestAssert (0.00s)\n"}, true},
		"go panic":                   {"go.mod", profile.Failure{Message: "Failed", Body: "=== RUN   TestPanic\n--- FAIL: TestPanic (0.00s)\npanic: assignment to entry in nil map [recovered, repanicked]\n\ngoroutine 4 [running]:\n"}, false},
		"python assert":              {"pyproject.toml", profile.Failure{Message: "assert (1 + 1) == 3"}, true},
		"python unittest assertion":  {"pyproject.toml", profile.Failure{Message: "AssertionError: 1 != 2"}, true},
		"python pytest.fail":         {"pyproject.toml", profile.Failure{Message: "Failed: deliberate"}, true},
		"python AttributeError":      {"pyproject.toml", profile.Failure{Message: "AttributeError: module 'os' has no attribute 'nothere'"}, false},
		"python NameError":           {"pyproject.toml", profile.Failure{Message: "NameError: name 'undefined_fn' is not defined"}, false},
		"python TypeError":           {"pyproject.toml", profile.Failure{Message: "TypeError: object of type 'int' has no len()"}, false},
		"python ModuleNotFoundError": {"pyproject.toml", profile.Failure{Message: "ModuleNotFoundError: No module named 'calc_missing'"}, false},
		"python NotImplementedError": {"pyproject.toml", profile.Failure{Message: "NotImplementedError: x"}, false},
		"node assert": {"package.json", profile.Failure{Type: "testCodeFailure", Message: "Expected values to be strictly equal:\n\n2 !== 3",
			Body: nodeBody("AssertionError [ERR_ASSERTION]: Expected values to be strictly equal:")}, true},
		"node not a function": {"package.json", profile.Failure{Type: "testCodeFailure", Message: "mod.add is not a function",
			Body: nodeBody("TypeError [Error]: mod.add is not a function")}, false},
		"node not defined": {"package.json", profile.Failure{Type: "testCodeFailure", Message: "undefinedFn is not defined",
			Body: nodeBody("ReferenceError [Error]: undefinedFn is not defined")}, false},
		"node thrown Error":      {"package.json", profile.Failure{Type: "testCodeFailure", Message: "not implemented", Body: nodeBody("Error: not implemented")}, false},
		"vitest expect":          {"package.json", profile.Failure{Type: "AssertionError", Message: "expected 2 to be 3 // Object.is equality"}, true},
		"vitest TypeError":       {"package.json", profile.Failure{Type: "TypeError", Message: "add is not a function"}, false},
		"vitest expect to throw": {"package.json", profile.Failure{Type: "AssertionError", Message: "expected [Function] to throw error matching TypeError"}, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p, err := profile.Detect(repoWith(t, tc.marker), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, p.AssertionFailure(tc.failure))
		})
	}
}

func TestAssertionFailure_OverrideAddsAPattern(t *testing.T) {
	p, err := profile.Detect(repoWith(t, "package.json"), map[string]string{"assertion_pattern": `^ExpectationFailed\b`})
	require.NoError(t, err)
	assert.True(t, p.AssertionFailure(profile.Failure{Message: "ExpectationFailed: want 3"}))
	assert.True(t, p.AssertionFailure(profile.Failure{Type: "AssertionError", Message: "expected 2 to be 3"}))
	assert.False(t, p.AssertionFailure(profile.Failure{Type: "TypeError", Message: "add is not a function"}))

	_, err = profile.Detect(repoWith(t, "package.json"), map[string]string{"assertion_pattern": `(`})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "assertion_pattern")
}

func TestUnreportedCode(t *testing.T) {
	repo := t.TempDir()
	real, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	tests := map[string]struct {
		marker string
		report string
		files  []string
		want   []string
	}{
		"python cobertura relative to a source folder": {
			marker: "pyproject.toml",
			report: fmt.Sprintf(`<?xml version="1.0" ?><coverage><sources><source>%s/src</source></sources><packages><package><classes><class filename="pkg/calc.py"></class></classes></package></packages></coverage>`, repo),
			files:  []string{"src/pkg/calc.py", "src/pkg/orphan.py", "tests/test_calc.py", "README.md"},
			want:   []string{"src/pkg/orphan.py"},
		},
		"go cobertura from the real path": {
			marker: "go.mod",
			report: fmt.Sprintf(`<coverage><sources><source>%s</source></sources><packages><package><classes><class filename="add.go"></class><class filename="sub/lonely.go"></class></classes></package></packages></coverage>`, real),
			files:  []string{"add.go", "./sub/lonely.go", "sub/new.go", "add_test.go"},
			want:   []string{"sub/new.go"},
		},
		"node lcov": {
			marker: "package.json",
			report: fmt.Sprintf("TN:\nSF:%s/src/a.js\nDA:1,1\nend_of_record\nSF:src/c.ts\nend_of_record\n", real),
			files:  []string{"src/a.js", "src/b.ts", "src/c.ts", "src/a.test.js", "vite.config.ts", "app/vitest.config.mts"},
			want:   []string{"src/b.ts"},
		},
		"everything reported": {
			marker: "go.mod",
			report: `<coverage><packages><package><classes><class filename="add.go"></class></classes></package></packages></coverage>`,
			files:  []string{"add.go"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			writeFile(t, filepath.Join(repo, tc.marker), "{}")
			defer os.Remove(filepath.Join(repo, tc.marker)) //nolint:errcheck // the next case writes its own marker
			p, err := profile.Detect(repo, nil)
			require.NoError(t, err)
			report := filepath.Join(t.TempDir(), "coverage")
			writeFile(t, report, tc.report)

			got, err := p.UnreportedCode(profile.Dirs{Repo: repo, Out: t.TempDir()}, report, tc.files)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestUnreportedCode_UnreadableReportIsAnError(t *testing.T) {
	repo := repoWith(t, "go.mod")
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.UnreportedCode(profile.Dirs{Repo: repo, Out: t.TempDir()}, filepath.Join(t.TempDir(), "missing.xml"), []string{"a.go"})

	require.Error(t, err)
}

// the shape of a real diff-cover 11.0.2 report on a pytest --cov=. run: the change adds pkg/calc.py, 4 of 6
// lines uncovered, and a large test file that diff-cover also measures.
func TestDiffCoverage_LeavesTestFilesOut(t *testing.T) {
	var covered strings.Builder
	for i := 1; i <= 124; i++ {
		if i > 1 {
			covered.WriteString(",")
		}
		fmt.Fprintf(&covered, "%d", i)
	}
	report := fmt.Sprintf(`{"total_num_lines": 130, "total_num_violations": 4, "total_percent_covered": 96, "src_stats": {
		"pkg/calc.py": {"percent_covered": 33.3, "covered_lines": [1, 2], "violation_lines": [3, 4, 5, 6]},
		"tests/test_calc.py": {"percent_covered": 100.0, "covered_lines": [%s], "violation_lines": []}}}`, covered.String())
	repo := repoWith(t, "pyproject.toml")
	fakePath(t, map[string]string{
		"uvx": fmt.Sprintf(`for a in "$@"; do case "$a" in json:*) printf '%%s' '%s' > "${a#json:}";; esac; done`, report),
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	got, err := p.DiffCoverage(context.Background(), dirs(t, repo), "/cov/coverage.xml", "origin/main")

	require.NoError(t, err)
	assert.Equal(t, 6, got.Lines)
	assert.Equal(t, 4, got.Missing)
	assert.InDelta(t, 33.3, got.Percent, 0.1)
}

func TestDiffCoverage_OnlyTestFilesChangedIsNotApplicable(t *testing.T) {
	report := `{"total_num_lines": 3, "total_num_violations": 0, "total_percent_covered": 100, "src_stats": {
		"tests/test_calc.py": {"percent_covered": 100.0, "covered_lines": [1, 2, 3], "violation_lines": []}}}`
	repo := repoWith(t, "pyproject.toml")
	fakePath(t, map[string]string{
		"uvx": fmt.Sprintf(`for a in "$@"; do case "$a" in json:*) printf '%%s' '%s' > "${a#json:}";; esac; done`, report),
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	got, err := p.DiffCoverage(context.Background(), dirs(t, repo), "/cov/coverage.xml", "origin/main")

	require.NoError(t, err)
	assert.Equal(t, profile.StatusNotApplicable, got.Status)
}

func TestDiffCoverage_ReportWithoutFileStatsCouldNotRun(t *testing.T) {
	repo := repoWith(t, "go.mod")
	fakePath(t, map[string]string{
		"uvx": `for a in "$@"; do case "$a" in json:*) printf '%s' '{"total_num_lines": 4}' > "${a#json:}";; esac; done`,
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.DiffCoverage(context.Background(), dirs(t, repo), "/cov/coverage.xml", "origin/main")

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
}

func TestMutation_FlatPythonLayoutNamesItsSourcePathsForMutmut(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	writeFile(t, filepath.Join(repo, "feed", "build.py"), "x = 1\n")
	writeFile(t, filepath.Join(repo, "voice", "hear.py"), "y = 1\n")
	writeFile(t, filepath.Join(repo, "app.py"), "z = 1\n")
	writeFile(t, filepath.Join(repo, "vocab.yaml"), "a: 1\n")
	writeFile(t, filepath.Join(repo, "tests", "test_build.py"), "def test_x(): pass\n")
	writeFile(t, filepath.Join(repo, ".venv", "lib", "site.py"), "")
	fakePath(t, map[string]string{"uv": "true"})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"feed/build.py"})

	require.NoError(t, err)
	cfg, err := os.ReadFile(filepath.Join(repo, "setup.cfg"))
	require.NoError(t, err)
	assert.Equal(t, "\n[mutmut]\nsource_paths =\n    app.py\n    feed\n    voice\nalso_copy =\n    pyproject.toml\n    vocab.yaml\nonly_mutate =\n    feed/build.py\n", string(cfg))
}

func TestMutation_PythonRepoWithMutmutConfigIsLeftAlone(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	writeFile(t, filepath.Join(repo, "pyproject.toml"), "[tool.mutmut]\nsource_paths = [\"calc\"]\n")
	writeFile(t, filepath.Join(repo, "calc", "core.py"), "x = 1\n")
	fakePath(t, map[string]string{"uv": "true"})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"calc/core.py"})

	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(repo, "setup.cfg"))
}

func TestMutation_FlatPythonLayoutRunsOnlyTheTestsThatImportTheChangedModules(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	writeFile(t, filepath.Join(repo, "feed", "build.py"), "x = 1\n")
	writeFile(t, filepath.Join(repo, "voice", "hear.py"), "y = 1\n")
	writeFile(t, filepath.Join(repo, "tests", "test_build.py"), "from feed.build import x\n")
	writeFile(t, filepath.Join(repo, "tests", "test_from.py"), "from feed import build\n")
	writeFile(t, filepath.Join(repo, "tests", "test_hear.py"), "import voice.hear\n")
	fakePath(t, map[string]string{"uv": "true"})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"feed/build.py"})

	require.NoError(t, err)
	cfg, err := os.ReadFile(filepath.Join(repo, "setup.cfg"))
	require.NoError(t, err)
	assert.Contains(t, string(cfg), "pytest_add_cli_args_test_selection =\n    tests/test_build.py\n    tests/test_from.py\n")
	assert.NotContains(t, string(cfg), "test_hear.py")
}

// commitAll commits every file of repo and returns the commit.
func commitAll(t *testing.T, repo string) string {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "c"}} {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	sha, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(sha))
}

// fakeUvWithPython runs `uv run python …` with the system python and records every other uv call in args.
func fakeUvWithPython(t *testing.T, args string) {
	t.Helper()
	fakePathWithSystem(t, map[string]string{
		"uv": fmt.Sprintf(`if [ "$1" = run ] && [ "$2" = python ]; then shift 2; exec python3 "$@"; fi; echo "$@" >> %s`, args),
	})
}

const pythonCalcBase = `LIMIT = 1


def add(a, b):
    return a + b


def sub(a, b):
    return a - b


class Calc:
    def mul(self, a, b):
        return a * b

    def div(self, a, b):
        return a / b
`

func TestMutation_PythonMutatesOnlyTheChangedLines(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	writeFile(t, filepath.Join(repo, "calc", "core.py"), pythonCalcBase)
	base := commitAll(t, repo)
	writeFile(t, filepath.Join(repo, "calc", "core.py"), strings.NewReplacer("a - b", "b - a", "a * b", "b * a").Replace(pythonCalcBase))
	commitAll(t, repo)
	args := filepath.Join(t.TempDir(), "args")
	fakeUvWithPython(t, args)
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	out := t.TempDir()

	_, err = p.Mutation(context.Background(), profile.Dirs{Repo: repo, Out: out, Base: base}, []string{"calc/core.py"})

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Contains(t, string(call), " calc.core.x_sub* calc.core.xǁCalcǁmul*\n")
	lines, err := os.ReadFile(filepath.Join(out, "mutmut-lines.json"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"calc/core.py": [9, 14]}`, string(lines))
}

func TestMutation_PythonChangeOutsideEveryFunctionIsNotApplicable(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	writeFile(t, filepath.Join(repo, "calc", "core.py"), pythonCalcBase)
	base := commitAll(t, repo)
	writeFile(t, filepath.Join(repo, "calc", "core.py"), strings.Replace(pythonCalcBase, "LIMIT = 1", "LIMIT = 2", 1))
	commitAll(t, repo)
	args := filepath.Join(t.TempDir(), "args")
	fakeUvWithPython(t, args)
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	got, err := p.Mutation(context.Background(), profile.Dirs{Repo: repo, Out: t.TempDir(), Base: base}, []string{"calc/core.py"})

	require.NoError(t, err)
	assert.Equal(t, profile.StatusNotApplicable, got.Status)
	assert.NoFileExists(t, args)
}

func TestMutation_PythonTimeBoxCoversMutmutsTwoTestRunsBeforeTheMutants(t *testing.T) {
	repo := repoWith(t, "pyproject.toml")
	writeFile(t, filepath.Join(repo, "calc", "core.py"), pythonCalcBase)
	fakePathWithSystem(t, map[string]string{
		"uv": `case "$*" in *"mutmut run"*) sleep 1;; *export-cicd-stats*) mkdir -p mutants; printf '{"killed": 3, "survived": 1, "total": 4}' > mutants/mutmut-cicd-stats.json;; esac`,
	})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)
	p.Floors.MutationTimeout = 100 * time.Millisecond

	got, err := p.Mutation(context.Background(), profile.Dirs{Repo: repo, Out: t.TempDir(), Baseline: time.Second}, []string{"calc/core.py"})

	require.NoError(t, err)
	assert.Equal(t, profile.StatusMeasured, got.Status)
	assert.Equal(t, 3, got.Killed)
}

const vitestPackage = `{"scripts":{"test":"vitest run"},"devDependencies":{"vitest":"^5.1.2"}}`

func TestTestDirFor_QAFilesInASubfolderWithItsOwnMarkerUseThatFolder(t *testing.T) {
	repo := repoWith(t, "go.mod", "internal/x/x_test.go")
	writeFile(t, filepath.Join(repo, "web", "package.json"), vitestPackage)
	writeFile(t, filepath.Join(repo, "web", "src", "a.test.ts"), "")

	web, err := profile.TestDirFor(repo, nil, []string{"web/src/a.test.ts"})
	require.NoError(t, err)
	root, err := profile.TestDirFor(repo, nil, []string{"internal/x/x_test.go"})
	require.NoError(t, err)
	none, err := profile.TestDirFor(repo, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(repo, "web"), web)
	assert.Equal(t, repo, root)
	assert.Equal(t, repo, none)
}

func TestTestDirFor_QAFilesInTwoTestFoldersAreRefused(t *testing.T) {
	repo := repoWith(t, "go.mod", "internal/x/x_test.go")
	writeFile(t, filepath.Join(repo, "web", "package.json"), vitestPackage)

	_, err := profile.TestDirFor(repo, nil, []string{"internal/x/x_test.go", "web/src/a.test.ts"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 test folders (., web)")
}

// red ran the Go tests of the dir override while QA's Python tests sat in their own pyproject.toml folder
func TestTestDirFor_TheDirOverrideCoversOnlyQAFilesWithoutAnotherMarkerFolder(t *testing.T) {
	repo := repoWith(t, "service/go.mod", "scripts/pyproject.toml", "service/web/package.json")
	tests := map[string]struct {
		files []string
		want  string
	}{
		"no file":                                 {want: "service"},
		"a file in the dir":                       {files: []string{"service/internal/x/x_test.go"}, want: "service"},
		"a file under a marker inside the dir":    {files: []string{"service/web/src/a.test.ts"}, want: "service"},
		"a file in another marker folder":         {files: []string{"scripts/test_cost.py"}, want: "scripts"},
		"a file outside every marker folder":      {files: []string{"docs/check.sh"}, want: "service"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir, err := profile.TestDirFor(repo, map[string]string{"dir": "service"}, tc.files)

			require.NoError(t, err)
			assert.Equal(t, filepath.Join(repo, tc.want), dir)
		})
	}
}

func TestTestDirFor_QAFilesInTheDirAndAnotherMarkerFolderAreRefused(t *testing.T) {
	repo := repoWith(t, "service/go.mod", "scripts/pyproject.toml")

	_, err := profile.TestDirFor(repo, map[string]string{"dir": "service"}, []string{"service/x_test.go", "scripts/test_cost.py"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 test folders (scripts, service)")
}

func TestMutation_GoSamplesTheChangedFilesWhenTheDiffHasTooManyMutants(t *testing.T) {
	repo := repoWith(t, "go.mod")
	for _, f := range []string{"a.go", "b.go", "c.go"} {
		writeFile(t, filepath.Join(repo, f), "package calc\n")
	}
	args := filepath.Join(t.TempDir(), "args")
	// a dry run lists 20 runnable mutants in each file: 60 in all, above the cap of 30
	dry := `for f in a.go b.go c.go; do i=0; while [ $i -lt 20 ]; do echo "   RUNNABLE ARITHMETIC_BASE at $f:$i:1"; i=$((i+1)); done; done`
	fakePathWithSystem(t, map[string]string{"go": fmt.Sprintf(`case "$*" in *--dry-run*) %s;; *) echo "$@" > %s;; esac`, dry, args)})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)
	d := dirs(t, repo)
	d.Base = "abc123"

	_, err = p.Mutation(context.Background(), d, []string{"a.go", "b.go", "c.go"})

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	excluded := 0
	for _, f := range []string{`a\.go`, `b\.go`, `c\.go`} {
		if strings.Contains(string(call), f) {
			excluded++
		}
	}
	assert.Equal(t, 2, excluded, "only one file of 20 mutants fits the cap of 30: %s", call)
}

func TestMutation_GoMutatesEveryChangedFileWhenTheMutantsFitTheCap(t *testing.T) {
	repo := repoWith(t, "go.mod")
	for _, f := range []string{"a.go", "b.go"} {
		writeFile(t, filepath.Join(repo, f), "package calc\n")
	}
	args := filepath.Join(t.TempDir(), "args")
	dry := `echo "   RUNNABLE ARITHMETIC_BASE at a.go:1:1"; echo "   NOT COVERED ARITHMETIC_BASE at b.go:1:1"`
	fakePathWithSystem(t, map[string]string{"go": fmt.Sprintf(`case "$*" in *--dry-run*) %s;; *) echo "$@" > %s;; esac`, dry, args)})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)
	d := dirs(t, repo)
	d.Base = "abc123"

	_, err = p.Mutation(context.Background(), d, []string{"a.go", "b.go"})

	require.NoError(t, err)
	call, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.NotContains(t, string(call), `a\.go`)
	assert.NotContains(t, string(call), `b\.go`)
}

func TestProbe_NodeTestRunnerNeedsANodeWhoseJUnitNamesTheFile(t *testing.T) {
	repo := repoWith(t, "package.json")
	// node 22 runs the probe script and exits 1: its junit reporter writes no file attribute
	fakePath(t, map[string]string{"node": `case "$*" in *versions*) exit 1;; esac`, "npx": "exit 0", "uvx": "exit 0"})
	p, err := profile.Detect(repo, nil)
	require.NoError(t, err)

	err = p.Probe(context.Background(), dirs(t, repo))

	require.ErrorIs(t, err, profile.ErrCouldNotRun)
	assert.Contains(t, err.Error(), "node >= 25")
}

func TestUnrunTestFiles_ListsChangedTestsOfAnotherTestFolder(t *testing.T) {
	repo := repoWith(t, "go.mod", "internal/x/x_test.go")
	writeFile(t, filepath.Join(repo, "web", "package.json"), vitestPackage)
	writeFile(t, filepath.Join(repo, "web", "src", "a.test.ts"), "")
	changed := []string{"internal/x/x_test.go", "internal/x/x.go", "web/src/a.test.ts", "web/src/a.ts"}

	fromWeb := profile.UnrunTestFiles(repo, nil, filepath.Join(repo, "web"), changed)
	fromRoot := profile.UnrunTestFiles(repo, nil, repo, changed)

	assert.Equal(t, []string{"internal/x/x_test.go"}, fromWeb)
	assert.Equal(t, []string{"web/src/a.test.ts"}, fromRoot)
	assert.Empty(t, profile.UnrunTestFiles(repo, nil, repo, []string{"internal/x/x_test.go", "README.md"}))
}
