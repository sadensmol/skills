package engine_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/engine"
)

func TestLoadDeletedTests_ValidManifest(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	const body = `{
		"deletions": [
			{
				"junit_name": "acme.core.TestOld",
				"reason": "duplicate of acme.core.TestCore",
				"kind": "duplicate",
				"file": "tests/old_test.stub"
			},
			{
				"junit_name": "acme.core.TestOld2",
				"reason": "markup check replaced by behaviour test"
			}
		]
	}`
	require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "deleted-tests.json"), []byte(body), 0o644))

	got, err := engine.LoadDeletedTests(base)

	require.NoError(t, err)
	require.Len(t, got.Deletions, 2)
	assert.Equal(t, engine.DeletedTest{
		JUnitName: "acme.core.TestOld",
		Reason:    "duplicate of acme.core.TestCore",
		Kind:      "duplicate",
		File:      "tests/old_test.stub",
	}, got.Deletions[0])
	assert.Equal(t, engine.DeletedTest{
		JUnitName: "acme.core.TestOld2",
		Reason:    "markup check replaced by behaviour test",
	}, got.Deletions[1])
}

func TestLoadDeletedTests_RejectsInvalidManifests(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		missing    bool
		wantNotExt bool
	}{
		{name: "missing file returns not exist", missing: true, wantNotExt: true},
		{name: "malformed json", body: "["},
		{name: "empty junit name", body: `{"deletions":[{"junit_name":"","reason":"duplicate"}]}`},
		{name: "whitespace junit name", body: `{"deletions":[{"junit_name":"   ","reason":"duplicate"}]}`},
		{name: "empty reason", body: `{"deletions":[{"junit_name":"acme.core.TestOld","reason":""}]}`},
		{name: "whitespace reason", body: `{"deletions":[{"junit_name":"acme.core.TestOld","reason":"   "}]}`},
		{name: "duplicate junit name", body: `{"deletions":[{"junit_name":"acme.core.TestOld","reason":"dup"},{"junit_name":"acme.core.TestOld","reason":"other"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			if !tt.missing {
				require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "deleted-tests.json"), []byte(tt.body), 0o644))
			}

			_, err := engine.LoadDeletedTests(base)

			if tt.wantNotExt {
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestExtractTest_SupportedLanguages(t *testing.T) {
	const goSrc = `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatal("existing")
	}
}

func TestAdd(t *testing.T) {
	run := func() int { return 1 + 2 }
	if run() != 3 {
		t.Fatal("add failed")
	}
}

type CalcSuite struct{}

func (s *CalcSuite) TestExisting() {
	_ = "existing suite"
}

func (s *CalcSuite) TestAdd() {
	_ = "suite add body"
}
`
	const goSrcSiblingEdited = `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	t.Log("builder edited sibling")
}

func TestAdd(t *testing.T) {
	run := func() int { return 1 + 2 }
	if run() != 3 {
		t.Fatal("add failed")
	}
}

type CalcSuite struct{}

func (s *CalcSuite) TestExisting() {
	_ = "builder edited sibling suite"
}

func (s *CalcSuite) TestAdd() {
	_ = "suite add body"
}
`
	const pySrc = `import pytest

def test_existing():
    assert 1 == 1

@pytest.mark.parametrize("a,b", [(1, 2)])
def test_add(a, b):
    """
    def test_other():
        pass
    """
    assert a + b == 3

def test_other():
    assert 2 == 2

class TestCalc:
    def test_existing(self):
        assert True

    def test_add(self):
        assert 2 + 2 == 4
`
	const pySrcSiblingEdited = `import pytest

def test_existing():
    assert 10 == 10

@pytest.mark.parametrize("a,b", [(1, 2)])
def test_add(a, b):
    """
    def test_other():
        pass
    """
    assert a + b == 3

def test_other():
    assert 20 == 20

class TestCalc:
    def test_existing(self):
        assert 1 == 1

    def test_add(self):
        assert 2 + 2 == 4
`
	const tsSrc = `import { describe, expect, it, test } from "vitest";

test("existing test", () => {
  expect(1).toBe(1);
});

test("adds numbers", () => {
  const sum = () => 1 + 2;
  expect(sum()).toBe(3);
});

describe("calc", () => {
  it("existing inside suite", () => {
    expect(true).toBe(true);
  });

  it("subtracts numbers", () => {
    expect(3 - 1).toBe(2);
  });
});
`
	const tsSrcSiblingEdited = `import { describe, expect, it, test } from "vitest";

test("existing test", () => {
  expect(2).toBe(2);
});

test("adds numbers", () => {
  const sum = () => 1 + 2;
  expect(sum()).toBe(3);
});

describe("calc", () => {
  it("existing inside suite", () => {
    expect(false).toBe(false);
  });

  it("subtracts numbers", () => {
    expect(3 - 1).toBe(2);
  });
});
`
	const stubSrc = "acme.add TestExisting pass\nacme.add TestAdd needs:src/add.txt\n"
	const stubSrcSiblingEdited = "acme.add TestExisting fail\nacme.add TestAdd needs:src/add.txt\n"

	tests := []struct {
		name          string
		file          string
		src           string
		siblingEdited string
		target        string
		wantContains  []string
		wantExcludes  []string
	}{
		{
			name:          "go top-level function",
			file:          "internal/calc/calc_test.go",
			src:           goSrc,
			siblingEdited: goSrcSiblingEdited,
			target:        "TestAdd",
			wantContains:  []string{"func TestAdd(t *testing.T)", "add failed"},
			wantExcludes:  []string{"TestExisting"},
		},
		{
			name:          "go suite method",
			file:          "internal/calc/calc_test.go",
			src:           goSrc,
			siblingEdited: goSrcSiblingEdited,
			target:        "CalcSuite.TestAdd",
			wantContains:  []string{"func (s *CalcSuite) TestAdd()", "suite add body"},
			wantExcludes:  []string{"TestExisting"},
		},
		{
			name:          "python decorated function with docstring",
			file:          "tests/test_calc.py",
			src:           pySrc,
			siblingEdited: pySrcSiblingEdited,
			target:        "test_add",
			wantContains:  []string{"@pytest.mark.parametrize", "def test_add(a, b):", "assert a + b == 3"},
			wantExcludes:  []string{"test_existing", "assert 2 == 2"},
		},
		{
			name:          "python class method",
			file:          "tests/test_calc.py",
			src:           pySrc,
			siblingEdited: pySrcSiblingEdited,
			target:        "TestCalc.test_add",
			wantContains:  []string{"def test_add(self):", "assert 2 + 2 == 4"},
			wantExcludes:  []string{"test_existing"},
		},
		{
			name:          "typescript top-level test call",
			file:          "src/calc.test.ts",
			src:           tsSrc,
			siblingEdited: tsSrcSiblingEdited,
			target:        "adds numbers",
			wantContains:  []string{"adds numbers", "expect(sum()).toBe(3)"},
			wantExcludes:  []string{"existing test"},
		},
		{
			name:          "javascript it call inside describe",
			file:          "src/calc.spec.js",
			src:           tsSrc,
			siblingEdited: tsSrcSiblingEdited,
			target:        "subtracts numbers",
			wantContains:  []string{"subtracts numbers", "expect(3 - 1).toBe(2)"},
			wantExcludes:  []string{"existing inside suite"},
		},
		{
			name:          "stub file testcase line",
			file:          "tests/add_test.stub",
			src:           stubSrc,
			siblingEdited: stubSrcSiblingEdited,
			target:        "TestAdd",
			wantContains:  []string{"acme.add TestAdd needs:src/add.txt"},
			wantExcludes:  []string{"TestExisting"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := engine.ExtractTest(tt.file, tt.src, tt.target)
			require.NoError(t, err)
			require.NotEmpty(t, got)
			for _, want := range tt.wantContains {
				assert.Contains(t, got, want)
			}
			for _, excl := range tt.wantExcludes {
				assert.NotContains(t, got, excl)
			}

			gotAfterSiblingEdit, err := engine.ExtractTest(tt.file, tt.siblingEdited, tt.target)
			require.NoError(t, err)
			assert.Equal(t, got, gotAfterSiblingEdit)
		})
	}
}

func TestExtractTest_FailsClosedOnInvalidOrAmbiguous(t *testing.T) {
	tests := []struct {
		name   string
		file   string
		src    string
		target string
	}{
		{
			name:   "missing go function",
			file:   "internal/calc/calc_test.go",
			src:    "package calc_test\nimport \"testing\"\nfunc TestOther(t *testing.T) {}\n",
			target: "TestMissing",
		},
		{
			name:   "malformed go syntax",
			file:   "internal/calc/calc_test.go",
			src:    "package calc_test\nfunc TestAdd(t *testing.T) {\n",
			target: "TestAdd",
		},
		{
			name:   "missing python function",
			file:   "tests/test_calc.py",
			src:    "def test_other():\n    assert True\n",
			target: "test_missing",
		},
		{
			name:   "ambiguous duplicate python function",
			file:   "tests/test_calc.py",
			src:    "def test_dup():\n    assert 1\n\ndef test_dup():\n    assert 2\n",
			target: "test_dup",
		},
		{
			name:   "missing javascript test",
			file:   "src/calc.test.ts",
			src:    `test("other", () => { expect(1).toBe(1); });`,
			target: "missing",
		},
		{
			name:   "malformed javascript unclosed call",
			file:   "src/calc.test.ts",
			src:    `test("broken", () => { expect(1).toBe(1);`,
			target: "broken",
		},
		{
			name:   "ambiguous duplicate javascript test",
			file:   "src/calc.test.ts",
			src:    `test("dup", () => {}); test("dup", () => {});`,
			target: "dup",
		},
		{
			name:   "missing stub test",
			file:   "tests/add_test.stub",
			src:    "acme.add TestOther pass\n",
			target: "TestMissing",
		},
		{
			name:   "ambiguous duplicate stub test",
			file:   "tests/add_test.stub",
			src:    "acme.add TestDup pass\nacme.add TestDup fail\n",
			target: "TestDup",
		},
		{
			name:   "empty test name",
			file:   "internal/calc/calc_test.go",
			src:    "package calc_test\nfunc TestAdd(t *testing.T) {}\n",
			target: "",
		},
		{
			name:   "unsupported extension",
			file:   "testdata/fixture.json",
			src:    `{"name":"TestAdd"}`,
			target: "TestAdd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := engine.ExtractTest(tt.file, tt.src, tt.target)
			require.Error(t, err)
		})
	}
}

func TestTestMatchesJUnit_MatchesAndRejectsPerLanguage(t *testing.T) {
	tests := []struct {
		name      string
		ownedName string
		junitName string
		want      bool
	}{
		{name: "go top-level exact", ownedName: "TestAdd", junitName: "github.com/acme/calc.TestAdd", want: true},
		{name: "go subtest", ownedName: "TestAdd", junitName: "github.com/acme/calc.TestAdd/positive", want: true},
		{name: "go prefix trap rejected", ownedName: "TestAdd", junitName: "github.com/acme/calc.TestAddMore"},
		{name: "go suite method", ownedName: "CalcSuite.TestAdd", junitName: "github.com/acme/calc.TestCalcSuite/TestAdd", want: true},
		{name: "go suite subtest", ownedName: "CalcSuite.TestAdd", junitName: "github.com/acme/calc.TestCalcSuite/TestAdd/case_1", want: true},
		{name: "go suite wrong method rejected", ownedName: "CalcSuite.TestAdd", junitName: "github.com/acme/calc.TestCalcSuite/TestSub"},
		{name: "python function exact", ownedName: "test_add", junitName: "tests.test_calc.test_add", want: true},
		{name: "python parametrized", ownedName: "test_add", junitName: "tests.test_calc.test_add[1-2]", want: true},
		{name: "python prefix trap rejected", ownedName: "test_add", junitName: "tests.test_calc.test_add_more"},
		{name: "python class method", ownedName: "TestCalc.test_add", junitName: "tests.test_calc.TestCalc.test_add", want: true},
		{name: "python wrong class rejected", ownedName: "TestCalc.test_add", junitName: "tests.test_calc.TestOther.test_add"},
		{name: "node test name", ownedName: "adds numbers", junitName: "src/calc.test.ts > calc > adds numbers", want: true},
		{name: "node suite and test name", ownedName: "calc > adds numbers", junitName: "src/calc.test.ts > calc > adds numbers", want: true},
		{name: "node prefix trap rejected", ownedName: "adds numbers", junitName: "src/calc.test.ts > calc > adds numbers twice"},
		{name: "stub short name", ownedName: "TestAdd", junitName: "acme.add.TestAdd", want: true},
		{name: "stub full name", ownedName: "acme.add.TestAdd", junitName: "acme.add.TestAdd", want: true},
		{name: "stub mismatch rejected", ownedName: "TestAdd", junitName: "acme.add.TestAddRejectsNegative"},
		{name: "empty owned rejected", ownedName: "", junitName: "acme.add.TestAdd"},
		{name: "empty junit rejected", ownedName: "TestAdd", junitName: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, engine.TestMatchesJUnit(tt.ownedName, tt.junitName))
		})
	}
}

func TestQATestManifestAndOwnership_PerTestEntries(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	const manifest = `{
		"files": [],
		"supplementary_files": [],
		"tests": [
			{"file": "./internal/calc/calc_test.go", "name": "TestAdd"}
		],
		"supplementary_tests": [
			{"file": "./internal/calc/calc_test.go", "name": "TestExisting"}
		]
	}`
	require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(manifest), 0o644))

	qa, err := engine.LoadQATestManifest(base)
	require.NoError(t, err)
	assert.Equal(t, []engine.QATest{{File: "internal/calc/calc_test.go", Name: "TestAdd"}}, qa.Tests)
	assert.Equal(t, []engine.QATest{{File: "internal/calc/calc_test.go", Name: "TestExisting"}}, qa.SupplementaryTests)

	criteria := engine.Criteria{
		Criteria: []engine.Criterion{
			{
				ID:   "AC1",
				Text: "adds numbers",
				Tests: []engine.TestRef{
					{
						ID:        "AC1-happy",
						Level:     engine.LevelUnit,
						Kind:      engine.KindHappy,
						File:      "internal/calc/calc_test.go",
						JUnitName: "github.com/acme/calc.TestAdd",
					},
					{
						ID:        "AC1-retained",
						Level:     engine.LevelUnit,
						Kind:      engine.KindHappy,
						File:      "internal/calc/calc_test.go",
						JUnitName: "github.com/acme/calc.TestExisting",
						Proof:     "retained",
					},
				},
			},
		},
	}

	problems := engine.QAOwnershipProblems(criteria, qa)
	assert.Empty(t, problems)
}

func TestQATestManifestAndOwnership_RejectsInvalidAndOverlapping(t *testing.T) {
	badManifests := []struct {
		name string
		body string
	}{
		{
			name: "dirty path in tests",
			body: `{"files":[],"tests":[{"file":"../escape_test.go","name":"TestAdd"}]}`,
		},
		{
			name: "glob path in tests",
			body: `{"files":[],"tests":[{"file":"tests/**","name":"TestAdd"}]}`,
		},
		{
			name: "dirty path in supplementary_tests",
			body: `{"files":[],"supplementary_tests":[{"file":"tests/","name":"TestAdd"}]}`,
		},
		{
			name: "empty name in tests",
			body: `{"files":[],"tests":[{"file":"pkg/calc_test.go","name":"   "}]}`,
		},
		{
			name: "empty name in supplementary_tests",
			body: `{"files":[],"supplementary_tests":[{"file":"pkg/calc_test.go","name":""}]}`,
		},
		{
			name: "overlapping test in tests and supplementary_tests",
			body: `{"files":[],"tests":[{"file":"pkg/calc_test.go","name":"TestAdd"}],"supplementary_tests":[{"file":"./PKG/CALC_TEST.GO","name":"TestAdd"}]}`,
		},
	}

	for _, tt := range badManifests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(tt.body), 0o644))

			_, err := engine.LoadQATestManifest(base)
			require.Error(t, err)
		})
	}

	t.Run("red criterion cannot use supplementary_tests or unmatched name", func(t *testing.T) {
		qa := engine.QATests{
			Tests:              []engine.QATest{{File: "pkg/calc_test.go", Name: "TestAdd"}},
			SupplementaryTests: []engine.QATest{{File: "pkg/calc_test.go", Name: "TestRegression"}},
		}
		criteria := engine.Criteria{
			Criteria: []engine.Criterion{
				{
					ID:   "AC1",
					Text: "checks ownership",
					Tests: []engine.TestRef{
						{
							ID:        "T-supp-as-red",
							Level:     engine.LevelUnit,
							Kind:      engine.KindHappy,
							File:      "pkg/calc_test.go",
							JUnitName: "github.com/acme/pkg.TestRegression",
						},
						{
							ID:        "T-unowned-sibling",
							Level:     engine.LevelUnit,
							Kind:      engine.KindNegative,
							File:      "pkg/calc_test.go",
							JUnitName: "github.com/acme/pkg.TestBuilderOwned",
						},
					},
				},
			},
		}

		problems := engine.QAOwnershipProblems(criteria, qa)
		require.Len(t, problems, 2, fmt.Sprintf("got problems: %v", problems))
	})
}
