package profile_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/gate/profile"
)

func TestDetect_DiffCoverageOverrideCappedAt80(t *testing.T) {
	assert.Equal(t, 80, profile.MaxDiffCoverageMin)

	tests := []struct {
		name      string
		overrides map[string]string
		want      float64
	}{
		{name: "default floor", want: 80},
		{name: "lower override preserved", overrides: map[string]string{"diff_coverage_min": "65"}, want: 65},
		{name: "exact cap preserved", overrides: map[string]string{"diff_coverage_min": "80"}, want: 80},
		{name: "override 90 capped at 80", overrides: map[string]string{"diff_coverage_min": "90"}, want: 80},
		{name: "override 95.5 capped at 80", overrides: map[string]string{"diff_coverage_min": "95.5"}, want: 80},
		{name: "override 100 capped at 80", overrides: map[string]string{"diff_coverage_min": "100"}, want: 80},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := profile.Detect(repoWith(t, "go.mod"), tt.overrides)
			require.NoError(t, err)
			assert.Equal(t, tt.want, p.Floors.DiffCoverageMin)
		})
	}
}

func TestDetect_DiffCoverageEdgeAndInvalidOverrides(t *testing.T) {
	t.Run("zero floor and fractional override above cap", func(t *testing.T) {
		pZero, err := profile.Detect(repoWith(t, "go.mod"), map[string]string{"diff_coverage_min": "0"})
		require.NoError(t, err)
		assert.Equal(t, 0.0, pZero.Floors.DiffCoverageMin)

		pCapped, err := profile.Detect(repoWith(t, "go.mod"), map[string]string{"diff_coverage_min": "80.1"})
		require.NoError(t, err)
		assert.Equal(t, float64(profile.MaxDiffCoverageMin), pCapped.Floors.DiffCoverageMin)
	})

	invalid := []struct {
		name  string
		value string
	}{
		{name: "negative percent", value: "-1"},
		{name: "above 100", value: "100.1"},
		{name: "not a number", value: "abc"},
		{name: "nan", value: "NaN"},
		{name: "positive infinity", value: "+Inf"},
		{name: "empty value", value: ""},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := profile.Detect(repoWith(t, "go.mod"), map[string]string{"diff_coverage_min": tt.value})
			require.Error(t, err)
		})
	}
}

func TestDetect_CriticalModulesAndSkippedMutationProbes(t *testing.T) {
	t.Run("default skips mutation tool probes across go python and node", func(t *testing.T) {
		cases := []struct {
			name   string
			marker string
			tools  map[string]string
		}{
			{
				name:   "go skips gremlins",
				marker: "go.mod",
				tools: map[string]string{
					"go":  `case "$*" in *gremlins*) exit 1;; esac`,
					"uvx": "exit 0",
				},
			},
			{
				name:   "python skips mutmut",
				marker: "pyproject.toml",
				tools: map[string]string{
					"uv":  `case "$*" in *mutmut*) exit 1;; esac`,
					"uvx": "exit 0",
				},
			},
			{
				name:   "node skips stryker",
				marker: "package.json",
				tools: map[string]string{
					"node": "exit 0",
					"npx":  `case "$*" in *stryker*) exit 1;; esac`,
					"uvx":  "exit 0",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repo := repoWith(t, tc.marker)
				fakePath(t, tc.tools)
				p, err := profile.Detect(repo, nil)
				require.NoError(t, err)
				assert.Empty(t, p.CriticalModules)

				require.NoError(t, p.Probe(context.Background(), dirs(t, repo)))
			})
		}
	})

	t.Run("configured critical_modules parses prefixes and probes mutation tool", func(t *testing.T) {
		repo := repoWith(t, "go.mod", "internal/gate/a.go")
		fakePath(t, map[string]string{
			"go":  `case "$*" in *gremlins*) echo "missing gremlins" >&2; exit 1;; esac`,
			"uvx": "exit 0",
		})
		p, err := profile.Detect(repo, map[string]string{
			"critical_modules": "internal/gate, ./internal/engine/",
			"mutation_min":     "60",
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"internal/gate", "internal/engine"}, p.CriticalModules)

		require.NoError(t, p.Probe(context.Background(), dirs(t, repo)))

		_, err = p.Mutation(context.Background(), dirs(t, repo), []string{"internal/gate/a.go"})
		require.ErrorIs(t, err, profile.ErrCouldNotRun)
		assert.Contains(t, err.Error(), "gremlins")
	})

	t.Run("wildcard critical_modules accepted", func(t *testing.T) {
		p, err := profile.Detect(repoWith(t, "go.mod"), map[string]string{"critical_modules": "*"})
		require.NoError(t, err)
		assert.Equal(t, []string{"*"}, p.CriticalModules)
	})
}

func TestDetect_RejectsInvalidCriticalModules(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "empty", value: ""},
		{name: "whitespace only", value: "   "},
		{name: "trailing comma empty token", value: "internal/gate,"},
		{name: "leading comma empty token", value: ",internal/gate"},
		{name: "middle empty token", value: "internal/gate, ,internal/engine"},
		{name: "absolute path", value: "/etc/passwd"},
		{name: "parent traversal", value: "../outside"},
		{name: "nested parent traversal", value: "internal/../outside"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := profile.Detect(repoWith(t, "go.mod"), map[string]string{"critical_modules": tt.value})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "not a known key")
		})
	}
}

func TestGoAndNode_CountAndStabilityTestsWithoutCoverage(t *testing.T) {
	const fakeGoScript = `printf '%s\n' "$@"
prev=""
for a in "$@"; do
	if [ "$prev" = "--junitfile" ]; then printf '<testsuites/>' > "$a"; fi
	case "$a" in --junitfile=*) printf '<testsuites/>' > "${a#*=}";; esac
	prev="$a"
done`

	const fakeNodeScript = `printf '%s\n' "$@"
for a in "$@"; do
	case "$a" in --test-reporter-destination=*.xml) printf '<testsuites/>' > "${a#*=}";; esac
done`

	const fakeVitestScript = `printf '%s\n' "$@"
for a in "$@"; do
	case "$a" in --outputFile.junit=*) printf '<testsuites/>' > "${a#*=}";; esac
done`

	t.Run("go count runs without coverage", func(t *testing.T) {
		repo := repoWith(t, "go.mod")
		fakePath(t, map[string]string{"go": fakeGoScript})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)
		d := dirs(t, repo)

		run, err := p.CountTests(context.Background(), d)

		require.NoError(t, err)
		body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
		require.NoError(t, err)
		assert.Empty(t, run.Coverage)
		assert.NotContains(t, string(body), "-coverpkg")
		assert.NotContains(t, string(body), "-coverprofile")
		assert.Contains(t, string(body), "-count=1")
		assert.Contains(t, string(body), "./...")
	})

	t.Run("go stability repeats deduplicated sorted packages without coverage", func(t *testing.T) {
		repo := repoWith(t, "go.mod", "internal/calc/calc_test.go", "internal/calc/extra_test.go", "tests/api_test.go")
		fakePath(t, map[string]string{"go": fakeGoScript})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)
		d := dirs(t, repo)

		run, err := p.StabilityTests(context.Background(), d, []string{
			"tests/api_test.go",
			"internal/calc/calc_test.go",
			"internal/calc/extra_test.go",
		})

		require.NoError(t, err)
		body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
		require.NoError(t, err)
		logText := string(body)
		assert.Empty(t, run.Coverage)
		assert.NotContains(t, logText, "-coverpkg")
		assert.NotContains(t, logText, "-coverprofile")
		assert.NotContains(t, logText, "./...")
		assert.Equal(t, 1, strings.Count(logText, "./internal/calc\n"))
		assert.Equal(t, 1, strings.Count(logText, "./tests\n"))
		assert.Less(t, strings.Index(logText, "./internal/calc\n"), strings.Index(logText, "./tests\n"))
	})

	t.Run("node built-in runner stability repeats selected files without coverage", func(t *testing.T) {
		repo := repoWith(t, "package.json", "src/a.test.js", "src/b.test.js")
		fakePath(t, map[string]string{
			"npm":  "exit 0",
			"node": fakeNodeScript,
		})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)
		d := dirs(t, repo)

		run, err := p.StabilityTests(context.Background(), d, []string{"src/b.test.js", "src/a.test.js", "src/a.test.js"})

		require.NoError(t, err)
		body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
		require.NoError(t, err)
		logText := string(body)
		assert.Empty(t, run.Coverage)
		assert.NotContains(t, logText, "c8")
		assert.NotContains(t, logText, "lcov")
		assert.Equal(t, 1, strings.Count(logText, "src/a.test.js\n"))
		assert.Equal(t, 1, strings.Count(logText, "src/b.test.js\n"))
		assert.Less(t, strings.Index(logText, "src/a.test.js\n"), strings.Index(logText, "src/b.test.js\n"))
	})

	t.Run("node vitest stability repeats selected files without coverage", func(t *testing.T) {
		repo := t.TempDir()
		writeFile(t, filepath.Join(repo, "package.json"), `{"devDependencies":{"vitest":"5.1.0"}}`)
		writeFile(t, filepath.Join(repo, "src", "a.test.ts"), "")
		writeFile(t, filepath.Join(repo, "src", "b.test.ts"), "")
		fakePath(t, map[string]string{
			"npm": "exit 0",
			"npx": fakeVitestScript,
		})
		p, err := profile.Detect(repo, nil)
		require.NoError(t, err)
		d := dirs(t, repo)

		run, err := p.StabilityTests(context.Background(), d, []string{"src/b.test.ts", "src/a.test.ts", "src/a.test.ts"})

		require.NoError(t, err)
		body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
		require.NoError(t, err)
		logText := string(body)
		assert.Empty(t, run.Coverage)
		assert.NotContains(t, logText, "--coverage")
		assert.Equal(t, 1, strings.Count(logText, "src/a.test.ts\n"))
		assert.Equal(t, 1, strings.Count(logText, "src/b.test.ts\n"))
		assert.Less(t, strings.Index(logText, "src/a.test.ts\n"), strings.Index(logText, "src/b.test.ts\n"))
	})
}

func TestGoAndNode_StabilityTestsFallbackOnEmptyMissingAndCustom(t *testing.T) {
	const fakeGoScript = `printf '%s\n' "$@"
prev=""
for a in "$@"; do
	if [ "$prev" = "--junitfile" ]; then printf '<testsuites/>' > "$a"; fi
	case "$a" in --junitfile=*) printf '<testsuites/>' > "${a#*=}";; esac
	prev="$a"
done`

	const fakeNodeScript = `printf '%s\n' "$@"
for a in "$@"; do
	case "$a" in --test-reporter-destination=*.xml) printf '<testsuites/>' > "${a#*=}";; esac
done`

	goSelections := []struct {
		name      string
		files     []string
		overrides map[string]string
		custom    bool
	}{
		{name: "go empty selection"},
		{name: "go missing file", files: []string{"internal/missing/missing_test.go"}},
		{name: "go non-go file", files: []string{"README.md"}},
		{name: "go custom test override", files: []string{"internal/calc/calc_test.go"}, overrides: map[string]string{"test": "printf 'custom go suite'; printf '<testsuites/>' > {junit}"}, custom: true},
	}

	for _, tt := range goSelections {
		t.Run(tt.name, func(t *testing.T) {
			repo := repoWith(t, "go.mod", "internal/calc/calc_test.go", "README.md")
			fakePath(t, map[string]string{"go": fakeGoScript})
			p, err := profile.Detect(repo, tt.overrides)
			require.NoError(t, err)
			d := dirs(t, repo)

			run, err := p.StabilityTests(context.Background(), d, tt.files)

			require.NoError(t, err)
			body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
			require.NoError(t, err)
			assert.Empty(t, run.Coverage)
			if tt.custom {
				assert.Equal(t, "custom go suite", string(body))
				return
			}
			assert.NotContains(t, string(body), "-coverpkg")
			assert.NotContains(t, string(body), "-coverprofile")
			assert.Contains(t, string(body), "./...")
		})
	}

	nodeSelections := []struct {
		name      string
		files     []string
		overrides map[string]string
		custom    bool
	}{
		{name: "node empty selection"},
		{name: "node missing file", files: []string{"src/missing.test.js"}},
		{name: "node non-test helper file", files: []string{"src/fixture.json"}},
		{name: "node custom test override", files: []string{"src/a.test.js"}, overrides: map[string]string{"test": "printf 'custom node suite'; printf '<testsuites/>' > {junit}"}, custom: true},
	}

	for _, tt := range nodeSelections {
		t.Run(tt.name, func(t *testing.T) {
			repo := repoWith(t, "package.json", "src/a.test.js", "src/fixture.json")
			fakePath(t, map[string]string{"npm": "exit 0", "node": fakeNodeScript})
			p, err := profile.Detect(repo, tt.overrides)
			require.NoError(t, err)
			d := dirs(t, repo)

			run, err := p.StabilityTests(context.Background(), d, tt.files)

			require.NoError(t, err)
			body, err := os.ReadFile(filepath.Join(d.Out, "test.log"))
			require.NoError(t, err)
			assert.Empty(t, run.Coverage)
			if tt.custom {
				assert.Equal(t, "custom node suite", string(body))
				return
			}
			assert.NotContains(t, string(body), "c8")
			assert.NotContains(t, string(body), "src/a.test.js")
		})
	}
}
