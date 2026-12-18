package engine_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/engine"
)

func TestLoadQATests_MissingFileIsAnError(t *testing.T) {
	_, err := engine.LoadQATests(t.TempDir())
	require.ErrorIs(t, err, engine.ErrQATestsMissing)
}

func TestLoadQATests_ReadsNormalisedFiles(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(`{"files":["./pkg/a_test.go","b_test.go"]}`), 0o644))
	got, err := engine.LoadQATests(base)
	require.NoError(t, err)
	require.Equal(t, []string{"pkg/a_test.go", "b_test.go"}, got)
}

func TestLoadQATests_MalformedFileIsAnError(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte("["), 0o644))
	_, err := engine.LoadQATests(base)
	require.Error(t, err)
}

func TestLoadQATests_RejectsEntriesThatAreNotCleanFilePaths(t *testing.T) {
	bad := []string{"tests/", "tests/**", "pkg/*_test.go", "a//b_test.go", "a/./b_test.go", "../x_test.go", "a/../b_test.go", "/abs/x_test.go", "", ".", "dir/?.go", "dir/[a].go"}
	for _, entry := range bad {
		t.Run(entry, func(t *testing.T) {
			base := t.TempDir()
			require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
			body := fmt.Sprintf(`{"files":[%q]}`, entry)
			require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(body), 0o644))
			_, err := engine.LoadQATests(base)
			require.Error(t, err)
			require.Contains(t, err.Error(), "not a clean repo-relative file path")
		})
	}
}

func TestLoadQATests_RejectsInvalidSupplementaryFiles(t *testing.T) {
	for _, entry := range []string{"tests/", "tests/**", "../x_test.go", "", "./PKG/A_TEST.GO"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
			body := fmt.Sprintf(`{"files":["pkg/a_test.go"],"supplementary_files":[%q]}`, entry)
			require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(body), 0o644))

			_, err := engine.LoadQATests(base)

			require.Error(t, err)
			if entry == "./PKG/A_TEST.GO" {
				require.Contains(t, err.Error(), "both files and supplementary_files")
			} else {
				require.Contains(t, err.Error(), "not a clean repo-relative file path")
			}
		})
	}
}

func TestExtractTest_PythonMultilineSignaturesAndDecorators(t *testing.T) {
	const src = `import pytest

@pytest.mark.parametrize(
    "a,b,want",
    [
        (1, 2, 3),
    ],
)
# comment between decorator and def

def test_multiline(
    a: int,
    b: int,
    want: int,
) -> None:
    assert a + b == want

@pytest.mark.usefixtures("db")
class TestCalc:
    def test_member(
        self,
        value: int,
    ) -> None:
        assert value > 0
`
	block, err := engine.ExtractTest("tests/test_calc.py", src, "test_multiline")
	require.NoError(t, err)
	require.Contains(t, block, `@pytest.mark.parametrize(`)
	require.Contains(t, block, `(1, 2, 3)`)
	require.Contains(t, block, `def test_multiline(`)
	require.Contains(t, block, `assert a + b == want`)

	member, err := engine.ExtractTest("tests/test_calc.py", src, "TestCalc.test_member")
	require.NoError(t, err)
	require.Contains(t, member, `@pytest.mark.usefixtures("db")`)
	require.Contains(t, member, `assert value > 0`)

	// Altering the body, decorator, or class decorator must change the extracted block.
	editedBody := `import pytest

@pytest.mark.parametrize(
    "a,b,want",
    [
        (1, 2, 3),
    ],
)
# comment between decorator and def

def test_multiline(
    a: int,
    b: int,
    want: int,
) -> None:
    assert True

@pytest.mark.usefixtures("db")
class TestCalc:
    def test_member(
        self,
        value: int,
    ) -> None:
        assert value > 0
`
	blockEdited, err := engine.ExtractTest("tests/test_calc.py", editedBody, "test_multiline")
	require.NoError(t, err)
	require.NotEqual(t, block, blockEdited)

	editedClassDec := `import pytest

@pytest.mark.parametrize(
    "a,b,want",
    [
        (1, 2, 3),
    ],
)
# comment between decorator and def

def test_multiline(
    a: int,
    b: int,
    want: int,
) -> None:
    assert a + b == want

@pytest.mark.xfail(reason="neutralize")
class TestCalc:
    def test_member(
        self,
        value: int,
    ) -> None:
        assert value > 0
`
	memberEdited, err := engine.ExtractTest("tests/test_calc.py", editedClassDec, "TestCalc.test_member")
	require.NoError(t, err)
	require.NotEqual(t, member, memberEdited)

	// Unterminated multi-line header fails closed.
	_, err = engine.ExtractTest("tests/test_calc.py", "def test_broken(\n    a: int\n", "test_broken")
	require.Error(t, err)
}

func TestVerifyOwnedTestUnchanged_FreezesEnvelopeAllowsSiblingTests(t *testing.T) {
	t.Run("go freezes imports helpers SetupTest and suite runner but allows sibling tests", func(t *testing.T) {
		const before = `package calc_test

import (
	"testing"
	"github.com/stretchr/testify/suite"
)

var factor = 1

func helper(v int) int { return v * factor }

type CalcSuite struct{ suite.Suite }

func (s *CalcSuite) SetupTest() { factor = 1 }
func (s *CalcSuite) TestExisting() { s.Equal(1, helper(1)) }
func (s *CalcSuite) TestAdd() { s.Equal(2, helper(2)) }

func TestCalcSuite(t *testing.T) { suite.Run(t, new(CalcSuite)) }
`
		const siblingEdit = `package calc_test

import (
	"testing"
	"github.com/stretchr/testify/suite"
)

var factor = 1

func helper(v int) int { return v * factor }

type CalcSuite struct{ suite.Suite }

func (s *CalcSuite) SetupTest() { factor = 1 }
func (s *CalcSuite) TestExisting() { s.Equal(3, helper(3)) }
func (s *CalcSuite) TestAdd() { s.Equal(2, helper(2)) }
func (s *CalcSuite) TestBuilderAdded() { s.Equal(4, helper(4)) }

func TestCalcSuite(t *testing.T) { suite.Run(t, new(CalcSuite)) }
`
		require.NoError(t, engine.VerifyOwnedTestUnchanged("calc_test.go", before, siblingEdit, "CalcSuite.TestAdd"))

		envelopeTamper := []struct {
			name string
			old  string
			new  string
		}{
			{"var", "var factor = 1", "var factor = 0"},
			{"helper", "return v * factor", "return 2"},
			{"SetupTest", "func (s *CalcSuite) SetupTest() { factor = 1 }", "func (s *CalcSuite) SetupTest() { factor = 99 }"},
			{"suite runner", "suite.Run(t, new(CalcSuite))", "_ = t"},
		}
		for _, tc := range envelopeTamper {
			t.Run(tc.name, func(t *testing.T) {
				tampered := strings.Replace(before, tc.old, tc.new, 1)
				err := engine.VerifyOwnedTestUnchanged("calc_test.go", before, tampered, "CalcSuite.TestAdd")
				require.Error(t, err)
				require.Contains(t, err.Error(), "envelope")
			})
		}
	})

	t.Run("python freezes fixtures and helpers but allows sibling tests", func(t *testing.T) {
		const before = `import pytest

@pytest.fixture
def seed():
    return 1

def test_existing(seed):
    assert seed == 1

def test_add(seed):
    assert seed + 1 == 2
`
		const sibling = `import pytest

@pytest.fixture
def seed():
    return 1

def test_existing(seed):
    assert seed == 1

def test_add(seed):
    assert seed + 1 == 2

def test_builder_added(seed):
    assert seed + 2 == 3
`
		require.NoError(t, engine.VerifyOwnedTestUnchanged("tests/test_calc.py", before, sibling, "test_add"))

		tampered := strings.Replace(before, "return 1", "return 999", 1)
		err := engine.VerifyOwnedTestUnchanged("tests/test_calc.py", before, tampered, "test_add")
		require.Error(t, err)
		require.Contains(t, err.Error(), "envelope")
	})

	t.Run("js freezes beforeEach and describe wrapper but allows sibling it calls", func(t *testing.T) {
		const before = `import { describe, beforeEach, it, expect } from "vitest";

describe("calc", () => {
  let base = 1;
  beforeEach(() => { base = 1; });
  it("existing", () => { expect(base).toBe(1); });
  it("adds", () => { expect(base + 1).toBe(2); });
});
`
		const sibling = `import { describe, beforeEach, it, expect } from "vitest";

describe("calc", () => {
  let base = 1;
  beforeEach(() => { base = 1; });
  it("existing", () => { expect(base).toBe(1); });
  it("adds", () => { expect(base + 1).toBe(2); });
  it("builder added", () => { expect(base + 2).toBe(3); });
});
`
		require.NoError(t, engine.VerifyOwnedTestUnchanged("src/calc.test.ts", before, sibling, "calc > adds"))

		tampered := strings.Replace(before, "beforeEach(() => { base = 1; });", "beforeEach(() => { base = 0; });", 1)
		err := engine.VerifyOwnedTestUnchanged("src/calc.test.ts", before, tampered, "calc > adds")
		require.Error(t, err)
		require.Contains(t, err.Error(), "envelope")
	})
}

func TestExtractTest_JSRegexLiteralsAndDivision(t *testing.T) {
	const src = `import { test, expect } from "vitest";

const slash = /['")/]/g;

test("regex with paren and quote", () => {
  expect("a)b").toMatch(/\)/);
  expect("it's").toMatch(/'/);
  const ratio = 10 / 2 / 5;
  expect(ratio).toBe(1);
  expect("trailing assertion").toBeTruthy();
});
`
	block, err := engine.ExtractTest("src/re.test.ts", src, "regex with paren and quote")
	require.NoError(t, err)
	require.Contains(t, block, `toMatch(/\)/)`)
	require.Contains(t, block, `toMatch(/'/)`)
	require.Contains(t, block, `expect("trailing assertion").toBeTruthy()`)
}

func TestLoadQATestManifest_RejectsCrossClassWholeAndPerTestOverlap(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "files and supplementary_tests overlap",
			body: `{"files":["pkg/a_test.go"],"supplementary_tests":[{"file":"pkg/a_test.go","name":"TestOld"}]}`,
			want: "both files and supplementary_tests",
		},
		{
			name: "supplementary_files and tests overlap",
			body: `{"files":[],"supplementary_files":["pkg/a_test.go"],"tests":[{"file":"pkg/a_test.go","name":"TestAdd"}]}`,
			want: "both supplementary_files and tests",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(tc.body), 0o644))
			_, err := engine.LoadQATestManifest(base)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestTestMatchesJUnit_GoUnqualifiedSuiteMethodAndCustomRunner(t *testing.T) {
	require.True(t, engine.TestMatchesJUnit("TestAdd", "github.com/acme/calc.TestCalcSuite/TestAdd"))
	require.True(t, engine.TestMatchesJUnit("TestAdd", "github.com/acme/calc.TestCalcSuite/TestAdd/case_1"))
	require.False(t, engine.TestMatchesJUnit("TestAdd", "github.com/acme/calc.TestCalcSuite/TestAddMore"))
	require.True(t, engine.TestMatchesJUnit("OrdersSuite.TestCreate", "github.com/acme/orders.TestOrders/TestCreate"))
	require.True(t, engine.TestMatchesJUnit("OrdersSuite.TestCreate", "github.com/acme/orders.TestOrders/TestCreate/sub"))
	require.False(t, engine.TestMatchesJUnit("OrdersSuite.TestCreate", "github.com/acme/orders.TestOrders/TestDelete"))
}
