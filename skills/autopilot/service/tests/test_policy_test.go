package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	policyKey        = domain.IssueKey("ACM-167")
	policyRepo       = "acme-policy"
	policyProduct    = "widgets"
	policyTimeout    = 30 * time.Second
	policyAddFile    = "tests/add_test.stub"
	policyOldFile    = "tests/old_test.stub"
	policySharedFile = "tests/calc_test.stub"
	policyTestAdd    = "acme.add.TestAdd"
	policyTestAddNeg = "acme.add.TestAddRejectsNegative"
	policyQAStubs    = "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/add.txt\n"
	policyBaseOld    = "acme.core TestOld1 pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\nacme.core TestOld4 pass\nacme.core TestOld5 pass\n"
	policyBaseShared = "acme.calc TestCalcBase pass\n"
)

type TestPolicySuite struct {
	Suite
	stub       *StubProfile
	runs       *repository.Run
	verdicts   *repository.Verdict
	parentRoot string
	caseSeq    int
	base       string
	checkout   string
	goModDir   string
	root       string
	mainSHA    string
	registry   config.Registry
	uc         *usecase.Gate
}

func TestTestPolicySuite(t *testing.T) {
	suite.Run(t, new(TestPolicySuite))
}

func (s *TestPolicySuite) SetupTest() {
	s.Suite.SetupTest()
	s.parentRoot = s.T().TempDir()
	s.caseSeq = 0
	s.initFixture()
}

func (s *TestPolicySuite) initFixture() {
	s.root = filepath.Join(s.parentRoot, fmt.Sprintf("case-%d", s.caseSeq))
	s.caseSeq++
	s.goModDir = filepath.Join(s.root, "go-profile")
	s.Require().NoError(os.MkdirAll(s.goModDir, 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(s.goModDir, "go.mod"), []byte("module example.test/policy\n\ngo 1.27\n"), 0o644))
	s.registry = config.Registry{
		Projects: []config.Project{
			{
				SlackChannel: policyProduct,
				LinearTeam:   "ACM",
				Repos:        []config.Repo{{Name: policyRepo, DefaultBranch: "main"}},
			},
		},
	}

	origin := filepath.Join(s.root, "origin.git")
	s.git(s.root, "init", "--quiet", "--bare", "-b", "main", origin)
	s.base = filepath.Join(s.root, "runs", string(policyKey))
	s.checkout = filepath.Join(s.base, policyRepo)
	s.git(s.root, "clone", "--quiet", origin, s.checkout)
	s.git(s.checkout, "checkout", "--quiet", "-b", "main")
	s.mainSHA = s.commit("main", map[string]string{
		policyOldFile:    policyBaseOld,
		policySharedFile: policyBaseShared,
		"src/core.txt":   "core\n",
	})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "-b", "kim/acm-167")
	s.Require().NoError(os.MkdirAll(engine.RunFolder(s.base), 0o755))

	s.writeCriteria(engine.Criteria{
		Criteria: []engine.Criterion{
			{
				ID:        "AC1",
				Text:      "adds two numbers",
				HasInputs: true,
				Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: policyAddFile, JUnitName: policyTestAdd},
					{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: policyAddFile, JUnitName: policyTestAddNeg},
				},
			},
		},
	})
	s.writeManifest(engine.QATests{Files: []string{policyAddFile}})

	s.stub = &StubProfile{}
	s.runs = repository.NewRun(s.DB)
	s.verdicts = repository.NewVerdict(s.DB)
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey:  policyKey,
		Product:   policyProduct,
		ChannelID: "C1",
		RequestTS: "1.1",
		ThreadTS:  "1.1",
		Phase:     "planning",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetSession(s.Ctx, policyKey, "sess-1", s.base, s.Clock.Now()))
	s.uc = s.newPolicyGate(s.detectWithOverrides)
}

func (s *TestPolicySuite) TearDownTest() {
	s.Equal(1, s.worktreeCount(), "the gate left a temporary worktree behind")
	s.Suite.TearDownTest()
}

func (s *TestPolicySuite) resetFixture() {
	s.Equal(1, s.worktreeCount(), "the gate left a temporary worktree behind")
	s.Require().NoError(s.DB.Close())
	s.Clock = &Clock{now: StartTime}
	s.DBPath = filepath.Join(s.parentRoot, fmt.Sprintf("db-%d-%s", s.caseSeq, repository.DBFileName))
	db, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	s.DB = db
	s.initFixture()
}

func (s *TestPolicySuite) detectWithOverrides(_ string, overrides map[string]string) (gate.Detected, error) {
	p, err := profile.Detect(s.goModDir, overrides)
	if err != nil {
		return gate.Detected{}, err
	}
	return gate.Detected{
		Profile:         s.stub,
		Language:        profile.LanguageGo,
		Floors:          p.Floors,
		SkipMarkers:     []*regexp.Regexp{regexp.MustCompile(fmt.Sprintf(`\.%s(f|Now)?\(`, "Skip"))},
		CriticalModules: p.CriticalModules,
	}, nil
}

func (s *TestPolicySuite) newPolicyGate(detect gate.DetectFunc) *usecase.Gate {
	return usecase.NewGate(usecase.GateData{
		Registry: s.registry,
		Runs:     s.runs,
		Verdicts: s.verdicts,
		Checker:  gate.New(gate.Data{Detect: detect, Timeout: policyTimeout}),
		Now:      s.Clock.Now,
	})
}

func (s *TestPolicySuite) git(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Kim Tester", "GIT_AUTHOR_EMAIL=kim@example.test",
		"GIT_COMMITTER_NAME=Kim Tester", "GIT_COMMITTER_EMAIL=kim@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	s.Require().NoError(err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func (s *TestPolicySuite) worktreeCount() int {
	out := s.git(s.checkout, "worktree", "list", "--porcelain")
	count := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			count++
		}
	}
	return count
}

func (s *TestPolicySuite) commit(message string, files map[string]string) string {
	for rel, content := range files {
		path := filepath.Join(s.checkout, rel)
		if content == "" {
			s.Require().NoError(os.Remove(path))
			continue
		}
		s.Require().NoError(os.MkdirAll(filepath.Dir(path), 0o755))
		s.Require().NoError(os.WriteFile(path, []byte(content), 0o644))
	}
	s.git(s.checkout, "add", "-A")
	s.git(s.checkout, "commit", "--quiet", "-m", message)
	return s.git(s.checkout, "rev-parse", "HEAD")
}

func (s *TestPolicySuite) writeCriteria(c engine.Criteria) {
	body, err := json.Marshal(c)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), body, 0o644))
}

func (s *TestPolicySuite) writeManifest(q engine.QATests) {
	body, err := json.Marshal(q)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), body, 0o644))
}

func (s *TestPolicySuite) writeDeletedTests(raw string) {
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "deleted-tests.json"), []byte(raw), 0o644))
}

func policyImplFiles(overrides map[string]string) map[string]string {
	files := map[string]string{
		"src/add.txt":           "add\n",
		".stub/coverage.xml":    "<coverage line-rate=\"0.9\"></coverage>\n",
		".stub/diff-cover.json": `{"lines":10,"missing":1,"percent":90}`,
		".stub/mutation.json":   `{"killed":8,"survived":2}`,
	}
	for k, v := range overrides {
		files[k] = v
	}
	return files
}

func (s *TestPolicySuite) proveStandardRed(implOverrides map[string]string) string {
	qaSHA := s.commit("qa tests", map[string]string{policyAddFile: policyQAStubs})
	_, err := s.uc.Red(s.Ctx, policyKey, policyRepo, qaSHA)
	s.Require().NoError(err)
	return s.commit("impl", policyImplFiles(implOverrides))
}

func policyCheckOf(v domain.Verdict, name string) domain.CheckResult {
	for _, c := range v.Checks {
		if c.Name == name {
			return c
		}
	}
	return domain.CheckResult{}
}

func (s *TestPolicySuite) TestTestCount_PassesWithNamedDeletions() {
	head := s.proveStandardRed(map[string]string{
		policyOldFile: "acme.core TestOld1 pass\nacme.core TestOld2 pass\n",
	})
	s.writeDeletedTests(`{
		"deletions": [
			{"junit_name": "acme.core.TestOld3", "reason": "duplicate of TestOld1"},
			{"junit_name": "acme.core.TestOld4", "reason": "obsolete markup check"},
			{"junit_name": "acme.core.TestOld5", "reason": "covered by unit table"}
		]
	}`)

	verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

	s.Require().NoError(err)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	check := policyCheckOf(verdict, gate.CheckTestCount)
	s.Equal(domain.CheckPass, check.Status, check.Detail)
}

func (s *TestPolicySuite) TestTestCount_RejectsIncompleteMalformedAndSkipMarker() {
	tests := []struct {
		name           string
		implChanges    map[string]string
		deletedJSON    string
		wantDetailPart string
	}{
		{
			name:        "malformed deletions file fails even without count drop",
			deletedJSON: `{"deletions":[{"junit_name":"acme.core.TestOld1","reason":""}]}`,
		},
		{
			name: "incomplete deletions fails naming unlisted removed test",
			implChanges: map[string]string{
				policyOldFile: "acme.core TestOld1 pass\nacme.core TestOld2 pass\n",
			},
			deletedJSON: `{
				"deletions": [
					{"junit_name": "acme.core.TestOld3", "reason": "duplicate"},
					{"junit_name": "acme.core.TestOld5", "reason": "duplicate"}
				]
			}`,
			wantDetailPart: "acme.core.TestOld4",
		},
		{
			name: "missing deletions file fails on count drop",
			implChanges: map[string]string{
				policyOldFile: "acme.core TestOld1 pass\nacme.core TestOld2 pass\n",
			},
		},
		{
			name: "new skip marker fails even when all deletions are named",
			implChanges: map[string]string{
				policyOldFile:     "acme.core TestOld1 pass\nacme.core TestOld2 pass\n",
				"tests/skip_test": fmt.Sprintf("t.%s(\"later\")\n", "Skip"),
			},
			deletedJSON: `{
				"deletions": [
					{"junit_name": "acme.core.TestOld3", "reason": "duplicate"},
					{"junit_name": "acme.core.TestOld4", "reason": "duplicate"},
					{"junit_name": "acme.core.TestOld5", "reason": "duplicate"}
				]
			}`,
			wantDetailPart: "new skip marker",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.resetFixture()
			head := s.proveStandardRed(tt.implChanges)
			if tt.deletedJSON != "" {
				s.writeDeletedTests(tt.deletedJSON)
			}

			verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

			s.Require().NoError(err)
			check := policyCheckOf(verdict, gate.CheckTestCount)
			s.Equal(domain.CheckFail, check.Status, "%+v", verdict.Checks)
			if tt.wantDetailPart != "" {
				s.Contains(check.Detail, tt.wantDetailPart)
			}
		})
	}
}

func (s *TestPolicySuite) TestDiffCoverage_CapsOverrideAt80AndKeepsManualQA50() {
	s.Run("override above 80 caps floor at 80", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"diff_coverage_min": "95"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			".stub/diff-cover.json": `{"lines":10,"missing":2,"percent":80}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		check := policyCheckOf(verdict, gate.CheckDiffCoverage)
		s.Equal(domain.CheckPass, check.Status, check.Detail)
		s.Contains(check.Detail, "floor 80%")
	})

	s.Run("gate clamps detected floor above 80 directly", func() {
		s.resetFixture()
		s.uc = s.newPolicyGate(func(dir string, overrides map[string]string) (gate.Detected, error) {
			det, err := s.stub.Detect(dir, overrides)
			det.Floors.DiffCoverageMin = 95
			return det, err
		})
		head := s.proveStandardRed(map[string]string{
			".stub/diff-cover.json": `{"lines":10,"missing":2,"percent":80}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		check := policyCheckOf(verdict, gate.CheckDiffCoverage)
		s.Equal(domain.CheckPass, check.Status, check.Detail)
		s.Contains(check.Detail, "floor 80%")
	})

	s.Run("manual-qa repo keeps 50 percent default", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].Test = config.RepoTest{Start: "make run", URL: "http://box.local:8000"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			".stub/diff-cover.json": `{"lines":10,"missing":5,"percent":50}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		check := policyCheckOf(verdict, gate.CheckDiffCoverage)
		s.Equal(domain.CheckPass, check.Status, check.Detail)
		s.Contains(check.Detail, "floor 50%")
	})
}

func (s *TestPolicySuite) TestDiffCoverage_FailsBelowEffectiveFloor() {
	s.Run("below capped 80 floor with 95 override", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"diff_coverage_min": "95"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			".stub/diff-cover.json": `{"lines":20,"missing":5,"percent":75}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		check := policyCheckOf(verdict, gate.CheckDiffCoverage)
		s.Equal(domain.CheckFail, check.Status, check.Detail)
		s.Contains(check.Detail, "below the floor of 80%")
	})

	s.Run("below manual-qa 50 floor", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].Test = config.RepoTest{Start: "make run", URL: "http://box.local:8000"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			".stub/diff-cover.json": `{"lines":10,"missing":6,"percent":40}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		check := policyCheckOf(verdict, gate.CheckDiffCoverage)
		s.Equal(domain.CheckFail, check.Status, check.Detail)
		s.Contains(check.Detail, "below the floor of 50%")
	})
}

type policyFailingMutationProfile struct {
	*StubProfile
}

func (p *policyFailingMutationProfile) Mutation(context.Context, profile.Dirs, []string) (profile.Mutation, error) {
	return profile.Mutation{}, &profile.CouldNotRunError{Step: "mutation", ExitCode: 2}
}

func (s *TestPolicySuite) TestMutation_NotApplicableByDefaultAndDiagnosticOnCriticalModules() {
	s.Run("default skips mutation without running tool", func() {
		s.resetFixture()
		head := s.proveStandardRed(map[string]string{
			".stub/mutation.json": `{"killed":1,"survived":9}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.True(verdict.Passed(), "%+v", verdict.Checks)
		check := policyCheckOf(verdict, gate.CheckMutation)
		s.Equal(domain.CheckNotApplicable, check.Status, check.Detail)
		s.Empty(s.stub.MutationFiles())
	})

	s.Run("manual-qa skips mutation even with critical_modules", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].Test = config.RepoTest{Start: "make run", URL: "http://box.local:8000"}
		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			".stub/mutation.json": `{"killed":1,"survived":9}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.True(verdict.Passed(), "%+v", verdict.Checks)
		check := policyCheckOf(verdict, gate.CheckMutation)
		s.Equal(domain.CheckNotApplicable, check.Status, check.Detail)
		s.Empty(s.stub.MutationFiles())
	})

	s.Run("critical_modules filters files and reports non-blocking diagnostic", func() {
		s.resetFixture()
		det, err := gate.DetectProfile(s.goModDir, map[string]string{"critical_modules": "src/critical"})
		s.Require().NoError(err)
		s.Equal([]string{"src/critical"}, det.CriticalModules)

		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "src/critical"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			"src/critical/a.code":   "a\n",
			"src/other/b.code":      "b\n",
			".stub/coverage-files":  "src/critical/a.code src/other/b.code\n",
			".stub/mutation.json":   `{"killed":4,"survived":6}`,
			".stub/diff-cover.json": `{"lines":10,"missing":1,"percent":90}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.True(verdict.Passed(), "%+v", verdict.Checks)
		check := policyCheckOf(verdict, gate.CheckMutation)
		s.Equal(domain.CheckDiagnostic, check.Status, check.Detail)
		s.Contains(check.Detail, "40.0%")
		s.Require().Len(s.stub.MutationFiles(), 1)
		s.Equal([]string{"src/critical/a.code"}, s.stub.MutationFiles()[0])
	})

	s.Run("critical_modules with no matching changed files is n/a", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "src/critical"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			"src/other/b.code":     "b\n",
			".stub/coverage-files": "src/other/b.code\n",
			".stub/mutation.json":  `{"killed":1,"survived":9}`,
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.True(verdict.Passed(), "%+v", verdict.Checks)
		check := policyCheckOf(verdict, gate.CheckMutation)
		s.Equal(domain.CheckNotApplicable, check.Status, check.Detail)
		s.Empty(s.stub.MutationFiles())
	})
}

func (s *TestPolicySuite) TestMutation_NonBlockingDiagnosticOnTimeoutAndToolError() {
	s.True(domain.Verdict{
		Checks: []domain.CheckResult{{Name: gate.CheckMutation, Status: domain.CheckDiagnostic}},
	}.Passed())

	s.Run("timeout on critical module is non-blocking diagnostic", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
		s.uc = s.newPolicyGate(s.detectWithOverrides)
		head := s.proveStandardRed(map[string]string{
			".stub/mutation-timeout": "1\n",
		})

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.True(verdict.Passed(), "%+v", verdict.Checks)
		check := policyCheckOf(verdict, gate.CheckMutation)
		s.Equal(domain.CheckDiagnostic, check.Status, check.Detail)
	})

	s.Run("tool error on critical module is non-blocking diagnostic", func() {
		s.resetFixture()
		s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
		s.uc = s.newPolicyGate(func(dir string, overrides map[string]string) (gate.Detected, error) {
			det, err := s.detectWithOverrides(dir, overrides)
			if err != nil {
				return gate.Detected{}, err
			}
			det.Profile = &policyFailingMutationProfile{StubProfile: s.stub}
			return det, nil
		})
		head := s.proveStandardRed(nil)

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.True(verdict.Passed(), "%+v", verdict.Checks)
		check := policyCheckOf(verdict, gate.CheckMutation)
		s.Equal(domain.CheckDiagnostic, check.Status, check.Detail)
	})
}

type policyWorkRepo struct {
	base string
	repo string
	head string
}

func (s *TestPolicySuite) newSharedWorkRepo() policyWorkRepo {
	base := s.T().TempDir()
	repo := filepath.Join(base, "api")
	s.Require().NoError(os.MkdirAll(repo, 0o755))
	s.git(repo, "init", "-b", "main")
	s.writeFile(filepath.Join(repo, "go.mod"), "module example.test/calc\n\ngo 1.27\n")
	s.writeFile(filepath.Join(repo, "internal/calc/calc.go"), "package calc\n\nfunc Add(a, b int) int { return a + b }\n")
	s.writeFile(filepath.Join(repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatal("existing")
	}
}

func TestAdd(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("add")
	}
}

func TestAddOverflow(t *testing.T) {
	if 2+2 != 4 {
		t.Fatal("overflow")
	}
}
`)
	s.writeFile(filepath.Join(repo, "tests/test_calc.py"), `def test_existing():
    assert 1 == 1

def test_add():
    assert 1 + 2 == 3
`)
	s.writeFile(filepath.Join(repo, "src/calc.test.ts"), `test("existing", () => {
  expect(1).toBe(1);
});

test("adds numbers", () => {
  expect(1 + 2).toBe(3);
});
`)
	s.git(repo, "add", ".")
	s.git(repo, "commit", "--quiet", "-m", "initial shared feature test files")
	head := s.git(repo, "rev-parse", "HEAD")

	s.Require().NoError(os.MkdirAll(engine.RunFolder(base), 0o755))
	s.writeFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), `{
		"files": [],
		"supplementary_files": [],
		"tests": [
			{"file": "internal/calc/calc_test.go", "name": "TestAdd"},
			{"file": "tests/test_calc.py", "name": "test_add"},
			{"file": "src/calc.test.ts", "name": "adds numbers"}
		],
		"supplementary_tests": [
			{"file": "internal/calc/calc_test.go", "name": "TestAddOverflow"}
		]
	}`)
	return policyWorkRepo{base: base, repo: repo, head: head}
}

func (s *TestPolicySuite) writeFile(path, content string) {
	s.Require().NoError(os.MkdirAll(filepath.Dir(path), 0o755))
	s.Require().NoError(os.WriteFile(path, []byte(content), 0o644))
}

func (s *TestPolicySuite) runEngine(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := cli.RunEngine(args, cli.Env{}, &out, &errOut)
	return code, out.String(), errOut.String()
}

func (s *TestPolicySuite) TestWorkAndCriteria_SharedFeatureTestFilePerTestOwnership() {
	w := s.newSharedWorkRepo()

	s.writeFile(filepath.Join(w.repo, "internal/calc/calc.go"), "package calc\n\nfunc Add(a, b int) int { return a + b }\nfunc Sub(a, b int) int { return a - b }\n")
	s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	t.Log("builder updated non-qa test")
}

func TestAdd(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("add")
	}
}

func TestAddOverflow(t *testing.T) {
	if 2+2 != 4 {
		t.Fatal("overflow")
	}
}

func TestBuilderAdded(t *testing.T) {
	if 3-1 != 2 {
		t.Fatal("sub")
	}
}
`)
	s.writeFile(filepath.Join(w.repo, "tests/test_calc.py"), `def test_existing():
    assert 2 == 2

def test_add():
    assert 1 + 2 == 3

def test_builder_added():
    assert 3 - 1 == 2
`)
	s.writeFile(filepath.Join(w.repo, "src/calc.test.ts"), `test("existing", () => {
  expect(2).toBe(2);
});

test("adds numbers", () => {
  expect(1 + 2).toBe(3);
});

test("builder added", () => {
  expect(3 - 1).toBe(2);
});
`)

	code, out, errOut := s.runEngine("work", "check", "--repo", w.repo, "--base", w.base, "--sha", w.head, "--role", "builder")
	s.Equal(cli.ExitOK, code, errOut)
	s.Equal("work ok\n", out)

	s.git(w.repo, "add", ".")
	s.git(w.repo, "commit", "--quiet", "-m", "builder edits non-qa tests")
	w.head = s.git(w.repo, "rev-parse", "HEAD")

	s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	t.Log("builder updated non-qa test")
}

func TestAdd(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("add")
	}
}

func TestAddOverflow(t *testing.T) {
	if 2+2 != 4 {
		t.Fatal("overflow")
	}
}

func TestBuilderAdded(t *testing.T) {
	if 3-1 != 2 {
		t.Fatal("sub")
	}
}

func TestAddRegression(t *testing.T) {
	if 0+0 != 0 {
		t.Fatal("zero")
	}
}
`)
	s.writeFile(filepath.Join(engine.RunFolder(w.base), "qa-tests.json"), `{
		"files": [],
		"supplementary_files": [],
		"tests": [
			{"file": "internal/calc/calc_test.go", "name": "TestAdd"},
			{"file": "tests/test_calc.py", "name": "test_add"},
			{"file": "src/calc.test.ts", "name": "adds numbers"}
		],
		"supplementary_tests": [
			{"file": "internal/calc/calc_test.go", "name": "TestAddOverflow"},
			{"file": "internal/calc/calc_test.go", "name": "TestAddRegression"}
		]
	}`)

	code, out, errOut = s.runEngine("work", "check", "--repo", w.repo, "--base", w.base, "--sha", w.head, "--role", "qa", "--zone", "internal/calc/calc_test.go")
	s.Equal(cli.ExitOK, code, errOut)
	s.Equal("work ok\n", out)

	criteriaPath := filepath.Join(engine.RunFolder(w.base), "criteria.json")
	s.writeFile(criteriaPath, `{
		"criteria": [
			{
				"id": "AC1",
				"text": "adds two numbers",
				"has_inputs": false,
				"tests": [
					{
						"id": "AC1-happy",
						"level": "unit",
						"kind": "happy",
						"file": "internal/calc/calc_test.go",
						"junit_name": "example.test/calc/internal/calc.TestAdd"
					}
				]
			}
		]
	}`)

	code, out, errOut = s.runEngine("criteria", "check", criteriaPath, "--repo", w.repo, "--base", w.base)
	s.Equal(cli.ExitOK, code, errOut)
	s.Equal("criteria ok\n", out)
}

func (s *TestPolicySuite) TestWorkAndMerge_RefusesTamperingAndMissingPerTestOwnership() {
	tamperCases := []struct {
		name   string
		mutate func(w policyWorkRepo)
	}{
		{
			name: "builder edits QA-owned Go test",
			mutate: func(w policyWorkRepo) {
				s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatal("existing")
	}
}

func TestAdd(t *testing.T) {
	if 1+2 != 999 {
		t.Fatal("weakened")
	}
}

func TestAddOverflow(t *testing.T) {
	if 2+2 != 4 {
		t.Fatal("overflow")
	}
}
`)
			},
		},
		{
			name: "builder renames QA-owned Go test",
			mutate: func(w policyWorkRepo) {
				s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatal("existing")
	}
}

func TestAddRenamed(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("add")
	}
}

func TestAddOverflow(t *testing.T) {
	if 2+2 != 4 {
		t.Fatal("overflow")
	}
}
`)
			},
		},
		{
			name: "builder deletes QA-owned Go test",
			mutate: func(w policyWorkRepo) {
				s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatal("existing")
	}
}

func TestAddOverflow(t *testing.T) {
	if 2+2 != 4 {
		t.Fatal("overflow")
	}
}
`)
			},
		},
		{
			name: "builder edits QA-owned supplementary Go test",
			mutate: func(w policyWorkRepo) {
				s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatal("existing")
	}
}

func TestAdd(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("add")
	}
}

func TestAddOverflow(t *testing.T) {
	t.Log("weakened overflow")
}
`)
			},
		},
		{
			name: "builder edits QA-owned Python test",
			mutate: func(w policyWorkRepo) {
				s.writeFile(filepath.Join(w.repo, "tests/test_calc.py"), `def test_existing():
    assert 1 == 1

def test_add():
    assert True
`)
			},
		},
		{
			name: "builder edits QA-owned TypeScript test",
			mutate: func(w policyWorkRepo) {
				s.writeFile(filepath.Join(w.repo, "src/calc.test.ts"), `test("existing", () => {
  expect(1).toBe(1);
});

test("adds numbers", () => {
  expect(true).toBe(true);
});
`)
			},
		},
	}

	for _, tt := range tamperCases {
		s.Run(tt.name, func() {
			w := s.newSharedWorkRepo()
			tt.mutate(w)

			code, _, errOut := s.runEngine("work", "check", "--repo", w.repo, "--base", w.base, "--sha", w.head, "--role", "builder")
			s.Equal(cli.ExitError, code, "expected refusal, got ok")
			s.NotEmpty(errOut)
		})
	}

	s.Run("criteria check rejects missing owned test in repo", func() {
		w := s.newSharedWorkRepo()
		s.writeFile(filepath.Join(engine.RunFolder(w.base), "qa-tests.json"), `{
			"files": [],
			"tests": [
				{"file": "internal/calc/calc_test.go", "name": "TestAdd"},
				{"file": "internal/calc/calc_test.go", "name": "TestDoesNotExist"}
			]
		}`)
		criteriaPath := filepath.Join(engine.RunFolder(w.base), "criteria.json")
		s.writeFile(criteriaPath, `{
			"criteria": [
				{
					"id": "AC1",
					"text": "adds two numbers",
					"has_inputs": false,
					"tests": [
						{
							"id": "AC1-happy",
							"level": "unit",
							"kind": "happy",
							"file": "internal/calc/calc_test.go",
							"junit_name": "example.test/calc/internal/calc.TestAdd"
						}
					]
				}
			]
		}`)

		code, _, errOut := s.runEngine("criteria", "check", criteriaPath, "--repo", w.repo, "--base", w.base)
		s.Equal(cli.ExitError, code, "expected missing owned test refusal")
		s.Contains(errOut, "TestDoesNotExist")
	})

	s.Run("merge handoff protects per-test shared files and forbids dropping or moving entries", func() {
		w := s.newSharedWorkRepo()
		s.git(w.repo, "checkout", "-b", "incoming")
		s.writeFile(filepath.Join(w.repo, "internal/calc/calc.go"), "package calc\n\nfunc Add(a, b int) int { return a + b + 1 }\n")
		s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	t.Log("incoming existing")
}

func TestAdd(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("incoming add")
	}
}
`)
		s.git(w.repo, "add", ".")
		s.git(w.repo, "commit", "--quiet", "-m", "incoming main")
		incoming := s.git(w.repo, "rev-parse", "HEAD")
		s.git(w.repo, "update-ref", "refs/remotes/origin/main", incoming)

		s.git(w.repo, "checkout", "main")
		s.writeFile(filepath.Join(w.repo, "internal/calc/calc.go"), "package calc\n\nfunc Add(a, b int) int { return a + b + 2 }\n")
		s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), `package calc_test

import "testing"

func TestExisting(t *testing.T) {
	t.Log("branch existing")
}

func TestAdd(t *testing.T) {
	if 1+2 != 3 {
		t.Fatal("branch add")
	}
}
`)
		s.git(w.repo, "add", ".")
		s.git(w.repo, "commit", "--quiet", "-m", "branch work")
		head := s.git(w.repo, "rev-parse", "HEAD")

		s.writeFile(filepath.Join(engine.RunFolder(w.base), "qa-tests.json"), `{
			"files": [],
			"tests": [{"file": "internal/calc/calc_test.go", "name": "TestAdd"}]
		}`)
		incomingManifest := filepath.Join(w.base, "incoming-qa-tests.json")
		s.writeFile(incomingManifest, `{
			"files": [],
			"tests": [{"file": "internal/calc/calc_test.go", "name": "TestAdd"}]
		}`)

		out, err := exec.Command("git", "-C", w.repo, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
		s.Require().Error(err, string(out))
		s.Require().Contains(string(out), "CONFLICT")

		autoConflict, err := os.ReadFile(filepath.Join(w.repo, "internal/calc/calc_test.go"))
		s.Require().NoError(err)

		s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), "package calc_test\n// builder tampered before merge capture\n")
		code, _, errOut := s.runEngine("work", "merge", "--repo", w.repo, "--base", w.base, "--sha", head, "--incoming", "origin/main", "--incoming-sha", incoming, "--incoming-qa-tests", incomingManifest)
		s.Equal(cli.ExitError, code, "builder tampering on per-test protected file must fail merge capture")
		s.Contains(errOut, "internal/calc/calc_test.go")

		s.writeFile(filepath.Join(w.repo, "internal/calc/calc_test.go"), string(autoConflict))
		s.writeFile(filepath.Join(w.repo, "internal/calc/calc.go"), "package calc\n\nfunc Add(a, b int) int { return a + b }\n")
		code, stdout, errOut := s.runEngine("work", "merge", "--repo", w.repo, "--base", w.base, "--sha", head, "--incoming", "origin/main", "--incoming-sha", incoming, "--incoming-qa-tests", incomingManifest)
		s.Require().Equal(cli.ExitOK, code, errOut)
		token := strings.TrimPrefix(strings.TrimSpace(stdout), "work baseline ")

		s.writeFile(filepath.Join(engine.RunFolder(w.base), "qa-tests.json"), `{"files":[],"tests":[]}`)
		code, _, _ = s.runEngine("work", "check", "--repo", w.repo, "--base", w.base, "--sha", head, "--role", "qa", "--baseline", token, "--zone", "internal/calc/calc_test.go")
		s.Equal(cli.ExitError, code, "dropping owned per-test entry during merge must fail")

		s.writeFile(filepath.Join(engine.RunFolder(w.base), "qa-tests.json"), `{
			"files": [],
			"tests": [],
			"supplementary_tests": [{"file": "internal/calc/calc_test.go", "name": "TestAdd"}]
		}`)
		code, _, _ = s.runEngine("work", "check", "--repo", w.repo, "--base", w.base, "--sha", head, "--role", "qa", "--baseline", token, "--zone", "internal/calc/calc_test.go")
		s.Equal(cli.ExitError, code, "moving owned per-test entry from tests to supplementary_tests must fail")
	})
}

func (s *TestPolicySuite) provePerTestRed() string {
	s.writeCriteria(engine.Criteria{
		Criteria: []engine.Criterion{
			{
				ID:        "AC1",
				Text:      "adds two numbers",
				HasInputs: true,
				Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: policySharedFile, JUnitName: "acme.calc.TestAdd"},
					{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: policySharedFile, JUnitName: "acme.calc.TestAddRejectsNegative"},
				},
			},
			{
				ID:   "AC2",
				Text: "keeps existing core check",
				Tests: []engine.TestRef{
					{ID: "T-ret", Level: engine.LevelUnit, Kind: engine.KindHappy, File: policyOldFile, JUnitName: "acme.core.TestOld1", Proof: "retained"},
				},
			},
		},
	})
	s.writeManifest(engine.QATests{
		Files: []string{},
		Tests: []engine.QATest{
			{File: policySharedFile, Name: "TestAdd"},
			{File: policySharedFile, Name: "TestAddRejectsNegative"},
		},
		SupplementaryTests: []engine.QATest{
			{File: policyOldFile, Name: "TestOld1"},
		},
	})
	qaSHA := s.commit("qa per-test in shared feature file", map[string]string{
		policySharedFile: fmt.Sprintf("%sacme.calc TestAdd needs:src/add.txt\nacme.calc TestAddRejectsNegative needs:src/add.txt\n", policyBaseShared),
	})
	_, err := s.uc.Red(s.Ctx, policyKey, policyRepo, qaSHA)
	s.Require().NoError(err)
	return qaSHA
}

func (s *TestPolicySuite) TestRedGreen_PerTestImmutabilityOnSharedFeatureFile() {
	s.provePerTestRed()

	s.writeManifest(engine.QATests{
		Files: []string{},
		Tests: []engine.QATest{
			{File: policySharedFile, Name: "TestAdd"},
			{File: policySharedFile, Name: "TestAddRejectsNegative"},
		},
		SupplementaryTests: []engine.QATest{
			{File: policyOldFile, Name: "TestOld1"},
			{File: policySharedFile, Name: "TestAddOverflow"},
		},
	})
	head := s.commit("impl and supplementary in shared file", policyImplFiles(map[string]string{
		policySharedFile: "acme.calc TestCalcBase pass\nacme.calc TestBuilderExtra pass\nacme.calc TestAdd needs:src/add.txt\nacme.calc TestAddRejectsNegative needs:src/add.txt\nacme.calc TestAddOverflow pass\n",
		policyOldFile:    fmt.Sprintf("%sacme.core TestOldHelper pass\n", policyBaseOld),
	}))

	verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

	s.Require().NoError(err)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckPass, policyCheckOf(verdict, gate.CheckRedGreen).Status)
	s.Equal(domain.CheckPass, policyCheckOf(verdict, gate.CheckCriteria).Status)
}

func (s *TestPolicySuite) TestRedGreen_RejectsAlteredDeletedOrDroppedPerTestProof() {
	s.Run("altering red-proven test fails red-green", func() {
		s.resetFixture()
		s.provePerTestRed()
		head := s.commit("weaken red test", policyImplFiles(map[string]string{
			policySharedFile: "acme.calc TestCalcBase pass\nacme.calc TestAdd pass\nacme.calc TestAddRejectsNegative needs:src/add.txt\n",
		}))

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.Equal(domain.CheckFail, policyCheckOf(verdict, gate.CheckRedGreen).Status)
	})

	s.Run("deleting red-proven test fails red-green", func() {
		s.resetFixture()
		s.provePerTestRed()
		head := s.commit("delete red test", policyImplFiles(map[string]string{
			policySharedFile: "acme.calc TestCalcBase pass\nacme.calc TestAddRejectsNegative needs:src/add.txt\n",
		}))

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.Equal(domain.CheckFail, policyCheckOf(verdict, gate.CheckRedGreen).Status)
	})

	s.Run("dropping red-proven test from qa-tests.json fails red-green", func() {
		s.resetFixture()
		s.provePerTestRed()
		s.writeManifest(engine.QATests{
			Files: []string{},
			Tests: []engine.QATest{
				{File: policySharedFile, Name: "TestAddRejectsNegative"},
			},
			SupplementaryTests: []engine.QATest{
				{File: policyOldFile, Name: "TestOld1"},
			},
		})
		head := s.commit("impl", policyImplFiles(nil))

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.Equal(domain.CheckFail, policyCheckOf(verdict, gate.CheckRedGreen).Status)
	})

	s.Run("altering retained per-test entry fails criteria", func() {
		s.resetFixture()
		s.provePerTestRed()
		head := s.commit("tamper retained test", policyImplFiles(map[string]string{
			policyOldFile: strings.Replace(policyBaseOld, "acme.core TestOld1 pass", "acme.core TestOld1 needs:src/add.txt", 1),
		}))

		verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

		s.Require().NoError(err)
		s.Equal(domain.CheckFail, policyCheckOf(verdict, gate.CheckCriteria).Status)
	})
}

type policyStabilityProfile struct {
	*StubProfile
	files    []string
	fullRuns []string
	flaky    bool
	nodeIDs  bool
}

func (p *policyStabilityProfile) TestID(repoDir string, c profile.JUnitCase) string {
	if p.nodeIDs {
		return fmt.Sprintf("%s > %s > %s", policyAddFile, c.Classname, c.Name)
	}
	return p.StubProfile.TestID(repoDir, c)
}

func (p *policyStabilityProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	p.fullRuns = append(p.fullRuns, filepath.Base(d.Out))
	return p.StubProfile.Tests(ctx, d)
}

func (p *policyStabilityProfile) StabilityTests(ctx context.Context, d profile.Dirs, files []string) (profile.TestRun, error) {
	p.files = append([]string(nil), files...)
	run, err := p.StubProfile.Tests(ctx, d)
	if err != nil || !p.flaky {
		return run, err
	}
	const flakyXML = `<testsuites><testsuite><testcase classname="acme.add" name="TestAdd"><failure message="assert false"/></testcase><testcase classname="acme.add" name="TestAddRejectsNegative"/></testsuite></testsuites>`
	if err := os.WriteFile(run.JUnit, []byte(flakyXML), 0o644); err != nil {
		return profile.TestRun{}, err
	}
	return run, nil
}

func (s *TestPolicySuite) configureStabilityLang(lang profile.Language, flaky bool) (*policyStabilityProfile, string) {
	isNode := lang == profile.LanguageNode
	addID := policyTestAdd
	negID := policyTestAddNeg
	if isNode {
		addID = fmt.Sprintf("%s > acme.add > TestAdd", policyAddFile)
		negID = fmt.Sprintf("%s > acme.add > TestAddRejectsNegative", policyAddFile)
		s.writeCriteria(engine.Criteria{
			Criteria: []engine.Criterion{
				{
					ID:        "AC1",
					Text:      "adds two numbers",
					HasInputs: true,
					Tests: []engine.TestRef{
						{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: policyAddFile, JUnitName: addID},
						{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: policyAddFile, JUnitName: negID},
					},
				},
			},
		})
	}
	sp := &policyStabilityProfile{StubProfile: s.stub, flaky: flaky, nodeIDs: isNode}
	s.uc = s.newPolicyGate(func(dir string, overrides map[string]string) (gate.Detected, error) {
		det, err := s.detectWithOverrides(dir, overrides)
		if err != nil {
			return gate.Detected{}, err
		}
		det.Language = lang
		det.Profile = sp
		return det, nil
	})
	return sp, addID
}

func (s *TestPolicySuite) TestStabilityGate_RepeatsScopedFilesForGoAndNode() {
	for _, lang := range []profile.Language{profile.LanguageGo, profile.LanguageNode} {
		s.Run(string(lang), func() {
			s.resetFixture()
			sp, _ := s.configureStabilityLang(lang, false)
			head := s.proveStandardRed(nil)
			sp.files = nil
			sp.fullRuns = nil

			verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

			s.Require().NoError(err)
			s.True(verdict.Passed(), "%+v", verdict.Checks)
			s.Equal([]string{policyAddFile}, sp.files)
			s.Equal([]string{"head"}, sp.fullRuns)
			s.Contains(policyCheckOf(verdict, gate.CheckTestsPass).Detail, "fresh criterion-file stability repeat:")
		})
	}
}

func (s *TestPolicySuite) TestStabilityGate_GoAndNodeFlakyAndCustomOverrideFallback() {
	for _, lang := range []profile.Language{profile.LanguageGo, profile.LanguageNode} {
		s.Run(fmt.Sprintf("%s flaky", lang), func() {
			s.resetFixture()
			sp, addID := s.configureStabilityLang(lang, true)
			head := s.proveStandardRed(nil)
			sp.files = nil
			sp.fullRuns = nil

			verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

			s.Require().NoError(err)
			s.Equal([]string{policyAddFile}, sp.files)
			s.Equal([]string{"head"}, sp.fullRuns)
			check := policyCheckOf(verdict, gate.CheckTestsPass)
			s.Equal(domain.CheckFail, check.Status)
			s.Contains(check.Detail, fmt.Sprintf("flaky: %s", addID))
		})

		s.Run(fmt.Sprintf("%s custom test override falls back to full suite", lang), func() {
			s.resetFixture()
			sp, _ := s.configureStabilityLang(lang, false)
			head := s.proveStandardRed(nil)
			s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"test": "custom suite"}
			sp.files = nil
			sp.fullRuns = nil
			s.uc = s.newPolicyGate(func(dir string, overrides map[string]string) (gate.Detected, error) {
				det, err := s.detectWithOverrides(dir, overrides)
				if err != nil {
					return gate.Detected{}, err
				}
				det.Language = lang
				det.Profile = sp
				return det, nil
			})

			verdict, err := s.uc.Run(s.Ctx, policyKey, policyRepo, head)

			s.Require().NoError(err)
			s.True(verdict.Passed(), "%+v", verdict.Checks)
			s.Empty(sp.files)
			s.Equal([]string{"head", "head-again"}, sp.fullRuns)
		})
	}
}

func (s *TestPolicySuite) startGateSocket() (string, func()) {
	sockDir, err := os.MkdirTemp("/tmp", "ap-pol-")
	s.Require().NoError(err)
	sockPath := filepath.Join(sockDir, "gate.sock")
	mux := socket.NewMux()
	mux.Register(socket.VerbGate, socket.NewGateHandler(s.uc))
	server, err := socket.NewServer(sockPath, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	return sockPath, func() {
		cancel()
		s.Require().NoError(<-done)
		s.Require().NoError(os.RemoveAll(sockDir))
	}
}

func (s *TestPolicySuite) TestGateCLI_PassesAcrossAllThreeHarnessesWithNewPolicies() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{
		"diff_coverage_min": "95",
		"critical_modules":  "src/critical",
	}
	s.uc = s.newPolicyGate(s.detectWithOverrides)

	s.provePerTestRed()
	s.writeManifest(engine.QATests{
		Files: []string{},
		Tests: []engine.QATest{
			{File: policySharedFile, Name: "TestAdd"},
			{File: policySharedFile, Name: "TestAddRejectsNegative"},
		},
		SupplementaryTests: []engine.QATest{
			{File: policyOldFile, Name: "TestOld1"},
			{File: policySharedFile, Name: "TestAddOverflow"},
		},
	})
	head := s.commit("impl with pruned tests capped floor and diagnostic mutation", policyImplFiles(map[string]string{
		policySharedFile:        "acme.calc TestCalcBase pass\nacme.calc TestAdd needs:src/add.txt\nacme.calc TestAddRejectsNegative needs:src/add.txt\nacme.calc TestAddOverflow pass\n",
		policyOldFile:           "acme.core TestOld1 pass\n",
		"src/critical/core.code": "critical\n",
		".stub/coverage-files":   "src/critical/core.code\n",
		".stub/diff-cover.json":  `{"lines":10,"missing":2,"percent":80}`,
		".stub/mutation.json":    `{"killed":4,"survived":6}`,
	}))
	s.writeDeletedTests(`{
		"deletions": [
			{"junit_name": "acme.core.TestOld2", "reason": "duplicate"},
			{"junit_name": "acme.core.TestOld3", "reason": "duplicate"},
			{"junit_name": "acme.core.TestOld4", "reason": "duplicate"},
			{"junit_name": "acme.core.TestOld5", "reason": "duplicate"}
		]
	}`)

	sockPath, stop := s.startGateSocket()
	defer stop()

	for _, harness := range []string{"claude", "opencode", "antigravity"} {
		s.Run(harness, func() {
			var out, errOut bytes.Buffer
			code := cli.Run([]string{"gate", string(policyKey), "--repo", policyRepo, "--sha", head}, cli.Env{
				Getenv: func(name string) string {
					switch name {
					case "AUTOPILOT_SOCKET":
						return sockPath
					case "AUTOPILOT_HARNESS":
						return harness
					default:
						return ""
					}
				},
				Getwd: func() (string, error) { return s.root, nil },
			}, &out, &errOut)

			s.Equal(cli.ExitOK, code, "%s%s", out.String(), errOut.String())
			s.Contains(out.String(), "gate PASS")
			s.Contains(out.String(), "red-green\tpass")
			s.Contains(out.String(), "diff-coverage\tpass")
			s.Contains(out.String(), "mutation\tdiagnostic")
			s.Contains(out.String(), "test-count\tpass")
		})
	}
}

func (s *TestPolicySuite) TestGateCLI_FailsAcrossAllThreeHarnessesOnPolicyViolation() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{
		"diff_coverage_min": "95",
		"critical_modules":  "src/critical",
	}
	s.uc = s.newPolicyGate(s.detectWithOverrides)

	head := s.proveStandardRed(map[string]string{
		policyOldFile:           "acme.core TestOld1 pass\nacme.core TestOld2 pass\n",
		"src/critical/core.code": "critical\n",
		".stub/coverage-files":   "src/critical/core.code\n",
		".stub/diff-cover.json":  `{"lines":20,"missing":5,"percent":75}`,
		".stub/mutation.json":    `{"killed":4,"survived":6}`,
	})
	s.writeDeletedTests(`{
		"deletions": [
			{"junit_name": "acme.core.TestOld3", "reason": "duplicate"},
			{"junit_name": "acme.core.TestOld5", "reason": "duplicate"}
		]
	}`)

	sockPath, stop := s.startGateSocket()
	defer stop()

	for _, harness := range []string{"claude", "opencode", "antigravity"} {
		s.Run(harness, func() {
			var out, errOut bytes.Buffer
			code := cli.Run([]string{"gate", string(policyKey), "--repo", policyRepo, "--sha", head}, cli.Env{
				Getenv: func(name string) string {
					switch name {
					case "AUTOPILOT_SOCKET":
						return sockPath
					case "AUTOPILOT_HARNESS":
						return harness
					default:
						return ""
					}
				},
				Getwd: func() (string, error) { return s.root, nil },
			}, &out, &errOut)

			s.Equal(cli.ExitError, code, out.String())
			s.Contains(out.String(), "gate FAIL")
			s.Contains(out.String(), "diff-coverage\tfail")
			s.Contains(out.String(), "below the floor of 80%")
			s.Contains(out.String(), "test-count\tfail")
			s.Contains(out.String(), "acme.core.TestOld4")
		})
	}
}
