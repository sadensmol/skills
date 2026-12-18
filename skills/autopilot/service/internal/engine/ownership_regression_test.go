package engine_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/engine"
)

func TestExtractTest_JSModifiersCommentsEscapesAndSuitePaths(t *testing.T) {
	const tsSrc = `// top comment with test("fake", () => {})
/* block comment
   test("fake block", () => {})
*/
describe("math", () => {
  test.each([
    [1, 2, 3],
  ])("adds %i + %i", (a, b, sum) => {
    const msg = "line\n\t\"ok\"\r";
    const tpl = ` + "`sum=${a + b}`" + `;
    // inline comment inside test
    /* block inside test */
    expect(a + b).toBe(sum);
  });

  it.concurrent('runs concurrently', () => {
    const escaped = 'it\'s ok';
    expect(escaped).toContain('ok');
  });

  it.sequential("handles\t\"tabs\"", () => {
    expect(1).toBe(1);
  });
});

describe("other", () => {
  it("runs concurrently", () => {
    expect(2).toBe(2);
  });
});
`

	gotEach, err := engine.ExtractTest("src/math.test.ts", tsSrc, "adds %i + %i")
	require.NoError(t, err)
	assert.Contains(t, gotEach, "test.each(")
	assert.Contains(t, gotEach, "expect(a + b).toBe(sum)")
	assert.NotContains(t, gotEach, "runs concurrently")

	gotScoped, err := engine.ExtractTest("src/math.test.ts", tsSrc, "math > runs concurrently")
	require.NoError(t, err)
	assert.Contains(t, gotScoped, "it.concurrent(")
	assert.Contains(t, gotScoped, "escaped")
	assert.NotContains(t, gotScoped, "expect(2).toBe(2)")

	gotEscaped, err := engine.ExtractTest("src/math.test.ts", tsSrc, "handles\t\"tabs\"")
	require.NoError(t, err)
	assert.Contains(t, gotEscaped, "it.sequential(")

	badCases := []struct {
		name   string
		src    string
		target string
	}{
		{name: "unterminated block comment", src: `/* unclosed`, target: "x"},
		{name: "unterminated string literal", src: `const s = "unclosed`, target: "x"},
		{name: "unterminated block comment before args", src: `test/* unclosed ("a", () => {})`, target: "a"},
		{name: "unclosed modifier call", src: `test.each([1, 2 ("a", () => {})`, target: "a"},
		{name: "unterminated template interpolation in body", src: "test(\"a\", () => { const x = `${1`; });", target: "a"},
		{name: "dynamic template title not matched", src: "test(`dyn ${name}`, () => {});", target: "dyn"},
	}
	for _, tt := range badCases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := engine.ExtractTest("src/bad.test.ts", tt.src, tt.target)
			require.Error(t, err)
		})
	}
}

func TestExtractTest_PythonTripleQuotesCommentsTabsAndClassScope(t *testing.T) {
	const pySrc = `# comment with """ fake triple quote
class TestFirst:
	def test_one(self):
		s = '''line with \'quote\'
def test_fake():
	pass
'''
		assert s != ""

class TestSecond:
    def test_one(self):
        assert 2 == 2
`

	gotFirst, err := engine.ExtractTest("tests/test_scope.py", pySrc, "TestFirst.test_one")
	require.NoError(t, err)
	assert.Contains(t, gotFirst, "def test_one(self):")
	assert.Contains(t, gotFirst, "assert s != \"\"")
	assert.NotContains(t, gotFirst, "assert 2 == 2")

	gotSecond, err := engine.ExtractTest("tests/test_scope.py", pySrc, "TestSecond.test_one")
	require.NoError(t, err)
	assert.Contains(t, gotSecond, "assert 2 == 2")
	assert.NotContains(t, gotSecond, "assert s != \"\"")

	_, err = engine.ExtractTest("tests/test_bad.py", "def test_bad():\n    x = \"\"\"unterminated\n", "test_bad")
	require.Error(t, err)
}

func TestExtractTest_GoGenericReceiverMethod(t *testing.T) {
	const goSrc = `package calc_test

type Suite[T any] struct{}
type PairSuite[K comparable, V any] struct{}

func (s *Suite[T]) TestAdd() {
	_ = "generic single"
}

func (s *PairSuite[K, V]) TestSub() {
	_ = "generic pair"
}
`

	gotSingle, err := engine.ExtractTest("calc_test.go", goSrc, "Suite.TestAdd")
	require.NoError(t, err)
	assert.Contains(t, gotSingle, "generic single")

	gotPair, err := engine.ExtractTest("calc_test.go", goSrc, "PairSuite.TestSub")
	require.NoError(t, err)
	assert.Contains(t, gotPair, "generic pair")
}

func TestTestMatchesJUnit_MultiSegmentNodeRejectsMismatches(t *testing.T) {
	assert.False(t, engine.TestMatchesJUnit("a > b > c > d", "src/x.test.ts > b > d"))
	assert.False(t, engine.TestMatchesJUnit("other > adds", "src/x.test.ts > calc > adds"))
}

func runGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Kim Tester", "GIT_AUTHOR_EMAIL=kim@example.test",
		"GIT_COMMITTER_NAME=Kim Tester", "GIT_COMMITTER_EMAIL=kim@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

func TestCheckWork_RoleQARejectsMissingAndAmbiguousOwnedTests(t *testing.T) {
	const (
		calcFile  = "internal/calc/calc_test.go"
		otherFile = "internal/other/other_test.go"
		dupJSFile = "src/dup.test.ts"
		calcBase  = "package calc_test\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n"
		otherBase = "package other_test\n\nimport \"testing\"\n\nfunc TestKeep(t *testing.T) {}\n"
		dupJSBase = "test(\"dup\", () => { expect(1).toBe(1); });\ntest(\"dup\", () => { expect(2).toBe(2); });\n"
	)

	cases := []struct {
		name         string
		manifest     string
		mutate       func(t *testing.T, repo string)
		wantContains string
	}{
		{
			name:     "missing owned test on changed file",
			manifest: `{"files":[],"tests":[{"file":"internal/calc/calc_test.go","name":"TestMissing"}]}`,
			mutate: func(t *testing.T, repo string) {
				writeTestFile(t, filepath.Join(repo, calcFile), "package calc_test\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { t.Log(\"edited\") }\n")
			},
			wantContains: "TestMissing",
		},
		{
			name:     "ambiguous owned test on changed file",
			manifest: `{"files":[],"tests":[{"file":"src/dup.test.ts","name":"dup"}]}`,
			mutate: func(t *testing.T, repo string) {
				writeTestFile(t, filepath.Join(repo, dupJSFile), "test(\"dup\", () => { expect(3).toBe(3); });\ntest(\"dup\", () => { expect(4).toBe(4); });\n")
			},
			wantContains: "dup",
		},
		{
			name:     "missing owned test on unchanged file",
			manifest: `{"files":[],"tests":[{"file":"internal/calc/calc_test.go","name":"TestAdd"}],"supplementary_tests":[{"file":"internal/other/other_test.go","name":"TestGhost"}]}`,
			mutate: func(t *testing.T, repo string) {
				writeTestFile(t, filepath.Join(repo, calcFile), "package calc_test\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { t.Log(\"valid edit\") }\n")
			},
			wantContains: "TestGhost",
		},
		{
			name:     "ambiguous owned test on unchanged file",
			manifest: `{"files":[],"tests":[{"file":"internal/calc/calc_test.go","name":"TestAdd"}],"supplementary_tests":[{"file":"src/dup.test.ts","name":"dup"}]}`,
			mutate: func(t *testing.T, repo string) {
				writeTestFile(t, filepath.Join(repo, calcFile), "package calc_test\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { t.Log(\"valid edit\") }\n")
			},
			wantContains: "dup",
		},
		{
			name:     "deleted changed owned test file",
			manifest: `{"files":[],"tests":[{"file":"internal/calc/calc_test.go","name":"TestAdd"}]}`,
			mutate: func(t *testing.T, repo string) {
				require.NoError(t, os.Remove(filepath.Join(repo, calcFile)))
			},
			wantContains: calcFile,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			require.NoError(t, os.MkdirAll(repo, 0o755))
			runGitInDir(t, repo, "init", "--quiet", "-b", "main")
			writeTestFile(t, filepath.Join(repo, calcFile), calcBase)
			writeTestFile(t, filepath.Join(repo, otherFile), otherBase)
			writeTestFile(t, filepath.Join(repo, dupJSFile), dupJSBase)
			runGitInDir(t, repo, "add", ".")
			runGitInDir(t, repo, "commit", "--quiet", "-m", "initial")
			head := runGitInDir(t, repo, "rev-parse", "HEAD")

			writeTestFile(t, filepath.Join(engine.RunFolder(base), "qa-tests.json"), tt.manifest)
			tt.mutate(t, repo)

			problems, err := engine.CheckWork(context.Background(), engine.WorkData{
				Repo:  repo,
				Base:  base,
				SHA:   head,
				Role:  engine.RoleQA,
				Zones: []string{"internal/**", "src/**"},
			})

			require.NoError(t, err)
			require.NotEmpty(t, problems)
			assert.Contains(t, strings.Join(problems, "\n"), tt.wantContains)
		})
	}
}
