package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/usecase"
	"github.com/sadensmol/autopilot/tests"
)

const (
	gateKey     = domain.IssueKey("ACM-11")
	gateRepo    = "acme-api"
	gateProduct = "widgets"

	addTestFile  = "tests/add_test.stub"
	oldTestFile  = "tests/old_test.stub"
	testAdd      = "acme.add.TestAdd"
	testAddNeg   = "acme.add.TestAddRejectsNegative"
	gateTimeout  = 30 * time.Second
	qaTestsAdded = "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/add.txt\n"
)

type GateTestSuite struct {
	tests.Suite
	stub     *tests.StubProfile
	runs     *repository.Run
	verdicts *repository.Verdict
	base     string
	checkout string
	mainSHA  string
	qaSHA    string
	root     string
	registry config.Registry
	uc       *usecase.Gate
}

func TestGateTestSuite(t *testing.T) {
	suite.Run(t, new(GateTestSuite))
}

func gateRegistry() config.Registry {
	var b config.Registry
	b.Projects = []config.Project{{
		SlackChannel: gateProduct, LinearTeam: "ACM",
		Repos: []config.Repo{{Name: gateRepo, DefaultBranch: "main"}},
	}}
	return b
}

func (s *GateTestSuite) SetupTest() {
	s.Suite.SetupTest()
	root := s.T().TempDir()
	s.root = root
	s.registry = gateRegistry()
	origin := filepath.Join(root, "origin.git")
	s.git(root, "init", "--quiet", "--bare", "-b", "main", origin)
	s.base = filepath.Join(root, "runs", string(gateKey))
	s.checkout = filepath.Join(s.base, gateRepo)
	s.git(root, "clone", "--quiet", origin, s.checkout)
	s.git(s.checkout, "checkout", "--quiet", "-b", "main")
	s.mainSHA = s.commit("main", map[string]string{
		oldTestFile:    "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n",
		"src/core.txt": "core\n",
	})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "-b", "kim/acm-11")
	s.Require().NoError(os.MkdirAll(engine.RunFolder(s.base), 0o755))
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
		{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
			{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
			{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: testAddNeg},
		}},
		{ID: "AC2", Text: "the result looks right on the page", Manual: "open the page and read the sum"},
	}})
	s.writeQATests(addTestFile)

	s.stub = &tests.StubProfile{}
	s.runs = repository.NewRun(s.DB)
	s.verdicts = repository.NewVerdict(s.DB)
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: gateKey, Product: gateProduct, ChannelID: "C1", RequestTS: "1.1", ThreadTS: "1.1", Phase: "planning",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetSession(s.Ctx, gateKey, "sess-1", s.base, s.Clock.Now()))
	s.uc = s.newGate(gateTimeout)
}

func (s *GateTestSuite) TearDownTest() {
	s.Equal(1, s.worktreeCount(), "the gate left a temporary worktree behind")
	s.Suite.TearDownTest()
}

func (s *GateTestSuite) newGate(timeout time.Duration) *usecase.Gate {
	return usecase.NewGate(usecase.GateData{
		Registry: s.registry,
		Runs:     s.runs,
		Verdicts: s.verdicts,
		Checker:  gate.New(gate.Data{Detect: s.stub.Detect, Timeout: timeout}),
		Now:      s.Clock.Now,
	})
}

func (s *GateTestSuite) git(dir string, args ...string) string {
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

// commit writes files (an empty content deletes the file) and commits them; it returns the new HEAD.
func (s *GateTestSuite) commit(message string, files map[string]string) string {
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

func (s *GateTestSuite) commitQA(content string, extra map[string]string) string {
	files := map[string]string{addTestFile: content}
	for k, v := range extra {
		files[k] = v
	}
	s.qaSHA = s.commit("qa tests", files)
	return s.qaSHA
}

// implFiles is a change that makes the QA tests pass and meets every floor.
func implFiles() map[string]string {
	return map[string]string{
		"src/add.txt":           "add\n",
		".stub/coverage.xml":    "<coverage line-rate=\"0.9\"></coverage>\n",
		".stub/diff-cover.json": `{"lines":10,"missing":1,"percent":90}`,
		".stub/mutation.json":   `{"killed":8,"survived":2}`,
	}
}

func (s *GateTestSuite) commitImpl(changes map[string]string) string {
	files := implFiles()
	for k, v := range changes {
		files[k] = v
	}
	return s.commit("implementation", files)
}

func (s *GateTestSuite) writeCriteria(c engine.Criteria) {
	body, err := json.Marshal(c)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), body, 0o644))
}

func (s *GateTestSuite) writeQATests(files ...string) {
	body, err := json.Marshal(engine.QATests{Files: files})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), body, 0o644))
}

func (s *GateTestSuite) worktreeCount() int {
	return strings.Count(s.git(s.checkout, "worktree", "list", "--porcelain"), "worktree ")
}

// provenRed writes QA's tests, proves them red and commits the implementation; it returns the head SHA.
func (s *GateTestSuite) provenRed(changes map[string]string) string {
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	return s.commitImpl(changes)
}

func (s *GateTestSuite) runGate(sha string) domain.Verdict {
	verdict, err := s.uc.Run(s.Ctx, gateKey, gateRepo, sha)
	s.Require().NoError(err)
	return verdict
}

func checkOf(v domain.Verdict, name string) domain.CheckResult {
	for _, c := range v.Checks {
		if c.Name == name {
			return c
		}
	}
	return domain.CheckResult{}
}

func (s *GateTestSuite) requireOnlyFailing(v domain.Verdict, name, detail string) {
	s.False(v.Passed())
	for _, c := range v.Checks {
		if c.Name == name {
			s.Equal(domain.CheckFail, c.Status, "%s: %s", c.Name, c.Detail)
			s.Contains(c.Detail, detail)
			continue
		}
		s.Contains([]domain.CheckStatus{domain.CheckPass, domain.CheckNotApplicable}, c.Status, "%s: %s", c.Name, c.Detail)
	}
}

func (s *GateTestSuite) TestGate_PassBindsToTheHeadSHA() {
	head := s.provenRed(nil)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(head, verdict.SHA)
	s.Equal(gateRepo, verdict.Repo)
	var names []string
	for _, c := range verdict.Checks {
		s.Equal(domain.CheckPass, c.Status, "%s: %s", c.Name, c.Detail)
		names = append(names, c.Name)
	}
	s.Equal([]string{gate.CheckTestsPass, gate.CheckRedGreen, gate.CheckCriteria, gate.CheckDiffCoverage, gate.CheckMutation, gate.CheckTestCount}, names)
	s.Equal([]string{"AC2: open the page and read the sum"}, verdict.Manual)
	stored, err := s.verdicts.Latest(s.Ctx, gateKey, gateRepo)
	s.Require().NoError(err)
	s.Equal(head, stored.SHA)
	s.Equal(verdict.Checks, stored.Checks)
	s.Equal(verdict.Manual, stored.Manual)
	s.Equal([]string{s.mainSHA}, s.stub.CompareRefs())
	s.Equal([][]string{{".stub/coverage.xml", ".stub/diff-cover.json", ".stub/mutation.json", "src/add.txt", addTestFile}}, s.stub.MutationFiles())
}

const mixedProofCriteria = `{"criteria":[
{"id":"AC1","text":"new behavior","has_inputs":true,"tests":[
{"id":"T1","level":"unit","kind":"happy","file":"tests/add_test.stub","junit_name":"acme.add.TestAdd"},
{"id":"T2","level":"unit","kind":"negative","file":"tests/add_test.stub","junit_name":"acme.add.TestAddRejectsNegative"}]},
{"id":"AC2","text":"recognizable pictures","has_inputs":true,"manual":"Owner checks the actual pictures",
"manual_cases":[{"kind":"happy","check":"Identify each picture without its label"},{"kind":"edge","check":"Rotate with the longest translated labels"}]},
{"id":"AC3","text":"retained behavior","has_inputs":true,"tests":[
{"id":"R1","proof":"retained","level":"unit","kind":"happy","file":"tests/old_test.stub","junit_name":"acme.core.TestOld"},
{"id":"R2","proof":"retained","level":"unit","kind":"edge","file":"tests/old_test.stub","junit_name":"acme.core.TestOld2"}]},
{"id":"AC4","text":"real parallel integration","has_inputs":true,"pending":"Requires the actual parallel implementation"}
]}`

const manualOnlyCriteria = `{"criteria":[{"id":"AC1","text":"English article and running owner preview","has_inputs":true,"manual":"Owner reviews the running article before publication","manual_cases":[{"kind":"happy","check":"Read the English article at the reviewed SHA"},{"kind":"negative","check":"Reject publication before review or a stopped preview"}]}]}`

func (s *GateTestSuite) manualOnlySetup() string {
	s.useManualQARepo()
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(manualOnlyCriteria), 0o600))
	s.writeQATests()
	return s.commit("existing regression tooling", map[string]string{
		".stub/coverage.xml": "<coverage line-rate=\"0.9\"></coverage>\n",
		".stub/diff-cover.json": `{"lines":0,"missing":0,"percent":0}`,
	})
}

func (s *GateTestSuite) TestManualOnlyCheckpointUsesCurrentHeadWithoutATestsCommit() {
	baseline := s.manualOnlySetup()

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)

	s.Require().NoError(err)
	s.Equal(baseline, proof.BaseSHA)
	s.Equal(baseline, proof.TestsSHA)
	s.Empty(proof.TestIDs)
	s.Empty(proof.QAFiles)
	s.Empty(s.stub.TestOuts(), "manual acceptance metadata is not automated test execution")
	s.Require().Len(proof.CriteriaTests, 1)
	s.Equal("manual", proof.CriteriaTests[0].Requirement)
	s.Equal("AC1", proof.CriteriaTests[0].CriterionID)
	head := s.commit("article content", map[string]string{"content/article.md": "English article\n"})
	verdict := s.runGate(head)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckRedGreen).Status)
	s.Contains(checkOf(verdict, gate.CheckRedGreen).Detail, "manual-only")
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckTestsPass).Status)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckTestCount).Status)
	s.Contains(checkOf(verdict, gate.CheckTestCount).Detail, "3 tests on the head")
	s.Contains(strings.Join(verdict.Manual, "\n"), "Reject publication before review or a stopped preview")
}

func (s *GateTestSuite) TestManualOnlyCheckpointRefreshesDuringPlanningWithoutATestsCommit() {
	baseline := s.manualOnlySetup()
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	head := s.commit("article content", map[string]string{"content/article.md": "English article\n"})

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(baseline, proof.BaseSHA)
	s.Equal(head, proof.TestsSHA)
	s.Len(proof.ReProofs, 2)
	s.Contains(proof.ReProofs[1], "manual-only acceptance checkpoint refreshed")
	s.Empty(proof.TestIDs)
	s.Empty(proof.QAFiles)
	s.Empty(s.stub.TestOuts())
	s.Equal(head, s.git(s.checkout, "rev-parse", "HEAD"))
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Require().Len(stored, 1)
	s.Equal(proof.CriteriaTests, stored[0].RedCriteriaTests)
	s.Equal(baseline, stored[0].RedBaseSHA)
	s.Equal(head, stored[0].RedTestsSHA)
}

func (s *GateTestSuite) TestManualOnlyCheckpointNewAutomatedEvidenceRequiresQA() {
	baseline := s.manualOnlySetup()
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	var c engine.Criteria
	s.Require().NoError(json.Unmarshal([]byte(manualOnlyCriteria), &c))
	c.Criteria = append(c.Criteria, engine.Criterion{ID: "AC2", Text: "new automated behavior", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: testAddNeg},
	}})
	s.writeCriteria(c)
	s.writeQATests(addTestFile)
	head := s.commitQA(qaTestsAdded, nil)

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().ErrorIs(err, gate.ErrRefused)
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Require().Len(stored, 1)
	s.Equal(baseline, stored[0].RedTestsSHA)
	s.Empty(stored[0].RedTestIDs)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)
	s.Require().NoError(err)
	s.Equal([]string{testAdd, testAddNeg}, proof.TestIDs)
	s.Equal(baseline, proof.BaseSHA)
	s.Contains(proof.CriteriaTests, stored[0].RedCriteriaTests[0])
}

func (s *GateTestSuite) TestManualOnlyCheckpointRefreshRequiresPlanningOrQA() {
	for _, phase := range []domain.Phase{"implementing", "review", "pr", "blocked"} {
		s.proofScenario(string(phase), func(s *GateTestSuite) {
			baseline := s.manualOnlySetup()
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, phase, s.Clock.Now()))

			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)

			s.Require().ErrorIs(err, gate.ErrRefused)
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(stored, 1)
			s.Equal(baseline, stored[0].RedTestsSHA)
			s.Empty(stored[0].RedReProofs)
		})
	}
}

func (s *GateTestSuite) TestManualOnlyCheckpointKeepsCleanHeadAndAncestryGuards() {
	for _, invalid := range []string{"dirty tree", "not HEAD", "unrelated head"} {
		s.proofScenario(invalid, func(s *GateTestSuite) {
			baseline := s.manualOnlySetup()
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
			s.Require().NoError(err)
			head := baseline
			switch invalid {
			case "dirty tree":
				s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "src/core.txt"), []byte("dirty\n"), 0o600))
			case "not HEAD":
				s.commit("article content", map[string]string{"content/article.md": "English article\n"})
			case "unrelated head":
				s.git(s.checkout, "checkout", "--quiet", "-b", "other-content", s.mainSHA)
				head = s.commit("other article", map[string]string{"content/article.md": "Different history\n"})
			}

			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)

			s.Require().ErrorIs(err, gate.ErrRefused)
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(stored, 1)
			s.Equal(baseline, stored[0].RedTestsSHA)
			s.Empty(stored[0].RedReProofs)
		})
	}
}

func (s *GateTestSuite) TestManualOnlyCheckpointCannotLoseObligationsOrBecomeAPendingWaiver() {
	for _, change := range []string{"criterion", "summary", "happy", "adversarial", "inputs", "pending", "owned files"} {
		s.proofScenario(change, func(s *GateTestSuite) {
			baseline := s.manualOnlySetup()
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
			s.Require().NoError(err)
			head := s.commit("article content", map[string]string{"content/article.md": "English article\n"})
			var c engine.Criteria
			s.Require().NoError(json.Unmarshal([]byte(manualOnlyCriteria), &c))
			switch change {
			case "criterion":
				c.Criteria[0].ID = "AC2"
			case "summary":
				c.Criteria[0].Manual = "Review anything"
			case "happy":
				c.Criteria[0].ManualCases = c.Criteria[0].ManualCases[1:]
			case "adversarial":
				c.Criteria[0].ManualCases = c.Criteria[0].ManualCases[:1]
			case "inputs":
				c.Criteria[0].HasInputs = false
				c.Criteria[0].ManualCases = c.Criteria[0].ManualCases[:1]
			case "pending":
				c.Criteria[0].Pending = "Required actual integration is missing"
			case "owned files":
				s.writeQATests(oldTestFile)
			}
			s.writeCriteria(c)

			s.False(s.runGate(head).Passed())
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)
			s.Require().ErrorIs(err, gate.ErrRefused)
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(stored, 1)
			s.Equal(baseline, stored[0].RedTestsSHA)
		})
	}
}

func (s *GateTestSuite) TestManualOnlyCheckpointAllowsAdditionsOnlyAfterRefreshingTheCheckpoint() {
	baseline := s.manualOnlySetup()
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	head := s.commit("article content", map[string]string{"content/article.md": "English article\n"})
	var c engine.Criteria
	s.Require().NoError(json.Unmarshal([]byte(manualOnlyCriteria), &c))
	c.Criteria[0].ManualCases = append(c.Criteria[0].ManualCases, engine.ManualCase{Kind: engine.KindEdge, Check: "Review the added source fact without dropping original requirements"})
	s.writeCriteria(c)
	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "refresh the proof checkpoint")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(baseline, proof.BaseSHA)
	s.Equal(head, proof.TestsSHA)
	s.Empty(proof.TestIDs)
	s.Empty(proof.QAFiles)
	s.True(s.runGate(head).Passed())
	s.NotEmpty(proof.ReProofs)
	s.NotContains(strings.Join(proof.ReProofs, "\n"), "red re-proven")
}

func (s *GateTestSuite) manualPolicySetup() (string, string) {
	baseline := s.manualOnlySetup()
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
		{ID: "AC1", Text: "Review the docs before publishing", HasInputs: true, Manual: "Review the docs in the staging preview", ManualCases: []engine.ManualCase{
			{Kind: engine.KindHappy, Check: "Read the complete reference page"},
			{Kind: engine.KindEdge, Check: "Check the longest Unicode label"},
			{Kind: engine.KindNegative, Check: "Reject an unreviewed revision"},
		}},
		{ID: "AC2", Text: "Keep all diagrams", Manual: "Compare all supplied diagrams", ManualCases: []engine.ManualCase{
			{Kind: engine.KindHappy, Check: "Match every diagram with its source"},
		}},
	}})
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	head := s.commit("docs revision", map[string]string{"docs/reference.md": "Synthetic reference page\n"})
	criteria, err := engine.LoadCriteria(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	criteria.Criteria[0].Manual = "Review the local docs before any remote publication"
	criteria.Criteria[0].ManualCases[0].Check = "Read the complete local reference page at this revision"
	s.writeCriteria(criteria)
	return baseline, head
}

func (s *GateTestSuite) TestManualPolicyRefreshArchivesBothPoliciesAndEnablesNativeGate() {
	baseline, head := s.manualPolicySetup()
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)
	s.Require().ErrorIs(err, gate.ErrRefused)
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Owner changed staging review to local review before publication"}
	response := socket.NewManualPolicyHandler(s.uc)(s.Ctx, socket.Request{Key: string(d.Key), Repo: d.Repo, SHA: d.SHA, Text: d.Reason})
	s.Require().Equal(socket.CodeOK, response.Code, response.Error)
	var preview usecase.ManualPolicyRefreshResult
	s.Require().NoError(json.Unmarshal([]byte(response.Output), &preview))
	s.NotContains(response.Output, "staging")
	s.NotContains(response.Output, "local docs")
	s.Len(preview.Receipt, 64)
	s.False(preview.Applied)
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(baseline, stored[0].RedTestsSHA)
	d.Receipt = preview.Receipt
	applied, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	s.True(applied.Applied)
	body, err := os.ReadFile(applied.Audit)
	s.Require().NoError(err)
	var audit domain.ManualPolicyAudit
	s.Require().NoError(json.Unmarshal(body, &audit))
	s.Equal(d.Reason, audit.Change.Reason)
	s.Equal(gateKey, audit.Change.IssueKey)
	s.Equal(gateRepo, audit.Change.Repo)
	s.Equal(head, audit.Change.SHA)
	s.Equal(baseline, audit.Change.Previous.BaseSHA)
	s.Equal("Review the docs in the staging preview", audit.Change.Previous.CriteriaTests[0].Manual)
	s.Contains(string(audit.Change.Criteria), "Review the local docs before any remote publication")
	s.Equal(preview.Receipt, audit.Receipt)
	s.True(audit.Checkpoint.ManualOnly())
	s.Equal(baseline, audit.Checkpoint.BaseSHA)
	s.Equal(head, audit.Checkpoint.TestsSHA)
	s.Empty(s.stub.TestOuts())
	stored, err = s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(audit.Checkpoint.CriteriaTests, stored[0].RedCriteriaTests)
	s.Equal(audit.Checkpoint.ReProofs, stored[0].RedReProofs)
	s.NotContains(stored[0].RedCriteriaTests[0].Manual, "staging")
	info, err := os.Stat(applied.Audit)
	s.Require().NoError(err)
	s.Equal(os.FileMode(0o600), info.Mode().Perm())
	folder, err := os.Stat(filepath.Dir(applied.Audit))
	s.Require().NoError(err)
	s.Equal(os.FileMode(0o700), folder.Mode().Perm())
	var formatted bytes.Buffer
	s.Require().NoError(json.Indent(&formatted, audit.Change.Criteria, "", "  "))
	audit.Change.Criteria = json.RawMessage(formatted.String())
	path, err := repository.NewManualPolicy(filepath.Dir(applied.Audit)).Save(audit)
	s.Require().NoError(err)
	s.Equal(applied.Audit, path)
	unchanged, err := os.ReadFile(path)
	s.Require().NoError(err)
	s.Equal(body, unchanged)
	s.True(s.runGate(head).Passed())
	_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().ErrorIs(err, gate.ErrRefused)
}

func (s *GateTestSuite) TestManualPolicyRefreshCannotChangeCheckpointWithoutAnAudit() {
	_, head := s.manualPolicySetup()
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Owner changed review delivery"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	d.Receipt = preview.Receipt
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "manual-policy-audit"), []byte("blocked"), 0o600))
	before, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().ErrorContains(err, "audit")
	after, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(before, after)
}

func (s *GateTestSuite) TestManualPolicyRefreshSerializesConcurrentReceipts() {
	_, head := s.manualPolicySetup()
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Owner changed review delivery"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	d.Receipt = preview.Receipt
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := s.uc.RefreshManualPolicy(s.Ctx, d)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first == nil { s.ErrorIs(second, gate.ErrRefused) } else {
		s.ErrorIs(first, gate.ErrRefused)
		s.NoError(second)
	}
	files, err := filepath.Glob(filepath.Join(engine.RunFolder(s.base), "manual-policy-audit", "*.json"))
	s.Require().NoError(err)
	s.Len(files, 1)
}

func (s *GateTestSuite) TestManualPolicyRefreshRefusesUnsafeTransitionsAndStaleReceipts() {
	for _, change := range []string{"old automated", "old pending", "no proof", "current automated", "current pending", "owned files", "supplementary files", "dropped id", "inputs downgrade", "edge downgrade", "negative downgrade", "empty reason", "wrong run", "wrong repo", "wrong head", "dirty checkout", "stale criteria", "stale checkpoint", "stale head", "stale reason", "unrelated head"} {
		s.proofScenario(change, func(s *GateTestSuite) {
			_, head := s.manualPolicySetup()
			d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Owner changed the review delivery policy"}
			preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
			s.Require().NoError(err)
			d.Receipt = preview.Receipt
			criteria, err := engine.LoadCriteria(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
			s.Require().NoError(err)
			repos, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			old := domain.RedBase{Repo: gateRepo, BaseSHA: repos[0].RedBaseSHA, TestsSHA: repos[0].RedTestsSHA, CriteriaTests: repos[0].RedCriteriaTests}
			switch change {
			case "old automated": old.TestIDs = []string{"acme.TestReference"}
			case "old pending": old.CriteriaTests[0].Requirement = "pending"
			case "no proof": old.TestsSHA = ""
			case "current automated": criteria.Criteria[0].Tests = []engine.TestRef{{ID: "T1", File: oldTestFile, JUnitName: "acme.TestReference"}}
			case "current pending": criteria.Criteria[0].Pending = "Required integration is missing"
			case "owned files": s.writeQATests(oldTestFile)
			case "supplementary files": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":[],"supplementary_files":["tests/reference.stub"]}`), 0o600))
			case "dropped id": criteria.Criteria = criteria.Criteria[:1]
			case "inputs downgrade": criteria.Criteria[0].HasInputs = false
			case "edge downgrade": criteria.Criteria[0].ManualCases = append(criteria.Criteria[0].ManualCases[:1], criteria.Criteria[0].ManualCases[2:]...)
			case "negative downgrade": criteria.Criteria[0].ManualCases = criteria.Criteria[0].ManualCases[:2]
			case "empty reason": d.Reason = " "
			case "wrong run": d.Key = "ABC-999"
			case "wrong repo": d.Repo = "other"
			case "wrong head": d.SHA = s.mainSHA
			case "dirty checkout": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "src/core.txt"), []byte("dirty\n"), 0o600))
			case "stale criteria": criteria.Criteria[1].Manual = "A later policy changed this criterion too"
			case "stale checkpoint": old.ReProofs = []string{"another refresh happened"}
			case "stale head": d.SHA = s.commit("later docs revision", map[string]string{"docs/reference.md": "Later synthetic reference page\n"})
			case "stale reason": d.Reason = "A different owner action"
			case "unrelated head":
				s.git(s.checkout, "checkout", "--quiet", "-b", "unrelated-policy", s.mainSHA)
				d.SHA = s.commit("other history", map[string]string{"docs/reference.md": "Other synthetic history\n"})
			}
			if strings.HasPrefix(change, "old ") || change == "no proof" || change == "stale checkpoint" {
				s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, old, s.Clock.Now()))
			}
			s.writeCriteria(criteria)
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
			s.Require().Error(err)
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
			files, err := filepath.Glob(filepath.Join(engine.RunFolder(s.base), "manual-policy-audit", "*.json"))
			s.Require().NoError(err)
			s.Empty(files)
		})
	}
}

func (s *GateTestSuite) TestManualOnlyCheckpointCannotReplaceStoredAutomatedOrPendingProofs() {
	for _, previous := range []string{"red", "retained", "pending"} {
		s.proofScenario(previous, func(s *GateTestSuite) {
			baseline := s.manualOnlySetup()
			old := domain.RedBase{Repo: gateRepo, BaseSHA: baseline, TestsSHA: baseline}
			switch previous {
			case "red":
				old.TestIDs = []string{"acme.core.TestOld"}
			case "retained":
				old.CriteriaTests = []domain.CriterionTest{{ID: "R1", JUnitName: "acme.core.TestOld", File: oldTestFile, Proof: "retained", BaselineSHA: baseline}}
			case "pending":
				old.CriteriaTests = []domain.CriterionTest{{CriterionID: "AC1", Requirement: "pending", HasInputs: true}}
			}
			s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, old, s.Clock.Now()))
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))

			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)

			s.Require().ErrorIs(err, gate.ErrRefused)
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(stored, 1)
			s.Equal(old.TestIDs, stored[0].RedTestIDs)
			s.Equal(old.CriteriaTests, stored[0].RedCriteriaTests)
		})
	}
}

func (s *GateTestSuite) TestManualOnlyCheckpointStillRequiresExistingRegressions() {
	baseline := s.manualOnlySetup()
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	head := s.commit("content cannot mask a failed regression", map[string]string{oldTestFile: "acme.core TestOld fail\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n"})

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckTestsPass).Status)
	s.Contains(checkOf(verdict, gate.CheckTestsPass).Detail, "acme.core.TestOld")
}

func (s *GateTestSuite) TestManualOnlyCheckpointCLIClaimsNoAutomatedRedProof() {
	baseline := s.manualOnlySetup()

	response := socket.NewRedHandler(s.uc)(s.Ctx, socket.Request{Key: string(gateKey), Repo: gateRepo, SHA: baseline})

	s.Equal(socket.CodeOK, response.Code, response.Error)
	s.Contains(response.Output, "manual-only acceptance checkpoint")
	s.Contains(response.Output, "no automated red proof")
	s.NotContains(response.Output, "red proven")
	s.Contains(response.Output, "manual\tAC1")
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Require().Len(stored, 1)
	s.Require().Len(stored[0].RedCriteriaTests, 1)
	s.Equal("Owner reviews the running article before publication", stored[0].RedCriteriaTests[0].Manual)
	s.Equal([]string{"Reject publication before review or a stopped preview"}, stored[0].RedCriteriaTests[0].ManualCases["negative"])
}

func (s *GateTestSuite) TestManualOnlyCheckpointIsNotAZeroTestCatchAll() {
	for _, invalid := range []string{"pending", "retained", "missing red file", "missing human cases", "supplementary files"} {
		s.proofScenario(invalid, func(s *GateTestSuite) {
			baseline := s.manualOnlySetup()
			var c engine.Criteria
			s.Require().NoError(json.Unmarshal([]byte(manualOnlyCriteria), &c))
			switch invalid {
			case "pending":
				c.Criteria[0].Manual = ""
				c.Criteria[0].ManualCases = nil
				c.Criteria[0].Pending = "Required implementation is not present"
			case "retained":
				c.Criteria[0].Tests = []engine.TestRef{
					{ID: "R1", Proof: "retained", Level: engine.LevelUnit, Kind: engine.KindHappy, File: oldTestFile, JUnitName: "acme.core.TestOld"},
					{ID: "R2", Proof: "retained", Level: engine.LevelUnit, Kind: engine.KindEdge, File: oldTestFile, JUnitName: "acme.core.TestOld2"},
				}
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":[],"supplementary_files":["tests/old_test.stub"]}`), 0o600))
			case "missing red file":
				c.Criteria[0].Tests = []engine.TestRef{
					{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "tests/missing.stub", JUnitName: "acme.future.TestHappy"},
					{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: "tests/missing.stub", JUnitName: "acme.future.TestRefusal"},
				}
				s.writeQATests("tests/missing.stub")
			case "missing human cases":
				c.Criteria[0].ManualCases = nil
			case "supplementary files":
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":[],"supplementary_files":["tests/old_test.stub"]}`), 0o600))
			}
			s.writeCriteria(c)

			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)

			s.Require().ErrorIs(err, gate.ErrRefused)
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Empty(stored)
		})
	}
}

func (s *GateTestSuite) mixedProofSetup() {
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(mixedProofCriteria), 0o600))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":["tests/add_test.stub"],"supplementary_files":["tests/old_test.stub"]}`), 0o600))
}

func (s *GateTestSuite) proofScenario(name string, run func(*GateTestSuite)) {
	s.Run(name, func() {
		child := new(GateTestSuite)
		child.SetT(s.T())
		child.SetupTest()
		defer child.TearDownTest()
		run(child)
	})
}

func (s *GateTestSuite) TestProofClassesKeepNewRedRetainedGreenAndManualSeparate() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)

	s.Require().NoError(err)
	s.Equal([]string{testAdd, testAddNeg}, proof.TestIDs)
	s.Equal([]string{addTestFile}, proof.QAFiles)
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	encoded, err := json.Marshal(repos[0].RedCriteriaTests)
	s.Require().NoError(err)
	s.Contains(string(encoded), `"proof":"retained"`)
	s.Contains(string(encoded), s.mainSHA)
	head := s.commitImpl(nil)
	verdict := s.runGate(head)
	s.requireOnlyFailing(verdict, gate.CheckCriteria, "pending")
	s.Contains(strings.Join(verdict.Manual, "\n"), "Identify each picture without its label")
	s.Contains(strings.Join(verdict.Manual, "\n"), "Rotate with the longest translated labels")
}

func (s *GateTestSuite) TestProofClassesPendingCannotBeDroppedOrDowngraded() {
	for _, change := range []string{"drop", "manual", "retained", "inputs"} {
		s.proofScenario(change, func(s *GateTestSuite) {
			s.mixedProofSetup()
			s.commitQA(qaTestsAdded, nil)
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
			s.Require().NoError(err)
			head := s.commitImpl(nil)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			var c engine.Criteria
			s.Require().NoError(json.Unmarshal([]byte(mixedProofCriteria), &c))
			switch change {
			case "drop":
				c.Criteria = c.Criteria[:3]
			case "manual":
				c.Criteria[3].Pending = ""
				c.Criteria[3].Manual = c.Criteria[1].Manual
				c.Criteria[3].ManualCases = c.Criteria[1].ManualCases
			case "retained":
				c.Criteria[3].Pending = ""
				c.Criteria[3].Tests = append([]engine.TestRef(nil), c.Criteria[2].Tests...)
				c.Criteria[3].Tests[0].ID = "I1"
				c.Criteria[3].Tests[1].ID = "I2"
			case "inputs":
				c.Criteria[3].HasInputs = false
			}
			s.writeCriteria(c)

			s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "AC4")
			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)
			s.Require().ErrorIs(err, gate.ErrRefused)
			s.Contains(err.Error(), "AC4")
		})
	}
}

func (s *GateTestSuite) TestProofClassesRedCannotBecomeRetainedOrManual() {
	for _, change := range []string{"retained", "manual"} {
		s.proofScenario(change, func(s *GateTestSuite) {
			head := s.provenRed(nil)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			var c engine.Criteria
			s.Require().NoError(json.Unmarshal([]byte(mixedProofCriteria), &c))
			c.Criteria = c.Criteria[:2]
			if change == "retained" {
				for i := range c.Criteria[0].Tests {
					c.Criteria[0].Tests[i].Proof = "retained"
				}
			} else {
				c.Criteria[0].Tests = nil
				c.Criteria[0].Manual = c.Criteria[1].Manual
				c.Criteria[0].ManualCases = c.Criteria[1].ManualCases
			}
			s.writeCriteria(c)

			s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "T1")
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)
			s.Require().ErrorIs(err, gate.ErrRefused)
			s.Contains(err.Error(), "T1")
		})
	}
}

func (s *GateTestSuite) TestProofClassesRetainedMustPassOnUntouchedBaseline() {
	for _, rule := range []string{"fail", "skip", "error", "missing", "edited"} {
		s.proofScenario(rule, func(s *GateTestSuite) {
			s.mixedProofSetup()
			var extra map[string]string
			if rule == "edited" {
				extra = map[string]string{oldTestFile: "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n"}
			} else {
				content := fmt.Sprintf("acme.core TestOld %s\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n", rule)
				if rule == "missing" {
					content = "acme.core TestOld2 pass\nacme.core TestOld3 pass\n"
				}
				s.commit("baseline with unproven retained case", map[string]string{oldTestFile: content})
			}
			s.commitQA(qaTestsAdded, extra)

			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)

			s.Require().ErrorIs(err, gate.ErrRefused)
			s.Contains(err.Error(), "retained")
		})
	}
}

func (s *GateTestSuite) TestProofClassesRetainedFileMustAlreadyExist() {
	s.mixedProofSetup()
	body := strings.ReplaceAll(mixedProofCriteria, oldTestFile, "tests/invented_test.stub")
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(body), 0o600))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":["tests/add_test.stub"],"supplementary_files":["tests/invented_test.stub"]}`), 0o600))
	s.commitQA(qaTestsAdded, map[string]string{"tests/invented_test.stub": "acme.core TestOld pass\nacme.core TestOld2 pass\n"})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "does not exist on baseline")
}

func (s *GateTestSuite) TestProofClassesRetainedHeadCannotWeakenBaselineTests() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commitImpl(map[string]string{oldTestFile: "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "retained QA file")
}

func (s *GateTestSuite) TestProofClassesRetainedCanOnlyPromoteWithRealRedProof() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	var c engine.Criteria
	s.Require().NoError(json.Unmarshal([]byte(mixedProofCriteria), &c))
	for i := range c.Criteria[2].Tests {
		c.Criteria[2].Tests[i].Proof = "red"
	}
	s.writeCriteria(c)
	s.writeQATests(addTestFile, oldTestFile)
	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, s.git(s.checkout, "rev-parse", "HEAD"))
	s.Require().ErrorIs(err, gate.ErrNotRed)
	promoted := s.commit("QA adds changed-behavior assertions without dropping identities", map[string]string{oldTestFile: "acme.core TestOld needs:src/retained-new.txt\nacme.core TestOld2 needs:src/retained-new.txt\nacme.core TestOld3 pass\n"})

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, promoted)

	s.Require().NoError(err)
	s.Equal([]string{testAdd, testAddNeg, "acme.core.TestOld", "acme.core.TestOld2"}, proof.TestIDs)
}

func (s *GateTestSuite) TestProofClassesRetainedBaselineCanFollowVerifiedMainMerge() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	main := s.commit("upstream fixture change keeps test identities", map[string]string{oldTestFile: "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
	head := s.git(s.checkout, "rev-parse", "HEAD")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(main, proof.BaseSHA)
	s.Equal([]string{testAdd, testAddNeg}, proof.TestIDs)
	encoded, err := json.Marshal(proof.CriteriaTests)
	s.Require().NoError(err)
	s.Contains(string(encoded), fmt.Sprintf(`"baseline_sha":%q`, main))
	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "pending")
}

func (s *GateTestSuite) TestProofClassesPendingResolutionNeedsNewRedProof() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	var c engine.Criteria
	s.Require().NoError(json.Unmarshal([]byte(mixedProofCriteria), &c))
	c.Criteria[3].Pending = ""
	c.Criteria[3].Tests = []engine.TestRef{
		{ID: "I1", Level: engine.LevelIntegration, Kind: engine.KindHappy, File: "tests/integration_test.stub", JUnitName: "acme.integration.TestReady"},
		{ID: "I2", Level: engine.LevelIntegration, Kind: engine.KindNegative, File: "tests/integration_test.stub", JUnitName: "acme.integration.TestReject"},
	}
	s.writeCriteria(c)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":["tests/add_test.stub","tests/integration_test.stub"],"supplementary_files":["tests/old_test.stub"]}`), 0o600))
	testsSHA := s.commit("QA tests actual integration", map[string]string{"tests/integration_test.stub": "acme.integration TestReady needs:src/integration.txt\nacme.integration TestReject needs:src/integration.txt\n"})
	before := s.runGate(testsSHA)
	s.Equal(domain.CheckFail, checkOf(before, gate.CheckCriteria).Status)
	s.Contains(checkOf(before, gate.CheckCriteria).Detail, "AC4")

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, testsSHA)

	s.Require().NoError(err)
	s.Equal([]string{testAdd, testAddNeg, "acme.integration.TestReady", "acme.integration.TestReject"}, proof.TestIDs)
	head := s.commit("implement actual integration", map[string]string{"src/integration.txt": "integrated\n"})
	verdict := s.runGate(head)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
}

func (s *GateTestSuite) TestProofClassesManualObligationsCannotDisappear() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commitImpl(nil)
	var c engine.Criteria
	s.Require().NoError(json.Unmarshal([]byte(mixedProofCriteria), &c))
	c.Criteria = append(c.Criteria[:1], c.Criteria[2:]...)
	s.writeCriteria(c)

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "AC2")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)
	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "manual criterion AC2")
}

func (s *GateTestSuite) TestProofClassesManualInputsCannotBeRelabeledToDropAdversarialChecks() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commitImpl(nil)
	var c engine.Criteria
	s.Require().NoError(json.Unmarshal([]byte(mixedProofCriteria), &c))
	c.Criteria[1].HasInputs = false
	c.Criteria[1].ManualCases = c.Criteria[1].ManualCases[:1]
	s.writeCriteria(c)

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "AC2")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)
	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "manual criterion AC2")
}
func (s *GateTestSuite) TestProofClassesRetainedMustStillPassOnHead() {
	s.commit("baseline behavioral evidence", map[string]string{oldTestFile: "acme.core TestOld needs:src/core.txt\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n"})
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commitImpl(map[string]string{"src/core.txt": ""})

	verdict := s.runGate(head)

	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckTestsPass).Status)
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckCriteria).Status)
	s.Contains(checkOf(verdict, gate.CheckCriteria).Detail, "test R1")
}

func (s *GateTestSuite) TestProofClassesCLISeparatesRedRetainedManualAndPending() {
	s.mixedProofSetup()
	s.commitQA(qaTestsAdded, nil)
	response := socket.NewRedHandler(s.uc)(s.Ctx, socket.Request{Key: string(gateKey), Repo: gateRepo, SHA: s.qaSHA})
	s.Equal(socket.CodeOK, response.Code, response.Error)
	s.Contains(response.Output, "for 2 tests:")
	s.Contains(response.Output, "retained\tR1\tacme.core.TestOld\tbaseline ")
	s.Contains(response.Output, "manual\tAC2")
	s.Contains(response.Output, "pending\tAC4")
	head := s.commitImpl(nil)
	response = socket.NewGateHandler(s.uc)(s.Ctx, socket.Request{Key: string(gateKey), Repo: gateRepo, SHA: head})
	s.Equal(socket.CodeError, response.Code)
	s.Contains(response.Output, "gate FAIL")
	s.Contains(response.Output, "manual\tAC2:")
	s.Contains(response.Output, "happy: Identify each picture without its label")
	s.Contains(response.Output, "edge: Rotate with the longest translated labels")
	stored, err := s.verdicts.Latest(s.Ctx, gateKey, gateRepo)
	s.Require().NoError(err)
	s.Contains(strings.Join(stored.Manual, "\n"), "edge: Rotate with the longest translated labels")
}

func (s *GateTestSuite) TestGate_MutationGetsTheCompareCommitAndTheTestRunTime() {
	head := s.provenRed(nil)

	s.runGate(head)

	mutation := s.stub.MutationDirs()
	s.Require().Len(mutation, 1)
	s.Equal(s.mainSHA, mutation[0].Base)
	s.Equal(tests.StubTestDuration, mutation[0].Baseline)
}

func (s *GateTestSuite) TestGate_FailingTestFails() {
	head := s.provenRed(map[string]string{"tests/broken_test.stub": "acme.core TestBroken fail\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckTestsPass, "acme.core.TestBroken")
}

func (s *GateTestSuite) TestGate_TestThatFailsInTheSecondRunIsFlaky() {
	head := s.provenRed(map[string]string{"tests/race_test.stub": "acme.core TestRace flaky\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckTestsPass, "flaky: acme.core.TestRace failed in one of two runs")
}

func (s *GateTestSuite) TestGate_TestsPassInBothRunsAtTheHead() {
	head := s.provenRed(nil)

	verdict := s.runGate(head)

	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckTestsPass).Status, checkOf(verdict, gate.CheckTestsPass).Detail)
	s.Subset(s.stub.TestOuts(), []string{"head", "head-again"})
}

func (s *GateTestSuite) TestGate_ErroringTestFails() {
	head := s.provenRed(map[string]string{"tests/broken_test.stub": "acme.core TestBroken error\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckTestsPass, "acme.core.TestBroken")
}

func (s *GateTestSuite) TestGate_CriterionTestMissingFromJUnitFails() {
	head := s.provenRed(nil)
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: "acme.add.TestGhost"},
	}}}})

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "acme.add.TestGhost")
}

func (s *GateTestSuite) TestGate_CriterionFileInNoRepoFails() {
	head := s.provenRed(nil)
	s.writeQATests(addTestFile, "tests/ghost_test.stub")
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T4", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "tests/ghost_test.stub", JUnitName: "acme.ghost.TestGhost"},
	}}}})

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "tests/ghost_test.stub")
}

func (s *GateTestSuite) TestGate_CriterionTestNotOwnedByQAFails() {
	head := s.provenRed(map[string]string{"tests/impl_test.stub": "acme.add TestImpl pass\n"})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "tests/impl_test.stub", JUnitName: "acme.add.TestImpl"},
	}}}})

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "not a QA test file")
}

func (s *GateTestSuite) TestGate_MissingCriteriaFileFails() {
	head := s.provenRed(nil)
	s.Require().NoError(os.Remove(filepath.Join(engine.RunFolder(s.base), "criteria.json")))

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "criteria")
}

func (s *GateTestSuite) TestGate_DiffCoverageBelowFloorFails() {
	head := s.provenRed(map[string]string{".stub/diff-cover.json": `{"lines":10,"missing":5,"percent":50}`})

	s.requireOnlyFailing(s.runGate(head), gate.CheckDiffCoverage, "50.0%")
}

func (s *GateTestSuite) TestGate_NoChangedCoverableLineIsNotApplicable() {
	head := s.provenRed(map[string]string{".stub/diff-cover.json": `{"lines":0,"missing":0,"percent":0}`})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckDiffCoverage).Status)
}

func (s *GateTestSuite) TestGate_MutationScoreBelowFloorFails() {
	head := s.provenRed(map[string]string{".stub/mutation.json": `{"killed":1,"survived":9}`})

	s.requireOnlyFailing(s.runGate(head), gate.CheckMutation, "10.0%")
}

func (s *GateTestSuite) useManualQARepo() {
	s.registry.Projects[0].Repos[0].Test = config.RepoTest{Start: "make run", URL: "http://box.local:8000"}
	s.uc = s.newGate(gateTimeout)
}

func (s *GateTestSuite) TestGate_ManualQARepoSkipsMutation() {
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/mutation.json": `{"killed":1,"survived":9}`})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckMutation).Status)
	s.Empty(s.stub.MutationFiles())
}

func (s *GateTestSuite) TestGate_ManualQARepoHasTheLowerDiffCoverageFloor() {
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/diff-cover.json": `{"lines":10,"missing":4,"percent":60}`})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Contains(checkOf(verdict, gate.CheckDiffCoverage).Detail, "floor 50%")
}

// the stub profile ignores overrides and keeps the default floor of 80%, which stands for the repo's own floor
func (s *GateTestSuite) TestGate_ManualQARepoWithADiffCoverageOverrideKeepsTheProfileFloor() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"diff_coverage_min": "80"}
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/diff-cover.json": `{"lines":10,"missing":4,"percent":60}`})

	s.requireOnlyFailing(s.runGate(head), gate.CheckDiffCoverage, "below the floor of 80%")
}

// a repo whose code is in one subfolder: every test run and the changed files are in that folder
func (s *GateTestSuite) TestGate_RunsInTheTestDirOfTheRepo() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"dir": "svc"}
	s.uc = s.newGate(gateTimeout)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.mainSHA = s.commit("move the code to svc", map[string]string{
		oldTestFile: "", "src/core.txt": "",
		"svc/" + oldTestFile: "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n",
		"svc/src/core.txt":   "core\n",
		"docs/notes.md":      "notes\n",
	})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "-B", "kim/acm-11", "main")
	qaFile := "svc/" + addTestFile
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
		{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
			{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: qaFile, JUnitName: testAdd},
			{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: qaFile, JUnitName: testAddNeg},
		}},
	}})
	s.writeQATests(qaFile)
	s.qaSHA = s.commit("qa tests", map[string]string{qaFile: qaTestsAdded})
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	impl := map[string]string{"docs/notes.md": "more notes\n"}
	for rel, content := range implFiles() {
		impl["svc/"+rel] = content
	}
	head := s.commit("implementation", impl)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal([][]string{{".stub/coverage.xml", ".stub/diff-cover.json", ".stub/mutation.json", "src/add.txt", addTestFile}}, s.stub.MutationFiles())
	s.Contains(checkOf(verdict, gate.CheckTestCount).Detail, "5 tests on the head, 3 on main")
}

func (s *GateTestSuite) TestGate_NothingMutableIsNotApplicable() {
	files := implFiles()
	delete(files, ".stub/mutation.json")
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commit("implementation", files)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckMutation).Status)
}

func (s *GateTestSuite) TestMutation_TimeboxHitFails() {
	head := s.provenRed(map[string]string{".stub/mutation-timeout": "x\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckMutation, "mutation timed out")
}

func (s *GateTestSuite) TestGate_MutationHasItsOwnTimeBoxAfterTheGateTimeBox() {
	head := s.provenRed(map[string]string{".stub/mutation-slow": "x\n"})
	s.uc = s.newGate(time.Second)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
}

func (s *GateTestSuite) TestGate_TestCountRunsBeforeMutation() {
	head := s.provenRed(nil)

	s.runGate(head)

	s.Contains(s.stub.OutsBeforeMutation(), "base")
}

func (s *GateTestSuite) TestGate_TestCountHasItsOwnTimeBoxAfterTheGateTimeBox() {
	head := s.provenRed(nil)
	s.uc = s.newGate(2 * time.Second)
	s.stub.DelayTests("head", 700*time.Millisecond)
	s.stub.DelayTests("head-again", 700*time.Millisecond)
	s.stub.DelayTests("base", 1200*time.Millisecond)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
}

func (s *GateTestSuite) TestGate_TestCountTimeBoxHitCouldNotRun() {
	head := s.provenRed(nil)
	s.uc = s.newGate(time.Second)
	s.stub.DelayTests("base", time.Hour)

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	for _, c := range verdict.Checks {
		if c.Name == gate.CheckTestCount {
			s.Equal(domain.CheckCouldNotRun, c.Status, c.Detail)
			s.Contains(c.Detail, "time box")
			continue
		}
		s.Contains([]domain.CheckStatus{domain.CheckPass, domain.CheckNotApplicable}, c.Status, "%s: %s", c.Name, c.Detail)
	}
}

func (s *GateTestSuite) TestGate_FewerTestsThanMainFails() {
	head := s.provenRed(map[string]string{oldTestFile: ""})

	s.requireOnlyFailing(s.runGate(head), gate.CheckTestCount, "2 tests on the head, 3 on main")
}

func (s *GateTestSuite) TestGate_MainGainingTestsAfterTheBranchStartPasses() {
	head := s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main adds tests", map[string]string{
		"tests/newer_test.stub": "acme.newer TestA pass\nacme.newer TestB pass\nacme.newer TestC pass\nacme.newer TestD pass\nacme.newer TestE pass\n",
	})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")

	verdict := s.runGate(head)

	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckTestCount).Status, checkOf(verdict, gate.CheckTestCount).Detail)
}

func (s *GateTestSuite) TestGate_NewSkipMarkerFails() {
	head := s.provenRed(map[string]string{"src/later.go": "package src\n\nfunc later(t T) {\n\tt.Skip(\"later\")\n}\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckTestCount, "src/later.go:4")
}

func (s *GateTestSuite) TestGate_NoRedProofFails() {
	s.commitQA(qaTestsAdded, nil)
	head := s.commitImpl(nil)

	s.requireOnlyFailing(s.runGate(head), gate.CheckRedGreen, "no red proof")
}

func (s *GateTestSuite) TestGate_DirtyTreeIsRefused() {
	head := s.provenRed(nil)
	s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "scratch.txt"), []byte("wip\n"), 0o644))

	_, err := s.uc.Run(s.Ctx, gateKey, gateRepo, head)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "dirty")
	s.Equal(0, s.CountRows("verdict"))
}

func (s *GateTestSuite) TestGate_SHANotHeadIsRefused() {
	s.provenRed(nil)

	_, err := s.uc.Run(s.Ctx, gateKey, gateRepo, s.qaSHA)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "HEAD")
	s.Equal(0, s.CountRows("verdict"))
}

func (s *GateTestSuite) TestGate_RepoOutsideTheProductIsRefused() {
	head := s.provenRed(nil)

	_, err := s.uc.Run(s.Ctx, gateKey, "other-repo", head)

	s.Require().Error(err)
	s.Contains(err.Error(), "other-repo")
	s.Equal(0, s.CountRows("verdict"))
}

func (s *GateTestSuite) TestGate_ProductNotInTheRegistryIsAClearError() {
	head := s.provenRed(nil)
	s.registry.Projects = nil
	s.uc = s.newGate(gateTimeout)

	_, err := s.uc.Run(s.Ctx, gateKey, gateRepo, head)

	s.Require().Error(err)
	s.Contains(err.Error(), fmt.Sprintf("product %s of run %s is not in the workspace registry", gateProduct, gateKey))
	s.Equal(0, s.CountRows("verdict"))
}

func (s *GateTestSuite) TestGate_ToolUnavailableCouldNotRun() {
	head := s.provenRed(map[string]string{".stub/probe-fails": "x\n"})

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	s.Len(verdict.Checks, 6)
	for _, c := range verdict.Checks {
		s.Equal(domain.CheckCouldNotRun, c.Status, c.Name)
		s.Contains(c.Detail, "download failed")
	}
}

func (s *GateTestSuite) TestGate_TimeBoxFailsAndRemovesWorktrees() {
	head := s.provenRed(map[string]string{".stub/sleep": "x\n"})
	s.uc = s.newGate(time.Second)

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	for _, c := range verdict.Checks {
		s.Equal(domain.CheckFail, c.Status, c.Name)
		s.Contains(c.Detail, "time box")
	}
}

func (s *GateTestSuite) TestGate_ManualQARepoTimeBoxLeavesMutationNotApplicable() {
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/sleep": "x\n"})
	s.uc = s.newGate(time.Second)

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckMutation).Status)
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckTestCount).Status)
}

func (s *GateTestSuite) TestGate_CancelRemovesWorktrees() {
	head := s.provenRed(map[string]string{".stub/sleep": "x\n"})
	ctx, cancel := context.WithTimeout(s.Ctx, 500*time.Millisecond)
	defer cancel()

	_, err := s.uc.Run(ctx, gateKey, gateRepo, head)

	s.Require().ErrorIs(err, context.DeadlineExceeded)
	s.Equal(0, s.CountRows("verdict"))
}

func (s *GateTestSuite) TestGateHandler_PassAnswersOKAndFailAnswersError() {
	head := s.provenRed(nil)
	handler := socket.NewGateHandler(s.uc)

	passed := handler(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(gateKey), Repo: gateRepo, SHA: head})
	s.Equal(socket.CodeOK, passed.Code, passed.Error)
	s.Contains(passed.Output, head)

	failing := s.commit("drop a test", map[string]string{oldTestFile: ""})
	failed := handler(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(gateKey), Repo: gateRepo, SHA: failing})
	s.Equal(socket.CodeError, failed.Code)
	s.Contains(failed.Output, gate.CheckTestCount)
}

func (s *GateTestSuite) TestRed_AssertionFailuresProveRed() {
	qa := s.commitQA(qaTestsAdded, nil)

	result, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.Require().NoError(err)
	s.Equal([]string{testAdd, testAddNeg}, result.TestIDs)
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(s.mainSHA, repos[0].RedBaseSHA)
	s.Equal(qa, repos[0].RedTestsSHA)
	s.Equal([]string{testAdd, testAddNeg}, repos[0].RedTestIDs)
}

func (s *GateTestSuite) TestRed_ErroringTestFails() {
	qa := s.commitQA("acme.add TestAdd compiles-with:src/add.txt\nacme.add TestAddRejectsNegative needs:src/add.txt\n", nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.requireNotRed(err, testAdd, "error")
}

func (s *GateTestSuite) TestRed_TestMissingFromJUnitFails() {
	qa := s.commitQA("acme.add TestAdd needs:src/add.txt\n", nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.requireNotRed(err, testAddNeg, "missing")
}

func (s *GateTestSuite) TestRed_TestAlreadyGreenOnTheBaseFails() {
	qa := s.commitQA("acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative pass\n", nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.requireNotRed(err, testAddNeg, "passes")
}

func (s *GateTestSuite) TestRed_AppliesOnlyQATestFiles() {
	qa := s.commitQA(qaTestsAdded, map[string]string{"src/add.txt": "add\n"})

	result, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.Require().NoError(err)
	s.Equal([]string{testAdd, testAddNeg}, result.TestIDs)
}

func (s *GateTestSuite) TestRed_SameIDsMustPassOnTheHead() {
	s.commitQA("acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n", nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commitImpl(nil)

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	redGreen := checkOf(verdict, gate.CheckRedGreen)
	s.Equal(domain.CheckFail, redGreen.Status)
	s.Contains(redGreen.Detail, testAddNeg)
	s.NotContains(redGreen.Detail, testAdd+" ")
}

func (s *GateTestSuite) TestRed_DirtyTreeIsRefused() {
	qa := s.commitQA(qaTestsAdded, nil)
	s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "src", "core.txt"), []byte("changed\n"), 0o644))

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "dirty")
}

func (s *GateTestSuite) TestRed_SHANotHeadIsRefused() {
	s.commitQA(qaTestsAdded, nil)
	s.commitImpl(nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "HEAD")
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Empty(repos)
}

func (s *GateTestSuite) requireNotRed(err error, id, reason string) {
	s.Require().ErrorIs(err, gate.ErrNotRed)
	for _, line := range strings.Split(err.Error(), "\n") {
		if strings.Contains(line, id) {
			s.Contains(line, reason)
			repos, rerr := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(rerr)
			s.Empty(repos)
			return
		}
	}
	s.Failf("no reason for the test", "%s not named in %q", id, err.Error())
}

// addWebRepo adds a second repo to the product whose clean checkout holds the only criterion test of the run.
func (s *GateTestSuite) addWebRepo() {
	origin := filepath.Join(s.root, "web.git")
	s.git(s.root, "init", "--quiet", "--bare", "-b", "main", origin)
	web := filepath.Join(s.base, "acme-web")
	s.git(s.root, "clone", "--quiet", origin, web)
	s.Require().NoError(os.MkdirAll(filepath.Join(web, "tests"), 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(web, "tests", "web_test.stub"), []byte("acme.web TestPage pass\n"), 0o644))
	s.git(web, "add", "-A")
	s.git(web, "commit", "--quiet", "-m", "web tests")
	s.registry.Projects[0].Repos = append(s.registry.Projects[0].Repos, config.Repo{Name: "acme-web", DefaultBranch: "main"})
	s.writeQATests("tests/web_test.stub")
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "shows the page", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelE2E, Kind: engine.KindHappy, File: "tests/web_test.stub", JUnitName: "acme.web.TestPage"},
	}}}})
	s.uc = s.newGate(gateTimeout)
}

func (s *GateTestSuite) TestRed_QATestEditedAfterRedFailsRedGreen() {
	head := s.provenRed(map[string]string{addTestFile: "acme.add TestAdd pass\nacme.add TestAddRejectsNegative pass\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckRedGreen, addTestFile)
}

func (s *GateTestSuite) TestRed_QATestRenamedAfterRedFailsRedGreen() {
	head := s.provenRed(map[string]string{addTestFile: "", "tests/sum_test.stub": qaTestsAdded})

	verdict := s.runGate(head)

	redGreen := checkOf(verdict, gate.CheckRedGreen)
	s.Equal(domain.CheckFail, redGreen.Status)
	s.Contains(redGreen.Detail, addTestFile)
}

func (s *GateTestSuite) TestRed_PanicOnTheBaseIsRefused() {
	qa := s.commitQA("acme.add TestAdd panic-unless:src/add.txt\nacme.add TestAddRejectsNegative needs:src/add.txt\n", nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.requireNotRed(err, testAdd, "errored")
}

func (s *GateTestSuite) TestRed_ImportErrorOnTheBaseIsRefused() {
	qa := s.commitQA("acme.add TestAdd raise-unless:src/add.txt:ModuleNotFoundError\nacme.add TestAddRejectsNegative needs:src/add.txt\n", nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.requireNotRed(err, testAdd, "errored")
}

func (s *GateTestSuite) TestRed_TypeErrorOnTheBaseIsRefused() {
	qa := s.commitQA("acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative raise-unless:src/add.txt:TypeError\n", nil)

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)

	s.requireNotRed(err, testAddNeg, "errored")
}

func (s *GateTestSuite) TestRed_SecondCallIsRefusedOutsideQA() {
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	again := s.commit("more qa tests", map[string]string{"tests/more_test.stub": "acme.more TestMore pass\n"})

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, again)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "already")
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.qaSHA, repos[0].RedTestsSHA)
}

func (s *GateTestSuite) TestRed_SecondCallIsAllowedBackInQA() {
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	again := s.commit("qa tests again", map[string]string{addTestFile: qaTestsAdded + "acme.add TestAddZero needs:src/add.txt\n"})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, again)

	s.Require().NoError(err)
	s.Equal(again, red.TestsSHA)
	s.Equal(s.mainSHA, red.BaseSHA)
}

func (s *GateTestSuite) TestGate_RepoWithoutCriterionTestsIsNotApplicableForRedGreen() {
	s.addWebRepo()
	head := s.commitImpl(nil)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckRedGreen).Status)
}

func (s *GateTestSuite) TestGate_ChangedFileMissingFromCoverageCountsAsUncovered() {
	head := s.provenRed(map[string]string{"src/orphan.code": "a\nb\nc\nd\ne\n"})

	s.requireOnlyFailing(s.runGate(head), gate.CheckDiffCoverage, "src/orphan.code")
}

func (s *GateTestSuite) TestGate_UnreportedCodeIsNotApplicableNever() {
	head := s.provenRed(map[string]string{
		"src/orphan.code":       "a\nb\n",
		".stub/diff-cover.json": `{"lines":0,"missing":0,"percent":0}`,
	})

	s.requireOnlyFailing(s.runGate(head), gate.CheckDiffCoverage, "src/orphan.code")
}

func (s *GateTestSuite) TestRed_ReProofInQAKeepsTheOriginalBase() {
	s.provenRed(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	verified := s.commit("qa verify edits a proven-red test", map[string]string{
		addTestFile: qaTestsAdded + "acme.add TestAddZero needs:src/add.txt\n",
	})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, verified)

	s.Require().NoError(err)
	s.Equal(s.mainSHA, red.BaseSHA)
	s.Equal(verified, red.TestsSHA)
	s.Equal([]string{testAdd, testAddNeg}, red.TestIDs)
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.mainSHA, repos[0].RedBaseSHA)
	s.Equal(verified, repos[0].RedTestsSHA)
	verdict := s.runGate(verified)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status)
}

func (s *GateTestSuite) TestRed_ReProofAlreadyGreenOnTheOriginalBaseIsRefused() {
	s.provenRed(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	verified := s.commit("qa verify weakens a proven-red test", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative pass\n",
	})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, verified)

	s.Require().ErrorIs(err, gate.ErrNotRed)
	s.Contains(err.Error(), s.mainSHA)
	s.Contains(err.Error(), testAddNeg+" passes")
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.qaSHA, repos[0].RedTestsSHA)
}

func (s *GateTestSuite) TestRed_ReProofOffTheOriginalBaseIsRefused() {
	qa := s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, domain.RedBase{Repo: gateRepo, BaseSHA: qa, TestsSHA: qa, TestIDs: []string{testAdd}}, s.Clock.Now()))
	s.git(s.checkout, "checkout", "--quiet", "-b", "elsewhere", s.mainSHA)
	elsewhere := s.commit("qa tests on another line", map[string]string{addTestFile: qaTestsAdded})

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, elsewhere)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "not an ancestor")
}

func (s *GateTestSuite) TestGate_LiveQAListCannotEscapeTheTamperDiff() {
	head := s.provenRed(nil)
	weak := "acme.add TestAdd pass\nacme.add TestAddRejectsNegative pass\n"
	head = s.commit("weaken and decoy", map[string]string{addTestFile: weak, "tests/decoy_test.stub": weak})
	s.writeQATests("tests/decoy_test.stub")
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "tests/decoy_test.stub", JUnitName: testAdd},
		{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: "tests/decoy_test.stub", JUnitName: testAddNeg},
	}}}})

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckRedGreen).Status)
	s.Contains(checkOf(verdict, gate.CheckRedGreen).Detail, addTestFile)
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckCriteria).Status)
}

func (s *GateTestSuite) TestGate_QAListDroppingAStoredFileFailsRedGreen() {
	head := s.provenRed(nil)
	s.writeQATests("tests/other_test.stub")

	verdict := s.runGate(head)

	redGreen := checkOf(verdict, gate.CheckRedGreen)
	s.Equal(domain.CheckFail, redGreen.Status)
	s.Contains(redGreen.Detail, "qa-tests.json")
}

func (s *GateTestSuite) TestGate_CriteriaDroppingAStoredTestFailsCriteria() {
	head := s.provenRed(nil)
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
	}}}})

	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "T2")
}

// reProofSetup proves red with a negative test the implementation does not satisfy, then moves the run back to QA.
func (s *GateTestSuite) reProofSetup() {
	s.commitQA("acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n", nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
}

func (s *GateTestSuite) TestRed_ReProofDroppingAStoredRedIDIsRefused() {
	s.reProofSetup()
	dropped := s.commit("drop the failing test", map[string]string{addTestFile: "acme.add TestAdd needs:src/add.txt\n"})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
	}}}})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, dropped)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), testAddNeg)
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.qaSHA, repos[0].RedTestsSHA)
}

func (s *GateTestSuite) TestRed_ReProofDroppingAStoredCriteriaTestIsRefused() {
	s.reProofSetup()
	renamed := s.commit("rename the failing test", map[string]string{addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddOther needs:src/neg.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n"})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: testAddNeg},
		{ID: "T4", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: "acme.add.TestAddOther"},
	}}}})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, renamed)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "T2")
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeOfMainProvesTheNewCriteriaOnTheMergedMain() {
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	newMain := s.commit("main moves on", map[string]string{"src/core.txt": "core v2\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	const testAddZero = "acme.add.TestAddZero"
	reworked := s.commit("qa reworks the tests for the merged main", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddZero needs:src/add.txt\n",
	})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: testAddZero},
	}}}})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().NoError(err)
	s.Equal(newMain, red.BaseSHA)
	s.Equal(reworked, red.TestsSHA)
	s.Equal([]string{testAdd, testAddZero}, red.TestIDs)
	s.Require().Len(red.ReProofs, 1)
	s.Contains(red.ReProofs[0], newMain)
	s.Contains(red.ReProofs[0], "main")
	verdict := s.runGate(reworked)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status, checkOf(verdict, gate.CheckRedGreen).Detail)
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeOfMainKeepsTheContractOnTheMergedMain() {
	contract := s.commit("contract stubs", map[string]string{"src/contract.txt": "stub\n"})
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	newMain := s.commit("main moves on", map[string]string{"src/core.txt": "core v2\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	reworked := s.commit("qa reworks the tests for the merged main", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddZero needs:src/add.txt\n",
	})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: "acme.add.TestAddZero"},
	}}}})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().NoError(err)
	s.Equal(fmt.Sprintf("%s %s", newMain, contract), s.git(s.checkout, "log", "-1", "--format=%P", red.BaseSHA))
	s.Equal("stub", s.git(s.checkout, "show", red.BaseSHA+":src/contract.txt"))
	s.Equal("core v2", s.git(s.checkout, "show", red.BaseSHA+":src/core.txt"))
	verdict := s.runGate(reworked)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status, checkOf(verdict, gate.CheckRedGreen).Detail)
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeKeepsBothSidesOfAContractConflict() {
	s.commit("contract stubs", map[string]string{"src/core.txt": "core\nregister contract api\n"})
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", map[string]string{"src/core.txt": "core\nregister main api\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	reworked := s.commit("qa reworks the tests for the merged main", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddZero needs:src/add.txt\n",
	})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: "acme.add.TestAddZero"},
	}}}})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().NoError(err)
	core := s.git(s.checkout, "show", red.BaseSHA+":src/core.txt")
	s.Contains(core, "register contract api")
	s.Contains(core, "register main api")
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeWhoseBothSidesDoNotBuildStaysOnTheOriginalRedBase() {
	s.commit("contract stubs", map[string]string{"src/core.txt": "core\ndeclare Repos []string\n"})
	s.provenRed(nil)
	original := s.git(s.checkout, "rev-parse", s.qaSHA+"^1")
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", map[string]string{"src/core.txt": "core\ndeclare Repos map[string]Repo\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	reworked := s.commit("qa reworks the tests for the merged main", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddZero needs:src/add.txt\n",
	})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: "acme.add.TestAddZero"},
	}}}})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().NoError(err)
	s.Equal(original, red.BaseSHA, "a both-sides merge that does not build falls back to the original red base")
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeKeepsTheProofOfTheTestsThatBuildOnNoBaseWhenTheTestsOnlyAdapt() {
	s.commit("contract stubs", map[string]string{"src/core.txt": "core\ndeclare Repos []string\n"})
	s.provenRed(nil)
	original := s.git(s.checkout, "rev-parse", s.qaSHA+"^1")
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", map[string]string{"src/core.txt": "core\ndeclare Repos map[string]Repo\n", "src/main-api.txt": "api\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	adapted := s.commit("qa adapts the tests to the merged main API", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative builds-with:src/main-api.txt\n",
	})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, adapted)

	s.Require().NoError(err)
	s.Equal(original, red.BaseSHA)
	s.Equal(adapted, red.TestsSHA)
	s.Equal([]string{testAdd, testAddNeg}, red.TestIDs)
	s.Require().Len(red.ReProofs, 1)
	s.Contains(red.ReProofs[0], "kept")
	verdict := s.runGate(adapted)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status, checkOf(verdict, gate.CheckRedGreen).Detail)
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeThatBuildsOnNoBaseRefusesANewRedTest() {
	s.commit("contract stubs", map[string]string{"src/core.txt": "core\ndeclare Repos []string\n"})
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", map[string]string{"src/core.txt": "core\ndeclare Repos map[string]Repo\n", "src/main-api.txt": "api\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	reworked := s.commit("qa adds a test on the merged main API", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative builds-with:src/main-api.txt\nacme.add TestAddZero builds-with:src/main-api.txt\n",
	})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: testAddNeg},
		{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: "acme.add.TestAddZero"},
	}}}})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().ErrorIs(err, gate.ErrNotRed)
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.qaSHA, repos[0].RedTestsSHA)
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeOfMainMustBeRedOnTheMergedMain() {
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main gets the add", map[string]string{"src/add.txt": "add\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	reworked := s.commit("qa drops a test", map[string]string{addTestFile: "acme.add TestAdd needs:src/add.txt\n"})
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
	}}}})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().ErrorIs(err, gate.ErrNotRed)
	s.Contains(err.Error(), testAdd+" passes")
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.qaSHA, repos[0].RedTestsSHA)
}

func (s *GateTestSuite) TestRed_ReProofIsListedInTheVerdict() {
	s.reProofSetup()
	weakened := s.commit("weaken the failing test", map[string]string{addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/add.txt\n"})

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, weakened)
	s.Require().NoError(err)
	verdict := s.runGate(weakened)

	s.Require().Len(verdict.RedReProofs, 1)
	s.Contains(verdict.RedReProofs[0], weakened)
	s.Contains(verdict.RedReProofs[0], addTestFile)
	stored, err := s.verdicts.Latest(s.Ctx, gateKey, gateRepo)
	s.Require().NoError(err)
	s.Equal(verdict.RedReProofs, stored.RedReProofs)
}

func (s *GateTestSuite) TestGate_NewQAFileAfterRedKeepsRedGreen() {
	head := s.provenRed(map[string]string{"tests/extra_test.stub": "acme.add TestAddExtra pass\n"})
	s.writeQATests(addTestFile, "tests/extra_test.stub")

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status)
}

func (s *GateTestSuite) TestRed_ReProofKeepsSupplementaryFilesOutOfProof() {
	const regression = "tests/settings-return_test.stub"
	const helper = "tests/settings-fixture.stub"
	s.provenRed(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":["tests/add_test.stub"],"supplementary_files":["tests/settings-return_test.stub","tests/settings-fixture.stub"]}`), 0o644))
	head := s.commit("qa regression", map[string]string{
		regression: "acme.add TestSettingsReturn compiles-with:src/add.txt\n",
		helper:     "fixture for the implemented API\n",
	})

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(s.mainSHA, proof.BaseSHA)
	s.Equal([]string{addTestFile}, proof.QAFiles)
	s.Equal([]string{testAdd, testAddNeg}, proof.TestIDs)
	report, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "red", gateRepo, "red", "junit.xml"))
	s.Require().NoError(err)
	s.NotContains(string(report), "TestSettingsReturn")
	verdict := s.runGate(head)
	s.True(verdict.Passed(), "%+v", verdict.Checks)

	head = s.commit("regression fails", map[string]string{regression: "acme.add TestSettingsReturn fail\n"})
	s.requireOnlyFailing(s.runGate(head), gate.CheckTestsPass, "TestSettingsReturn")
}

func (s *GateTestSuite) TestRed_StoredFilesCannotBecomeSupplementary() {
	head := s.provenRed(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{"files":[],"supplementary_files":["tests/add_test.stub"]}`), 0o644))

	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "not a QA test file")
	verdict := s.runGate(head)
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckRedGreen).Status)
	s.Contains(checkOf(verdict, gate.CheckRedGreen).Detail, "no longer lists")
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckCriteria).Status)
}

func (s *GateTestSuite) TestGate_DotSlashPathsInTheRunFilesPass() {
	s.writeQATests("./" + addTestFile)
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
		{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "./" + addTestFile, JUnitName: testAdd},
		{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: "./" + addTestFile, JUnitName: testAddNeg},
	}}}})
	head := s.provenRed(nil)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckCriteria).Status)
}

func (s *GateTestSuite) TestRed_ReProofDroppingAStoredQAFileIsRefused() {
	const helperFile = "tests/helper.stub"
	s.writeQATests(addTestFile, helperFile)
	s.commitQA(qaTestsAdded, map[string]string{helperFile: "strict helper\n"})
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commitImpl(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	s.writeQATests(addTestFile)

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), helperFile)
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(s.qaSHA, repos[0].RedTestsSHA)
	s.Equal([]string{addTestFile, helperFile}, repos[0].RedQAFiles)
}
