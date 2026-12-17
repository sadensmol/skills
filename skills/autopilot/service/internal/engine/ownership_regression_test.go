package engine_test

import (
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
