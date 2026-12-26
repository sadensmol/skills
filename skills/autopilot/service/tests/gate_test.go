package tests_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/proc"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/sadensmol/autopilot/internal/usecase"
	"github.com/sadensmol/autopilot/tests"
	"github.com/stretchr/testify/require"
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
	seed := new(GateTestSuite)
	seed.SetT(t)
	seed.SetupSuite()
	t.Cleanup(seed.TearDownSuite)

	// Keep tests that mutate process env vars or assert tight wall-clock time boxes sequential.
	sequential := map[string]bool{
		"TestFixtureAcceptanceRefusesEveryTrustBoundaryChange":                   true,
		"TestNativeConfiguredPriorityPreservesRealReproofThroughCleanupAndStorage": true,
		"TestGate_MutationHasItsOwnTimeBoxAfterTheGateTimeBox":                   true,
		"TestGate_TestCountHasItsOwnTimeBoxAfterTheGateTimeBox":                  true,
		"TestGate_TestCountTimeBoxHitCouldNotRun":                                true,
		"TestGate_TimeBoxFailsAndRemovesWorktrees":                               true,
		"TestGate_ManualQARepoTimeBoxLeavesMutationNotApplicable":                true,
	}
	canParallel := os.Getenv("GOFLAGS") == "" && os.Getenv("PYTEST_ADDOPTS") == "" && os.Getenv("NODE_OPTIONS") == ""
	suiteType := reflect.TypeOf((*GateTestSuite)(nil))
	for i := 0; i < suiteType.NumMethod(); i++ {
		m := suiteType.Method(i)
		if !strings.HasPrefix(m.Name, "Test") || m.Type.NumIn() != 1 || m.Type.NumOut() != 0 {
			continue
		}
		method := m
		t.Run(method.Name, func(t *testing.T) {
			if canParallel && !sequential[method.Name] {
				t.Parallel()
			}
			s := new(GateTestSuite)
			s.SetT(t)
			s.SetupTest()
			defer s.TearDownTest()
			method.Func.Call([]reflect.Value{reflect.ValueOf(s)})
		})
	}
}

func gateRegistry() config.Registry {
	var b config.Registry
	b.Projects = []config.Project{{
		SlackChannel: gateProduct, LinearTeam: "ACM",
		Repos: []config.Repo{{Name: gateRepo, DefaultBranch: "main"}},
	}}
	return b
}

type gateRepoSeed struct {
	origin   string
	checkout string
	mainSHA  string
}

var gateSeed *gateRepoSeed

func (s *GateTestSuite) SetupSuite() {
	root := s.T().TempDir()
	origin := filepath.Join(root, "origin.git")
	checkout := filepath.Join(root, "checkout")
	s.git(root, "init", "--quiet", "--bare", "-b", "main", origin)
	s.git(root, "clone", "--quiet", origin, checkout)
	s.git(checkout, "checkout", "--quiet", "-b", "main")
	s.checkout = checkout
	mainSHA := s.commit("main", map[string]string{
		oldTestFile:    "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n",
		"src/core.txt": "core\n",
	})
	s.git(checkout, "push", "--quiet", "origin", "main")
	s.git(checkout, "checkout", "--quiet", "-b", "kim/acm-11")
	s.checkout = ""
	gateSeed = &gateRepoSeed{origin: origin, checkout: checkout, mainSHA: mainSHA}
}

func (s *GateTestSuite) TearDownSuite() {
	gateSeed = nil
}

func (s *GateTestSuite) SetupTest() {
	s.Suite.SetupTest()
	root := s.T().TempDir()
	s.root = root
	s.registry = gateRegistry()
	origin := filepath.Join(root, "origin.git")
	s.base = filepath.Join(root, "runs", string(gateKey))
	s.checkout = filepath.Join(s.base, gateRepo)
	if gateSeed != nil {
		s.Require().NoError(os.CopyFS(origin, os.DirFS(gateSeed.origin)))
		s.Require().NoError(os.CopyFS(s.checkout, os.DirFS(gateSeed.checkout)))
		cfgPath := filepath.Join(s.checkout, ".git", "config")
		raw, err := os.ReadFile(cfgPath)
		s.Require().NoError(err)
		s.Require().NoError(os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(raw), gateSeed.origin, origin)), 0o644))
		s.mainSHA = gateSeed.mainSHA
	} else {
		s.git(root, "init", "--quiet", "--bare", "-b", "main", origin)
		s.git(root, "clone", "--quiet", origin, s.checkout)
		s.git(s.checkout, "checkout", "--quiet", "-b", "main")
		s.mainSHA = s.commit("main", map[string]string{
			oldTestFile:    "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n",
			"src/core.txt": "core\n",
		})
		s.git(s.checkout, "push", "--quiet", "origin", "main")
		s.git(s.checkout, "checkout", "--quiet", "-b", "kim/acm-11")
	}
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
		s.Contains([]domain.CheckStatus{domain.CheckPass, domain.CheckNotApplicable, domain.CheckDiagnostic}, c.Status, "%s: %s", c.Name, c.Detail)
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
		if c.Name == gate.CheckMutation {
			s.Equal(domain.CheckNotApplicable, c.Status, "%s: %s", c.Name, c.Detail)
		} else {
			s.Equal(domain.CheckPass, c.Status, "%s: %s", c.Name, c.Detail)
		}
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
	s.Empty(s.stub.MutationFiles())
}

type planningSampler struct{}

func (planningSampler) Sample(context.Context) (domain.Resources, error) {
	return domain.Resources{MemTotal: 10 << 30, MemAvailable: 6 << 30, Load1: 8, CPUs: 4}, nil
}

func (s *GateTestSuite) TestNativeCompletedGateReturnsToPlanningForTheNextRepo() {
	head := s.provenRed(nil)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	verdict := s.runGate(head)
	s.Require().True(verdict.Passed(), "%+v", verdict.Checks)
	proofs, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	verdicts, err := s.verdicts.List(s.Ctx, gateKey)
	s.Require().NoError(err)
	for _, loop := range []domain.Loop{domain.LoopGate, domain.LoopReview, domain.LoopPR} {
		_, err := s.runs.IncLoop(s.Ctx, gateKey, loop, s.Clock.Now())
		s.Require().NoError(err)
	}
	tracker := tests.NewFakeLinear(s.T())
	tracker.On("IssueByKey", func(map[string]any) tests.LinearReply {
		return tests.LinearReply{Data: map[string]any{"issue": map[string]any{"id": "issue", "state": map[string]any{"name": "In QA"}}}}
	})
	tracker.On("TeamByKey", func(map[string]any) tests.LinearReply {
		return tests.LinearReply{Data: map[string]any{"teams": map[string]any{"nodes": []map[string]any{{"id": "team", "key": "ACM"}}}}}
	})
	tracker.On("WorkflowStates", func(map[string]any) tests.LinearReply {
		return tests.LinearReply{Data: map[string]any{"workflowStates": map[string]any{"nodes": []map[string]any{
			{"id": "planning", "name": "Planning"}, {"id": "qa", "name": "In QA"},
		}, "pageInfo": map[string]any{"hasNextPage": false}}}}
	})
	tracker.On("SetState", func(map[string]any) tests.LinearReply {
		return tests.LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
	registry := s.registry
	registry.Linear.Statuses = map[string]string{"planning": "Planning", "qa": "In QA"}
	guard := usecase.NewAsk(usecase.AskData{})
	status := usecase.NewStatus(usecase.StatusData{
		Registry: registry, Runs: s.runs, Asks: repository.NewAsk(s.DB), Guard: guard,
		Linear: linear.NewClient(tracker.URL(), "unused", nil), Now: s.Clock.Now,
	})
	steps := socket.NewSteps()
	watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: domain.ResourceLimits{MemoryCriticalPercent: 5, MemoryHighPercent: 12},
		Runs: s.runs, Status: status, Guard: guard, Steps: steps, Sampler: planningSampler{},
		Processes: proc.New(), Projects: config.NewProjectStore(registry), Tests: testslot.New(s.T().TempDir()), Now: s.Clock.Now,
	})
	mux := socket.NewMux()
	mux.Register(socket.VerbStatus, socket.PlanningStatus(watch, socket.PauseGuard(s.runs, guard, s.Clock.Now,
		socket.QALane(watch, steps, s.runs, guard, s.Clock.Now, socket.NewStatusHandler(status)))))
	path := s.shortSocketPath("planning.sock")
	server, err := socket.NewServer(path, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	defer func() { cancel(); s.Require().NoError(<-done) }()
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			s.Require().NoError(status.Move(s.Ctx, gateKey, "qa"))
			before, err := s.runs.FindByKey(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Equal(domain.PauseNone, before.Pause)
			s.Require().Empty(steps.Running())
			var out, errOut bytes.Buffer

			code := cli.Run([]string{"status", string(gateKey), "planning"}, cli.Env{
				Getenv: func(name string) string {
					if name == "AUTOPILOT_SOCKET" { return path }
					if name == "AUTOPILOT_HARNESS" { return harness }
					return ""
				},
				Getwd: func() (string, error) { return s.base, nil },
			}, &out, &errOut)

			s.Require().Equal(cli.ExitOK, code, errOut.String())
			after, err := s.runs.FindByKey(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(domain.Phase("planning"), after.Phase)
			s.Equal(domain.Phase("qa"), after.PreviousPhase)
			s.Equal(domain.PauseNone, after.Pause)
			s.Equal(before.SessionID, after.SessionID)
			storedProofs, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(proofs, storedProofs)
			storedVerdicts, err := s.verdicts.List(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(verdicts, storedVerdicts)
			loops, err := s.runs.Loops(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(map[domain.Loop]int{domain.LoopGate: 1, domain.LoopReview: 1, domain.LoopPR: 1}, loops)
		})
	}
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

func (s *GateTestSuite) TestManualOnlyCheckpointCoexistsWithMergeImportedSupplementaryOwnership() {
	// fails when ownership that a work-merge receipt imported from the merged base counts as new automated evidence
	const imported, own = "tests/imported-helper.stub", "tests/own-helper.stub"
	baseline := s.manualOnlySetup()
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, baseline)
	s.Require().NoError(err)
	branch := s.git(s.checkout, "rev-parse", "--abbrev-ref", "HEAD")
	s.git(s.checkout, "checkout", "--quiet", "-b", "upstream", baseline)
	incoming := s.commit("merged sibling QA helper", map[string]string{imported: "proven upstream helper\n"})
	s.git(s.checkout, "update-ref", "refs/remotes/origin/main", incoming)
	s.git(s.checkout, "checkout", "--quiet", branch)
	s.commit("article content", map[string]string{"content/article.md": "English article\n"})
	s.git(s.checkout, "merge", "--no-commit", "--no-ff", "origin/main")
	manifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.Require().NoError(os.WriteFile(manifest, []byte(fmt.Sprintf(`{"supplementary_files":[%q]}`, imported)), 0o600))
	_, err = engine.MergeWork(s.Ctx, engine.MergeWorkData{Repo: s.checkout, Base: s.base, SHA: s.git(s.checkout, "rev-parse", "HEAD"), Incoming: "origin/main", IncomingSHA: incoming, IncomingQATests: manifest})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(fmt.Sprintf(`{"supplementary_files":[%q]}`, imported)), 0o600))
	head := s.commit("merge origin/main", nil)

	verdict := s.runGate(head)

	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckRedGreen).Status, checkOf(verdict, gate.CheckRedGreen).Detail)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(fmt.Sprintf(`{"supplementary_files":[%q,%q]}`, imported, own)), 0o600))
	head = s.commit("own new helper", map[string]string{own: "new evidence of this run\n"})
	verdict = s.runGate(head)
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckRedGreen).Status)
	s.Contains(checkOf(verdict, gate.CheckRedGreen).Detail, "new automated evidence needs its own proof")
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
		s.proofScenarioParallel(string(phase), func(s *GateTestSuite) {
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
		s.proofScenarioParallel(invalid, func(s *GateTestSuite) {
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
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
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

func (s *GateTestSuite) TestMixedManualScopeCorrection_PerTestOwnershipAllowsSiblingEditRejectsOwnedEdit() {
	s.mixedProofSetup()
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(`{
		"files": [],
		"supplementary_files": [],
		"tests": [
			{"file": "tests/add_test.stub", "name": "TestAdd"},
			{"file": "tests/add_test.stub", "name": "TestAddRejectsNegative"}
		],
		"supplementary_tests": [
			{"file": "tests/old_test.stub", "name": "TestOld"},
			{"file": "tests/old_test.stub", "name": "TestOld2"}
		]
	}`), 0o600))
	s.commitQA(qaTestsAdded+"acme.add TestSibling pass\n", nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)

	// Builder edits an independent sibling test in the shared per-test file.
	impl := implFiles()
	impl[addTestFile] = qaTestsAdded + "acme.add TestSibling pass\nacme.add TestBuilderAdded pass\n"
	head := s.commit("builder adds sibling test", impl)

	store := repository.NewAsk(s.DB)
	s.uc = usecase.NewGate(usecase.GateData{OwnerAsks: store, Guard: usecase.NewAsk(usecase.AskData{}), Registry: s.registry,
		Runs: s.runs, Verdicts: s.verdicts, Checker: gate.New(gate.Data{Detect: s.stub.Detect, Timeout: gateTimeout}), Now: s.Clock.Now})
	ask, err := store.Create(s.Ctx, repository.CreateAskData{IssueKey: gateKey, Question: "Scope?", Now: s.Clock.Now()})
	s.Require().NoError(err)
	s.Require().NoError(store.Answer(s.Ctx, ask.ID, domain.AskAnswer{Text: "Keep original scope.", By: domain.AnsweredBySlack}, s.Clock.Now()))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "issue.md"), []byte("Original scope.\n"), 0o600))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "scope-proposal.md"), []byte("# Scope\n"), 0o600))
	patch := `{"changes":[{"criterion_id":"AC2","field":"manual","before":"Owner checks the actual pictures","after":"Owner checks the requested pictures"}]}`
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "scope-corrections.json"), []byte(patch), 0o600))

	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Clarify manual scope", OwnerAsk: ask.ID,
		QAProposal: "run/scope-proposal.md", Corrections: "run/scope-corrections.json"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	s.Len(preview.Receipt, 64)

	// Editing the QA-owned test in the shared file must be refused.
	tampered := s.commit("tamper owned test", map[string]string{
		addTestFile: "acme.add TestAdd pass\nacme.add TestAddRejectsNegative needs:src/add.txt\nacme.add TestSibling pass\n",
	})
	d.SHA = tampered
	_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "TestAdd")
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativePreviewPreservesProof() {
	head, ask := s.scopeCorrectionSetup(true)
	before, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	criteriaBefore, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	proofRuns := len(s.stub.TestOuts())
	mux := socket.NewMux()
	mux.Register(socket.VerbManualPolicyRefresh, socket.NewManualPolicyHandler(s.uc))
	path := s.shortSocketPath("scope-policy.sock")
	server, err := socket.NewServer(path, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	defer func() { cancel(); s.Require().NoError(<-done) }()
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			var out, errOut bytes.Buffer
			args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head,
				"--reason", "Control room adjudicates the answered source as a scope correction, not a policy selection",
				"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json"}
			code := cli.Run(args, cli.Env{Getenv: func(name string) string {
				if name == "AUTOPILOT_SOCKET" { return path }
				if name == "AUTOPILOT_HARNESS" { return harness }
				return ""
			}, Getwd: func() (string, error) { return s.root, nil }}, &out, &errOut)
			s.Require().Equal(cli.ExitOK, code, errOut.String())
			s.Contains(out.String(), "receipt")
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
			criteriaAfter, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
			s.Require().NoError(err)
			s.Equal(criteriaBefore, criteriaAfter)
			s.Equal(proofRuns, len(s.stub.TestOuts()))
		})
	}
}

func (s *GateTestSuite) scopeCorrectionSetup(includePending bool) (string, domain.Ask) {
	s.mixedProofSetup()
	if !includePending {
		criteria, err := engine.LoadCriteria(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
		s.Require().NoError(err)
		criteria.Criteria = criteria.Criteria[:3]
		s.writeCriteria(criteria)
	}
	head := s.provenRed(nil)
	store := repository.NewAsk(s.DB)
	s.uc = usecase.NewGate(usecase.GateData{OwnerAsks: store, Guard: usecase.NewAsk(usecase.AskData{}), Registry: s.registry,
		Runs: s.runs, Verdicts: s.verdicts, Checker: gate.New(gate.Data{Detect: s.stub.Detect, Timeout: gateTimeout}), Now: s.Clock.Now})
	ask, err := store.Create(s.Ctx, repository.CreateAskData{IssueKey: gateKey, Question: "Choose the agent-added scenario?", Now: s.Clock.Now()})
	s.Require().NoError(err)
	s.Require().NoError(store.Answer(s.Ctx, ask.ID, domain.AskAnswer{Text: "I did not request that scenario. Keep the original scope.", By: domain.AnsweredBySlack}, s.Clock.Now()))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "issue.md"), []byte("Original owner scope: recognizable pictures and the real integration.\n"), 0o600))
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "scope-proposal.md"), []byte("# QA scope correction\nRemove agent-added wording only. Keep every automated identity, human case kind and required integration pending.\n"), 0o600))
	patch := `{"changes":[{"criterion_id":"AC2","field":"manual","before":"Owner checks the actual pictures","after":"Owner checks the requested recognizable pictures"},{"criterion_id":"AC2","field":"manual_case","case_index":1,"kind":"edge","before":"Rotate with the longest translated labels","after":"Rotate through the existing supported views with the longest translated labels"},{"criterion_id":"AC4","field":"pending","before":"Requires the actual parallel implementation","after":"Requires the actual parallel implementation within the original owner scope"}]}`
	if !includePending {
		var edits domain.ManualScopeEdits
		s.Require().NoError(json.Unmarshal([]byte(patch), &edits))
		edits.Changes = edits.Changes[:2]
		body, err := json.Marshal(edits)
		s.Require().NoError(err)
		patch = string(body)
	}
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "scope-corrections.json"), []byte(patch), 0o600))
	return head, ask
}

func (s *GateTestSuite) scopeNativeClient() (func(string, ...string) (int, string, string), func()) {
	mux := socket.NewMux()
	mux.Register(socket.VerbManualPolicyRefresh, socket.NewManualPolicyHandler(s.uc))
	path := s.shortSocketPath("scope-native.sock")
	server, err := socket.NewServer(path, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	call := func(harness string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := cli.Run(args, cli.Env{Getenv: func(name string) string {
			if name == "AUTOPILOT_SOCKET" { return path }
			if name == "AUTOPILOT_HARNESS" { return harness }
			return ""
		}, Getwd: func() (string, error) { return s.root, nil }}, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	return call, func() { cancel(); s.Require().NoError(<-done) }
}

func (s *GateTestSuite) scopeRunnerSetup(language profile.Language, folder string) (string, domain.Ask) {
	s.mixedProofSetup()
	criteria, err := engine.LoadCriteria(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	primary, retained := filepath.ToSlash(filepath.Join(folder, addTestFile)), filepath.ToSlash(filepath.Join(folder, oldTestFile))
	redClass, oldClass := "acme.add", "acme.core"
	baseline := map[string]string{"go.mod": "module example.test/host\n"}
	if language == profile.LanguageNode {
		baseline[filepath.Join(folder, "package.json")] = `{"devDependencies":{"vitest":"5.1.2"}}`
		redClass, oldClass = addTestFile, oldTestFile
		if folder == "" { delete(baseline, "go.mod") }
	} else if language == profile.LanguagePython {
		delete(baseline, "go.mod")
		baseline["pyproject.toml"] = "[project]\nname = 'acme'\nversion = '1.0'\n"
	}
	baseline[retained] = fmt.Sprintf("%s TestOld pass\n%s TestOld2 pass\n", oldClass, oldClass)
	for i := range criteria.Criteria {
		for j, ref := range criteria.Criteria[i].Tests {
			criteria.Criteria[i].Tests[j].File = filepath.ToSlash(filepath.Join(folder, ref.File))
			if language == profile.LanguageNode {
				class := redClass
				if ref.Proof == "retained" { class = oldClass }
				parts := strings.Split(ref.JUnitName, ".")
				criteria.Criteria[i].Tests[j].JUnitName = fmt.Sprintf("%s > arithmetic > %s", class, parts[len(parts)-1])
			}
		}
	}
	s.mainSHA = s.commit("runner baseline", baseline)
	s.git(s.checkout, "push", "--quiet", "origin", "HEAD:main")
	s.writeCriteria(criteria)
	ownership, err := json.Marshal(engine.QATests{Files: []string{primary}, SupplementaryFiles: []string{retained}})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), ownership, 0o600))
	store := repository.NewAsk(s.DB)
	var calls atomic.Int32
	var fail atomic.Bool
	s.uc = usecase.NewGate(usecase.GateData{OwnerAsks: store, Guard: usecase.NewAsk(usecase.AskData{}), Registry: s.registry,
		Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
		Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
			metadata, err := profile.Detect(dir, overrides)
			if err != nil { return gate.Detected{}, err }
			return gate.Detected{Profile: &publicationProfileTool{StubProfile: s.stub, metadata: metadata, calls: &calls, fail: &fail}, Language: metadata.Language, Floors: metadata.Floors}, nil
		}})})
	head := s.commit("runner assertion proof", map[string]string{primary: fmt.Sprintf("%s TestAdd needs:src/add.txt\n%s TestAddRejectsNegative needs:src/add.txt\n", redClass, redClass)})
	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)
	s.Require().NoError(err)
	ask, err := store.Create(s.Ctx, repository.CreateAskData{IssueKey: gateKey, Question: "Was the additional scenario requested?", Now: s.Clock.Now()})
	s.Require().NoError(err)
	s.Require().NoError(store.Answer(s.Ctx, ask.ID, domain.AskAnswer{Text: "Keep the original scope.", By: domain.AnsweredBySlack}, s.Clock.Now()))
	for name, body := range map[string]string{
		"issue.md": "Original owner scope: recognizable pictures and the required integration.\n",
		"scope-proposal.md": "Full QA proposal: clarify only the existing human summary. Keep every automated identity, human case and pending integration.\n",
		"scope-corrections.json": `{"changes":[{"criterion_id":"AC2","field":"manual","before":"Owner checks the actual pictures","after":"Owner checks the requested recognizable pictures"}]}`,
	} {
		s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), name), []byte(body), 0o600))
	}
	return head, ask
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativeUsesSelectedRunner() {
	for _, harness := range []string{"claude", "opencode"} {
		for _, runner := range []struct { name string; language profile.Language; folder string }{
			{name: "nested Vitest", language: profile.LanguageNode, folder: "web"},
			{name: "Vitest dir override", language: profile.LanguageNode, folder: "web"},
			{name: "root Vitest", language: profile.LanguageNode},
			{name: "Go", language: profile.LanguageGo},
			{name: "Python", language: profile.LanguagePython},
		} {
			s.proofScenarioParallel(fmt.Sprintf("%s/%s", harness, runner.name), func(s *GateTestSuite) {
				if runner.name == "Vitest dir override" { s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"dir": runner.folder} }
				head, ask := s.scopeRunnerSetup(runner.language, runner.folder)
				before, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				criteriaPath := filepath.Join(engine.RunFolder(s.base), "criteria.json")
				original, err := os.ReadFile(criteriaPath)
				s.Require().NoError(err)
				proofRuns := len(s.stub.TestOuts())
				call, stop := s.scopeNativeClient()
				defer stop()
				args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Source-bound wording correction only",
					"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json"}

				code, output, errOut := call(harness, args...)

				s.Require().Equal(cli.ExitOK, code, errOut)
				var preview usecase.ManualPolicyRefreshResult
				s.Require().NoError(json.Unmarshal([]byte(output), &preview))
				s.False(preview.Applied)
				s.Equal(fmt.Sprintf("%x", sha256.Sum256(original)), preview.BeforeHash)
				expected := bytes.Replace(original, []byte(`"Owner checks the actual pictures"`), []byte(`"Owner checks the requested recognizable pictures"`), 1)
				s.Equal(string(expected), preview.Criteria)
				s.Equal(fmt.Sprintf("%x", sha256.Sum256(expected)), preview.AfterHash)
				unchanged, err := os.ReadFile(criteriaPath)
				s.Require().NoError(err)
				s.Equal(original, unchanged)
				after, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(before, after)
				s.Require().NoError(os.WriteFile(criteriaPath, expected, 0o600))
				code, output, errOut = call(harness, append(args, "--receipt", preview.Receipt)...)
				s.Require().Equal(cli.ExitOK, code, errOut)
				var applied usecase.ManualPolicyRefreshResult
				s.Require().NoError(json.Unmarshal([]byte(output), &applied))
				s.True(applied.Applied)
				s.Equal(preview.Receipt, applied.Receipt)
				after, err = s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(before[0].RedBaseSHA, after[0].RedBaseSHA)
				s.Equal(before[0].RedTestsSHA, after[0].RedTestsSHA)
				s.Equal(before[0].RedTestIDs, after[0].RedTestIDs)
				s.Equal(before[0].RedQAFiles, after[0].RedQAFiles)
				for i, claim := range before[0].RedCriteriaTests {
					if claim.Requirement != "manual" { s.Equal(claim, after[0].RedCriteriaTests[i]) }
				}
				s.Equal(proofRuns, len(s.stub.TestOuts()), "scope correction must not execute tests")
			})
		}
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativeRejectsInvalidRunnerEvidence() {
	for _, harness := range []string{"claude", "opencode"} {
		for _, invalid := range []string{"malformed name", "Go grammar", "retained file", "missing working evidence", "missing index evidence", "changed evidence", "missing profile", "mixed folders", "missing source"} {
			s.proofScenarioParallel(fmt.Sprintf("%s/%s", harness, invalid), func(s *GateTestSuite) {
				head, ask := s.scopeRunnerSetup(profile.LanguageNode, "web")
				criteriaPath := filepath.Join(engine.RunFolder(s.base), "criteria.json")
				criteria, err := engine.LoadCriteria(criteriaPath)
				s.Require().NoError(err)
				file := filepath.Join("web", addTestFile)
				switch invalid {
				case "malformed name": criteria.Criteria[0].Tests[0].JUnitName = "tests/add_test.stub >  > TestAdd"
				case "Go grammar": criteria.Criteria[0].Tests[0].JUnitName = "acme.add.TestAdd"
				case "retained file": criteria.Criteria[2].Tests[0].JUnitName = "unrelated/old_test.stub > arithmetic > TestOld"
				case "missing working evidence": s.Require().NoError(os.Remove(filepath.Join(s.checkout, file)))
				case "missing index evidence": s.git(s.checkout, "update-index", "--force-remove", "--", file)
				case "changed evidence": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, file), []byte("changed assertion\n"), 0o644))
				case "missing profile":
					s.Require().NoError(os.Remove(filepath.Join(s.checkout, "web/package.json")))
					s.Require().NoError(os.Remove(filepath.Join(s.checkout, "go.mod")))
				case "mixed folders":
					body, err := json.Marshal(engine.QATests{Files: []string{file, oldTestFile}, SupplementaryFiles: []string{filepath.ToSlash(filepath.Join("web", oldTestFile))}})
					s.Require().NoError(err)
					s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), body, 0o600))
				case "missing source": ask.ID = 9999
				}
				s.writeCriteria(criteria)
				before, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				call, stop := s.scopeNativeClient()
				defer stop()

				code, _, errOut := call(harness, "manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Scope correction cannot waive evidence",
					"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json")

				s.Equal(cli.ExitError, code, errOut)
				switch invalid {
				case "malformed name", "Go grammar": s.Contains(errOut, `not "file > suite > test"`)
				case "retained file": s.Contains(errOut, "JUnit file does not match")
				case "mixed folders": s.Contains(errOut, "2 test folders")
				case "missing working evidence", "missing index evidence", "changed evidence": s.Contains(errOut, "scope evidence")
				}
				after, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(before, after)
			})
		}
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativeRejectsStaleRunnerSource() {
	for _, harness := range []string{"claude", "opencode"} {
		for _, changed := range []string{"issue", "proposal", "corrections", "HEAD", "working evidence"} {
			s.proofScenarioParallel(fmt.Sprintf("%s/%s", harness, changed), func(s *GateTestSuite) {
				head, ask := s.scopeRunnerSetup(profile.LanguageNode, "web")
				call, stop := s.scopeNativeClient()
				defer stop()
				args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Source-bound wording correction only",
					"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json"}
				code, body, errOut := call(harness, args...)
				s.Require().Equal(cli.ExitOK, code, errOut)
				var preview usecase.ManualPolicyRefreshResult
				s.Require().NoError(json.Unmarshal([]byte(body), &preview))
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(preview.Criteria), 0o600))
				switch changed {
				case "issue", "proposal", "corrections":
					name := "issue.md"
					if changed == "proposal" { name = "scope-proposal.md" }
					if changed == "corrections" { name = "scope-corrections.json" }
					path := filepath.Join(engine.RunFolder(s.base), name)
					body, err := os.ReadFile(path)
					s.Require().NoError(err)
					s.Require().NoError(os.WriteFile(path, append(body, '\n'), 0o600))
				case "HEAD": s.commit("later product revision", map[string]string{"src/later.txt": "later\n"})
				case "working evidence": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "web", addTestFile), []byte("changed assertion\n"), 0o644))
				}
				before, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)

				code, _, errOut = call(harness, append(args, "--receipt", preview.Receipt)...)

				s.Equal(cli.ExitError, code, errOut)
				after, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(before, after)
			})
		}
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativeApplyKeepsAutomatedProofAndPendingClass() {
	for _, harness := range []string{"claude", "opencode"} {
		s.proofScenarioParallel(harness, func(s *GateTestSuite) {
			head, ask := s.scopeCorrectionSetup(true)
			call, stop := s.scopeNativeClient()
			defer stop()
			args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Control-room provenance adjudication; no policy outcome selected",
				"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json"}
			code, body, errOut := call(harness, args...)
			s.Require().Equal(cli.ExitOK, code, errOut)
			var preview usecase.ManualPolicyRefreshResult
			s.Require().NoError(json.Unmarshal([]byte(body), &preview))
			s.False(preview.Applied)
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			proofRuns := len(s.stub.TestOuts())
			code, _, _ = call(harness, append(args, "--receipt", preview.Receipt)...)
			s.Equal(cli.ExitError, code, "apply must wait for the same QA's exact corrected criteria bytes")
			s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(preview.Criteria), 0o600))
			code, body, errOut = call(harness, append(args, "--receipt", preview.Receipt)...)
			s.Require().Equal(cli.ExitOK, code, errOut)
			var result usecase.ManualPolicyRefreshResult
			s.Require().NoError(json.Unmarshal([]byte(body), &result))
			s.True(result.Applied)
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before[0].RedTestsSHA, after[0].RedTestsSHA)
			s.Equal(before[0].RedBaseSHA, after[0].RedBaseSHA)
			s.Equal(before[0].RedTestIDs, after[0].RedTestIDs)
			s.Equal(before[0].RedQAFiles, after[0].RedQAFiles)
			for i, old := range before[0].RedCriteriaTests {
				if old.Requirement != "manual" { s.Equal(old, after[0].RedCriteriaTests[i]) }
			}
			s.Equal(proofRuns, len(s.stub.TestOuts()), "metadata correction must not invent or rerun red proof")
			criteria, err := engine.LoadCriteria(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
			s.Require().NoError(err)
			s.Equal("Requires the actual parallel implementation within the original owner scope", criteria.Criteria[3].Pending)
			s.Empty(criteria.Criteria[3].Manual)
			audit, err := repository.NewManualPolicy(filepath.Dir(result.Audit)).Load(result.Receipt)
			s.Require().NoError(err)
			s.Require().NotNil(audit.Change.Scope)
			s.Equal(ask.ID, audit.Change.Scope.Ask.ID)
			s.Equal("I did not request that scenario. Keep the original scope.", audit.Change.Scope.Ask.Answer)
			s.Equal("C1", audit.Change.Scope.ChannelID)
			s.Equal("1.1", audit.Change.Scope.ThreadTS)
			s.Equal(preview.BeforeHash, audit.Change.Scope.BeforeHash)
			s.Equal(preview.AfterHash, audit.Change.Scope.AfterHash)
			verdict := s.runGate(head)
			s.False(verdict.Passed(), "the corrected integration remains pending")
			s.Contains(checkOf(verdict, gate.CheckCriteria).Detail, "pending")
			code, _, _ = call(harness, append(args, "--receipt", preview.Receipt)...)
			s.Equal(cli.ExitError, code, "a consumed original proof receipt cannot apply a second correction")
		})
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativePreservesUnrelatedProductWIP() {
	for _, harness := range []string{"claude", "opencode"} {
		s.proofScenarioParallel(harness, func(s *GateTestSuite) {
			head, ask := s.scopeCorrectionSetup(true)
			s.False(s.runGate(head).Passed(), "the original integration remains pending")
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			proofRuns := len(s.stub.TestOuts())
			verdicts, err := s.verdicts.List(s.Ctx, gateKey)
			s.Require().NoError(err)
			indexPath := s.git(s.checkout, "rev-parse", "--git-path", "index")
			if !filepath.IsAbs(indexPath) { indexPath = filepath.Join(s.checkout, indexPath) }
			s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "src/add.txt"), []byte("staged product implementation\n"), 0o644))
			s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "menu.txt"), []byte("staged new product menu\n"), 0o644))
			s.git(s.checkout, "add", "--", "src/add.txt", "menu.txt")
			s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "src/add.txt"), []byte("newer unstaged product implementation\n"), 0o644))
			s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "src/core.txt"), []byte("unstaged existing product work\n"), 0o644))
			s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "shop-asset.bin"), []byte{0, 255, 1, 128, 10}, 0o644))
			snapshot := func() map[string][]byte {
				state := map[string][]byte{
					"HEAD": []byte(s.git(s.checkout, "rev-parse", "HEAD")),
					"status": []byte(s.git(s.checkout, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all")),
					"index entries": []byte(s.git(s.checkout, "ls-files", "--stage", "-z")),
					"index flags": []byte(s.git(s.checkout, "ls-files", "-v", "-z")),
					"staged patch": []byte(s.git(s.checkout, "diff", "--cached", "--binary", "--no-ext-diff")),
					"working patch": []byte(s.git(s.checkout, "diff", "--binary", "--no-ext-diff")),
				}
				for _, path := range []string{indexPath, filepath.Join(s.checkout, "src/add.txt"), filepath.Join(s.checkout, "src/core.txt"), filepath.Join(s.checkout, "menu.txt"), filepath.Join(s.checkout, "shop-asset.bin"),
					filepath.Join(s.checkout, addTestFile), filepath.Join(s.checkout, oldTestFile), filepath.Join(engine.RunFolder(s.base), "qa-tests.json"),
					filepath.Join(engine.RunFolder(s.base), "issue.md"), filepath.Join(engine.RunFolder(s.base), "scope-proposal.md"), filepath.Join(engine.RunFolder(s.base), "scope-corrections.json")} {
					body, err := os.ReadFile(path)
					s.Require().NoError(err)
					state[path] = body
				}
				return state
			}
			wip := snapshot()
			s.Contains(string(wip["status"]), "MM src/add.txt")
			s.Contains(string(wip["status"]), "A  menu.txt")
			s.Contains(string(wip["status"]), " M src/core.txt")
			s.Contains(string(wip["status"]), "?? shop-asset.bin")
			criteriaPath := filepath.Join(engine.RunFolder(s.base), "criteria.json")
			criteriaBefore, err := os.ReadFile(criteriaPath)
			s.Require().NoError(err)
			call, stop := s.scopeNativeClient()
			defer stop()
			args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Provenance correction only; preserved product WIP receives no approval",
				"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json"}
			code, body, errOut := call(harness, args...)
			s.Require().Equal(cli.ExitOK, code, errOut)
			var preview usecase.ManualPolicyRefreshResult
			s.Require().NoError(json.Unmarshal([]byte(body), &preview))
			s.False(preview.Applied)
			s.Equal(wip, snapshot())
			unchanged, err := os.ReadFile(criteriaPath)
			s.Require().NoError(err)
			s.Equal(criteriaBefore, unchanged)
			proof, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, proof)
			code, _, _ = call(harness, append(args, "--receipt", preview.Receipt)...)
			s.Equal(cli.ExitError, code, "the same QA must install the exact previewed criteria before apply")
			s.Equal(wip, snapshot())
			s.Require().NoError(os.WriteFile(criteriaPath, []byte(preview.Criteria), 0o600))
			code, body, errOut = call(harness, append(args, "--receipt", preview.Receipt)...)
			s.Require().Equal(cli.ExitOK, code, errOut)
			var result usecase.ManualPolicyRefreshResult
			s.Require().NoError(json.Unmarshal([]byte(body), &result))
			s.True(result.Applied)
			s.Equal(wip, snapshot())
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before[0].RedBaseSHA, after[0].RedBaseSHA)
			s.Equal(before[0].RedTestsSHA, after[0].RedTestsSHA)
			s.Equal(before[0].RedTestIDs, after[0].RedTestIDs)
			s.Equal(before[0].RedQAFiles, after[0].RedQAFiles)
			for i, claim := range before[0].RedCriteriaTests {
				if claim.Requirement != "manual" { s.Equal(claim, after[0].RedCriteriaTests[i]) }
			}
			s.Equal(proofRuns, len(s.stub.TestOuts()))
			_, err = s.uc.Run(s.Ctx, gateKey, gateRepo, head)
			s.ErrorIs(err, gate.ErrRefused, "metadata correction cannot waive the actual gate's clean-tree prerequisite")
			s.Equal(wip, snapshot())
			stored, err := s.verdicts.List(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(verdicts, stored)
			s.ErrorIs(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, head), gate.ErrRefused)
		})
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionNativeRejectsProtectedEvidenceChanges() {
	for _, harness := range []string{"claude", "opencode"} {
		for _, changed := range []string{"unstaged red", "unstaged retained", "staged red", "staged retained", "assume unchanged", "skip worktree", "symlink file", "symlink directory", "deleted working", "deleted index", "index symlink mode", "working executable mode", "new registered input", "committed evidence"} {
			s.proofScenarioParallel(fmt.Sprintf("%s/%s", harness, changed), func(s *GateTestSuite) {
				head, ask := s.scopeCorrectionSetup(true)
				call, stop := s.scopeNativeClient()
				defer stop()
				args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Source correction must preserve every protected proof input",
					"--owner-ask", fmt.Sprint(ask.ID), "--qa-proposal", "run/scope-proposal.md", "--corrections", "run/scope-corrections.json"}
				code, body, errOut := call(harness, args...)
				s.Require().Equal(cli.ExitOK, code, errOut)
				var preview usecase.ManualPolicyRefreshResult
				s.Require().NoError(json.Unmarshal([]byte(body), &preview))
				file := addTestFile
				if changed == "unstaged retained" || changed == "staged retained" || changed == "skip worktree" { file = oldTestFile }
				path := filepath.Join(s.checkout, file)
				original, err := os.ReadFile(path)
				s.Require().NoError(err)
				switch changed {
				case "unstaged red", "unstaged retained", "staged red", "staged retained", "assume unchanged", "skip worktree", "committed evidence":
					if changed == "assume unchanged" { s.git(s.checkout, "update-index", "--assume-unchanged", "--", file) }
					if changed == "skip worktree" { s.git(s.checkout, "update-index", "--skip-worktree", "--", file) }
					s.Require().NoError(os.WriteFile(path, []byte("modified protected assertion input\n"), 0o644))
					if changed == "staged red" || changed == "staged retained" {
						s.git(s.checkout, "add", "--", file)
						s.Require().NoError(os.WriteFile(path, original, 0o644))
					}
					if changed == "committed evidence" { args[5] = s.commit("changed protected evidence", nil) }
				case "symlink file":
					s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "proof-copy.stub"), original, 0o644))
					s.Require().NoError(os.Remove(path))
					s.Require().NoError(os.Symlink("../proof-copy.stub", path))
				case "symlink directory":
					s.Require().NoError(os.Rename(filepath.Join(s.checkout, "tests"), filepath.Join(s.checkout, "proof-tests")))
					s.Require().NoError(os.Symlink("proof-tests", filepath.Join(s.checkout, "tests")))
				case "deleted working": s.Require().NoError(os.Remove(path))
				case "deleted index": s.git(s.checkout, "update-index", "--force-remove", "--", file)
				case "index symlink mode":
					blob := s.git(s.checkout, "rev-parse", fmt.Sprintf("HEAD:%s", file))
					s.git(s.checkout, "update-index", "--cacheinfo", fmt.Sprintf("120000,%s,%s", blob, file))
				case "working executable mode": s.Require().NoError(os.Chmod(path, 0o755))
				case "new registered input":
					file = "tests/new-input.stub"
					s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, file), []byte("new uncommitted proof input\n"), 0o644))
					manifest := engine.QATests{Files: []string{addTestFile}, SupplementaryFiles: []string{oldTestFile, file}}
					body, err := json.Marshal(manifest)
					s.Require().NoError(err)
					s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), body, 0o600))
				}
				indexPath := s.git(s.checkout, "rev-parse", "--git-path", "index")
				if !filepath.IsAbs(indexPath) { indexPath = filepath.Join(s.checkout, indexPath) }
				snapshot := func() map[string][]byte {
					index, err := os.ReadFile(indexPath)
					s.Require().NoError(err)
					state := map[string][]byte{"index bytes": index,
						"HEAD": []byte(s.git(s.checkout, "rev-parse", "HEAD")),
						"status": []byte(s.git(s.checkout, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all")),
						"index entries": []byte(s.git(s.checkout, "ls-files", "--stage", "-z")),
						"index flags": []byte(s.git(s.checkout, "ls-files", "-v", "-z")),
					}
					for _, name := range []string{addTestFile, oldTestFile, "tests", "tests/new-input.stub", "proof-copy.stub"} {
						path := filepath.Join(s.checkout, name)
						info, err := os.Lstat(path)
						if os.IsNotExist(err) { state[name] = []byte("missing"); continue }
						s.Require().NoError(err)
						state[fmt.Sprintf("%s mode", name)] = []byte(info.Mode().String())
						if info.Mode()&os.ModeSymlink != 0 {
							target, err := os.Readlink(path)
							s.Require().NoError(err)
							state[name] = []byte(target)
						} else if info.Mode().IsRegular() {
							data, err := os.ReadFile(path)
							s.Require().NoError(err)
							state[name] = data
						}
					}
					return state
				}
				before, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				evidence := snapshot()
				code, _, errOut = call(harness, args...)
				s.Equal(cli.ExitError, code)
				s.Contains(errOut, "scope evidence")
				s.Contains(errOut, file)
				s.Equal(evidence, snapshot())
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(preview.Criteria), 0o600))
				code, _, errOut = call(harness, append(args, "--receipt", preview.Receipt)...)
				s.Equal(cli.ExitError, code)
				s.Contains(errOut, "scope evidence")
				s.Equal(evidence, snapshot())
				after, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(before, after)
			})
		}
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionRequiresActualFreshGateWithoutChangingOldVerdict() {
	head, ask := s.scopeCorrectionSetup(false)
	old := s.runGate(head)
	s.Require().True(old.Passed(), "%+v", old.Checks)
	s.Require().NoError(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, head))
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Source-backed scope adjudication, not a selected policy",
		OwnerAsk: ask.ID, QAProposal: "run/scope-proposal.md", Corrections: "run/scope-corrections.json"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(preview.Criteria), 0o600))
	s.ErrorIs(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, head), gate.ErrRefused, "an old gate cannot authorize changed live obligations before correction")
	d.Receipt = preview.Receipt
	_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	s.ErrorIs(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, head), gate.ErrRefused, "old gate lacks the correction receipt")
	stored, err := s.verdicts.Latest(s.Ctx, gateKey, gateRepo)
	s.Require().NoError(err)
	s.Equal(old, stored, "no synthetic FAIL/PASS or historical verdict rewrite")
	fresh := s.runGate(head)
	s.Require().True(fresh.Passed(), "%+v", fresh.Checks)
	s.NotEqual(old.RedReProofs, fresh.RedReProofs)
	s.NoError(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, head))
}

type publicationProfileTool struct {
	*tests.StubProfile
	metadata profile.Profile
	calls *atomic.Int32
	fail *atomic.Bool
}

func (p *publicationProfileTool) Probe(ctx context.Context, d profile.Dirs) error {
	p.calls.Add(1)
	if p.fail.Load() { return fmt.Errorf("external test tool unavailable") }
	return p.StubProfile.Probe(ctx, d)
}

func (p *publicationProfileTool) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	p.calls.Add(1)
	run, err := p.StubProfile.Tests(ctx, d)
	if err != nil { return profile.TestRun{}, err }
	if p.metadata.Language == profile.LanguageNode {
		body, err := os.ReadFile(run.JUnit)
		if err != nil { return profile.TestRun{}, err }
		body = bytes.ReplaceAll(body, []byte(`name="Test`), []byte(`name="arithmetic &gt; Test`))
		if err := os.WriteFile(run.JUnit, body, 0o600); err != nil { return profile.TestRun{}, err }
	}
	return run, nil
}

func (p *publicationProfileTool) CountTests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	return p.Tests(ctx, d)
}

func (p *publicationProfileTool) TestID(dir string, c profile.JUnitCase) string {
	return p.metadata.TestID(dir, c)
}

func (s *GateTestSuite) TestNativePRRevalidatesExistingGateWithItsTestProfile() {
	const pr = "https://github.com/acme/acme-api/pull/7"
	for _, harness := range []string{"claude", "opencode"} {
		for _, change := range []string{"nested web", "node root", "go root", "python root", "dir override",
			"remote SHA", "latest FAIL", "missing verdict", "dropped ID", "swapped ID", "swapped file", "swapped class", "ownership",
			"manual summary", "manual case", "reproofs", "pending integration", "malformed Node", "wrong Node grammar",
			"unrelated retained file", "mixed selected folders", "missing profile", "invalid dir", "Go rejects Node", "Python rejects Node"} {
			s.proofScenarioParallel(fmt.Sprintf("%s_%s", harness, strings.ReplaceAll(change, " ", "_")), func(s *GateTestSuite) {
				folder, language := "web", profile.LanguageNode
				if change == "node root" { folder = "" }
				if change == "go root" || change == "Go rejects Node" { folder, language = "", profile.LanguageGo }
				if change == "python root" || change == "Python rejects Node" { folder, language = "", profile.LanguagePython }
				primary, retained := filepath.ToSlash(filepath.Join(folder, "tests/add_test.stub")), filepath.ToSlash(filepath.Join(folder, "tests/old_test.stub"))
				redClass, oldClass := "tests/add_test.stub", "tests/old_test.stub"
				redHappy, redEdge := "tests/add_test.stub > arithmetic > TestAdd", "tests/add_test.stub > arithmetic > TestReject"
				oldHappy, oldEdge := "tests/old_test.stub > arithmetic > TestOld", "tests/old_test.stub > arithmetic > TestOldEdge"
				if language != profile.LanguageNode {
					redClass, oldClass = "acme.calc", "acme.old"
					redHappy, redEdge, oldHappy, oldEdge = "acme.calc.TestAdd", "acme.calc.TestReject", "acme.old.TestOld", "acme.old.TestOldEdge"
				}
				baseline := map[string]string{
					"go.mod": "module example.test/host\n", "internal/legacy_test.go": "package host\n",
					retained: fmt.Sprintf("%s TestOld pass\n%s TestOldEdge pass\n", oldClass, oldClass),
				}
				switch language {
				case profile.LanguageNode:
					baseline[filepath.Join(folder, "package.json")] = `{"devDependencies":{"vitest":"5.1.2"}}`
					if folder == "" { delete(baseline, "go.mod") }
				case profile.LanguagePython:
					delete(baseline, "go.mod")
					baseline["pyproject.toml"] = "[project]\nname = 'acme'\nversion = '1.0'\n"
				}
				s.mainSHA = s.commit("profile baseline", baseline)
				s.git(s.checkout, "push", "--quiet", "origin", "HEAD:main")
				criteria := engine.Criteria{Criteria: []engine.Criterion{
					{ID: "AC1", Text: "new arithmetic", HasInputs: true, Tests: []engine.TestRef{
						{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: primary, JUnitName: redHappy},
						{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: primary, JUnitName: redEdge},
					}},
					{ID: "AC2", Text: "existing arithmetic", HasInputs: true, Tests: []engine.TestRef{
						{ID: "R1", Proof: "retained", Level: engine.LevelUnit, Kind: engine.KindHappy, File: retained, JUnitName: oldHappy},
						{ID: "R2", Proof: "retained", Level: engine.LevelUnit, Kind: engine.KindEdge, File: retained, JUnitName: oldEdge},
					}},
					{ID: "AC3", Text: "visible result", HasInputs: true, Manual: "Owner checks the actual display", ManualCases: []engine.ManualCase{
						{Kind: engine.KindHappy, Check: "Read the actual sum"}, {Kind: engine.KindEdge, Check: "Read it in a narrow view"},
					}},
				}}
				ownership := engine.QATests{Files: []string{primary}, SupplementaryFiles: []string{retained, "internal/legacy_test.go"}}
				s.writeCriteria(criteria)
				qaBody, err := json.Marshal(ownership)
				s.Require().NoError(err)
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), qaBody, 0o600))
				if change == "dir override" { s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"dir": folder} }
				var calls atomic.Int32
				var fail atomic.Bool
				var detected []string
				s.uc = usecase.NewGate(usecase.GateData{Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
					Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
						metadata, err := profile.Detect(dir, overrides)
						if err != nil { return gate.Detected{}, err }
						detected = append(detected, dir)
						return gate.Detected{Profile: &publicationProfileTool{StubProfile: s.stub, metadata: metadata, calls: &calls, fail: &fail}, Language: metadata.Language, Floors: metadata.Floors, SkipMarkers: metadata.SkipMarkers}, nil
					}})})
				remote := &fixturePublicationGit{}
				slack := tests.NewFakeSlack(s.T())
				open := usecase.NewPROpen(usecase.PROpenData{Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts,
					GH: remote, Slack: slackpost.NewPoster(slack.API()), Guard: usecase.NewAsk(usecase.AskData{}), FixtureCheck: s.uc.RequireCurrentGate, Now: s.Clock.Now})
				mux := socket.NewMux()
				mux.Register(socket.VerbPR, socket.NewPRHandler(open))
				mux.Register(socket.VerbRed, socket.NewRedHandler(s.uc))
				mux.Register(socket.VerbGate, socket.NewGateHandler(s.uc))
				path := s.shortSocketPath("publication.sock")
				server, err := socket.NewServer(path, mux)
				s.Require().NoError(err)
				ctx, cancel := context.WithTimeout(s.Ctx, 20*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- server.Serve(ctx) }()
				defer func() { cancel(); s.NoError(<-done) }()
				call := func(args ...string) (int, string, string) {
					var out, errOut bytes.Buffer
					env := cli.Env{Getenv: func(name string) string {
						if name == "AUTOPILOT_SOCKET" { return path }
						if name == "AUTOPILOT_HARNESS" { return harness }
						return ""
					}, Getwd: func() (string, error) { return s.base, nil }}
					var code int
					if cli.IsEngineCommand(args[0]) {
						code = cli.RunEngine(args, env, &out, &errOut)
					} else {
						code = cli.Run(args, env, &out, &errOut)
					}
					return code, out.String(), errOut.String()
				}
				qa := s.commit("original QA proof", map[string]string{primary: fmt.Sprintf("%s TestAdd needs:src/add.txt\n%s TestReject needs:src/add.txt\n", redClass, redClass)})
				code, output, errOut := call("red", string(gateKey), "--repo", gateRepo, "--sha", qa)
				s.Require().Equal(cli.ExitOK, code, errOut)
				files := map[string]string{}
				for name, body := range implFiles() { files[filepath.Join(folder, name)] = body }
				head := s.commit("implemented arithmetic", files)
				remote.head = head
				code, output, errOut = call("criteria", "check", filepath.Join(engine.RunFolder(s.base), "criteria.json"), "--repo", s.checkout, "--base", s.base)
				s.Require().Equal(cli.ExitOK, code, errOut)
				s.Require().Contains(output, "criteria ok")
				s.T().Log(strings.TrimSpace(output))
				code, output, errOut = call("gate", string(gateKey), "--repo", gateRepo, "--sha", head)
				s.Require().Equal(cli.ExitOK, code, errOut)
				s.Require().Contains(output, fmt.Sprintf("gate PASS for %s at %s", gateRepo, head))
				s.T().Log(strings.Split(output, "\n")[0])
				reviewer := filepath.Join(engine.RunFolder(s.base), "reviewer-original.md")
				s.Require().NoError(os.WriteFile(reviewer, []byte(fmt.Sprintf("### Status\ndone\n### Verdict\nPASS\n%s at %s\n### Blocking\nnone\n", gateRepo, head)), 0o600))
				switch change {
				case "remote SHA": remote.head = s.mainSHA
				case "latest FAIL":
					fail.Store(true)
					code, output, _ = call("gate", string(gateKey), "--repo", gateRepo, "--sha", head)
					s.Require().Equal(cli.ExitError, code)
					s.Require().Contains(output, "gate FAIL")
					fail.Store(false)
				case "missing verdict":
					_, err := s.DB.ExecContext(s.Ctx, "DELETE FROM verdict WHERE issue_key = ? AND repo = ?", gateKey, gateRepo)
					s.Require().NoError(err)
				case "dropped ID": criteria.Criteria[0].Tests = criteria.Criteria[0].Tests[1:]
				case "swapped ID": criteria.Criteria[0].Tests[0].ID = "other-test"
				case "swapped file": criteria.Criteria[0].Tests[0].File = retained
				case "swapped class": criteria.Criteria[0].Tests[0].Proof = "retained"
				case "ownership": ownership.Files = nil
				case "manual summary": criteria.Criteria[2].Manual = "Different human obligation"
				case "manual case": criteria.Criteria[2].ManualCases[1].Check = "Different edge obligation"
				case "reproofs":
					rows, err := s.runs.Repos(s.Ctx, gateKey)
					s.Require().NoError(err)
					r := rows[0]
					s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, domain.RedBase{Repo: gateRepo, BaseSHA: r.RedBaseSHA, TestsSHA: r.RedTestsSHA,
						TestIDs: r.RedTestIDs, QAFiles: r.RedQAFiles, CriteriaTests: r.RedCriteriaTests, ReProofs: []string{"new actual proof receipt"}}, s.Clock.Now()))
				case "pending integration": criteria.Criteria = append(criteria.Criteria, engine.Criterion{ID: "AC4", Text: "Required integration", Pending: "Needs actual integration evidence"})
				case "malformed Node": criteria.Criteria[0].Tests[0].JUnitName = "tests/add_test.stub >  > TestAdd"
				case "wrong Node grammar": criteria.Criteria[0].Tests[0].JUnitName = "acme.calc.TestAdd"
				case "Go rejects Node", "Python rejects Node": criteria.Criteria[0].Tests[0].JUnitName = "tests/add_test.stub > arithmetic > TestAdd"
				case "unrelated retained file": criteria.Criteria[1].Tests[0].JUnitName = "unrelated/old_test.stub > arithmetic > TestOld"
				case "mixed selected folders":
					ownership.Files = append(ownership.Files, "internal/legacy_test.go")
					ownership.SupplementaryFiles = []string{retained}
				case "missing profile":
					s.Require().NoError(os.Remove(filepath.Join(s.checkout, "web/package.json")))
					s.Require().NoError(os.Remove(filepath.Join(s.checkout, "go.mod")))
				case "invalid dir": s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"dir": "../outside"}
				}
				s.writeCriteria(criteria)
				qaBody, err = json.Marshal(ownership)
				s.Require().NoError(err)
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), qaBody, 0o600))
				snapshot := map[string][]byte{}
				for _, name := range []string{"criteria.json", "qa-tests.json", "reviewer-original.md"} {
					snapshot[name], err = os.ReadFile(filepath.Join(engine.RunFolder(s.base), name))
					s.Require().NoError(err)
				}
				proofs, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				verdicts, err := s.verdicts.List(s.Ctx, gateKey)
				s.Require().NoError(err)
				beforeCalls, beforeDetection := calls.Load(), len(detected)

				code, _, errOut = call("pr", string(gateKey), pr)

				positive := change == "nested web" || change == "node root" || change == "go root" || change == "python root" || change == "dir override"
				if positive {
					s.Require().Equal(cli.ExitOK, code, errOut)
					s.Require().Greater(len(detected), beforeDetection, "publication must resolve real metadata")
					s.Equal(filepath.Join(s.checkout, folder), detected[len(detected)-1])
					rows, err := s.runs.Repos(s.Ctx, gateKey)
					s.Require().NoError(err)
					s.Require().Len(rows, 1)
					s.Equal(pr, rows[0].PRURL)
					s.Equal("OPEN", strings.ToUpper(rows[0].Watch.State))
					s.Require().Len(slack.Posts(), 1)
					for _, manual := range verdicts[0].Manual { s.Contains(slack.Posts()[0].Text, manual) }
				} else {
					s.Equal(cli.ExitError, code, errOut)
					rows, err := s.runs.Repos(s.Ctx, gateKey)
					s.Require().NoError(err)
					s.Empty(rows[0].PRURL)
					s.Empty(rows[0].Watch.State)
					s.Empty(slack.Posts())
					if change == "malformed Node" || change == "wrong Node grammar" { s.Contains(errOut, `not "file > suite > test"`) }
					if change == "unrelated retained file" { s.Contains(errOut, "JUnit file does not match") }
					if change == "Go rejects Node" || change == "Python rejects Node" { s.Contains(errOut, `not "classname.name"`) }
					if change == "mixed selected folders" { s.Contains(errOut, "2 test folders") }
				}
				s.Equal(beforeCalls, calls.Load(), "publication must not probe, install, execute tests, or run another gate")
				afterVerdicts, err := s.verdicts.List(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(verdicts, afterVerdicts)
				rows, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				s.Equal(proofs[0].RedTestsSHA, rows[0].RedTestsSHA)
				s.Equal(proofs[0].RedBaseSHA, rows[0].RedBaseSHA)
				s.Equal(proofs[0].RedCriteriaTests, rows[0].RedCriteriaTests)
				s.Equal(proofs[0].RedTestIDs, rows[0].RedTestIDs)
				s.Equal(proofs[0].RedQAFiles, rows[0].RedQAFiles)
				s.Equal(proofs[0].RedReProofs, rows[0].RedReProofs)
				for name, body := range snapshot {
					after, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), name))
					s.Require().NoError(err)
					s.Equal(body, after, name)
				}
			})
		}
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionRefusesMissingAuthorityAndUnsafeEdits() {
	for _, invalid := range []string{"reason alone", "open source", "cancelled source", "other issue", "missing source", "empty proposal", "outside proposal", "criterion text", "inputs", "case kind", "case missing", "pending removal", "wrong before"} {
		s.proofScenarioParallel(invalid, func(s *GateTestSuite) {
			head, ask := s.scopeCorrectionSetup(true)
			call, stop := s.scopeNativeClient()
			defer stop()
			id, proposal := ask.ID, "run/scope-proposal.md"
			store := repository.NewAsk(s.DB)
			switch invalid {
			case "open source", "cancelled source":
				next, err := store.Create(s.Ctx, repository.CreateAskData{IssueKey: gateKey, Question: "Unanswered", Now: s.Clock.Now()})
				s.Require().NoError(err)
				id = next.ID
				if invalid == "cancelled source" { s.Require().NoError(store.Cancel(s.Ctx, id, s.Clock.Now())) }
			case "other issue":
				_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-99", ChannelID: "other", ThreadTS: "2.2", RequestTS: "2.2", Phase: "qa"}, s.Clock.Now())
				s.Require().NoError(err)
				next, err := store.Create(s.Ctx, repository.CreateAskData{IssueKey: "ACM-99", Question: "Other source", Now: s.Clock.Now()})
				s.Require().NoError(err)
				s.Require().NoError(store.Answer(s.Ctx, next.ID, domain.AskAnswer{Text: "A different issue", By: domain.AnsweredBySlack}, s.Clock.Now()))
				id = next.ID
			case "missing source": id = 9999
			case "empty proposal": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "scope-proposal.md"), nil, 0o600))
			case "outside proposal": proposal = filepath.Join(s.root, "outside.md")
			case "criterion text", "inputs", "case kind", "case missing", "pending removal", "wrong before":
				path := filepath.Join(engine.RunFolder(s.base), "scope-corrections.json")
				body, err := os.ReadFile(path)
				s.Require().NoError(err)
				var edits domain.ManualScopeEdits
				s.Require().NoError(json.Unmarshal(body, &edits))
				switch invalid {
				case "criterion text": edits.Changes[0].Field = "text"
				case "inputs": edits.Changes[0].Field = "has_inputs"
				case "case kind": edits.Changes[1].Kind = "happy"
				case "case missing": missing := 99; edits.Changes[1].CaseIndex = &missing
				case "pending removal": edits.Changes[2].After = ""
				case "wrong before": edits.Changes[0].Before = "Unrelated text"
				}
				body, err = json.Marshal(edits)
				s.Require().NoError(err)
				s.Require().NoError(os.WriteFile(path, body, 0o600))
			}
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			args := []string{"manual-policy-refresh", string(gateKey), "--repo", gateRepo, "--sha", head, "--reason", "Arbitrary reason is not authority"}
			if invalid != "reason alone" { args = append(args, "--owner-ask", fmt.Sprint(id), "--qa-proposal", proposal, "--corrections", "run/scope-corrections.json") }
			code, _, _ := call("opencode", args...)
			s.Equal(cli.ExitError, code)
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
		})
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionRefusesStaleSourceProofAndEvidence() {
	for _, changed := range []string{"owner source", "thread", "proposal", "patch", "issue", "criteria", "proof", "HEAD", "ownership", "working evidence"} {
		s.proofScenarioParallel(changed, func(s *GateTestSuite) {
			head, ask := s.scopeCorrectionSetup(true)
			d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Explicit original-scope adjudication", OwnerAsk: ask.ID,
				QAProposal: "run/scope-proposal.md", Corrections: "run/scope-corrections.json"}
			preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
			s.Require().NoError(err)
			d.Receipt = preview.Receipt
			s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(preview.Criteria), 0o600))
			switch changed {
			case "owner source":
				store := repository.NewAsk(s.DB)
				next, err := store.Create(s.Ctx, repository.CreateAskData{IssueKey: gateKey, Question: "Different source", Now: s.Clock.Now()})
				s.Require().NoError(err)
				s.Require().NoError(store.Answer(s.Ctx, next.ID, domain.AskAnswer{Text: "Another answer", By: domain.AnsweredByAgterm}, s.Clock.Now()))
				d.OwnerAsk = next.ID
			case "thread":
				_, err := s.DB.ExecContext(s.Ctx, `UPDATE run SET thread_ts = ? WHERE issue_key = ?`, "wrong-thread", gateKey)
				s.Require().NoError(err)
			case "proposal", "patch", "issue":
				name := "scope-proposal.md"
				if changed == "patch" { name = "scope-corrections.json" }
				if changed == "issue" { name = "issue.md" }
				path := filepath.Join(engine.RunFolder(s.base), name)
				body, err := os.ReadFile(path)
				s.Require().NoError(err)
				s.Require().NoError(os.WriteFile(path, append(body, '\n'), 0o600))
			case "criteria":
				changedBody := strings.Replace(preview.Criteria, "new behavior", "changed criterion text", 1)
				s.Require().NotEqual(preview.Criteria, changedBody)
				s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(changedBody), 0o600))
			case "proof":
				repos, err := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(err)
				proof := domain.RedBase{Repo: gateRepo, BaseSHA: repos[0].RedBaseSHA, TestsSHA: repos[0].RedTestsSHA,
					TestIDs: repos[0].RedTestIDs, QAFiles: repos[0].RedQAFiles, CriteriaTests: repos[0].RedCriteriaTests, ReProofs: []string{"independent native proof update"}}
				s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, proof, s.Clock.Now()))
			case "HEAD": s.commitImpl(map[string]string{"src/later.txt": "later\n"})
			case "ownership": s.writeQATests(addTestFile, oldTestFile)
			case "working evidence":
				s.git(s.checkout, "update-index", "--assume-unchanged", addTestFile)
				s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, addTestFile), []byte("modified assertion evidence\n"), 0o600))
			}
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
			s.Require().Error(err)
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
		})
	}
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionSerializesCompetingApplies() {
	head, ask := s.scopeCorrectionSetup(true)
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Source-linked control-room scope adjudication", OwnerAsk: ask.ID,
		QAProposal: "run/scope-proposal.md", Corrections: "run/scope-corrections.json"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	d.Receipt = preview.Receipt
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), []byte(preview.Criteria), 0o600))
	results := make(chan error, 2)
	for range 2 { go func() { _, err := s.uc.RefreshManualPolicy(s.Ctx, d); results <- err }() }
	first, second := <-results, <-results
	if first == nil { s.Error(second) } else { s.NoError(second) }
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Len(repos[0].RedReProofs, 1)
	files, err := filepath.Glob(filepath.Join(engine.RunFolder(s.base), "manual-policy-audit", "*.json"))
	s.Require().NoError(err)
	s.Len(files, 1)
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionKeepsEveryOtherPendingByteAndClaim() {
	head, ask := s.scopeCorrectionSetup(true)
	criteriaPath := filepath.Join(engine.RunFolder(s.base), "criteria.json")
	criteria, err := engine.LoadCriteria(criteriaPath)
	s.Require().NoError(err)
	const prefix = "Retained-owner no-seed, replay, acknowledgement, restore and valid-save duties remain. "
	const suffix = " The real required integration remains pending."
	oldText := fmt.Sprintf("%s%s%s", prefix, criteria.Criteria[3].Pending, suffix)
	criteria.Criteria[3].Pending = oldText
	s.writeCriteria(criteria)
	before, err := os.ReadFile(criteriaPath)
	s.Require().NoError(err)
	patchPath := filepath.Join(engine.RunFolder(s.base), "scope-corrections.json")
	body, err := os.ReadFile(patchPath)
	s.Require().NoError(err)
	var edits domain.ManualScopeEdits
	s.Require().NoError(json.Unmarshal(body, &edits))
	edits.Changes = edits.Changes[2:]
	body, err = json.Marshal(edits)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(patchPath, body, 0o600))
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Source-backed wording clarification; no obligation class change", OwnerAsk: ask.ID,
		QAProposal: "run/scope-proposal.md", Corrections: "run/scope-corrections.json"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	newText := strings.Replace(oldText, edits.Changes[0].Before, edits.Changes[0].After, 1)
	oldJSON, err := json.Marshal(oldText)
	s.Require().NoError(err)
	newJSON, err := json.Marshal(newText)
	s.Require().NoError(err)
	s.Equal(string(bytes.Replace(before, oldJSON, newJSON, 1)), preview.Criteria)
	proofs, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(criteriaPath, []byte(preview.Criteria), 0o600))
	d.Receipt = preview.Receipt
	_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	after, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(proofs[0].RedCriteriaTests, after[0].RedCriteriaTests)
	s.Equal(proofs[0].RedTestIDs, after[0].RedTestIDs)
	s.Equal(proofs[0].RedQAFiles, after[0].RedQAFiles)
}

type scopeRaceProfile struct {
	*tests.StubProfile
	started chan struct{}
	release chan struct{}
	once sync.Once
}

func (p *scopeRaceProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	p.once.Do(func() { close(p.started) })
	select {
	case <-ctx.Done(): return profile.TestRun{}, ctx.Err()
	case <-p.release:
	}
	return p.StubProfile.Tests(ctx, d)
}

func (s *GateTestSuite) TestMixedManualScopeCorrectionRejectsPolicyRacesDuringAnActualGate() {
	head, ask := s.scopeCorrectionSetup(false)
	d := usecase.ManualPolicyRefreshData{Key: gateKey, Repo: gateRepo, SHA: head, Reason: "Source-linked control-room scope adjudication", OwnerAsk: ask.ID,
		QAProposal: "run/scope-proposal.md", Corrections: "run/scope-corrections.json"}
	preview, err := s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	d.Receipt = preview.Receipt
	path := filepath.Join(engine.RunFolder(s.base), "criteria.json")
	s.Require().NoError(os.WriteFile(path, []byte(preview.Criteria), 0o600))
	_, err = s.uc.RefreshManualPolicy(s.Ctx, d)
	s.Require().NoError(err)
	p := &scopeRaceProfile{StubProfile: s.stub, started: make(chan struct{}), release: make(chan struct{})}
	runner := usecase.NewGate(usecase.GateData{Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
		Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
			detected, err := s.stub.Detect(dir, overrides)
			detected.Profile = p
			return detected, err
		}})})
	before, err := s.verdicts.List(s.Ctx, gateKey)
	s.Require().NoError(err)
	result, done := make(chan error, 1), make(chan struct{})
	go func() { defer close(done); _, err := runner.Run(s.Ctx, gateKey, gateRepo, head); result <- err }()
	var once sync.Once
	finish := func() { once.Do(func() { close(p.release) }) }
	defer func() { finish(); <-done }()
	select {
	case <-p.started:
	case err := <-result: s.FailNow("actual gate did not start", "%v", err)
	}
	changed := strings.Replace(preview.Criteria, "Owner checks the requested recognizable pictures", "Concurrent changed manual policy", 1)
	s.Require().NotEqual(preview.Criteria, changed)
	s.Require().NoError(os.WriteFile(path, []byte(changed), 0o600))
	finish()
	s.ErrorIs(<-result, gate.ErrRefused)
	after, err := s.verdicts.List(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(before, after, "a raced gate cannot create an authoritative verdict")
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
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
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
		s.proofScenarioParallel(previous, func(s *GateTestSuite) {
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
	for _, invalid := range []string{"pending", "missing red file", "missing human cases", "supplementary files"} {
		s.proofScenarioParallel(invalid, func(s *GateTestSuite) {
			baseline := s.manualOnlySetup()
			var c engine.Criteria
			s.Require().NoError(json.Unmarshal([]byte(manualOnlyCriteria), &c))
			switch invalid {
			case "pending":
				c.Criteria[0].Manual = ""
				c.Criteria[0].ManualCases = nil
				c.Criteria[0].Pending = "Required implementation is not present"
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

func (s *GateTestSuite) shortSocketPath(name string) string {
	dir, err := os.MkdirTemp("/tmp", "ap-gate-")
	s.Require().NoError(err)
	t := s.T()
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("cannot remove the socket folder: %v", err)
		}
	})
	return filepath.Join(dir, name)
}

func (s *GateTestSuite) proofScenarioParallel(name string, run func(*GateTestSuite)) {
	s.T().Run(name, func(t *testing.T) {
		if os.Getenv("GOFLAGS") == "" && os.Getenv("PYTEST_ADDOPTS") == "" && os.Getenv("NODE_OPTIONS") == "" {
			t.Parallel()
		}
		child := new(GateTestSuite)
		child.SetT(t)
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
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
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
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.uc = s.newGate(gateTimeout)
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

type stabilityProfileTool struct {
	*tests.StubProfile
	files []string
	mode string
	fullRuns []string
}

func (p *stabilityProfileTool) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	p.fullRuns = append(p.fullRuns, filepath.Base(d.Out))
	return p.StubProfile.Tests(ctx, d)
}

func (p *stabilityProfileTool) StabilityTests(ctx context.Context, d profile.Dirs, files []string) (profile.TestRun, error) {
	p.files = append([]string(nil), files...)
	run, err := p.StubProfile.Tests(ctx, d)
	if err != nil || p.mode == "pass" {
		return run, err
	}
	body := `<testsuites><testsuite><testcase classname="acme.core" name="TestOld"/></testsuite></testsuites>`
	if p.mode == "flaky" {
		body = `<testsuites><testsuite><testcase classname="acme.add" name="TestAdd"><failure message="assert false"/></testcase><testcase classname="acme.add" name="TestAddRejectsNegative"/></testsuite></testsuites>`
	}
	if err := os.WriteFile(run.JUnit, []byte(body), 0o644); err != nil {
		return profile.TestRun{}, fmt.Errorf("cannot write external runner report: %w", err)
	}
	return run, nil
}

func (s *GateTestSuite) TestPythonStabilityGateThroughBothHarnessCLIs() {
	head := s.provenRed(nil)
	p := &stabilityProfileTool{StubProfile: s.stub}
	s.uc = usecase.NewGate(usecase.GateData{
		Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
		Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
			det, err := s.stub.Detect(dir, overrides)
			det.Language, det.Profile = profile.LanguagePython, p
			return det, err
		}}),
	})
	mux := socket.NewMux()
	mux.Register(socket.VerbGate, socket.NewGateHandler(s.uc))
	path := s.shortSocketPath("stability.sock")
	server, err := socket.NewServer(path, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	defer func() { cancel(); s.Require().NoError(<-done) }()
	for _, harness := range []string{"claude", "opencode"} {
		for _, mode := range []string{"pass", "missing", "flaky", "custom"} {
			s.Run(fmt.Sprintf("%s %s", harness, mode), func() {
				p.mode, p.files, p.fullRuns = mode, nil, nil
				s.registry.Projects[0].Repos[0].ProfileOverrides = nil
				if mode == "custom" {
					s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"test": "owner full suite"}
				}
				var out, errOut bytes.Buffer
				code := cli.Run([]string{"gate", string(gateKey), "--repo", gateRepo, "--sha", head}, cli.Env{
					Getenv: func(name string) string {
						if name == "AUTOPILOT_SOCKET" { return path }
						if name == "AUTOPILOT_HARNESS" { return harness }
						return ""
					}, Getwd: func() (string, error) { return s.root, nil },
				}, &out, &errOut)
				if mode == "custom" {
					s.Empty(p.files)
					s.Equal([]string{"head", "head-again"}, p.fullRuns)
				} else {
					s.Equal([]string{addTestFile}, p.files)
					s.Equal([]string{"head"}, p.fullRuns)
				}
				if mode == "missing" {
					s.Equal(cli.ExitError, code, out.String())
					s.Contains(out.String(), "stability repeat:")
				} else if mode == "flaky" {
					s.Equal(cli.ExitError, code, out.String())
					s.Contains(out.String(), "flaky: acme.add.TestAdd")
				} else {
					s.Equal(cli.ExitOK, code, errOut.String())
					s.Contains(out.String(), "gate PASS")
					if mode == "pass" { s.Contains(out.String(), "fresh criterion-file stability repeat:") }
				}
			})
		}
	}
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
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.uc = s.newGate(gateTimeout)
	head := s.provenRed(map[string]string{".stub/mutation.json": `{"killed":1,"survived":9}`})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckDiagnostic, checkOf(verdict, gate.CheckMutation).Status)
	s.Contains(checkOf(verdict, gate.CheckMutation).Detail, "10.0%")
}

func (s *GateTestSuite) useManualQARepo() {
	s.registry.Projects[0].Repos[0].Test = config.RepoTest{Start: "make run", URL: "http://box.local:8000"}
	s.uc = s.newGate(gateTimeout)
}

func (s *GateTestSuite) TestGate_ManualQARepoSkipsMutation() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/mutation.json": `{"killed":1,"survived":9}`})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	mut := checkOf(verdict, gate.CheckMutation)
	s.Equal(domain.CheckNotApplicable, mut.Status)
	s.Equal("skipped: the owner tests this repo by hand", mut.Detail)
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
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"dir": "svc", "critical_modules": "*"}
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

func (s *GateTestSuite) TestGate_SubfolderRepoMatchesRepoRelativeCriticalModules() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"dir": "svc", "critical_modules": "svc/src"}
	s.uc = s.newGate(gateTimeout)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.mainSHA = s.commit("move the code to svc", map[string]string{
		oldTestFile: "", "src/core.txt": "",
		"svc/" + oldTestFile: "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n",
		"svc/src/core.txt":   "core\n",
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
	impl := map[string]string{}
	for rel, content := range implFiles() {
		impl["svc/"+rel] = content
	}
	head := s.commit("implementation", impl)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	mut := checkOf(verdict, gate.CheckMutation)
	s.Equal(domain.CheckDiagnostic, mut.Status, mut.Detail)
	s.Equal([][]string{{"src/add.txt"}}, s.stub.MutationFiles())
}

func (s *GateTestSuite) TestGate_NothingMutableIsNotApplicable() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.uc = s.newGate(gateTimeout)
	files := implFiles()
	delete(files, ".stub/mutation.json")
	s.commitQA(qaTestsAdded, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	head := s.commit("implementation", files)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	mut := checkOf(verdict, gate.CheckMutation)
	s.Equal(domain.CheckNotApplicable, mut.Status)
	s.Equal("no mutable code in the changed files", mut.Detail)
	s.Len(s.stub.MutationFiles(), 1)
}

func (s *GateTestSuite) TestRed_RefusesUnextractableOrAmbiguousOwnedTest() {
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
		{ID: "AC1", Text: "adds two numbers", HasInputs: false, Tests: []engine.TestRef{
			{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
		}},
	}})
	body, err := json.Marshal(engine.QATests{
		Files: []string{},
		Tests: []engine.QATest{{File: addTestFile, Name: "TestAdd"}},
	})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), body, 0o644))
	// Ambiguous duplicate TestAdd in addTestFile matches TestMatchesJUnit but fails ExtractTest.
	sha := s.commit("ambiguous owned test", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAdd needs:src/other.txt\n",
	})

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, sha)

	s.Require().ErrorIs(err, gate.ErrRefused)
	s.Contains(err.Error(), "ambiguous")
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Empty(repos)
}

func (s *GateTestSuite) TestMutation_TimeboxHitFails() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.uc = s.newGate(gateTimeout)
	head := s.provenRed(map[string]string{".stub/mutation-timeout": "x\n"})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckDiagnostic, checkOf(verdict, gate.CheckMutation).Status)
	s.Contains(checkOf(verdict, gate.CheckMutation).Detail, "mutation timed out")
}

func (s *GateTestSuite) TestGate_MutationHasItsOwnTimeBoxAfterTheGateTimeBox() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	head := s.provenRed(map[string]string{".stub/mutation-slow": "x\n"})
	s.uc = s.newGate(time.Second)

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
}

func (s *GateTestSuite) TestGate_TestCountRunsBeforeMutation() {
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.uc = s.newGate(gateTimeout)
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
		s.Contains([]domain.CheckStatus{domain.CheckPass, domain.CheckNotApplicable, domain.CheckDiagnostic}, c.Status, "%s: %s", c.Name, c.Detail)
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
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.uc = s.newGate(gateTimeout)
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
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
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
	s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"critical_modules": "*"}
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/sleep": "x\n"})
	s.uc = s.newGate(time.Second)

	verdict := s.runGate(head)

	s.False(verdict.Passed())
	mut := checkOf(verdict, gate.CheckMutation)
	s.Equal(domain.CheckNotApplicable, mut.Status)
	s.Equal("skipped: the owner tests this repo by hand", mut.Detail)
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

type compositionProfile struct {
	*tests.StubProfile
	validate func(profile.Dirs)
}

func (p *compositionProfile) Validate(_ context.Context, d profile.Dirs) error {
	if p.validate != nil {
		p.validate(d)
	}
	files := token.NewFileSet()
	source, err := parser.ParseFile(files, filepath.Join(d.Repo, "src/model.go"), nil, parser.AllErrors)
	if err != nil {
		return fmt.Errorf("candidate syntax: %w", err)
	}
	_, err = (&types.Config{}).Check("example.test/model", files, []*ast.File{source}, nil)
	if err != nil {
		return fmt.Errorf("candidate types: %w", err)
	}
	return nil
}

func (p *compositionProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	if err := p.Validate(ctx, d); err != nil {
		return profile.TestRun{}, err
	}
	return p.StubProfile.Tests(ctx, d)
}

func (s *GateTestSuite) TestRed_ReProofComposesAdjacentDeclarationEditsBeforePublication() {
	const original = `package model

type Entry struct {
	Item string
}

type State struct {
	Active *struct { Elapsed int }
}

func Idle(s State) State { return s }
`
	const contract = `package model

type Activity string

type Entry struct {
	Item string
}

type State struct {
	Active *struct { Elapsed int; Kind Activity }
}

func Begin(s State, activity Activity) State { return s }

func Idle(s State) State { return s }
`
	const upstream = `package model

const Capacity = 12

type Entry interface {
	Value() string
}

type State struct {
	Active *struct { Elapsed int }
	Stored int
}

func Idle(s State) State { return s }
`
	const expected = `package model

type Activity string

const Capacity = 12

type Entry interface {
	Value() string
}

type State struct {
	Active *struct { Elapsed int; Kind Activity }
	Stored int
}

func Begin(s State, activity Activity) State { return s }

func Idle(s State) State { return s }
`
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("original model", map[string]string{"src/model.go": original})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
	contractSHA := s.commit("neutral contract", map[string]string{"src/model.go": contract})
	p := &compositionProfile{StubProfile: s.stub}
	s.uc = usecase.NewGate(usecase.GateData{
		Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
		Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
			detected, err := s.stub.Detect(dir, overrides)
			detected.Profile = p
			return detected, err
		}}),
	})
	s.mixedProofSetup()
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	merged := s.commit("upstream model", map[string]string{"src/model.go": upstream})
	s.Require().NoError(p.Validate(s.Ctx, profile.Dirs{Repo: s.checkout}))
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	head := s.commit("integrate model", map[string]string{"src/model.go": expected})
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	refs := s.git(s.checkout, "for-each-ref", "--format=%(refname) %(objectname)", "refs/autopilot/red-base/")
	validated := false
	p.validate = func(d profile.Dirs) {
		if filepath.Base(d.Out) == "composition" {
			validated = true
			s.Equal(refs, s.git(s.checkout, "for-each-ref", "--format=%(refname) %(objectname)", "refs/autopilot/red-base/"))
		}
	}

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.True(validated, "the complete candidate must type-check before publication")
	s.Equal(strings.TrimSpace(expected), s.git(s.checkout, "show", fmt.Sprintf("%s:src/model.go", proof.BaseSHA)))
	s.Equal(merged, s.git(s.checkout, "rev-parse", fmt.Sprintf("%s^1", proof.BaseSHA)))
	s.Equal(contractSHA, s.git(s.checkout, "rev-parse", fmt.Sprintf("%s^2", proof.BaseSHA)))
	s.Equal(head, proof.TestsSHA)
	s.Equal([]string{testAdd, testAddNeg}, proof.TestIDs)
	for _, test := range proof.CriteriaTests {
		if test.Proof == "retained" {
			s.Equal(proof.BaseSHA, test.BaselineSHA)
		}
	}
	s.Empty(s.git(s.checkout, "status", "--porcelain"))
	s.Equal(head, s.git(s.checkout, "rev-parse", "HEAD"))
}

func (s *GateTestSuite) TestRed_ReProofComposesOverlappingReplacementsFromTheNeutralContractAdaptation() {
	for _, adaptation := range []string{"matching", "stale"} {
		s.proofScenario(adaptation, func(s *GateTestSuite) {
			const original = "package model\n\ntype State struct{ Value int }\n"
			const contract = "package model\n\ntype State struct{ Value, Combat int }\n"
			const upstream = "package model\n\ntype State struct{ Value, Outfit int }\n"
			const adapted = "package model\n\ntype State struct{ Value, Outfit, Combat int }\n"
			s.git(s.checkout, "checkout", "--quiet", "main")
			s.commit("original model", map[string]string{"src/model.go": original, "src/version.txt": "one\n"})
			s.git(s.checkout, "push", "--quiet", "origin", "main")
			s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
			s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
			contractSHA := s.commit("neutral contract", map[string]string{"src/model.go": contract})
			p := &compositionProfile{StubProfile: s.stub}
			s.uc = usecase.NewGate(usecase.GateData{
				Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
				Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
					detected, err := s.stub.Detect(dir, overrides)
					detected.Profile = p
					return detected, err
				}}),
			})
			s.mixedProofSetup()
			s.provenRed(nil)
			s.git(s.checkout, "checkout", "--quiet", "main")
			older := s.git(s.checkout, "rev-parse", "HEAD")
			merged := s.commit("upstream model", map[string]string{"src/model.go": upstream, "src/version.txt": "two\n"})
			s.git(s.checkout, "push", "--quiet", "origin", "main")
			parent := merged
			if adaptation == "stale" {
				parent = older
			}
			s.git(s.checkout, "checkout", "--quiet", "--detach", parent)
			s.commit("resolution", map[string]string{"src/model.go": adapted, "src/version.txt": "not main\n"})
			tree := s.git(s.checkout, "rev-parse", "HEAD^{tree}")
			adaptationSHA := s.git(s.checkout, "commit-tree", tree, "-p", parent, "-p", contractSHA, "-m", "contract adaptation")
			s.git(s.checkout, "update-ref", "refs/autopilot/contract-adaptation/"+contractSHA, adaptationSHA)
			s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
			s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
			head := s.commit("integrate model", map[string]string{"src/model.go": adapted})
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))

			proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

			if adaptation == "stale" {
				s.Require().ErrorIs(err, gate.ErrRefused)
				s.Contains(err.Error(), "refs/autopilot/contract-adaptation/"+contractSHA)
				s.Contains(err.Error(), merged)
				return
			}
			s.Require().NoError(err)
			s.Equal(strings.TrimSpace(adapted), s.git(s.checkout, "show", fmt.Sprintf("%s:src/model.go", proof.BaseSHA)))
			s.Equal("two", s.git(s.checkout, "show", fmt.Sprintf("%s:src/version.txt", proof.BaseSHA)), "an adaptation resolves only conflicted files")
			s.Equal(merged, s.git(s.checkout, "rev-parse", fmt.Sprintf("%s^1", proof.BaseSHA)))
			s.Equal(contractSHA, s.git(s.checkout, "rev-parse", fmt.Sprintf("%s^2", proof.BaseSHA)))
			s.Equal(head, proof.TestsSHA)
			s.Empty(s.git(s.checkout, "status", "--porcelain"))
		})
	}
}

func (s *GateTestSuite) TestRed_ReProofCompositionRefusalPreservesProofAndRefs() {
	for _, failure := range []string{"overlapping replacements", "incompatible types", "compiler mutation", "compiler index mutation", "compiler untracked source", "passing red"} {
		s.proofScenario(failure, func(s *GateTestSuite) {
			const original = "package model\n\ntype State struct { Value int }\n"
			const contract = "package model\n\ntype State struct { Value string }\n"
			upstream := "package model\n\ntype State struct { Value int }\n\nfunc Count(s State) int { return s.Value }\n"
			if failure == "overlapping replacements" {
				upstream = "package model\n\ntype State struct { Value bool }\n"
			}
			if strings.HasPrefix(failure, "compiler ") || failure == "passing red" {
				upstream = "package model\n\ntype State struct { Value int }\n\nconst Limit = 12\n"
			}
			s.git(s.checkout, "checkout", "--quiet", "main")
			s.commit("original model", map[string]string{"src/model.go": original})
			s.git(s.checkout, "push", "--quiet", "origin", "main")
			s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
			s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
			s.commit("neutral contract", map[string]string{"src/model.go": contract})
			p := &compositionProfile{StubProfile: s.stub}
			s.uc = usecase.NewGate(usecase.GateData{
				Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
				Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
					detected, err := s.stub.Detect(dir, overrides)
					detected.Profile = p
					return detected, err
				}}),
			})
			s.mixedProofSetup()
			s.provenRed(nil)
			s.git(s.checkout, "checkout", "--quiet", "main")
			s.commit("first upstream advance", map[string]string{"src/version.txt": "version two\n"})
			s.git(s.checkout, "push", "--quiet", "origin", "main")
			s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
			s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.git(s.checkout, "rev-parse", "HEAD"))
			s.Require().NoError(err)
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.git(s.checkout, "checkout", "--quiet", "main")
			changes := map[string]string{"src/model.go": upstream}
			if failure == "passing red" {
				changes["src/add.txt"] = "implemented upstream\n"
			}
			s.commit("upstream model", changes)
			s.Require().NoError(p.Validate(s.Ctx, profile.Dirs{Repo: s.checkout}))
			s.git(s.checkout, "push", "--quiet", "origin", "main")
			s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
			s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
			head := s.git(s.checkout, "rev-parse", "HEAD")
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			refs := s.git(s.checkout, "for-each-ref", "--format=%(refname) %(objectname)", "refs/autopilot/red-base/")
			s.NotEmpty(refs, "a prior successful synthetic baseline must remain protected")
			if strings.HasPrefix(failure, "compiler ") {
				p.validate = func(d profile.Dirs) {
					if filepath.Base(d.Out) == "composition" {
						if failure == "compiler untracked source" {
							s.Require().NoError(os.WriteFile(filepath.Join(d.Repo, "src/extra.go"), []byte("package model\n"), 0o644))
						} else {
							s.Require().NoError(os.WriteFile(filepath.Join(d.Repo, "src/model.go"), []byte(original), 0o644))
							if failure == "compiler index mutation" {
								s.git(d.Repo, "add", "src/model.go")
							}
						}
					}
				}
			}

			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, head)

			if failure == "passing red" {
				s.Require().ErrorIs(err, gate.ErrNotRed)
			} else {
				s.Require().ErrorIs(err, gate.ErrRefused)
				s.Contains(err.Error(), "baseline")
			}
			again, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(stored, again)
			s.Equal(refs, s.git(s.checkout, "for-each-ref", "--format=%(refname) %(objectname)", "refs/autopilot/red-base/"))
			s.Equal(head, s.git(s.checkout, "rev-parse", "HEAD"))
			s.Empty(s.git(s.checkout, "status", "--porcelain"))
		})
	}
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeWhoseBothSidesDoNotBuildPreservesTheStoredProof() {
	s.commit("contract stubs", map[string]string{"src/core.txt": "core\ndeclare Repos []string\n"})
	s.provenRed(nil)
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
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

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, reworked)

	s.Require().ErrorIs(err, gate.ErrRefused)
	again, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(stored, again)
	s.Empty(s.git(s.checkout, "for-each-ref", "--format=%(refname)", "refs/autopilot/red-base/"))
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeValidatesTheCompositionWithQATestFiles() {
	// fails when the composed base is validated without QA's red-proof files, which replace its only broken file
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("existing test", map[string]string{addTestFile: "acme.add TestAdd pass\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
	s.commit("contract stubs", map[string]string{addTestFile: "acme.add TestAdd pass\ndeclare Poses short\n"})
	s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", map[string]string{addTestFile: "acme.add TestAdd pass\ndeclare Poses long\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	head := s.git(s.checkout, "rev-parse", "HEAD")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(head, red.TestsSHA)
	s.Equal([]string{testAdd, testAddNeg}, red.TestIDs)
	s.Contains(s.git(s.checkout, "show", red.BaseSHA+":"+addTestFile), "declare Poses long")
	s.Empty(s.git(s.checkout, "status", "--porcelain"))
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeRefusesUnbuiltAdaptationsWithoutReplacingProof() {
	s.commit("contract stubs", map[string]string{"src/core.txt": "core\ndeclare Repos []string\n"})
	s.provenRed(nil)
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", map[string]string{"src/core.txt": "core\ndeclare Repos map[string]Repo\n", "src/main-api.txt": "api\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	adapted := s.commit("qa adapts the tests to the merged main API", map[string]string{
		addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative builds-with:src/main-api.txt\n",
	})

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, adapted)

	s.Require().ErrorIs(err, gate.ErrRefused)
	again, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(stored, again)
	s.Empty(s.git(s.checkout, "for-each-ref", "--format=%(refname)", "refs/autopilot/red-base/"))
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

	s.Require().ErrorIs(err, gate.ErrRefused)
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

const qaTestsUnbuiltWithMainAPI = "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs-unbuilt-with:src/add.txt:src/main-api.txt\n"

// mergeMainAPI merges a main commit with files whose src/main-api.txt the contract stubs do not implement, so QA's
// tests do not build on main plus the contract; it returns the original red base and the merge.
func (s *GateTestSuite) mergeMainAPI(files map[string]string) (string, string) {
	original := s.git(s.checkout, "rev-parse", s.qaSHA+"^1")
	s.git(s.checkout, "checkout", "--quiet", "main")
	files["src/main-api.txt"] = "api\n"
	s.commit("main extends the api", files)
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	return original, s.git(s.checkout, "rev-parse", "HEAD")
}

// fails when QA's tests that do not build on the merged red base refuse red instead of keeping the original red base
func (s *GateTestSuite) TestRed_ReProofAfterAMergeWhoseTestsDoNotBuildOnTheMergedBaseKeepsTheOriginalBase() {
	s.commit("contract stubs", map[string]string{"src/contract.txt": "stub\n"})
	s.commitQA(qaTestsUnbuiltWithMainAPI, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	original, head := s.mergeMainAPI(map[string]string{})

	red, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(original, red.BaseSHA)
	s.Equal(head, red.TestsSHA)
	s.Equal([]string{testAdd, testAddNeg}, red.TestIDs)
	s.Require().Len(red.ReProofs, 1)
	s.Contains(red.ReProofs[0], fmt.Sprintf("red re-proven at %s on base %s", head, original))
	verdict := s.runGate(head)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status, checkOf(verdict, gate.CheckRedGreen).Detail)
}

// fails when the retained baseline does not follow the merged main while the red set stays on the original red base
func (s *GateTestSuite) TestRed_ReProofAfterAMergeWhoseTestsDoNotBuildOnTheMergedBaseRenewsTheRetainedBaselineOnMain() {
	s.mixedProofSetup()
	s.commit("contract stubs", map[string]string{"src/contract.txt": "stub\n"})
	s.commitQA(qaTestsUnbuiltWithMainAPI, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	original, head := s.mergeMainAPI(map[string]string{oldTestFile: "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n"})
	main := s.git(s.checkout, "rev-parse", "main")

	proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.Equal(original, proof.BaseSHA)
	encoded, err := json.Marshal(proof.CriteriaTests)
	s.Require().NoError(err)
	s.Contains(string(encoded), fmt.Sprintf(`"baseline_sha":%q`, main))
	s.requireOnlyFailing(s.runGate(head), gate.CheckCriteria, "pending")
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeWhoseTestsDoNotBuildOnTheMergedBaseRefusesAPassingTest() {
	s.commit("contract stubs", map[string]string{"src/contract.txt": "stub\n"})
	s.commitQA(qaTestsUnbuiltWithMainAPI, nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(nil)
	s.mergeMainAPI(map[string]string{})
	weakened := s.commit("qa weakens a test", map[string]string{
		addTestFile: "acme.add TestAdd pass\nacme.add TestAddRejectsNegative needs-unbuilt-with:src/add.txt:src/main-api.txt\n",
	})

	_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, weakened)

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

func (s *GateTestSuite) proofMigrationSetup() usecase.ProofMigrationStateData {
	s.mixedProofSetup()
	head := s.provenRed(nil)
	s.git(s.checkout, "checkout", "--quiet", "main")
	incoming := s.commit("incoming supplementary QA helper", map[string]string{"tests/strict-helper.stub": "unchanged independent helper\n"})
	s.git(s.checkout, "update-ref", "refs/remotes/origin/main", incoming)
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--no-commit", "--no-ff", "origin/main")
	incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.Require().NoError(os.WriteFile(incomingManifest, []byte(`{"supplementary_files":["tests/strict-helper.stub"]}`), 0o600))
	receipt, err := engine.MergeWork(s.Ctx, engine.MergeWorkData{
		Repo: s.checkout, Base: s.base, SHA: head, Incoming: "origin/main", IncomingSHA: incoming, IncomingQATests: incomingManifest,
	})
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	return usecase.ProofMigrationStateData{Key: gateKey, Repo: gateRepo, Receipt: receipt}
}

func (s *GateTestSuite) TestProofMigrationStateBindsTheOriginalReceiptWithoutMutation() {
	d := s.proofMigrationSetup()
	receiptPath := filepath.Join(engine.RunFolder(s.base), "work-merge", fmt.Sprintf("%s.json", d.Receipt))
	beforeReceipt, err := os.ReadFile(receiptPath)
	s.Require().NoError(err)
	beforeProof, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	beforeCriteria, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	beforeOwnership, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"))
	s.Require().NoError(err)
	index := exec.CommandContext(s.Ctx, "git", "ls-files", "--stage", "-z")
	index.Dir = s.checkout
	beforeIndex, err := index.Output()
	s.Require().NoError(err)
	head := s.git(s.checkout, "rev-parse", "HEAD")
	incoming := s.git(s.checkout, "rev-parse", "MERGE_HEAD")

	state, err := s.uc.ProofMigrationState(s.Ctx, d)

	s.Require().NoError(err)
	s.Nil(state.Generation)
	s.Equal(d.Receipt, state.Binding.Receipt)
	s.Equal(fmt.Sprintf("%x", sha256.Sum256(beforeReceipt)), state.Binding.ReceiptHash)
	s.Equal(head, state.Binding.Head)
	s.Equal(incoming, state.Binding.Incoming)
	s.Equal(fmt.Sprintf("%x", sha256.Sum256(beforeIndex)), state.Binding.IndexHash)
	s.Equal(fmt.Sprintf("%x", sha256.Sum256(beforeCriteria)), state.Binding.CriteriaHash)
	s.Equal(fmt.Sprintf("%x", sha256.Sum256(beforeOwnership)), state.Binding.OwnershipHash)
	s.Len(state.Binding.ProofHash, 64)
	s.Len(state.BindingHash, 64)
	var protected []string
	for _, file := range state.Binding.Files {
		protected = append(protected, file.Path)
		s.NotEmpty(file.Mode)
		s.Len(file.Digest, 64)
	}
	s.ElementsMatch([]string{addTestFile, oldTestFile, "tests/strict-helper.stub"}, protected)
	afterReceipt, err := os.ReadFile(receiptPath)
	s.Require().NoError(err)
	s.Equal(beforeReceipt, afterReceipt)
	afterProof, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(beforeProof, afterProof)
	afterCriteria, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	s.Equal(beforeCriteria, afterCriteria)
	afterOwnership, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"))
	s.Require().NoError(err)
	s.Equal(beforeOwnership, afterOwnership)
	index = exec.CommandContext(s.Ctx, "git", "ls-files", "--stage", "-z")
	index.Dir = s.checkout
	afterIndex, err := index.Output()
	s.Require().NoError(err)
	s.Equal(beforeIndex, afterIndex)
	s.Equal(head, s.git(s.checkout, "rev-parse", "HEAD"))
	s.Equal(incoming, s.git(s.checkout, "rev-parse", "MERGE_HEAD"))
}

func (s *GateTestSuite) TestProofMigrationStateRefusesChangedProtectedBindingsAtomically() {
	for _, change := range []string{"receipt", "supplementary helper", "protected mode", "index", "criteria", "ownership"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d := s.proofMigrationSetup()
			switch change {
			case "receipt":
				path := filepath.Join(engine.RunFolder(s.base), "work-merge", fmt.Sprintf("%s.json", d.Receipt))
				s.Require().NoError(os.WriteFile(path, []byte(`{}`), 0o600))
			case "supplementary helper":
				s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "tests/strict-helper.stub"), []byte("weakened helper\n"), 0o644))
			case "protected mode":
				s.Require().NoError(os.Chmod(filepath.Join(s.checkout, addTestFile), 0o755))
			case "index":
				s.git(s.checkout, "update-index", "--chmod=+x", addTestFile)
			case "criteria":
				s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "Changed", Manual: "Lost original obligations"}}})
			case "ownership":
				s.writeQATests(addTestFile)
			}
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)

			state, err := s.uc.ProofMigrationState(s.Ctx, d)

			s.Require().ErrorIs(err, gate.ErrRefused)
			s.Nil(state.Generation)
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
		})
	}
}

func (s *GateTestSuite) TestProofMigrationCannotEnterFixtureReplacement() {
	d := s.proofMigrationSetup()
	before, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.uc = usecase.NewGate(usecase.GateData{
		Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Checker: gate.New(gate.Data{Detect: s.stub.Detect, Timeout: gateTimeout}),
		Now: s.Clock.Now, Fixtures: repository.NewFixture(s.DB), FixtureGit: git.New(),
		Review: (transcript.Activity{}).VerifyReview,
	})

	_, err = s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key: gateKey, Repo: gateRepo, Receipt: d.Receipt, Review: "reviewer-rejected.md"})

	s.Require().ErrorIs(err, gate.ErrRefused)
	after, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(before, after)
	generation, err := repository.NewFixture(s.DB).Latest(s.Ctx, gateKey, gateRepo)
	s.Require().NoError(err)
	s.Empty(generation.ID)
}

const migrationRetainedTests = `package migration
import "testing"
func TestKeep(t *testing.T) { if Keep(2) != 2 { t.Fatal("changed possession") } }
func TestKeepNegative(t *testing.T) { if Keep(-1) != -1 { t.Fatal("changed negative possession") } }
`

const migrationRedTests = `
func TestAdd(t *testing.T) { if Add(2, 1) != 3 { t.Fatal("wrong sum") }; if Add(4, 2) != 6 { t.Fatal("lost later assertion") } }
func TestAddNegative(t *testing.T) { if Add(-1, 2) != 1 { t.Fatal("wrong negative sum") }; if Add(-4, 2) != -2 { t.Fatal("lost later negative assertion") } }
`

type migrationLifecycle struct {
	state domain.ProofMigrationState
	predecessor domain.RedBase
	native tests.NativeAuditFixture
	reserve usecase.ReserveProofMigrationData
	proposal domain.ProofMigrationProposal
	criteria engine.Criteria
	call func(...string) (int, string)
}

type migrationFinalizationBarrier struct {
	stopAt string
	reached chan struct{}
	proceed chan struct{}
	reach sync.Once
	release sync.Once
}

type migrationFinalizationProfile struct {
	gate.IProfile
	barrier *migrationFinalizationBarrier
}

func (p *migrationFinalizationProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	run, err := p.IProfile.Tests(ctx, d)
	if err != nil { return run, err }
	if filepath.Base(d.Out) == p.barrier.stopAt {
		p.barrier.reach.Do(func() { close(p.barrier.reached) })
		select {
		case <-p.barrier.proceed:
		case <-ctx.Done(): return run, fmt.Errorf("native finalization observation stopped: %w", ctx.Err())
		}
	}
	return run, nil
}

func (s *GateTestSuite) nativeMigrationGate(native tests.NativeAuditFixture, guard *usecase.Ask, detect gate.DetectFunc) *usecase.Gate {
	return usecase.NewGate(usecase.GateData{
		Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts,
		Checker: gate.New(gate.Data{Detect: detect, Timeout: 2*time.Minute}), Now: s.Clock.Now,
		Guard: guard, OwnerAsks: repository.NewAsk(s.DB), Migrations: repository.NewProofMigration(s.DB),
		MigrationAudits: native.Activity.VerifyProofMigrationAudits, MigrationApproval: native.Activity.VerifyProofMigrationApproval,
		Review: native.Activity.VerifyReview,
	})
}

func (s *GateTestSuite) migrationLifecycleSetup(harness string) migrationLifecycle {
	s.git(s.checkout, "checkout", "--quiet", "main")
	base := s.commit("real pre-implementation baseline", map[string]string{
		"go.mod": "module example.test/migration\n\ngo 1.24\n",
		"calc.go": "package migration\nfunc Add(a, b int) int { return a-b }\nfunc Keep(x int) int { return x }\nfunc Ready(x int) bool { return x<0 }\n",
		"legacy_test.go": "package migration\n",
		"feature_test.go": migrationRetainedTests,
		"duplicate_test.go": "package migration\nimport \"testing\"\nfunc TestDuplicate(t *testing.T) { if Keep(2) != 2 { t.Fatal(\"changed possession\") } }\n",
		"helper_test.go": "package migration\nconst independentFixture = 2\nfunc oldFixture(x int) int { return x }\n",
	})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "-b", "migration-qa")
	c := engine.Criteria{Criteria: []engine.Criterion{
		{ID: "AC1", Text: "adds signed values", HasInputs: true, Tests: []engine.TestRef{
			{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "legacy_test.go", JUnitName: "example.test/migration.TestAdd"},
			{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: "legacy_test.go", JUnitName: "example.test/migration.TestAddNegative"},
		}},
		{ID: "AC2", Text: "keeps private possessions", HasInputs: true, Tests: []engine.TestRef{
			{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "feature_test.go", JUnitName: "example.test/migration.TestKeep", Proof: "retained"},
			{ID: "T4", Level: engine.LevelUnit, Kind: engine.KindNegative, File: "feature_test.go", JUnitName: "example.test/migration.TestKeepNegative", Proof: "retained"},
		}},
		{ID: "AC3", Text: "visible refusal", HasInputs: true, Manual: "Check the actual localized refusal", ManualCases: []engine.ManualCase{
			{Kind: engine.KindHappy, Check: "Read the allowed result"}, {Kind: engine.KindNegative, Check: "Read the localized refusal"},
		}},
		{ID: "AC4", Text: "real ready integration", HasInputs: true, Pending: "Ready has no integrated implementation"},
	}}
	s.writeCriteria(c)
	ownership := `{"files":["legacy_test.go"],"supplementary_files":["duplicate_test.go","helper_test.go"],"supplementary_tests":[{"file":"feature_test.go","name":"TestKeep"},{"file":"feature_test.go","name":"TestKeepNegative"}]}`
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), []byte(ownership), 0o600))
	s.uc = usecase.NewGate(usecase.GateData{Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Checker: gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: 2*time.Minute}), Now: s.Clock.Now})
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	qa := s.commit("genuine original QA assertions", map[string]string{"legacy_test.go": fmt.Sprintf("package migration\nimport \"testing\"\n%s", strings.ReplaceAll(migrationRedTests, "Add(2, 1)", "Add(oldFixture(2), 1)"))})
	original, err := s.uc.Red(s.Ctx, gateKey, gateRepo, qa)
	s.Require().NoError(err)
	s.Equal(base, original.BaseSHA)
	head := s.commit("ordinary implementation", map[string]string{"calc.go": "package migration\nfunc Add(a, b int) int { return a+b }\nfunc Keep(x int) int { return x }\nfunc Ready(x int) bool { return x<0 }\n"})
	s.git(s.checkout, "checkout", "--quiet", "main")
	incoming := s.commit("accepted upstream pruning", map[string]string{"legacy_test.go": "", "duplicate_test.go": "", "helper_test.go": "package migration\nconst independentFixture = 2\n"})
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "migration-qa")
	merge := exec.CommandContext(s.Ctx, "git", "merge", "--no-commit", "--no-ff", "origin/main")
	merge.Dir = s.checkout
	out, mergeErr := merge.CombinedOutput()
	s.Require().Error(mergeErr, string(out))
	manifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.Require().NoError(os.WriteFile(manifest, []byte(`{"supplementary_files":["feature_test.go","helper_test.go"]}`), 0o600))
	receipt, err := engine.MergeWork(s.Ctx, engine.MergeWorkData{Repo: s.checkout, Base: s.base, SHA: head, Incoming: "origin/main", IncomingSHA: incoming, IncomingQATests: manifest})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "duplicate_test.go"), []byte(fmt.Sprintf("%s\n", s.git(s.checkout, "show", fmt.Sprintf("%s:duplicate_test.go", head)))), 0o644))
	s.Require().NoError(s.runs.SetHarness(s.Ctx, gateKey, harness, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "blocked", s.Clock.Now()))
	_, err = s.runs.IncLoop(s.Ctx, gateKey, domain.LoopResume, s.Clock.Now())
	s.Require().NoError(err)
	state, err := s.uc.ProofMigrationState(s.Ctx, usecase.ProofMigrationStateData{Key: gateKey, Repo: gateRepo, Receipt: receipt})
	s.Require().NoError(err)
	files := map[string]domain.ProofMigrationDisposition{
		"legacy_test.go": {Reason: "consolidated: move both signed-sum cases and inline oldFixture(2), whose original body returns 2", Successors: []string{"feature_test.go"}, Assertions: map[string]string{"TestAdd/TestAddNegative": "feature_test.go signed sums; oldFixture(2) and literal 2 have identical inputs"}, Expectations: map[string]string{"signed sums": "3, 6, 1 and -2"}, AfterFormerFailures: map[string]string{"second assertions": "6 and -2 remain independently checked"}, Helpers: []string{"helper_test.go"}},
		"duplicate_test.go": {Reason: "duplicate: TestDuplicate has the same Keep(2) != 2 assertion as TestKeep", Successors: []string{"feature_test.go"}, Assertions: map[string]string{"TestDuplicate": "TestKeep"}, Expectations: map[string]string{"Keep(2)": "2"}, AfterFormerFailures: map[string]string{"none": "single assertion"}},
		"feature_test.go": {Reason: "retained: unchanged private possession oracles", Successors: []string{"feature_test.go"}, Assertions: map[string]string{"TestKeep/TestKeepNegative": "unchanged bodies and imports"}, Expectations: map[string]string{"Keep": "2 and -1"}, AfterFormerFailures: map[string]string{"none": "single assertions"}},
		"helper_test.go": {Reason: "helper: unchanged independent fixture", Successors: []string{"helper_test.go"}, Assertions: map[string]string{"independentFixture": "constant 2"}, Expectations: map[string]string{"fixture": "2"}, AfterFormerFailures: map[string]string{"none": "no assertion body"}},
	}
	failedSuite := exec.CommandContext(s.Ctx, "go", "test", "-count=1", "-parallel=4", "./...")
	failedSuite.Dir = s.checkout
	failure, failureErr := failedSuite.CombinedOutput()
	s.Require().Error(failureErr, string(failure))
	s.Require().Contains(string(failure), "undefined: oldFixture")
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "measured-failure.txt"), failure, 0o600))
	var reports, bodies []string
	for _, name := range []string{"failure-qa.json", "failure-reviewer.json"} {
		body, err := json.Marshal(domain.ProofMigrationAudit{Version: 1, Kind: "failure", BindingHash: state.BindingHash, FailureReport: "measured-failure.txt", FailureHash: fmt.Sprintf("%x", sha256.Sum256(failure)), Files: files})
		s.Require().NoError(err)
		path := filepath.Join(engine.RunFolder(s.base), name)
		s.Require().NoError(os.WriteFile(path, body, 0o600))
		reports, bodies = append(reports, path), append(bodies, string(body))
	}
	fx := tests.NewProofMigrationAuditFixture(s.T(), tests.NativeAuditFixtureData{Base: s.base, Reports: reports, Bodies: bodies, Harness: harness}, "failure")
	for role, report := range reports {
		tests.ContinueProofMigration(s.T(), fx, tests.NativeMissionData{Role: role, Report: report, Body: bodies[role], Final: fmt.Sprintf("proof-migration failure %x", sha256.Sum256([]byte(bodies[role]))), Start: s.Clock.Now()})
	}
	s.Clock.Advance(time.Second)
	s.Require().NoError(s.runs.SetAgentSession(s.Ctx, gateKey, fx.Run.AgentSession, s.Clock.Now()))
	if harness == "opencode" { s.Require().NoError(s.runs.SetAgentSession(s.Ctx, gateKey, "coordinator", s.Clock.Now())) }
	asks := repository.NewAsk(s.DB)
	ask, err := asks.Create(s.Ctx, repository.CreateAskData{IssueKey: gateKey, Question: transcript.ProofMigrationQuestion(gateKey), Now: time.Unix(1, 0)})
	s.Require().NoError(err)
	s.Require().NoError(asks.Answer(s.Ctx, ask.ID, domain.AskAnswer{Text: "Allow audited migration", By: domain.AnsweredBySlack}, time.Unix(2, 0)))
	body, err := json.Marshal(map[string]any{"version": 1, "binding_hash": state.BindingHash, "owner_ask": ask.ID})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "authorization.json"), body, 0o600))
	guard := usecase.NewAsk(usecase.AskData{})
	s.uc = s.nativeMigrationGate(fx, guard, gate.DetectProfile)
	sampler := &fixtureFinalizationSampler{}
	sampler.available.Store(6<<30)
	steps := socket.NewSteps()
	watch := usecase.NewResourceWatch(usecase.ResourceWatchData{Limits: domain.ResourceLimits{MemoryCriticalPercent: 5, MemoryHighPercent: 12}, Runs: s.runs, Guard: guard, Steps: steps, Sampler: sampler, Processes: proc.New(), Projects: config.NewProjectStore(s.registry), Tests: testslot.New(s.T().TempDir()), Now: s.Clock.Now})
	mux := socket.NewMux()
	for _, verb := range []string{socket.VerbProofMigrationState, socket.VerbProofMigrationReserve, socket.VerbProofMigrationAccept, socket.VerbProofMigrationReview} {
		handler := socket.NewProofMigrationHandler(s.uc)
		if verb == socket.VerbProofMigrationAccept { handler = socket.QALane(watch, steps, s.runs, guard, s.Clock.Now, handler) }
		mux.Register(verb, handler)
	}
	mux.Register(socket.VerbGate, socket.QALane(watch, steps, s.runs, guard, s.Clock.Now, socket.NewGateHandler(s.uc)))
	path := s.shortSocketPath("migration.sock")
	server, err := socket.NewServer(path, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	served := make(chan error, 1)
	go func() { served <- server.Serve(ctx) }()
	s.T().Cleanup(func() { cancel(); s.NoError(<-served) })
	call := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(args, cli.Env{Getenv: func(name string) string {
			if name == "AUTOPILOT_SOCKET" { return path }; if name == "AUTOPILOT_HARNESS" { return harness }; return ""
		}, Getwd: func() (string, error) { return s.base, nil }}, &stdout, &stderr)
		return code, fmt.Sprintf("%s%s", stdout.String(), stderr.String())
	}
	return migrationLifecycle{state: state, predecessor: original, native: fx, criteria: c, proposal: domain.ProofMigrationProposal{Version: 1, Files: files},
		reserve: usecase.ReserveProofMigrationData{Key: gateKey, Repo: gateRepo, Receipt: receipt, Authorization: "authorization.json", QAAudit: "failure-qa.json", ReviewerAudit: "failure-reviewer.json"}, call: call}
}

func (s *GateTestSuite) migrationCandidateAudits(f *migrationLifecycle) usecase.AcceptProofMigrationData {
	s.Clock.Advance(3*time.Minute)
	suffix := s.Clock.Now().UnixMilli()
	d := usecase.AcceptProofMigrationData{Key: gateKey, Repo: gateRepo, Generation: f.proposal.Generation, SHA: f.proposal.SHA, Proposal: fmt.Sprintf("proposal-%d.json", suffix), QAAudit: fmt.Sprintf("carryover-qa-%d.json", suffix), ReviewerAudit: fmt.Sprintf("carryover-reviewer-%d.json", suffix)}
	body, err := json.Marshal(f.proposal)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), d.Proposal), body, 0o600))
	failure, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "measured-failure.txt"))
	s.Require().NoError(err)
	for role, name := range []string{d.QAAudit, d.ReviewerAudit} {
		audit, err := json.Marshal(domain.ProofMigrationAudit{Version: 1, Kind: "carryover", BindingHash: f.state.BindingHash, Generation: d.Generation, SHA: d.SHA, ProposalHash: fmt.Sprintf("%x", sha256.Sum256(body)), FailureReport: "measured-failure.txt", FailureHash: fmt.Sprintf("%x", sha256.Sum256(failure)), Files: f.proposal.Files})
		s.Require().NoError(err)
		tests.ContinueProofMigration(s.T(), f.native, tests.NativeMissionData{Role: role, Report: filepath.Join(engine.RunFolder(s.base), name), Body: string(audit), Final: fmt.Sprintf("proof-migration carryover %x", sha256.Sum256(audit)), Start: s.Clock.Now()})
	}
	s.Clock.Advance(time.Second)
	return d
}

func (s *GateTestSuite) TestProofMigrationNativeSmallerViewLifecycle() {
	for _, harness := range []string{"opencode", "claude", "antigravity"} {
		s.proofScenarioParallel(harness, func(s *GateTestSuite) {
			s.migrationNativeSmallerViewLifecycle(harness, "")
		})
	}
}

func (s *GateTestSuite) TestProofMigrationCompletionRefusesChangedCheckout() {
	for _, completion := range []string{"acceptance", "review"} {
		s.proofScenarioParallel(completion, func(s *GateTestSuite) {
			s.migrationNativeSmallerViewLifecycle("opencode", completion)
		})
	}
}

func (s *GateTestSuite) migrationNativeSmallerViewLifecycle(harness, completion string) {
			f := s.migrationLifecycleSetup(harness)
			before, err := s.runs.FindByKey(s.Ctx, gateKey)
			s.Require().NoError(err)
			index := s.git(s.checkout, "ls-files", "--stage")
			authorization := filepath.Join(engine.RunFolder(s.base), f.reserve.Authorization)
			authorized, err := os.ReadFile(authorization)
			s.Require().NoError(err)
			for _, refused := range []struct { name string; body string }{
				{name: "copied owner sentence", body: `{"version":1,"approval":"Allow audited migration"}`},
				{name: "different source binding", body: `{"version":1,"binding_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","owner_ask":1}`},
				{name: "missing native owner record", body: fmt.Sprintf(`{"version":1,"binding_hash":%q,"owner_ask":999}`, f.state.BindingHash)},
			} {
				s.Require().NoError(os.WriteFile(authorization, []byte(refused.body), 0o600))
				code, output := f.call("proof-migration-reserve", string(gateKey), "--repo", gateRepo, "--receipt", f.reserve.Receipt, "--authorization", f.reserve.Authorization, "--qa-audit", f.reserve.QAAudit, "--reviewer-audit", f.reserve.ReviewerAudit)
				s.Require().NotEqual(cli.ExitOK, code, "%s: %s", refused.name, output)
				s.Zero(s.CountRows("proof_migration"))
			}
			s.Require().NoError(os.WriteFile(authorization, authorized, 0o600))
			other := s.nativeMigrationGate(f.native, usecase.NewAsk(usecase.AskData{}), gate.DetectProfile)
			type reservationResult struct { code int; output string }
			results := make(chan reservationResult, 2)
			start := make(chan struct{})
			go func() {
				<-start
				code, output := f.call("proof-migration-reserve", string(gateKey), "--repo", gateRepo, "--receipt", f.reserve.Receipt, "--authorization", f.reserve.Authorization, "--qa-audit", f.reserve.QAAudit, "--reviewer-audit", f.reserve.ReviewerAudit)
				results <- reservationResult{code: code, output: output}
			}()
			go func() {
				<-start
				value, err := other.ReserveProofMigration(s.Ctx, f.reserve)
				if err != nil { results <- reservationResult{code: cli.ExitError, output: err.Error()}; return }
				body, err := json.Marshal(value)
				if err != nil { results <- reservationResult{code: cli.ExitError, output: err.Error()}; return }
				results <- reservationResult{code: cli.ExitOK, output: string(body)}
			}()
			close(start)
			code, output, successes := cli.ExitError, "", 0
			for range 2 {
				result := <-results
				if result.code == cli.ExitOK { code, output, successes = result.code, result.output, successes+1 }
			}
			s.Require().Equal(1, successes)
			s.Equal(1, s.CountRows("proof_migration"))
			s.Require().Equal(cli.ExitOK, code, output)
			var reserved domain.ProofMigrationGeneration
			s.Require().NoError(json.Unmarshal([]byte(output), &reserved))
			s.Equal("reserved", reserved.Stage)
			s.Equal(f.predecessor, reserved.Predecessor)
			after, err := s.runs.FindByKey(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
			var resumes int
			s.Require().NoError(s.DB.QueryRowContext(s.Ctx, "SELECT count FROM run_loop WHERE issue_key = ? AND loop = ?", gateKey, domain.LoopResume).Scan(&resumes))
			s.Equal(1, resumes)
			s.Equal(index, s.git(s.checkout, "ls-files", "--stage"))
			s.Equal(f.state.Binding.Head, s.git(s.checkout, "rev-parse", "HEAD"))
			s.Equal(f.state.Binding.Incoming, s.git(s.checkout, "rev-parse", "MERGE_HEAD"))
			s.T().Logf("%s: native blocked-QA reservation preserved HEAD, incoming, index, original proof and resume=1", harness)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			candidate := s.commit("audited smaller feature view", map[string]string{"legacy_test.go": "", "duplicate_test.go": "", "feature_test.go": fmt.Sprintf("%s%s", migrationRetainedTests, migrationRedTests)})
			s.Equal(fmt.Sprintf("%s %s", f.state.Binding.Head, f.state.Binding.Incoming), s.git(s.checkout, "show", "-s", "--format=%P", candidate))
			_, statErr := os.Stat(filepath.Join(s.checkout, ".git", "MERGE_HEAD"))
			s.True(os.IsNotExist(statErr))
			problems, err := engine.CheckWork(s.Ctx, engine.WorkData{Repo: s.checkout, Base: s.base, SHA: f.state.Binding.Head, Role: engine.RoleQA, Baseline: f.reserve.Receipt})
			s.True(err != nil || len(problems) > 0)
			f.proposal.Generation, f.proposal.SHA = reserved.ID, candidate
			c := f.criteria
			c.Criteria[0].Tests = append([]engine.TestRef(nil), c.Criteria[0].Tests...)
			for i := range c.Criteria[0].Tests { c.Criteria[0].Tests[i].File = "feature_test.go" }
			f.proposal.Criteria, err = json.Marshal(c)
			s.Require().NoError(err)
			f.proposal.Ownership = json.RawMessage(`{"tests":[{"file":"feature_test.go","name":"TestAdd"},{"file":"feature_test.go","name":"TestAddNegative"}],"supplementary_files":["helper_test.go"],"supplementary_tests":[{"file":"feature_test.go","name":"TestKeep"},{"file":"feature_test.go","name":"TestKeepNegative"}]}`)
			for _, original := range f.predecessor.CriteriaTests {
				next := original
				if next.File == "legacy_test.go" { next.File, next.OwnedTest = "feature_test.go", strings.TrimPrefix(next.JUnitName, "example.test/migration.") }
				f.proposal.Carryover = append(f.proposal.Carryover, domain.ProofMigrationCarryover{Original: original, Successors: []domain.CriterionTest{next}, Rationale: "Same independent oracle and exact values in the existing feature owner"})
			}
			validProposal, err := json.Marshal(f.proposal)
			s.Require().NoError(err)
			for _, defect := range []string{"missing helper", "lost assertion", "lost expectation", "lost later assertion", "unaccounted dependency", "unnamed deletion", "lost manual refusal", "pending waiver", "lost original claim", "proof-class downgrade"} {
				var invalid domain.ProofMigrationProposal
				s.Require().NoError(json.Unmarshal(validProposal, &invalid))
				var invalidCriteria engine.Criteria
				s.Require().NoError(json.Unmarshal(invalid.Criteria, &invalidCriteria))
				entry := invalid.Files["legacy_test.go"]
				switch defect {
				case "missing helper": delete(invalid.Files, "helper_test.go")
				case "lost assertion": entry.Assertions = nil
				case "lost expectation": entry.Expectations = nil
				case "lost later assertion": entry.AfterFormerFailures = nil
				case "unaccounted dependency": entry.Helpers = append(entry.Helpers, "unaccounted_test.go")
				case "unnamed deletion": entry.Reason = "removed without a reason"
				case "lost manual refusal": invalidCriteria.Criteria[2].ManualCases = invalidCriteria.Criteria[2].ManualCases[:1]
				case "pending waiver": invalidCriteria.Criteria[3].Pending = ""
				case "lost original claim": invalid.Carryover = invalid.Carryover[:len(invalid.Carryover)-1]
				case "proof-class downgrade":
					for i := range invalidCriteria.Criteria[0].Tests { invalidCriteria.Criteria[0].Tests[i].Proof = "retained" }
					for i := range invalid.Carryover {
						if invalid.Carryover[i].Original.CriterionID == "AC1" { invalid.Carryover[i].Successors[0].Proof = "retained" }
					}
				}
				invalid.Files["legacy_test.go"] = entry
				invalid.Criteria, err = json.Marshal(invalidCriteria)
				s.Require().NoError(err)
				f.proposal = invalid
				refusal := s.migrationCandidateAudits(&f)
				code, output = f.call("proof-migration-accept", string(gateKey), "--repo", gateRepo, "--generation", refusal.Generation, "--sha", refusal.SHA, "--proposal", refusal.Proposal, "--qa-audit", refusal.QAAudit, "--reviewer-audit", refusal.ReviewerAudit)
				s.Require().NotEqual(cli.ExitOK, code, "%s: %s", defect, output)
				unchosen, readErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(readErr)
				s.Equal("reserved", unchosen.Stage, defect)
				s.Empty(unchosen.Proof.TestsSHA, defect)
				s.Equal(f.predecessor, unchosen.Predecessor, defect)
				f.proposal = domain.ProofMigrationProposal{}
				s.Require().NoError(json.Unmarshal(validProposal, &f.proposal))
			}
			if harness == "opencode" && completion == "" {
				for _, defect := range []string{"baseline green", "runtime panic", "baseline skip", "compile error", "changed retained oracle"} {
					feature := fmt.Sprintf("%s%s", migrationRetainedTests, migrationRedTests)
					switch defect {
					case "baseline green":
						feature = strings.ReplaceAll(feature, "Add(2, 1) != 3", "Keep(3) != 3")
						feature = strings.ReplaceAll(feature, "Add(4, 2) != 6", "Keep(6) != 6")
					case "runtime panic": feature = strings.ReplaceAll(feature, `t.Fatal("wrong sum")`, `panic("wrong sum")`)
					case "baseline skip": feature = strings.ReplaceAll(feature, `t.Fatal("wrong sum")`, `t.Skip("wrong sum")`)
					case "compile error": feature = fmt.Sprintf("%s\nfunc invalidDependency() { missingOriginalAPI() }\n", feature)
					case "changed retained oracle": feature = strings.ReplaceAll(feature, "Keep(2) != 2", "Keep(3) != 3")
					}
					f.proposal.SHA = s.commit(fmt.Sprintf("invalid proof candidate: %s", defect), map[string]string{"feature_test.go": feature})
					refusal := s.migrationCandidateAudits(&f)
					code, output = f.call("proof-migration-accept", string(gateKey), "--repo", gateRepo, "--generation", refusal.Generation, "--sha", refusal.SHA, "--proposal", refusal.Proposal, "--qa-audit", refusal.QAAudit, "--reviewer-audit", refusal.ReviewerAudit)
					s.Require().NotEqual(cli.ExitOK, code, "%s: %s", defect, output)
					unselected, readErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
					s.Require().NoError(readErr)
					s.Equal("reserved", unselected.Stage, defect)
					s.Empty(unselected.Proof.TestsSHA, defect)
					s.Equal(f.predecessor, unselected.Predecessor, defect)
					s.T().Logf("%s: refused real native proof defect %s: %s", harness, defect, output)
				}
				candidate = s.commit("restore the independently valid feature oracles", map[string]string{"feature_test.go": fmt.Sprintf("%s%s", migrationRetainedTests, migrationRedTests)})
				f.proposal.SHA = candidate
			}
			observe := func(stopAt string) (*migrationFinalizationBarrier, socket.HandlerFunc) {
				barrier := &migrationFinalizationBarrier{stopAt: stopAt, reached: make(chan struct{}), proceed: make(chan struct{})}
				guard := usecase.NewAsk(usecase.AskData{})
				detect := func(dir string, overrides map[string]string) (gate.Detected, error) {
					detected, err := gate.DetectProfile(dir, overrides)
					if err != nil { return detected, err }
					detected.Profile = &migrationFinalizationProfile{IProfile: detected.Profile, barrier: barrier}
					return detected, nil
				}
				var auditCalls, reviewCalls atomic.Int32
				controlled := usecase.NewGate(usecase.GateData{
					Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts,
					Checker: gate.New(gate.Data{Detect: detect, Timeout: 2*time.Minute}), Now: s.Clock.Now,
					Guard: guard, OwnerAsks: repository.NewAsk(s.DB), Migrations: repository.NewProofMigration(s.DB),
					MigrationApproval: f.native.Activity.VerifyProofMigrationApproval,
					MigrationAudits: func(ctx context.Context, data transcript.ProofMigrationAuditsData) ([]domain.NativeAudit, error) {
						audits, err := f.native.Activity.VerifyProofMigrationAudits(ctx, data)
						if err == nil && data.Kind == "carryover" && stopAt == "acceptance-complete" && auditCalls.Add(1) == 2 {
							barrier.reach.Do(func() { close(barrier.reached) })
							select {
							case <-barrier.proceed:
							case <-ctx.Done(): return nil, fmt.Errorf("native audit completion observation stopped: %w", ctx.Err())
							}
						}
						return audits, err
					},
					Review: func(ctx context.Context, data transcript.ReviewData) (domain.NativeAudit, error) {
						review, err := f.native.Activity.VerifyReview(ctx, data)
						if err == nil && stopAt == "review-complete" && reviewCalls.Add(1) == 2 {
							barrier.reach.Do(func() { close(barrier.reached) })
							select {
							case <-barrier.proceed:
							case <-ctx.Done(): return domain.NativeAudit{}, fmt.Errorf("native review completion observation stopped: %w", ctx.Err())
							}
						}
						return review, err
					},
				})
				sampler := &fixtureFinalizationSampler{}
				sampler.available.Store(6<<30)
				steps := socket.NewSteps()
				watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
					Limits: domain.ResourceLimits{MemoryCriticalPercent: 5, MemoryHighPercent: 12}, Runs: s.runs, Guard: guard,
					Steps: steps, Sampler: sampler, Processes: proc.New(), Projects: config.NewProjectStore(s.registry),
					Tests: testslot.New(s.T().TempDir()), Now: s.Clock.Now,
				})
				handler := socket.NewProofMigrationHandler(controlled)
				if stopAt == "head-again" { handler = socket.NewGateHandler(controlled) }
				if stopAt == "review-complete" { return barrier, handler }
				return barrier, socket.QALane(watch, steps, s.runs, guard, s.Clock.Now, handler)
			}
			refuseChangedCheckout := func(request socket.Request, barrier *migrationFinalizationBarrier, handler socket.HandlerFunc) {
				before, err := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(err)
				beforeBody, err := json.Marshal(before)
				s.Require().NoError(err)
				folder := filepath.Join(engine.RunFolder(s.base), "proof-migrations", gateRepo, before.ID)
				entries, err := os.ReadDir(folder)
				s.Require().NoError(err)
				existing := map[string]bool{}
				for _, entry := range entries { existing[entry.Name()] = true }
				result := make(chan socket.Response, 1)
				done := make(chan struct{})
				go func() { defer close(done); result <- handler(s.Ctx, request) }()
				defer func() { barrier.release.Do(func() { close(barrier.proceed) }); <-done }()
				select {
				case <-barrier.reached:
				case response := <-result: s.FailNow("completion ended before successful native verification", response.Error)
				case <-time.After(2*time.Minute): s.FailNow("completion did not reach its authenticated boundary")
				}
				path := filepath.Join(s.checkout, "calc.go")
				original, err := os.ReadFile(path)
				s.Require().NoError(err)
				s.Require().NoError(os.WriteFile(path, append(original, '\n'), 0o644))
				barrier.release.Do(func() { close(barrier.proceed) })
				response := <-result
				after, err := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(err)
				afterBody, err := json.Marshal(after)
				s.Require().NoError(err)
				s.T().Logf("%s checkout freshness: code=%d stage=%s->%s revision=%d->%d error=%s", completion, response.Code, before.Stage, after.Stage, before.Revision, after.Revision, response.Error)
				s.NotEqual(socket.CodeOK, response.Code, "changed checkout must refuse completion after genuine native verification")
				s.Equal(fmt.Sprintf("%x", sha256.Sum256(beforeBody)), fmt.Sprintf("%x", sha256.Sum256(afterBody)), "selected generation must remain entirely unchanged")
				entries, err = os.ReadDir(folder)
				s.Require().NoError(err)
				preserved := false
				for _, entry := range entries {
					if existing[entry.Name()] { continue }
					if request.Verb == socket.VerbProofMigrationAccept && entry.IsDir() && strings.HasPrefix(entry.Name(), "accept-") {
						body, readErr := os.ReadFile(filepath.Join(folder, entry.Name(), "result.json"))
						s.Require().NoError(readErr)
						var proof struct { Proof domain.RedBase; Error string }
						s.Require().NoError(json.Unmarshal(body, &proof))
						s.Equal(request.SHA, proof.Proof.TestsSHA)
						s.Empty(proof.Error, "the genuine native proof must succeed before the freshness refusal")
						_, readErr = os.Stat(filepath.Join(folder, entry.Name(), "audits.json"))
						s.Require().NoError(readErr)
						preserved = true
					}
					if request.Verb == socket.VerbProofMigrationReview && strings.HasPrefix(entry.Name(), "review-") {
						body, readErr := os.ReadFile(filepath.Join(folder, entry.Name()))
						s.Require().NoError(readErr)
						var archive struct { Review domain.NativeAudit; Body []byte }
						s.Require().NoError(json.Unmarshal(body, &archive))
						s.Equal(before.Audits[1].Child, archive.Review.Child)
						s.Contains(string(archive.Body), fmt.Sprintf("%s at %s", gateRepo, before.Gate.SHA))
						preserved = true
					}
				}
				s.True(preserved, "the completed native evidence must survive a refused or unfinished transition")
				s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, request.SHA), "later publication remains guarded; this test claims no publication bypass")
				s.Require().NoError(os.WriteFile(path, original, 0o644))
			}
			d := s.migrationCandidateAudits(&f)
			if completion == "acceptance" {
				barrier, handler := observe("acceptance-complete")
				refuseChangedCheckout(socket.Request{Verb: socket.VerbProofMigrationAccept, Key: string(gateKey), Repo: gateRepo, Generation: d.Generation, SHA: d.SHA, File: d.Proposal, QAAudit: d.QAAudit, ReviewerAudit: d.ReviewerAudit}, barrier, handler)
				return
			}
			var acceptanceBarrier *migrationFinalizationBarrier
			var acceptanceResult chan socket.Response
			if harness == "opencode" && completion == "" {
				barrier, handler := observe("head")
				acceptanceBarrier, acceptanceResult = barrier, make(chan socket.Response, 1)
				done := make(chan struct{})
				go func() {
					defer close(done)
					acceptanceResult <- handler(s.Ctx, socket.Request{Verb: socket.VerbProofMigrationAccept, Key: string(gateKey), Repo: gateRepo, Generation: d.Generation, SHA: d.SHA, File: d.Proposal, QAAudit: d.QAAudit, ReviewerAudit: d.ReviewerAudit})
				}()
				defer func() { barrier.release.Do(func() { close(barrier.proceed) }); <-done }()
				select {
				case <-barrier.reached:
				case response := <-acceptanceResult: s.FailNow("acceptance ended before its real native head completed", response.Error)
				case <-time.After(2*time.Minute): s.FailNow("acceptance did not reach its native finalization barrier")
				}
				f.proposal.Carryover[0].Rationale = fmt.Sprintf("%s; independently reconfirmed before the competing acceptance", f.proposal.Carryover[0].Rationale)
				d = s.migrationCandidateAudits(&f)
			}
			code, output = f.call("proof-migration-accept", string(gateKey), "--repo", gateRepo, "--generation", d.Generation, "--sha", d.SHA, "--proposal", d.Proposal, "--qa-audit", d.QAAudit, "--reviewer-audit", d.ReviewerAudit)
			current, currentErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(currentErr)
			s.Equal(f.predecessor, current.Predecessor)
			s.Equal(f.state.Binding, current.Binding)
			if code != cli.ExitOK {
				s.Equal("reserved", current.Stage)
				s.Empty(current.Proof.TestsSHA)
				s.Greater(current.Revision, reserved.Revision)
				s.Equal(candidate, s.git(s.checkout, "rev-parse", "HEAD"))
				for report := range current.Reports {
					if strings.HasSuffix(report, "baselines.json") {
						baselines, readErr := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "proof-migrations", gateRepo, reserved.ID, report))
						s.Require().NoError(readErr)
						s.T().Logf("%s native pinned-baseline attempts: %s", harness, baselines)
					}
				}
			}
			s.Require().Equal(cli.ExitOK, code, output)
			var accepted domain.ProofMigrationGeneration
			s.Require().NoError(json.Unmarshal([]byte(output), &accepted))
			if acceptanceBarrier != nil {
				acceptanceBarrier.release.Do(func() { close(acceptanceBarrier.proceed) })
				stale := <-acceptanceResult
				s.Require().NotEqual(socket.CodeOK, stale.Code, stale.Output)
				latest, readErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(readErr)
				s.Equal(accepted, latest)
				currentRun, readErr := s.runs.FindByKey(s.Ctx, gateKey)
				s.Require().NoError(readErr)
				_, staleRevision := repository.NewProofMigration(s.DB).Append(s.Ctx, repository.AppendProofMigrationData{
					Run: currentRun, Repo: gateRepo, Expected: accepted.Revision-1, Next: accepted, Now: s.Clock.Now(),
				})
				s.Require().ErrorContains(staleRevision, "revision changed")
				unchanged, readErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(readErr)
				s.Equal(accepted, unchanged)
				s.T().Logf("acceptance race: a genuine native positive won once; stale finalization refused %s; stale revision append preserved that selection", stale.Error)
			}
			s.Equal("accepted", accepted.Stage)
			s.Equal(candidate, accepted.Proof.TestsSHA)
			s.ElementsMatch([]string{"example.test/migration.TestAdd", "example.test/migration.TestAddNegative"}, accepted.Proof.TestIDs)
			s.Equal(f.predecessor, accepted.Predecessor)
			s.ElementsMatch([]string{"feature_test.go", "helper_test.go"}, strings.Fields(s.git(s.checkout, "ls-files", "*_test.go")))
			code, output = f.call("gate", string(gateKey), "--repo", gateRepo, "--sha", candidate)
			s.NotEqual(cli.ExitOK, code, output)
			s.Contains(output, "AC4")
			s.T().Logf("%s: smaller-view acceptance passed; the normal gate still refuses pending AC4", harness)

			advanced := s.commit("ordinary builder fulfills the pending integration", map[string]string{
				"calc.go": "package migration\nfunc Add(a, b int) int { return a+b }\nfunc Keep(x int) int { return x }\nfunc Ready(x int) bool { return x>0 }\n",
			})
			s.Require().NotEqual(candidate, advanced)
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, advanced))
			const pendingTests = `
func TestReady(t *testing.T) { if !Ready(2) { t.Fatal("positive readiness refused") }; if !Ready(4) { t.Fatal("lost later readiness assertion") } }
func TestReadyNegative(t *testing.T) { if Ready(-1) { t.Fatal("negative readiness accepted") }; if Ready(-4) { t.Fatal("lost later readiness refusal") } }
`
			f.proposal.SHA = s.commit("QA proves the actual pending integration", map[string]string{
				"feature_test.go": fmt.Sprintf("%s%s%s", migrationRetainedTests, migrationRedTests, pendingTests),
			})
			s.git(s.checkout, "merge-base", "--is-ancestor", candidate, f.proposal.SHA)
			s.git(s.checkout, "merge-base", "--is-ancestor", advanced, f.proposal.SHA)
			c.Criteria[3].Pending = ""
			c.Criteria[3].Tests = []engine.TestRef{
				{ID: "T5", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "feature_test.go", JUnitName: "example.test/migration.TestReady"},
				{ID: "T6", Level: engine.LevelUnit, Kind: engine.KindNegative, File: "feature_test.go", JUnitName: "example.test/migration.TestReadyNegative"},
			}
			f.proposal.Criteria, err = json.Marshal(c)
			s.Require().NoError(err)
			f.proposal.Ownership = json.RawMessage(`{"tests":[{"file":"feature_test.go","name":"TestAdd"},{"file":"feature_test.go","name":"TestAddNegative"},{"file":"feature_test.go","name":"TestReady"},{"file":"feature_test.go","name":"TestReadyNegative"}],"supplementary_files":["helper_test.go"],"supplementary_tests":[{"file":"feature_test.go","name":"TestKeep"},{"file":"feature_test.go","name":"TestKeepNegative"}]}`)
			for i := range f.proposal.Carryover {
				if f.proposal.Carryover[i].Original.Requirement != "pending" { continue }
				f.proposal.Carryover[i].Successors = []domain.CriterionTest{
					{ID: "T5", JUnitName: "example.test/migration.TestReady", File: "feature_test.go", OwnedTest: "TestReady", CriterionID: "AC4", HasInputs: true},
					{ID: "T6", JUnitName: "example.test/migration.TestReadyNegative", File: "feature_test.go", OwnedTest: "TestReadyNegative", CriterionID: "AC4", HasInputs: true},
				}
				f.proposal.Carryover[i].Rationale = "Real Ready implementation now accepts 2 and 4 and refuses -1 and -4; both oracles fail on the existing pinned implementation"
			}
			d = s.migrationCandidateAudits(&f)
			code, output = f.call("proof-migration-accept", string(gateKey), "--repo", gateRepo, "--generation", d.Generation, "--sha", d.SHA, "--proposal", d.Proposal, "--qa-audit", d.QAAudit, "--reviewer-audit", d.ReviewerAudit)
			s.Require().Equal(cli.ExitOK, code, output)
			var reproved domain.ProofMigrationGeneration
			s.Require().NoError(json.Unmarshal([]byte(output), &reproved))
			s.Equal("accepted", reproved.Stage)
			s.Equal(f.predecessor, reproved.Predecessor)
			s.Equal(f.proposal.SHA, reproved.Proof.TestsSHA)
			s.Contains([]string{f.state.Binding.Incoming, f.predecessor.BaseSHA}, reproved.Proof.BaseSHA)
			s.ElementsMatch([]string{"example.test/migration.TestAdd", "example.test/migration.TestAddNegative", "example.test/migration.TestReady", "example.test/migration.TestReadyNegative"}, reproved.Proof.TestIDs)
			s.Empty(reproved.Gate.SHA)
			s.Empty(reproved.Review.Report)
			s.Empty(reproved.Outcome)
			for name, hash := range accepted.Reports { s.Equal(hash, reproved.Reports[name]) }
			for _, claim := range accepted.Proof.CriteriaTests {
				if claim.Requirement == "pending" { continue }
				s.Contains(reproved.Proof.CriteriaTests, claim)
			}
			s.T().Logf("%s: ordinary descendant reproof satisfied pending AC4 on existing baseline %s", harness, reproved.Proof.BaseSHA)

			publicationSHA := f.proposal.SHA
			if harness == "opencode" && completion == "" {
				barrier, handler := observe("head-again")
				result := make(chan socket.Response, 1)
				done := make(chan struct{})
				go func() {
					defer close(done)
					result <- handler(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(gateKey), Repo: gateRepo, SHA: publicationSHA})
				}()
				defer func() { barrier.release.Do(func() { close(barrier.proceed) }); <-done }()
				select {
				case <-barrier.reached:
				case response := <-result: s.FailNow("gate ended before its real second native head completed", response.Error)
				case <-time.After(2*time.Minute): s.FailNow("gate did not reach its native finalization barrier")
				}
				failedHead := s.commit("ordinary source changes while a passing gate awaits finalization", map[string]string{
					"calc.go": "package migration\nfunc Add(a, b int) int { return a-b }\nfunc Keep(x int) int { return x }\nfunc Ready(x int) bool { return x>0 }\n",
				})
				code, output = f.call("gate", string(gateKey), "--repo", gateRepo, "--sha", failedHead)
				s.Require().NotEqual(cli.ExitOK, code, output)
				newerFailure, readErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(readErr)
				s.Equal("gated", newerFailure.Stage)
				s.Require().False(newerFailure.Gate.Passed())
				s.Equal(failedHead, newerFailure.Gate.SHA)
				barrier.release.Do(func() { close(barrier.proceed) })
				stale := <-result
				s.Require().NotEqual(socket.CodeOK, stale.Code, stale.Output)
				current, readErr := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
				s.Require().NoError(readErr)
				s.Equal(newerFailure, current)
				s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA))
				s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, failedHead))
				publicationSHA = s.commit("ordinary builder repairs the source with unchanged accepted tests", map[string]string{
					"calc.go": "package migration\nfunc Add(a, b int) int { return a+b+0 }\nfunc Keep(x int) int { return x }\nfunc Ready(x int) bool { return x>0 }\n",
				})
				s.NotEqual(reproved.Proof.TestsSHA, publicationSHA)
				s.T().Log("gate race: changed current HEAD refused stale success and preserved the newer failed gate; the real failure attempt remains archived")
			}
			code, output = f.call("gate", string(gateKey), "--repo", gateRepo, "--sha", publicationSHA)
			s.Require().Equal(cli.ExitOK, code, output)
			gated, err := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(err)
			s.Require().Equal("gated", gated.Stage)
			s.Require().True(gated.Gate.Passed(), "%+v", gated.Gate.Checks)
			s.Equal(publicationSHA, gated.Gate.SHA)
			s.NotEmpty(gated.Gate.Manual)
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA))
			s.Clock.Advance(time.Second)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "review", s.Clock.Now()))
			reviewBody := fmt.Sprintf("### Status\ndone\n\n### Verdict\nPASS\n%s at %s\nGeneration: `%s`.\n\n### Summary\nThe real pending integration and preserved private-state oracles pass.\n\n### Earlier findings\nThe earlier pending gate failure remains archived.\n\n### Blocking\nnone\n\n### Completion\nAC1: signed sum assertions remain.\nAC2: independent private possessions remain.\nAC3: original human checks remain visible.\nAC4: real integration has assertion-red proof on its original pinned baseline.\n\n### Follow-ups\nnone\n", gateRepo, publicationSHA, reserved.ID)
			tests.ContinueProofMigration(s.T(), f.native, tests.NativeMissionData{Role: 1, Report: filepath.Join(engine.RunFolder(s.base), "final-review.md"), Body: reviewBody, Final: fmt.Sprintf("done\nPASS\n%s at %s\nrun/final-review.md", gateRepo, publicationSHA), Start: s.Clock.Now()})
			if completion == "review" {
				barrier, handler := observe("review-complete")
				refuseChangedCheckout(socket.Request{Verb: socket.VerbProofMigrationReview, Key: string(gateKey), Repo: gateRepo, Generation: reserved.ID, SHA: publicationSHA, Review: "final-review.md", Verdict: "PASS"}, barrier, handler)
				return
			}
			code, output = f.call("proof-migration-review", string(gateKey), "--repo", gateRepo, "--generation", reserved.ID, "--review", "final-review.md", "--verdict", "PASS")
			s.Require().Equal(cli.ExitOK, code, output)
			var reviewed domain.ProofMigrationGeneration
			s.Require().NoError(json.Unmarshal([]byte(output), &reviewed))
			s.Equal("reviewed", reviewed.Stage)
			s.Equal("PASS", reviewed.Outcome)
			s.Equal(reproved.Audits[1].Child, reviewed.Review.Child)
			s.NotEqual(reproved.Audits[1].Invocation, reviewed.Review.Invocation)
			s.Require().NoError(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA))
			s.T().Logf("%s: exact-current-head gate, original-reviewer full review and publication revalidation passed at %s", harness, publicationSHA)
			folder := filepath.Join(engine.RunFolder(s.base), "proof-migrations", gateRepo, reserved.ID)
			var proofReport string
			for name := range reproved.Reports {
				if strings.HasSuffix(name, "result.json") { proofReport = filepath.Join(folder, name); break }
			}
			s.Require().NotEmpty(proofReport)
			for _, changed := range []struct { name string; path string }{
				{name: "source", path: filepath.Join(s.checkout, "calc.go")},
				{name: "helper", path: filepath.Join(s.checkout, "helper_test.go")},
				{name: "original criteria", path: filepath.Join(engine.RunFolder(s.base), "criteria.json")},
				{name: "original ownership", path: filepath.Join(engine.RunFolder(s.base), "qa-tests.json")},
				{name: "native carryover", path: reproved.Audits[0].Report},
				{name: "native review", path: reviewed.Review.Report},
				{name: "proof report", path: proofReport},
				{name: "predecessor snapshot", path: filepath.Join(folder, "predecessor.json")},
			} {
				body, readErr := os.ReadFile(changed.path)
				s.Require().NoError(readErr)
				info, statErr := os.Stat(changed.path)
				s.Require().NoError(statErr)
				s.Require().NoError(os.Chmod(changed.path, 0o600))
				s.Require().NoError(os.WriteFile(changed.path, append(body, '\n'), 0o600))
				s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA), changed.name)
				s.Require().NoError(os.WriteFile(changed.path, body, 0o600))
				s.Require().NoError(os.Chmod(changed.path, info.Mode().Perm()))
			}
			s.Require().NoError(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA))
			interrupted := filepath.Join(folder, "accept-interrupted")
			s.Require().NoError(os.Mkdir(interrupted, 0o700))
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA))
			s.Require().NoError(os.Remove(interrupted))
			s.Require().NoError(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, publicationSHA))
			previousSHA := publicationSHA
			f.proposal.SHA = s.commit("ordinary descendant regresses signed sums", map[string]string{
				"calc.go": "package migration\nfunc Add(a, b int) int { return a-b }\nfunc Keep(x int) int { return x }\nfunc Ready(x int) bool { return x>0 }\n",
			})
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, previousSHA))
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, f.proposal.SHA))
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			d = s.migrationCandidateAudits(&f)
			code, output = f.call("proof-migration-accept", string(gateKey), "--repo", gateRepo, "--generation", d.Generation, "--sha", d.SHA, "--proposal", d.Proposal, "--qa-audit", d.QAAudit, "--reviewer-audit", d.ReviewerAudit)
			s.Require().NotEqual(cli.ExitOK, code, output)
			s.Contains(output, "migration head")
			failed, err := repository.NewProofMigration(s.DB).Latest(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(err)
			s.Equal("accepted", failed.Stage)
			s.Equal(reproved.Proof, failed.Proof)
			s.Equal(f.predecessor, failed.Predecessor)
			s.Empty(failed.Gate.SHA)
			s.Empty(failed.Review.Report)
			s.Empty(failed.Outcome)
			for name, hash := range reviewed.Reports { s.Equal(hash, failed.Reports[name]) }
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, previousSHA))
			s.Require().Error(s.uc.RequireCurrentGate(s.Ctx, gateKey, gateRepo, f.proposal.SHA))
			repos, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(repos, 1)
			s.Equal(f.predecessor.BaseSHA, repos[0].RedBaseSHA)
			s.Equal(f.predecessor.TestsSHA, repos[0].RedTestsSHA)
			s.Equal(f.predecessor.TestIDs, repos[0].RedTestIDs)
			s.Equal(f.predecessor.QAFiles, repos[0].RedQAFiles)
			s.Equal(f.predecessor.CriteriaTests, repos[0].RedCriteriaTests)
			s.Equal(f.predecessor.ReProofs, repos[0].RedReProofs)
			s.T().Logf("%s: changed evidence, interrupted attempts and failed descendant reproof refuse stale publication while preserving original proof", harness)
}

func (s *GateTestSuite) fixtureSetup(change string) usecase.FixtureAcceptanceData {
	for _, name := range []string{"GOFLAGS", "PYTEST_ADDOPTS", "NODE_OPTIONS"} {
		if os.Getenv(name) != "" {
			s.T().Setenv(name, "")
		}
	}
	s.git(s.checkout, "checkout", "--quiet", "main")
	baseline := map[string]string{
		".stub/coverage.xml": "<coverage/>",
		".stub/diff-cover.json": `{"lines":0,"missing":0,"percent":0}`,
		".stub/mutation.json": `{"killed":0,"survived":0}`,
		"tests/fixture.json": `{"layout":"legacy"}`,
	}
	if change == "baseline fails" { baseline[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 fail\n" }
	s.mainSHA = s.commit("existing fixture tooling", baseline)
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "-B", "kim/acm-11", "main")
	c := engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "Maintain fixture representation without changing behavior", HasInputs: true, Tests: []engine.TestRef{
		{ID:"F1", Proof:"fixture", Level:engine.LevelUnit, Kind:engine.KindHappy, File:oldTestFile, JUnitName:"acme.core.TestOld"},
		{ID:"F2", Proof:"fixture", Level:engine.LevelUnit, Kind:engine.KindEdge, File:oldTestFile, JUnitName:"acme.core.TestOld2"},
	}}}}
	qa := engine.QATests{SupplementaryFiles: []string{oldTestFile, "tests/fixture.json"}}
	headFiles := map[string]string{oldTestFile:"acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n", "tests/fixture.json":`{"layout":"migrated"}`}
	switch change {
	case "removed test": headFiles[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\n"
	case "skipped test": headFiles[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 skip\n"
	case "renamed test": headFiles[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestDifferent pass\n"
	case "duplicate testcase": headFiles[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\nacme.core TestOld3 pass\n"
	case "skip marker": headFiles[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n t.Skip(\"later\")\n"
	case "head fails": headFiles[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 fail\n"
	case "product change": headFiles["src/core.txt"] = "changed product\n"
	case "claimed product": headFiles["src/core.txt"] = "changed product\n"; qa.SupplementaryFiles = append(qa.SupplementaryFiles, "src/core.txt")
	case "unowned helper": qa.SupplementaryFiles = qa.SupplementaryFiles[:1]
	case "protected red": qa.Files = []string{oldTestFile}; qa.SupplementaryFiles = []string{"tests/fixture.json"}
	case "per-test proof": qa.Tests = []engine.QATest{{File: oldTestFile, Name: "TestOld"}}; qa.SupplementaryFiles = []string{"tests/fixture.json"}
	case "per-test supplementary": qa.SupplementaryTests = []engine.QATest{{File: oldTestFile, Name: "TestOld"}}; qa.SupplementaryFiles = []string{"tests/fixture.json"}
	case "retained substitution": c.Criteria[0].Tests[0].Proof = "retained"
	case "pending": c.Criteria[0].Pending = "Required integration"
	}
	s.writeCriteria(c)
	qaBody, err := json.Marshal(qa)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), qaBody, 0o600))
	head := s.commit("QA migrates fixtures", headFiles)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	return usecase.FixtureAcceptanceData{Key:gateKey, Repo:gateRepo, SHA:head, Before:s.mainSHA, QAAudit:"qa-audit.json", ReviewerAudit:"reviewer-audit.json"}
}

func (s *GateTestSuite) nativeFixtureAudits(d usecase.FixtureAcceptanceData, harness, change string) tests.NativeAuditFixture {
	criteria, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	qa, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"))
	s.Require().NoError(err)
	binding := domain.FixtureBinding{Before:d.Before, After:d.SHA, CriteriaHash:fmt.Sprintf("%x", sha256.Sum256(criteria)), OwnershipHash:fmt.Sprintf("%x", sha256.Sum256(qa))}
	changed := strings.Fields(s.git(s.checkout, "diff", "--name-only", "--no-renames", d.Before, d.SHA))
	for _, path := range changed {
		before := s.git(s.checkout, "rev-parse", fmt.Sprintf("%s:%s", d.Before, path))
		after := s.git(s.checkout, "rev-parse", fmt.Sprintf("%s:%s", d.SHA, path))
		binding.Files = append(binding.Files, domain.FixtureFile{Path:path, BeforeBlob:before, AfterBlob:after})
	}
	var paths, bodies []string
	for i, name := range []string{d.QAAudit, d.ReviewerAudit} {
		audit := domain.FixtureAudit{Binding:binding, Verdict:"equivalent", Assertions:map[string]string{}, Expectations:map[string]string{}, AfterFormerFailures:map[string]string{}}
		for _, file := range binding.Files {
			audit.Assertions[file.Path] = "Compared each original behavior assertion with its migrated assertion at both pinned revisions."
			audit.Expectations[file.Path] = "All original happy and adversarial expected values remain identical."
			audit.AfterFormerFailures[file.Path] = "Compared the assertions after each former fixture failure; all still execute with the same expectations."
		}
		if i == 1 {
			switch change {
			case "stale audit": audit.Binding.After = d.Before
			case "missing assertions": audit.Assertions = nil
			case "missing expectations": audit.Expectations = nil
			case "missing later assertions": audit.AfterFormerFailures = nil
			case "negative audit": audit.Verdict = "not equivalent"
			}
		}
		body, err := json.Marshal(audit)
		s.Require().NoError(err)
		path := filepath.Join(engine.RunFolder(s.base), name)
		s.Require().NoError(os.WriteFile(path, body, 0o600))
		paths = append(paths, path)
		bodies = append(bodies, string(body))
	}
	fx := tests.NewNativeAuditFixture(s.T(), tests.NativeAuditFixtureData{Base:s.base, Reports:paths, Bodies:bodies, Harness:harness})
	if harness != "opencode" { s.Require().NoError(s.runs.SetAgentSession(s.Ctx, gateKey, fx.Run.AgentSession, s.Clock.Now())) }
	s.uc = usecase.NewGate(usecase.GateData{Registry:s.registry, Runs:s.runs, Verdicts:s.verdicts, Checker:gate.New(gate.Data{Detect:s.stub.Detect, Timeout:gateTimeout}), Now:s.Clock.Now, Audits:fx.Activity.VerifyAudits, Review:fx.Activity.VerifyReview, Fixtures:repository.NewFixture(s.DB), FixtureGit:git.New()})
	return fx
}

func (s *GateTestSuite) TestFixtureAcceptanceUsesTwoNativeAuditorsAndKeepsTheWholeGate() {
	for _, harness := range []string{"opencode", "claude", "claude-background"} {
		s.proofScenarioParallel(harness, func(s *GateTestSuite) {
			d := s.fixtureSetup("")
			s.nativeFixtureAudits(d, harness, "")
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, d.SHA)
			s.Require().ErrorIs(err, gate.ErrRefused)
			response := socket.NewFixtureHandler(s.uc)(s.Ctx, socket.Request{Key:string(d.Key), Repo:d.Repo, SHA:d.SHA, Before:d.Before, QAAudit:d.QAAudit, ReviewerAudit:d.ReviewerAudit})
			s.Require().Equal(socket.CodeOK, response.Code, response.Error)
			s.Contains(response.Output, "fixture-migration acceptance checkpoint")
			s.Contains(response.Output, "no assertion-red proof")
			s.Equal([]string{"fixture-baseline", "fixture-head"}, s.stub.TestOuts())
			repos, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(repos, 1)
			s.Empty(repos[0].RedTestIDs)
			checkpoint := repos[0].RedCriteriaTests[len(repos[0].RedCriteriaTests)-1].Fixture
			s.Require().NotNil(checkpoint)
			s.Equal(map[string]int{"acme.core.TestOld":1, "acme.core.TestOld2":1, "acme.core.TestOld3":1}, checkpoint.Cases)
			s.Len(checkpoint.Audits, 2)
			s.Len(checkpoint.Reports, 2)
			s.Len(checkpoint.Receipt, 64)
			verdict := s.runGate(d.SHA)
			s.True(verdict.Passed(), "%+v", verdict.Checks)
			s.Contains(checkOf(verdict, gate.CheckRedGreen).Detail, "fixture-migration acceptance")
			s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckTestCount).Status)
			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, d.SHA)
			s.ErrorIs(err, gate.ErrRefused)
			_, err = s.uc.AcceptFixture(s.Ctx, d)
			s.ErrorIs(err, gate.ErrRefused)
		})
	}
}

func (s *GateTestSuite) TestFixtureAcceptanceRefusesEveryTrustBoundaryChange() {
	for _, change := range []string{"missing baseline", "wrong baseline", "dirty tree", "product change", "claimed product", "unowned helper", "protected red", "per-test proof", "per-test supplementary", "retained substitution", "pending", "removed test", "renamed test", "duplicate testcase", "skipped test", "skip marker", "head fails", "baseline fails", "missing audit", "caller roles only", "stale audit", "missing assertions", "missing expectations", "missing later assertions", "negative audit", "custom command", "inherited filter", "old proof"} {
		scenario := s.proofScenarioParallel
		if change == "inherited filter" {
			scenario = s.proofScenario
		}
		scenario(change, func(s *GateTestSuite) {
			d := s.fixtureSetup(change)
			s.nativeFixtureAudits(d, "opencode", change)
			switch change {
			case "missing baseline": d.Before = ""
			case "wrong baseline": d.Before = d.SHA
			case "dirty tree": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "scratch.txt"), []byte("dirty"), 0o600))
			case "missing audit": s.Require().NoError(os.Remove(filepath.Join(engine.RunFolder(s.base), d.ReviewerAudit)))
			case "caller roles only": s.uc = s.newGate(gateTimeout)
			case "custom command": s.registry.Projects[0].Repos[0].ProfileOverrides = map[string]string{"test":"selected tests"}; s.nativeFixtureAudits(d, "opencode", "")
			case "inherited filter": s.T().Setenv("GOFLAGS", "-run=SelectedOnly")
			case "old proof": s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, domain.RedBase{Repo:gateRepo, BaseSHA:d.Before, TestsSHA:d.SHA, TestIDs:[]string{"acme.core.TestOld"}}, s.Clock.Now()))
			}
			before, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			_, err = s.uc.AcceptFixture(s.Ctx, d)
			s.Require().Error(err)
			after, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(before, after)
		})
	}
}

func (s *GateTestSuite) TestFixtureCheckpointRefusesPostAcceptanceChanges() {
	for _, change := range []string{"head", "criteria", "ownership", "report", "native completion", "native revision", "suite evidence", "proof identity"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d := s.fixtureSetup("")
			fx := s.nativeFixtureAudits(d, "opencode", "")
			proof, err := s.uc.AcceptFixture(s.Ctx, d)
			s.Require().NoError(err)
			switch change {
			case "head": d.SHA = s.commit("later QA edit", map[string]string{"tests/fixture.json":`{"layout":"later"}`})
			case "criteria": s.writeCriteria(engine.Criteria{Criteria:[]engine.Criterion{{ID:"different", Text:"changed", Manual:"look"}}})
			case "ownership": s.writeQATests(oldTestFile)
			case "report": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), d.QAAudit), []byte("altered"), 0o600))
			case "native completion": _, err = fx.DB.Exec(`update session_message set data=json_set(data,'$.time.completed',null) where id='final-1'`); s.Require().NoError(err)
			case "native revision": _, err = fx.DB.Exec(`update session_message set data=json_set(data,'$.time.completed',29) where id='final-1'`); s.Require().NoError(err)
			case "suite evidence": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "red", gateRepo, "fixture-baseline", "junit.xml"), []byte("<testsuite/>"), 0o600))
			case "proof identity": proof.CriteriaTests[len(proof.CriteriaTests)-1].Fixture.Cases["acme.core.TestOld3"] = 2; s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, proof, s.Clock.Now()))
			}
			verdict, err := s.uc.Run(s.Ctx, gateKey, gateRepo, d.SHA)
			s.True(err != nil || !verdict.Passed())
		})
	}
}

type fixtureAcceptanceLane struct { entries int }

func (l *fixtureAcceptanceLane) Enter(context.Context, domain.IssueKey) (func(), error) {
	l.entries++
	return func() {}, nil
}

func (s *GateTestSuite) qaDirectoryFixture(change string) (usecase.FixtureAcceptanceData, map[string]string) {
	for _, name := range []string{"GOFLAGS", "PYTEST_ADDOPTS", "NODE_OPTIONS"} {
		if os.Getenv(name) != "" {
			s.T().Setenv(name, "")
		}
	}
	const testFile = "web/tests/layout_test.stub"
	helpers := []string{"web/src/qa/first/fake-client.ts", "web/src/qa/second/actions.ts", "web/src/qa/third/runtime.ts"}
	if change != "" && change != "absent before" { helpers[0] = change }
	baseline := map[string]string{
		"web/go.mod":"module example.test/ui\n",
		"web/.stub/coverage.xml":"<coverage/>",
		"web/.stub/diff-cover.json":`{"lines":0,"missing":0,"percent":0}`,
		"web/.stub/mutation.json":`{"killed":0,"survived":0}`,
		testFile:"example.ui TestHappy pass\nexample.ui TestEdge pass\nexample.ui TestStable pass\n",
	}
	headFiles := map[string]string{testFile:fmt.Sprintf("%s\n", baseline[testFile])}
	for _, path := range helpers {
		baseline[path] = "export const fixture = { legacy: true };\n"
		headFiles[path] = "export const fixture = { representation: 'migrated' };\n"
	}
	if change == "absent before" { delete(baseline, helpers[0]) }
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.mainSHA = s.commit("existing UI tests and QA helpers", baseline)
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "-b", "fixture-maintenance", "main")
	s.writeCriteria(engine.Criteria{Criteria:[]engine.Criterion{{ID:"AC1", Text:"Migrate existing observation fixtures without changing assertions", HasInputs:true, Tests:[]engine.TestRef{
		{ID:"F1", Proof:"fixture", Level:engine.LevelUnit, Kind:engine.KindHappy, File:testFile, JUnitName:"example.ui.TestHappy"},
		{ID:"F2", Proof:"fixture", Level:engine.LevelUnit, Kind:engine.KindEdge, File:testFile, JUnitName:"example.ui.TestEdge"},
	}}}})
	owned := append([]string{testFile}, helpers...)
	body, err := json.Marshal(engine.QATests{SupplementaryFiles:owned})
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"), body, 0o600))
	return usecase.FixtureAcceptanceData{Key:gateKey, Repo:gateRepo, Before:s.mainSHA, QAAudit:"qa-audit.json", ReviewerAudit:"reviewer-audit.json"}, headFiles
}

func (s *GateTestSuite) TestFixtureAcceptanceMigratesExistingSourceQADirectoriesFromPlanning() {
	for _, harness := range []string{"opencode", "claude-background"} {
		s.proofScenarioParallel(harness, func(s *GateTestSuite) {
			d, files := s.qaDirectoryFixture("")
			run, err := s.runs.FindByKey(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Equal(domain.Phase("planning"), run.Phase)
			proofs, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Empty(proofs)
			s.registry.Linear.Statuses = map[string]string{"planning":"Planning", "qa":"QA", "review":"Review"}
			tracker := tests.NewFakeLinear(s.T())
			tracker.On("IssueByKey", func(map[string]any) tests.LinearReply { return tests.LinearReply{Data:map[string]any{"issue":map[string]any{"id":"issue", "identifier":string(gateKey), "state":map[string]any{"name":"Planning"}}}} })
			tracker.On("TeamByKey", func(map[string]any) tests.LinearReply { return tests.LinearReply{Data:map[string]any{"teams":map[string]any{"nodes":[]map[string]any{{"id":"team", "key":"ACM", "name":"Generic"}}}}} })
			tracker.On("WorkflowStates", func(map[string]any) tests.LinearReply { return tests.LinearReply{Data:map[string]any{"workflowStates":map[string]any{"nodes":[]map[string]any{{"id":"qa-state", "name":"QA"}}, "pageInfo":map[string]any{"hasNextPage":false}}}} })
			tracker.On("SetState", func(map[string]any) tests.LinearReply { return tests.LinearReply{Data:map[string]any{"issueUpdate":map[string]any{"success":true}}} })
			lock := usecase.NewAsk(usecase.AskData{})
			status := usecase.NewStatus(usecase.StatusData{Registry:s.registry, Runs:s.runs, Asks:repository.NewAsk(s.DB), Guard:lock, Linear:linear.NewClient(tracker.URL(), "unused", nil), Now:s.Clock.Now})
			lane := &fixtureAcceptanceLane{}
			steps := socket.NewSteps()
			mux := socket.NewMux()
			mux.Register(socket.VerbStatus, socket.PauseGuard(s.runs, lock, s.Clock.Now, socket.QALane(lane, steps, s.runs, lock, s.Clock.Now, socket.NewStatusHandler(status))))
			mux.Register(socket.VerbFixtureAccept, socket.PauseGuard(s.runs, lock, s.Clock.Now, socket.QALane(lane, steps, s.runs, lock, s.Clock.Now, func(ctx context.Context, req socket.Request) socket.Response { return socket.NewFixtureHandler(s.uc)(ctx, req) })))
			mux.Register(socket.VerbGate, socket.PauseGuard(s.runs, lock, s.Clock.Now, socket.QALane(lane, steps, s.runs, lock, s.Clock.Now, func(ctx context.Context, req socket.Request) socket.Response { return socket.NewGateHandler(s.uc)(ctx, req) })))
			socketDir, err := os.MkdirTemp("", "fx-")
			s.Require().NoError(err)
			defer func() { s.Require().NoError(os.RemoveAll(socketDir)) }()
			path := filepath.Join(socketDir, socket.FileName)
			server, err := socket.NewServer(path, mux)
			s.Require().NoError(err)
			ctx, cancel := context.WithCancel(s.Ctx)
			done := make(chan error, 1)
			go func() { done <- server.Serve(ctx) }()
			defer func() { cancel(); s.Require().NoError(<-done) }()
			call := func(args ...string) (int, string, string) {
				var out, errOut bytes.Buffer
				code := cli.Run(args, cli.Env{Getenv:func(name string) string { if name == "AUTOPILOT_SOCKET" { return path }; return "" }, Getwd:func() (string,error) { return s.base,nil }}, &out, &errOut)
				return code, out.String(), errOut.String()
			}
			code, _, errOut := call("status", string(gateKey), "qa")
			s.Require().Equal(0, code, errOut)
			run, err = s.runs.FindByKey(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(domain.Phase("qa"), run.Phase)
			s.Equal(domain.Phase("planning"), run.PreviousPhase)
			s.Equal("SetState", tracker.Requests()[len(tracker.Requests())-1].Operation)
			for file, content := range files {
				s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, file), []byte(content), 0o600))
			}
			qa, err := engine.LoadQATestManifest(s.base)
			s.Require().NoError(err)
			problems, err := engine.CheckWork(s.Ctx, engine.WorkData{Repo:s.checkout, Base:s.base, SHA:d.Before, Role:engine.RoleQA, Zones:qa.SupplementaryFiles})
			s.Require().NoError(err)
			s.Require().Empty(problems)
			d.SHA = s.commit("QA fixture maintenance", nil)
			s.Equal(fmt.Sprintf("%s %s", d.SHA, d.Before), s.git(s.checkout, "rev-list", "--parents", "-n", "1", d.SHA))
			s.nativeFixtureAudits(d, harness, "")
			proofs, err = s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Empty(proofs)
			code, out, errOut := call("fixture-accept", string(gateKey), "--repo", gateRepo, "--sha", d.SHA, "--before", d.Before, "--qa-audit", d.QAAudit, "--reviewer-audit", d.ReviewerAudit)
			s.Require().Equal(0, code, errOut)
			s.Contains(out, "fixture-migration acceptance checkpoint")
			code, out, errOut = call("gate", string(gateKey), "--repo", gateRepo, "--sha", d.SHA)
			s.Require().Equal(0, code, errOut)
			s.Contains(out, fmt.Sprintf("gate PASS for %s at %s", gateRepo, d.SHA))
			s.Equal(3, lane.entries)
			s.Empty(steps.Running())
			proofs, err = s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(proofs, 1)
			s.Len(proofs[0].RedQAFiles, 4)
			s.Empty(proofs[0].RedTestIDs)
		})
	}
}

func (s *GateTestSuite) TestFixtureQADirectorySupportKeepsProductConfigAndExistingFileGuards() {
	for _, change := range []string{"web/src/components/runtime.ts", "web/src/qa-tools/runtime.ts", "web/qa/runtime.ts", "web/src/qa/first/package.json", "web/src/qa/first/vite.config.ts", "absent before"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d, files := s.qaDirectoryFixture(change)
			d.SHA = s.commit("attempted fixture maintenance", files)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			response := socket.NewFixtureHandler(s.uc)(s.Ctx, socket.Request{Key:string(gateKey), Repo:gateRepo, SHA:d.SHA, Before:d.Before, QAAudit:d.QAAudit, ReviewerAudit:d.ReviewerAudit})
			s.Equal(socket.CodeError, response.Code)
			if change == "absent before" { s.Contains(response.Error, "both revisions") } else { s.Contains(response.Error, "non-QA or protected configuration path") }
			proofs, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Empty(proofs)
		})
	}
}

type fixtureFullReviewData struct {
	Native tests.NativeAuditFixture
	SHA string
	Verdict string
	Report string
	Background bool
}

type fixturePublicationGit struct { head string; merges int }

func (f *fixturePublicationGit) View(context.Context, string) (gh.PullRequest, error) {
	return gh.PullRequest{State:"OPEN", HeadRefOID:f.head, CreatedAt:tests.StartTime}, nil
}

func (f *fixturePublicationGit) MergeMethod(context.Context, gh.PRRef) (string, error) { return "squash", nil }

func (f *fixturePublicationGit) Merge(_ context.Context, _, _, head string) error {
	if head == "" || head != f.head { return fmt.Errorf("publication head differs from the authorized commit") }
	f.merges++
	return nil
}

func (s *GateTestSuite) fixtureFullReview(d fixtureFullReviewData) {
	blocking, summary := "none", "No P0 or P1 findings remain."
	if d.Verdict == "FAIL" { blocking, summary = fmt.Sprintf("B1 P1 %s:1: the migration loses an independent oracle; route qa-verify", oldTestFile), "One P1 fixture assertion defect blocks readiness." }
	body := fmt.Sprintf("### Status\ndone\n\n### Verdict\n%s\n%s at %s\n\n### Summary\n%s\n\n### Earlier findings\nfirst review\n\n### Blocking\n%s\n\n### Completion\nAC1: behavior assertions require the independent oracle.\n\n### Follow-ups\nnone\n", d.Verdict, gateRepo, d.SHA, summary, blocking)
	d.Native.Continue(s.T(), tests.NativeMissionData{Role:1, Report:filepath.Join(engine.RunFolder(s.base), d.Report), Body:body, Final:fmt.Sprintf("done\n%s\n%s at %s\nrun/%s", d.Verdict, gateRepo, d.SHA, d.Report), Start:s.Clock.Now(), Background:d.Background})
	s.Clock.Advance(time.Second)
}

func (s *GateTestSuite) rejectedFixture(harness string) (usecase.FixtureAcceptanceData, tests.NativeAuditFixture, domain.FixtureCheckpoint) {
	d := s.fixtureSetup("")
	fx := s.nativeFixtureAudits(d, harness, "")
	proof, err := s.uc.AcceptFixture(s.Ctx, d)
	s.Require().NoError(err)
	checkpoint, ok := proof.FixtureCheckpoint()
	s.Require().True(ok)
	verdict, err := s.uc.Run(s.Ctx, gateKey, gateRepo, d.SHA)
	s.Require().NoError(err)
	s.Require().True(verdict.Passed(), "%+v", verdict.Checks)
	s.Clock.Advance(time.Second)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "review", s.Clock.Now()))
	s.fixtureFullReview(fixtureFullReviewData{Native:fx, SHA:d.SHA, Verdict:"FAIL", Report:"reviewer-rejected.md", Background:harness == "claude-background"})
	return d, fx, checkpoint
}

func (s *GateTestSuite) replacementFixtureAudits(d usecase.FixtureAcceptanceData, fx tests.NativeAuditFixture) {
	criteria, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"))
	s.Require().NoError(err)
	qa, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "qa-tests.json"))
	s.Require().NoError(err)
	binding := domain.FixtureBinding{Generation:d.Generation, Before:d.Before, After:d.SHA, CriteriaHash:fmt.Sprintf("%x", sha256.Sum256(criteria)), OwnershipHash:fmt.Sprintf("%x", sha256.Sum256(qa))}
	for _, path := range strings.Fields(s.git(s.checkout, "diff", "--name-only", "--no-renames", d.Before, d.SHA)) {
		binding.Files = append(binding.Files, domain.FixtureFile{Path:path, BeforeBlob:s.git(s.checkout, "rev-parse", fmt.Sprintf("%s:%s", d.Before, path)), AfterBlob:s.git(s.checkout, "rev-parse", fmt.Sprintf("%s:%s", d.SHA, path))})
	}
	for i, name := range []string{d.QAAudit, d.ReviewerAudit} {
		audit := domain.FixtureAudit{Binding:binding, Verdict:"equivalent", Assertions:map[string]string{}, Expectations:map[string]string{}, AfterFormerFailures:map[string]string{}}
		for _, file := range binding.Files {
			audit.Assertions[file.Path] = "Every original assertion remains independent of the observed representation."
			audit.Expectations[file.Path] = "Original happy and edge expectations remain unchanged."
			audit.AfterFormerFailures[file.Path] = "All assertions after each former fixture failure execute independently."
		}
		body, err := json.Marshal(audit)
		s.Require().NoError(err)
		fx.Continue(s.T(), tests.NativeMissionData{Role:i, Report:filepath.Join(engine.RunFolder(s.base), name), Body:string(body), Final:fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256(body)), Start:s.Clock.Now()})
		s.Clock.Advance(time.Second)
	}
}

func (s *GateTestSuite) TestFixtureReplacementCLIArchivesRejectedHistoryAndRequiresFreshGateAndReview() {
	for _, harness := range []string{"opencode", "claude", "claude-background"} {
		s.proofScenarioParallel(harness, func(s *GateTestSuite) {
			d, fx, predecessor := s.rejectedFixture(harness)
			originalArchive, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "fixture-acceptance", gateRepo, fmt.Sprintf("%s.json", predecessor.Receipt)))
			s.Require().NoError(err)
			mux := socket.NewMux()
			for _, verb := range []string{socket.VerbFixtureReplace, socket.VerbFixturePrepare, socket.VerbFixtureReview} { mux.Register(verb, socket.NewFixtureGenerationHandler(s.uc)) }
			mux.Register(socket.VerbFixtureAccept, socket.NewFixtureHandler(s.uc))
			mux.Register(socket.VerbGate, socket.NewGateHandler(s.uc))
			dir, err := os.MkdirTemp("", "fg-")
			s.Require().NoError(err)
			defer func() { s.Require().NoError(os.RemoveAll(dir)) }()
			path := filepath.Join(dir, socket.FileName)
			server, err := socket.NewServer(path, mux)
			s.Require().NoError(err)
			ctx, cancel := context.WithCancel(s.Ctx)
			done := make(chan error, 1)
			go func() { done <- server.Serve(ctx) }()
			defer func() { cancel(); s.Require().NoError(<-done) }()
			call := func(args ...string) string {
				var out, errOut bytes.Buffer
				code := cli.Run(args, cli.Env{Getenv:func(name string) string { if name == "AUTOPILOT_SOCKET" { return path }; return "" }, Getwd:func() (string, error) { return s.base, nil }}, &out, &errOut)
				s.Require().Equal(0, code, errOut.String())
				return out.String()
			}
			out := call("fixture-replace", string(gateKey), "--repo", gateRepo, "--receipt", predecessor.Receipt, "--review", "reviewer-rejected.md")
			store := repository.NewFixture(s.DB)
			generation, err := store.Latest(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(err)
			s.Contains(out, generation.ID)
			s.Equal("reserved", generation.Stage)
			s.Equal(d.SHA, s.git(s.checkout, "rev-parse", "HEAD"))
			_, err = store.Branch(s.Ctx, gateKey, gateRepo)
			s.Error(err)
			_, err = s.uc.Run(s.Ctx, gateKey, gateRepo, d.SHA)
			s.ErrorIs(err, gate.ErrRefused)
			_, err = s.uc.AcceptFixture(s.Ctx, d)
			s.ErrorIs(err, gate.ErrRefused)
			s.Contains(call("fixture-prepare", string(gateKey), "--repo", gateRepo, "--generation", generation.ID), "prepared")
			branch, err := store.Branch(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(err)
			s.Equal(generation.Branch, branch)
			s.Equal(generation.Before, s.git(s.checkout, "rev-parse", "HEAD"))
			s.Equal(d.SHA, s.git(s.checkout, "rev-parse", generation.RejectedBranch))
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			d.Generation, d.Before = generation.ID, generation.Before
			d.SHA = s.commit("QA corrects the rejected fixture migration", map[string]string{oldTestFile:"acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n\n", "tests/fixture.json":`{"layout":"corrected"}`})
			d.QAAudit, d.ReviewerAudit = "qa-generation.json", "reviewer-generation.json"
			s.replacementFixtureAudits(d, fx)
			out = call("fixture-accept", string(gateKey), "--repo", gateRepo, "--sha", d.SHA, "--before", d.Before, "--generation", d.Generation, "--qa-audit", d.QAAudit, "--reviewer-audit", d.ReviewerAudit)
			s.Contains(out, "service receipt")
			generation, err = store.Latest(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(err)
			checkpoint, ok := generation.Proof.FixtureCheckpoint()
			s.Require().True(ok)
			s.NotEqual(predecessor.Receipt, checkpoint.Receipt)
			s.Equal(predecessor.Receipt, checkpoint.Predecessor)
			s.Equal(generation.ID, checkpoint.Generation)
			s.Equal(predecessor.Cases, checkpoint.Cases)
			s.ErrorIs(s.uc.RequireFixture(s.Ctx, gateKey, gateRepo, d.SHA), gate.ErrRefused)
			publication := &fixturePublicationGit{head:d.SHA}
			poster := slackpost.NewPoster(tests.NewFakeSlack(s.T()).API())
			open := usecase.NewPROpen(usecase.PROpenData{Registry:s.registry, Runs:s.runs, Verdicts:s.verdicts, GH:publication, Slack:poster, Guard:usecase.NewAsk(usecase.AskData{}), FixtureCheck:s.uc.RequireFixture, Now:s.Clock.Now})
			const pr = "https://github.com/acme/acme-api/pull/7"
			s.Error(open.Open(s.Ctx, gateKey, pr))
			s.Contains(call("gate", string(gateKey), "--repo", gateRepo, "--sha", d.SHA), fmt.Sprintf("gate PASS for %s at %s", gateRepo, d.SHA))
			s.ErrorIs(s.uc.RequireFixture(s.Ctx, gateKey, gateRepo, d.SHA), gate.ErrRefused)
			s.Error(open.Open(s.Ctx, gateKey, pr))
			s.Clock.Advance(time.Second)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "review", s.Clock.Now()))
			s.fixtureFullReview(fixtureFullReviewData{Native:fx, SHA:d.SHA, Verdict:"PASS", Report:"reviewer-passed.md", Background:harness == "claude-background"})
			s.Contains(call("fixture-review", string(gateKey), "--repo", gateRepo, "--generation", d.Generation, "--review", "reviewer-passed.md", "--verdict", "PASS"), "full-review verdict PASS")
			s.Require().NoError(s.uc.RequireFixture(s.Ctx, gateKey, gateRepo, d.SHA))
			s.ErrorIs(s.uc.RequireFixture(s.Ctx, gateKey, gateRepo, predecessor.Binding.After), gate.ErrRefused)
			reopened, err := repository.Open(s.Ctx, s.DBPath)
			s.Require().NoError(err)
			recovered, err := repository.NewRun(reopened).Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(d.SHA, recovered[0].RedTestsSHA)
			s.Equal(d.Generation, recovered[0].Fixture.ID)
			s.Equal("reviewed", recovered[0].Fixture.Stage)
			s.Require().NoError(reopened.Close())
			s.Require().NoError(open.Open(s.Ctx, gateKey, pr))
			merger := usecase.NewPRMerge(usecase.PRMergeData{GH:publication, Runs:s.runs, Verdicts:s.verdicts, Slack:poster, FixtureCheck:s.uc.RequireFixture, Now:s.Clock.Now})
			s.Require().NoError(merger.Request(s.Ctx, gateKey, gateRepo, d.SHA))
			s.Equal(1, publication.merges)
			publication.head = predecessor.Binding.After
			s.Error(open.Open(s.Ctx, gateKey, pr))
			s.Error(merger.Request(s.Ctx, gateKey, gateRepo, d.SHA))
			s.Equal(1, publication.merges)
			var stored string
			s.Require().NoError(s.DB.QueryRow(`SELECT red_tests_sha FROM run_repo WHERE issue_key = ? AND repo = ?`, gateKey, gateRepo).Scan(&stored))
			s.Equal(predecessor.Binding.After, stored)
			preserved, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "fixture-acceptance", gateRepo, fmt.Sprintf("%s.json", predecessor.Receipt)))
			s.Require().NoError(err)
			s.Equal(originalArchive, preserved)
			s.Equal(5, s.CountRows("fixture_generation"))
			_, err = s.DB.Exec(`UPDATE fixture_generation SET state = '{}'`)
			s.Error(err)
			_, err = s.DB.Exec(`DELETE FROM fixture_generation`)
			s.Error(err)
			s.Error(s.runs.Reopen(s.Ctx, gateKey, "planning", s.Clock.Now()))
			publication.head = d.SHA
			s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "red", gateRepo, "generations", d.Generation, "fixture-head", "junit.xml"), []byte("changed accepted evidence"), 0o600))
			s.Error(merger.Request(s.Ctx, gateKey, gateRepo, d.SHA))
			s.Equal(1, publication.merges)
		})
	}
}

func (s *GateTestSuite) TestFixtureReplacementRefusesInvalidPredecessorsAndRejections() {
	for _, change := range []string{"stale receipt", "equivalence report", "changed review", "unfinished reviewer", "wrong coordinator", "missing acceptance archive", "changed suite", "dirty tree", "product route", "unpassed gate", "ordinary proof", "paused run"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d, fx, checkpoint := s.rejectedFixture("opencode")
			req := usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:checkpoint.Receipt, Review:"reviewer-rejected.md"}
			switch change {
			case "stale receipt": req.Receipt = strings.Repeat("a", 64)
			case "equivalence report": req.Review = d.ReviewerAudit
			case "changed review": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), req.Review), []byte("copied rejection"), 0o600))
			case "unfinished reviewer": _, err := fx.DB.Exec(`UPDATE session_part SET data=json_set(data,'$.state.status','running') WHERE call_id LIKE 'continuation-1-%'`); s.Require().NoError(err)
			case "wrong coordinator": s.Require().NoError(s.runs.SetAgentSession(s.Ctx, gateKey, "other", s.Clock.Now()))
			case "missing acceptance archive": s.Require().NoError(os.Remove(filepath.Join(engine.RunFolder(s.base), "fixture-acceptance", gateRepo, fmt.Sprintf("%s.json", checkpoint.Receipt))))
			case "changed suite": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "red", gateRepo, "fixture-baseline", "junit.xml"), []byte("changed evidence"), 0o600))
			case "dirty tree": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "uncommitted.txt"), []byte("unfinished QA"), 0o600))
			case "product route":
				body, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), req.Review)); s.Require().NoError(err)
				body = []byte(strings.ReplaceAll(string(body), "route qa-verify", "route implement"))
				fx.Continue(s.T(), tests.NativeMissionData{Role:1, Report:filepath.Join(engine.RunFolder(s.base), req.Review), Body:string(body), Final:fmt.Sprintf("FAIL\n%s at %s\nrun/%s", gateRepo, d.SHA, req.Review), Start:s.Clock.Now()})
			case "unpassed gate": s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{IssueKey:gateKey, Repo:gateRepo, SHA:d.SHA, Checks:[]domain.CheckResult{{Name:"tests", Status:domain.CheckFail}}}, s.Clock.Now()))
			case "ordinary proof": s.Require().NoError(s.runs.SetRedBase(s.Ctx, gateKey, domain.RedBase{Repo:gateRepo, BaseSHA:d.Before, TestsSHA:d.SHA, TestIDs:[]string{"original.assertion"}}, s.Clock.Now()))
			case "paused run": s.Require().NoError(s.runs.SetPause(s.Ctx, gateKey, domain.PauseStep, nil, s.Clock.Now()))
			}
			_, err := s.uc.ReplaceFixture(s.Ctx, req)
			s.Require().Error(err)
			s.Zero(s.CountRows("fixture_generation"))
			s.Equal(d.SHA, s.git(s.checkout, "rev-parse", "HEAD"))
		})
	}
}

func (s *GateTestSuite) TestFixtureReplacementReservationHasOneSuccessorAcrossConcurrentServiceInstances() {
	d, fx, checkpoint := s.rejectedFixture("opencode")
	req := usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:checkpoint.Receipt, Review:"reviewer-rejected.md"}
	other := usecase.NewGate(usecase.GateData{Registry:s.registry, Runs:s.runs, Verdicts:s.verdicts, Checker:gate.New(gate.Data{Detect:s.stub.Detect, Timeout:gateTimeout}), Now:s.Clock.Now, Audits:fx.Activity.VerifyAudits, Review:fx.Activity.VerifyReview, Fixtures:repository.NewFixture(s.DB), FixtureGit:git.New()})
	results := make(chan error, 2)
	for _, worker := range []*usecase.Gate{s.uc, other} {
		go func(g *usecase.Gate) { _, err := g.ReplaceFixture(s.Ctx, req); results <- err }(worker)
	}
	successes := 0
	for range 2 { if <-results == nil { successes++ } }
	s.Equal(1, successes)
	s.Equal(1, s.CountRows("fixture_generation"))
	s.Equal(d.SHA, s.git(s.checkout, "rev-parse", "HEAD"))
	_, err := s.uc.ReplaceFixture(s.Ctx, req)
	s.Error(err)
}

func (s *GateTestSuite) TestFixtureReplacementPreparationRecoversAfterBranchCreationWithoutRewritingHistory() {
	d, _, checkpoint := s.rejectedFixture("opencode")
	generation, err := s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:checkpoint.Receipt, Review:"reviewer-rejected.md"})
	s.Require().NoError(err)
	s.Require().NoError(git.New().PrepareFixture(s.Ctx, git.PrepareFixtureData{Dir:s.checkout, DefaultBranch:"main", Before:generation.Before, Branch:generation.Branch, RejectedBranch:generation.RejectedBranch, RejectedSHA:d.SHA}))
	prepared, err := s.uc.PrepareFixture(s.Ctx, gateKey, gateRepo, generation.ID)
	s.Require().NoError(err)
	s.Equal("prepared", prepared.Stage)
	s.Equal(generation.Before, s.git(s.checkout, "rev-parse", "HEAD"))
	s.Equal(d.SHA, s.git(s.checkout, "rev-parse", generation.RejectedBranch))
	s.Equal(2, s.CountRows("fixture_generation"))
	s.Error(s.runs.SetRedBase(s.Ctx, gateKey, generation.Predecessor, s.Clock.Now()))
	_, err = s.DB.Exec(`UPDATE run_repo SET red_tests_sha = 'replacement' WHERE issue_key = ? AND repo = ?`, gateKey, gateRepo)
	s.Error(err)
	_, err = s.uc.PrepareFixture(s.Ctx, gateKey, gateRepo, generation.ID)
	s.Error(err)
}

func (s *GateTestSuite) TestFixtureReplacementPreparationRejectsChangedReservedInputs() {
	for _, change := range []string{"archive", "metadata", "rejected ref", "baseline", "dirty checkout", "stale generation"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d, _, checkpoint := s.rejectedFixture("opencode")
			generation, err := s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:checkpoint.Receipt, Review:"reviewer-rejected.md"})
			s.Require().NoError(err)
			id := generation.ID
			switch change {
			case "archive": s.Require().NoError(os.Remove(filepath.Join(engine.RunFolder(s.base), "fixture-generations", gateRepo, id, "predecessor.json")))
			case "metadata": s.writeQATests(oldTestFile)
			case "rejected ref": s.git(s.checkout, "update-ref", fmt.Sprintf("refs/heads/%s", generation.RejectedBranch), d.Before)
			case "baseline":
				s.git(s.checkout, "checkout", "--quiet", "main")
				s.commit("new default branch change", map[string]string{"src/core.txt":"new baseline\n"})
				s.git(s.checkout, "push", "--quiet", "origin", "main")
				s.git(s.checkout, "checkout", "--quiet", generation.RejectedBranch)
			case "dirty checkout": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "dirty.txt"), []byte("QA edits began too early"), 0o600))
			case "stale generation": id = strings.Repeat("a", 64)
			}
			_, err = s.uc.PrepareFixture(s.Ctx, gateKey, gateRepo, id)
			s.Require().Error(err)
			s.Equal(1, s.CountRows("fixture_generation"))
			s.Equal(generation.RejectedBranch, s.git(s.checkout, "symbolic-ref", "--short", "HEAD"))
		})
	}
}

func (s *GateTestSuite) TestFixtureReplacementAcceptanceRejectsStaleAuditsAndChangedContracts() {
	for _, change := range []string{"wrong generation", "missing generation", "wrong baseline", "stale audits", "changed reviewer", "changed criteria", "changed ownership", "product change", "changed testcase", "dirty checkout"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d, fx, checkpoint := s.rejectedFixture("opencode")
			generation, err := s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:checkpoint.Receipt, Review:"reviewer-rejected.md"})
			s.Require().NoError(err)
			_, err = s.uc.PrepareFixture(s.Ctx, gateKey, gateRepo, generation.ID)
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			d.Generation, d.Before = generation.ID, generation.Before
			files := map[string]string{oldTestFile:"acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n", "tests/fixture.json":`{"layout":"corrected"}`}
			if change == "product change" { files["src/core.txt"] = "product change\n" }
			if change == "changed testcase" { files[oldTestFile] = "acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core Different pass\n" }
			d.SHA = s.commit("candidate corrected fixture", files)
			if change != "stale audits" { d.QAAudit, d.ReviewerAudit = "new-qa.json", "new-reviewer.json"; s.replacementFixtureAudits(d, fx) }
			switch change {
			case "wrong generation": d.Generation = strings.Repeat("a", 64)
			case "missing generation": d.Generation = ""
			case "wrong baseline": d.Before = d.SHA
			case "changed reviewer": _, err := fx.DB.Exec(`UPDATE session_v2 SET parent_id='other' WHERE id='child-1'`); s.Require().NoError(err)
			case "changed criteria": body, err := os.ReadFile(filepath.Join(engine.RunFolder(s.base), "criteria.json")); s.Require().NoError(err); s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "criteria.json"), append(body, '\n'), 0o600))
			case "changed ownership": s.writeQATests(oldTestFile)
			case "dirty checkout": s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, "dirty.txt"), []byte("unfinished QA"), 0o600))
			}
			_, err = s.uc.AcceptFixture(s.Ctx, d)
			s.Require().Error(err)
			active, err := repository.NewFixture(s.DB).Latest(s.Ctx, gateKey, gateRepo)
			s.Require().NoError(err)
			s.Equal("prepared", active.Stage)
			s.Empty(active.Proof.TestsSHA)
			s.ErrorIs(s.uc.RequireFixture(s.Ctx, gateKey, gateRepo, d.SHA), gate.ErrRefused)
		})
	}
}

func (s *GateTestSuite) TestFixtureReplacementKeepsEveryRejectedGenerationInItsSuccessorHistory() {
	for _, change := range []string{"ancestor archive", "ancestor ref"} {
		s.proofScenarioParallel(change, func(s *GateTestSuite) {
			d, fx, original := s.rejectedFixture("opencode")
			first, err := s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:original.Receipt, Review:"reviewer-rejected.md"})
			s.Require().NoError(err)
			_, err = s.uc.PrepareFixture(s.Ctx, gateKey, gateRepo, first.ID)
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			d.Generation, d.Before = first.ID, first.Before
			d.SHA = s.commit("first corrected fixture", map[string]string{oldTestFile:"acme.core TestOld pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\n\n", "tests/fixture.json":`{"layout":"first-correction"}`})
			d.QAAudit, d.ReviewerAudit = "qa-first.json", "reviewer-first.json"
			s.replacementFixtureAudits(d, fx)
			proof, err := s.uc.AcceptFixture(s.Ctx, d)
			s.Require().NoError(err)
			checkpoint, ok := proof.FixtureCheckpoint()
			s.Require().True(ok)
			verdict, err := s.uc.Run(s.Ctx, gateKey, gateRepo, d.SHA)
			s.Require().NoError(err)
			s.Require().True(verdict.Passed())
			s.Clock.Advance(time.Second)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "review", s.Clock.Now()))
			s.fixtureFullReview(fixtureFullReviewData{Native:fx, SHA:d.SHA, Verdict:"FAIL", Report:"reviewer-first-rejected.md"})
			_, err = s.uc.ReviewFixture(s.Ctx, usecase.FixtureReviewData{Key:gateKey, Repo:gateRepo, Generation:first.ID, Report:"reviewer-first-rejected.md", Verdict:"FAIL"})
			s.Require().NoError(err)
			_, err = s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:original.Receipt, Review:"reviewer-first-rejected.md"})
			s.ErrorIs(err, gate.ErrRefused)
			second, err := s.uc.ReplaceFixture(s.Ctx, usecase.ReplaceFixtureData{Key:gateKey, Repo:gateRepo, Receipt:checkpoint.Receipt, Review:"reviewer-first-rejected.md"})
			s.Require().NoError(err)
			s.NotEqual(first.ID, second.ID)
			s.Equal(map[string]string{first.ID:first.ArchiveHash}, second.ArchiveHistory)
			s.Equal(6, second.Revision)
			repos, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(d.SHA, repos[0].RedTestsSHA)
			s.Equal(second.ID, repos[0].Fixture.ID)
			if change == "ancestor archive" {
				s.Require().NoError(os.Remove(filepath.Join(engine.RunFolder(s.base), "fixture-generations", gateRepo, first.ID, "predecessor.json")))
			} else {
				s.git(s.checkout, "update-ref", fmt.Sprintf("refs/heads/%s", first.RejectedBranch), original.Binding.Before)
			}
			_, err = s.uc.PrepareFixture(s.Ctx, gateKey, gateRepo, second.ID)
			s.Error(err)
			s.Equal(6, s.CountRows("fixture_generation"))
		})
	}
}

type fixtureFinalizationProfile struct {
	*tests.StubProfile
	reached chan struct{}
	proceed chan struct{}
	stopAt string
}

func (p *fixtureFinalizationProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	if filepath.Base(d.Out)==p.stopAt || p.stopAt=="" && filepath.Base(d.Out)=="fixture-head" {
		close(p.reached)
		select { case <-p.proceed: case <-ctx.Done(): return profile.TestRun{},ctx.Err() }
	}
	return p.StubProfile.Tests(ctx,d)
}

type fixtureFinalizationSampler struct { available atomic.Uint64 }

func (s *fixtureFinalizationSampler) Sample(context.Context) (domain.Resources,error) {
	return domain.Resources{MemTotal:10<<30, MemAvailable:s.available.Load(), CPUs:4},nil
}

type preservedProofStage struct {
	ctx context.Context
	dirs profile.Dirs
}

type preservedProofProfile struct {
	*tests.StubProfile
	reached chan preservedProofStage
	proceed chan struct{}
}

func (p *preservedProofProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	select {
	case p.reached <- preservedProofStage{ctx: ctx, dirs: d}:
	case <-ctx.Done():
		return profile.TestRun{}, fmt.Errorf("proof execution stopped: %w", ctx.Err())
	}
	select {
	case <-p.proceed:
	case <-ctx.Done():
		return profile.TestRun{}, fmt.Errorf("proof barrier stopped: %w", ctx.Err())
	}
	return p.StubProfile.Tests(ctx, d)
}

type preservedProofProcesses struct {
	*proc.System
	kills atomic.Int32
	stops atomic.Int32
	closed atomic.Int32
	wakes atomic.Int32
}

func (p *preservedProofProcesses) Kill(pids []int) error {
	p.kills.Add(1)
	return p.System.Kill(pids)
}

func (p *preservedProofProcesses) Stop(pids []int) error {
	p.stops.Add(1)
	return p.System.Stop(pids)
}

func (p *preservedProofProcesses) Close(context.Context, string) error {
	p.closed.Add(1)
	return nil
}

func (p *preservedProofProcesses) Deliver(context.Context, domain.IssueKey, string) error {
	p.wakes.Add(1)
	return nil
}

func (s *GateTestSuite) TestNativeConfiguredPriorityPreservesRealReproofThroughCleanupAndStorage() {
	const waiter = domain.IssueKey("ACM-12")
	for _, harness := range []string{"claude", "opencode"} {
		s.proofScenario(harness, func(s *GateTestSuite) {
			s.mixedProofSetup()
			s.commitQA(qaTestsAdded, nil)
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
			s.Require().NoError(err)
			original, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(original, 1)
			s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
			sha := s.commit("correct QA inputs", map[string]string{addTestFile: fmt.Sprintf("%s\n", qaTestsAdded)})
			_, err = s.DB.ExecContext(s.Ctx, `CREATE TABLE proof_write (id INTEGER PRIMARY KEY, sha TEXT NOT NULL);
CREATE TRIGGER record_proof_write AFTER UPDATE OF red_tests_sha ON run_repo
BEGIN INSERT INTO proof_write (sha) VALUES (NEW.red_tests_sha); END`)
			s.Require().NoError(err)
			observer, err := repository.Open(s.Ctx, s.DBPath)
			s.Require().NoError(err)
			defer func() { s.NoError(observer.Close()) }()
			observedRuns := repository.NewRun(observer)
			s.DB.SetMaxOpenConns(1)

			barrier := s.T().TempDir()
			fifo := filepath.Join(barrier, "release")
			s.Require().NoError(syscall.Mkfifo(fifo, 0o600))
			pipe, err := os.OpenFile(fifo, os.O_RDWR, 0o600)
			s.Require().NoError(err)
			defer func() { s.NoError(pipe.Close()) }()
			var cleanupOnce sync.Once
			releaseCleanup := func() {
				cleanupOnce.Do(func() {
					s.Require().NoError(os.WriteFile(filepath.Join(barrier, "released"), nil, 0o600))
					_, writeErr := pipe.WriteString("continue\n")
					s.Require().NoError(writeErr)
				})
			}
			defer releaseCleanup()
			realGit, err := exec.LookPath("git")
			s.Require().NoError(err)
			proxy := fmt.Sprintf(`#!/bin/sh
if [ "$5" = %q ] && [ "$6" = worktree ] && [ "$7" = remove ] && [ ! -f %q ]; then
    : > %q
    read release < %q
fi
exec %q "$@"
`, s.checkout, filepath.Join(barrier, "released"), filepath.Join(barrier, "reached"), fifo, realGit)
			s.Require().NoError(os.WriteFile(filepath.Join(barrier, "git"), []byte(proxy), 0o700))
			s.T().Setenv("PATH", fmt.Sprintf("%s%c%s", barrier, os.PathListSeparator, os.Getenv("PATH")))
			p := &preservedProofProfile{StubProfile: s.stub, reached: make(chan preservedProofStage, 1), proceed: make(chan struct{})}
			s.uc = usecase.NewGate(usecase.GateData{
				Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
				Checker: gate.New(gate.Data{Timeout: gateTimeout, Detect: func(dir string, overrides map[string]string) (gate.Detected, error) {
					detected, detectErr := s.stub.Detect(dir, overrides)
					detected.Profile = p
					return detected, detectErr
				}}),
			})
			guard := usecase.NewAsk(usecase.AskData{})
			steps := socket.NewSteps()
			sampler := &fixtureFinalizationSampler{}
			sampler.available.Store(6 << 30)
			processes := &preservedProofProcesses{System: proc.New()}
			registry := gateRegistry()
			registry.Projects[0].Repos[0].QAMemoryMB = 3000
			watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
				Limits: domain.ResourceLimits{MemoryCriticalPercent: 5, MemoryHighPercent: 12, MemoryResumePercent: 25},
				Runs: observedRuns, Guard: guard, Steps: steps, Sampler: sampler, Processes: processes,
				Projects: config.NewProjectStore(registry), Tests: testslot.New(s.T().TempDir()),
				Sessions: processes, Waker: processes, Now: s.Clock.Now,
			})
			mux := socket.NewMux()
			mux.Register(socket.VerbRed, socket.QALane(watch, steps, observedRuns, guard, s.Clock.Now, socket.NewRedHandler(s.uc)))
			mux.Register(socket.VerbStatus, socket.QALane(watch, steps, observedRuns, guard, s.Clock.Now,
				func(context.Context, socket.Request) socket.Response { return socket.Response{} }))
			path := s.shortSocketPath("proof.sock")
			server, err := socket.NewServer(path, mux)
			s.Require().NoError(err)
			ctx, cancel := context.WithTimeout(s.Ctx, 20*time.Second)
			defer cancel()
			served := make(chan error, 1)
			go func() { served <- server.Serve(ctx) }()
			defer func() { cancel(); s.NoError(<-served) }()
			call := func(args ...string) (int, string) {
				var out, errOut bytes.Buffer
				code := cli.Run(args, cli.Env{
					Getenv: func(name string) string {
						if name == "AUTOPILOT_SOCKET" { return path }
						if name == "AUTOPILOT_HARNESS" { return harness }
						return ""
					},
					Getwd: func() (string, error) { return s.base, nil },
				}, &out, &errOut)
				return code, fmt.Sprintf("%s%s", out.String(), errOut.String())
			}
			result := make(chan struct { code int; output string }, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				code, output := call("red", string(gateKey), "--repo", gateRepo, "--sha", sha)
				result <- struct { code int; output string }{code: code, output: output}
			}()
			defer func() { cancel(); close(p.proceed); releaseCleanup(); <-done }()
			for _, name := range []string{"red", "retained-0"} {
				var stage preservedProofStage
				select {
				case stage = <-p.reached:
				case answer := <-result:
					s.FailNow("proof ended before its execution barrier", "%d: %s", answer.code, answer.output)
				case <-ctx.Done():
					s.FailNow("proof did not reach its execution barrier", name)
				}
				s.Require().Equal(name, filepath.Base(stage.dirs.Out))
				if name == "red" {
					_, err = s.runs.Create(s.Ctx, domain.Run{IssueKey: waiter, Product: gateProduct, Phase: "qa"}, s.Clock.Now())
					s.Require().NoError(err)
					s.Require().NoError(s.runs.SetPriority(s.Ctx, waiter, domain.PriorityUrgent, s.Clock.Now()))
					s.Require().NoError(s.runs.SetPause(s.Ctx, waiter, domain.PauseLane, nil, s.Clock.Now()))
				}
				code, output := call("status", string(waiter), "qa")
				s.Require().Equal(cli.ExitPaused, code, output)
				for range 2 { s.Require().NoError(watch.Tick(s.Ctx)) }
				s.Require().NoError(stage.ctx.Err(), name)
				s.Equal([]domain.IssueKey{gateKey}, steps.Running())
				s.Zero(processes.kills.Load())
				s.Zero(processes.stops.Load())
				s.Zero(processes.closed.Load())
				stored, readErr := s.runs.Repos(s.Ctx, gateKey)
				s.Require().NoError(readErr)
				s.Equal(original, stored)
				s.Zero(s.CountRows("proof_write"))
				p.proceed <- struct{}{}
			}
			s.Require().Eventually(func() bool { _, statErr := os.Stat(filepath.Join(barrier, "reached")); return statErr == nil }, 5*time.Second, time.Millisecond)
			s.Require().NoError(watch.Tick(s.Ctx))
			s.Equal([]domain.IssueKey{gateKey}, steps.Running(), "cleanup must remain part of the tracked proof")
			s.Zero(processes.kills.Load())
			s.Zero(processes.stops.Load())
			s.Zero(processes.closed.Load())
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(original, stored)
			s.Zero(s.CountRows("proof_write"))
			code, output := call("status", string(waiter), "qa")
			s.Require().Equal(cli.ExitPaused, code, output)
			storage, err := s.DB.Conn(ctx)
			s.Require().NoError(err)
			var storageOnce sync.Once
			releaseStorage := func() { storageOnce.Do(func() { s.NoError(storage.Close()) }) }
			defer releaseStorage()
			waits := s.DB.Stats().WaitCount
			releaseCleanup()
			s.Require().Eventually(func() bool { return s.DB.Stats().WaitCount > waits }, 5*time.Second, time.Millisecond,
				"the actual repository must reach its storage connection wait after cleanup")
			s.Equal(1, s.worktreeCount())
			for range 2 { s.Require().NoError(watch.Tick(s.Ctx)) }
			s.Equal([]domain.IssueKey{gateKey}, steps.Running(), "storage must remain part of the tracked proof")
			s.Zero(processes.kills.Load())
			s.Zero(processes.stops.Load())
			s.Zero(processes.closed.Load())
			stored, err = observedRuns.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(original, stored)
			var writes int
			s.Require().NoError(observer.QueryRowContext(s.Ctx, "SELECT COUNT(*) FROM proof_write").Scan(&writes))
			s.Zero(writes)
			code, output = call("status", string(waiter), "qa")
			s.Require().Equal(cli.ExitPaused, code, output)
			releaseStorage()
			select {
			case answer := <-result:
				s.Require().Equal(cli.ExitOK, answer.code, answer.output)
				s.Contains(answer.output, fmt.Sprintf("red proven at %s on base %s", sha, original[0].RedBaseSHA))
			case <-ctx.Done():
				s.FailNow("re-proof did not finish")
			}
			s.Empty(steps.Running())
			s.Equal(1, s.CountRows("proof_write"))
			stored, err = s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Require().Len(stored, 1)
			s.Equal(sha, stored[0].RedTestsSHA)
			s.Equal(original[0].RedBaseSHA, stored[0].RedBaseSHA)
			s.Equal(original[0].RedTestIDs, stored[0].RedTestIDs)
			s.Equal(original[0].RedCriteriaTests, stored[0].RedCriteriaTests)
			s.Equal(original[0].RedQAFiles, stored[0].RedQAFiles)
			s.Len(stored[0].RedReProofs, len(original[0].RedReProofs)+1)
			s.Equal(1, s.worktreeCount())
			for range 2 { s.Require().NoError(watch.Tick(s.Ctx)) }
			code, output = call("status", string(waiter), "qa")
			s.Equal(cli.ExitOK, code, output)
			s.Equal(int32(1), processes.wakes.Load())
		})
	}
}

func (s *GateTestSuite) TestFixtureFinalizationCompletesAdmittedNextStepPauseAndHousekeeping() {
	for _, harness := range []string{"opencode","claude"} {
		s.proofScenarioParallel(harness,func(s *GateTestSuite) {
			d,fx,checkpoint := s.rejectedFixture(harness)
			generation,err := s.uc.ReplaceFixture(s.Ctx,usecase.ReplaceFixtureData{Key:gateKey,Repo:gateRepo,Receipt:checkpoint.Receipt,Review:"reviewer-rejected.md"})
			s.Require().NoError(err)
			_,err=s.uc.PrepareFixture(s.Ctx,gateKey,gateRepo,generation.ID)
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"qa",s.Clock.Now()))
			d.Generation,d.Before=generation.ID,generation.Before
			d.SHA=s.commit("corrected fixture",map[string]string{"tests/fixture.json":`{"layout":"corrected"}`})
			d.QAAudit,d.ReviewerAudit="qa-finalize.json","reviewer-finalize.json"
			s.replacementFixtureAudits(d,fx)
			p:=&fixtureFinalizationProfile{StubProfile:s.stub,reached:make(chan struct{}),proceed:make(chan struct{})}
			s.uc=usecase.NewGate(usecase.GateData{Registry:s.registry,Runs:s.runs,Verdicts:s.verdicts,Fixtures:repository.NewFixture(s.DB),FixtureGit:git.New(),Audits:fx.Activity.VerifyAudits,Review:fx.Activity.VerifyReview,Now:s.Clock.Now,Checker:gate.New(gate.Data{Timeout:gateTimeout,Detect:func(dir string,overrides map[string]string)(gate.Detected,error){ detected,err:=s.stub.Detect(dir,overrides);detected.Profile=p;return detected,err }})})
			guard:=usecase.NewAsk(usecase.AskData{})
			steps:=socket.NewSteps()
			sampler:=&fixtureFinalizationSampler{}
			sampler.available.Store(6<<30)
			watch:=usecase.NewResourceWatch(usecase.ResourceWatchData{Limits:domain.ResourceLimits{MemoryCriticalPercent:5,MemoryHighPercent:12},Runs:s.runs,Guard:guard,Steps:steps,Sampler:sampler,Processes:proc.New(),Projects:config.NewProjectStore(s.registry),Tests:testslot.New(s.T().TempDir()),Now:s.Clock.Now})
			_,err=s.runs.Create(s.Ctx,domain.Run{IssueKey:"ACM-1",Product:gateProduct,ChannelID:"C1",RequestTS:"2.1",ThreadTS:"2.1",Phase:"implementing",Priority:domain.PriorityUrgent},s.Clock.Now())
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPriority(s.Ctx,"ACM-1",domain.PriorityUrgent,s.Clock.Now()))
			handler:=socket.QALane(watch,steps,s.runs,guard,s.Clock.Now,socket.NewFixtureHandler(s.uc))
			result:=make(chan socket.Response,1)
			go func(){ result<-handler(s.Ctx,socket.Request{Verb:socket.VerbFixtureAccept,Key:string(gateKey),Repo:gateRepo,SHA:d.SHA,Before:d.Before,Generation:d.Generation,QAAudit:d.QAAudit,ReviewerAudit:d.ReviewerAudit}) }()
			select { case <-p.reached: case <-time.After(10*time.Second): s.FailNow("acceptance did not reach its head suite") }
			s.Require().Equal([]domain.IssueKey{gateKey},steps.Running())
			s.Require().NoError(s.runs.SetLastPostAt(s.Ctx,gateKey,s.Clock.Now().Add(time.Minute)))
			s.Require().NoError(s.runs.SetIssueCreatedAt(s.Ctx,gateKey,s.Clock.Now().Add(-time.Hour),s.Clock.Now()))
			s.Require().NoError(s.runs.SetPriority(s.Ctx,gateKey,domain.PriorityLow,s.Clock.Now()))
			sampler.available.Store(800<<20)
			s.Require().NoError(watch.Tick(s.Ctx))
			paused,err:=s.runs.FindByKey(s.Ctx,gateKey)
			s.Require().NoError(err)
			s.Require().Equal(domain.PauseStep,paused.Pause)
			close(p.proceed)
			var response socket.Response
			select { case response=<-result: case <-time.After(10*time.Second): s.FailNow("acceptance did not finish") }
			s.Require().Equal(socket.CodeOK,response.Code,response.Error)
			active,err:=repository.NewFixture(s.DB).Latest(s.Ctx,gateKey,gateRepo)
			s.Require().NoError(err)
			s.Equal("accepted",active.Stage)
			s.Equal(d.SHA,active.Proof.TestsSHA)
			current,err:=s.runs.FindByKey(s.Ctx,gateKey)
			s.Require().NoError(err)
			s.Equal(paused,current)
			s.Empty(steps.Running())
			response=handler(s.Ctx,socket.Request{Verb:socket.VerbFixtureAccept,Key:string(gateKey),Repo:gateRepo,SHA:d.SHA,Before:d.Before,Generation:d.Generation,QAAudit:d.QAAudit,ReviewerAudit:d.ReviewerAudit})
			s.NotEqual(socket.CodeOK,response.Code)
			s.Equal(3,s.CountRows("fixture_generation"))
		})
	}
}

func (s *GateTestSuite) TestFixtureFinalizationRefusesProtectedAndStaleExecution() {
	for _,change:=range []string{"phase","session","coordinator","ended","critical","owner","lane","cancelled","criteria","audit","generation race","unadmitted step"} {
		s.proofScenarioParallel(change,func(s *GateTestSuite) {
			d,fx,checkpoint:=s.rejectedFixture("opencode")
			generation,err:=s.uc.ReplaceFixture(s.Ctx,usecase.ReplaceFixtureData{Key:gateKey,Repo:gateRepo,Receipt:checkpoint.Receipt,Review:"reviewer-rejected.md"})
			s.Require().NoError(err)
			_,err=s.uc.PrepareFixture(s.Ctx,gateKey,gateRepo,generation.ID)
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"qa",s.Clock.Now()))
			d.Generation,d.Before=generation.ID,generation.Before
			d.SHA=s.commit("corrected fixture",map[string]string{"tests/fixture.json":`{"layout":"corrected"}`})
			d.QAAudit,d.ReviewerAudit="qa-finalize.json","reviewer-finalize.json"
			s.replacementFixtureAudits(d,fx)
			p:=&fixtureFinalizationProfile{StubProfile:s.stub,reached:make(chan struct{}),proceed:make(chan struct{})}
			s.uc=usecase.NewGate(usecase.GateData{Registry:s.registry,Runs:s.runs,Verdicts:s.verdicts,Fixtures:repository.NewFixture(s.DB),FixtureGit:git.New(),Audits:fx.Activity.VerifyAudits,Review:fx.Activity.VerifyReview,Now:s.Clock.Now,Checker:gate.New(gate.Data{Timeout:gateTimeout,Detect:func(dir string,overrides map[string]string)(gate.Detected,error){ detected,err:=s.stub.Detect(dir,overrides);detected.Profile=p;return detected,err }})})
			guard:=usecase.NewAsk(usecase.AskData{})
			steps:=socket.NewSteps()
			sampler:=&fixtureFinalizationSampler{}
			sampler.available.Store(6<<30)
			watch:=usecase.NewResourceWatch(usecase.ResourceWatchData{Limits:domain.ResourceLimits{MemoryCriticalPercent:5,MemoryHighPercent:12},Runs:s.runs,Guard:guard,Steps:steps,Sampler:sampler,Processes:proc.New(),Projects:config.NewProjectStore(s.registry),Tests:testslot.New(s.T().TempDir()),Now:s.Clock.Now})
			handler:=socket.QALane(watch,steps,s.runs,guard,s.Clock.Now,socket.NewFixtureHandler(s.uc))
			if change=="unadmitted step" { handler=socket.NewFixtureHandler(s.uc) }
			result:=make(chan socket.Response,1)
			go func(){ result<-handler(s.Ctx,socket.Request{Verb:socket.VerbFixtureAccept,Key:string(gateKey),Repo:gateRepo,SHA:d.SHA,Before:d.Before,Generation:d.Generation,QAAudit:d.QAAudit,ReviewerAudit:d.ReviewerAudit}) }()
			select { case <-p.reached: case <-time.After(10*time.Second): s.FailNow("acceptance did not reach its head suite") }
			switch change {
			case "phase": s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"review",s.Clock.Now()))
			case "session": s.Require().NoError(s.runs.SetSession(s.Ctx,gateKey,"another-session",s.base,s.Clock.Now()))
			case "coordinator": s.Require().NoError(s.runs.SetAgentSession(s.Ctx,gateKey,"another-coordinator",s.Clock.Now()))
			case "ended": s.Require().NoError(s.runs.End(s.Ctx,gateKey,s.Clock.Now()))
			case "critical": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseFrozen,[]int{999999},s.Clock.Now()))
			case "owner": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseTest,nil,s.Clock.Now()));steps.Stop(gateKey)
			case "lane": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseLane,nil,s.Clock.Now()))
			case "cancelled": steps.Stop(gateKey)
			case "criteria": body,err:=os.ReadFile(filepath.Join(engine.RunFolder(s.base),"criteria.json"));s.Require().NoError(err);s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base),"criteria.json"),append(body,'\n'),0o600))
			case "audit": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base),d.QAAudit),[]byte("changed report"),0o600))
			case "generation race":
				other:=usecase.NewGate(usecase.GateData{Registry:s.registry,Runs:s.runs,Verdicts:s.verdicts,Fixtures:repository.NewFixture(s.DB),FixtureGit:git.New(),Audits:fx.Activity.VerifyAudits,Review:fx.Activity.VerifyReview,Now:s.Clock.Now,Checker:gate.New(gate.Data{Timeout:gateTimeout,Detect:s.stub.Detect})})
				_,err:=other.AcceptFixture(s.Ctx,d);s.Require().NoError(err)
			case "unadmitted step": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseStep,nil,s.Clock.Now()))
			}
			close(p.proceed)
			var response socket.Response
			select { case response=<-result: case <-time.After(10*time.Second): s.FailNow("acceptance did not finish") }
			s.NotEqual(socket.CodeOK,response.Code,response.Output)
			active,err:=repository.NewFixture(s.DB).Latest(s.Ctx,gateKey,gateRepo)
			s.Require().NoError(err)
			if change=="generation race" { s.Equal("accepted",active.Stage);s.Equal(3,active.Revision) } else { s.Equal("prepared",active.Stage);s.Equal(2,active.Revision) }
			s.Empty(steps.Running())
		})
	}
}

func (s *GateTestSuite) TestFixtureFinalizationRetryPreservesAnIdenticalUnselectedArchive() {
	for _,change:=range []string{"identical","corrupted"} {
		s.proofScenarioParallel(change,func(s *GateTestSuite) {
			d,fx,checkpoint:=s.rejectedFixture("opencode")
			generation,err:=s.uc.ReplaceFixture(s.Ctx,usecase.ReplaceFixtureData{Key:gateKey,Repo:gateRepo,Receipt:checkpoint.Receipt,Review:"reviewer-rejected.md"})
			s.Require().NoError(err)
			_,err=s.uc.PrepareFixture(s.Ctx,gateKey,gateRepo,generation.ID);s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"qa",s.Clock.Now()))
			d.Generation,d.Before=generation.ID,generation.Before
			d.SHA=s.commit("corrected fixture",map[string]string{"tests/fixture.json":`{"layout":"corrected"}`})
			d.QAAudit,d.ReviewerAudit="qa-retry.json","reviewer-retry.json"
			s.replacementFixtureAudits(d,fx)
			calls:=0
			s.uc=usecase.NewGate(usecase.GateData{Registry:s.registry,Runs:s.runs,Verdicts:s.verdicts,Fixtures:repository.NewFixture(s.DB),FixtureGit:git.New(),Review:fx.Activity.VerifyReview,Now:s.Clock.Now,Checker:gate.New(gate.Data{Timeout:gateTimeout,Detect:s.stub.Detect}),Audits:func(ctx context.Context,data transcript.AuditData)([]domain.NativeAudit,error){ audits,err:=fx.Activity.VerifyAudits(ctx,data);calls++;if err==nil && calls==3 { if err:=s.runs.SetPhase(ctx,gateKey,"review",s.Clock.Now());err!=nil{return nil,err} };return audits,err }})
			_,err=s.uc.AcceptFixture(s.Ctx,d)
			s.Require().Error(err)
			active,err:=repository.NewFixture(s.DB).Latest(s.Ctx,gateKey,gateRepo);s.Require().NoError(err);s.Equal("prepared",active.Stage)
			dir:=filepath.Join(engine.RunFolder(s.base),"fixture-acceptance",gateRepo)
			entries,err:=os.ReadDir(dir);s.Require().NoError(err)
			candidate:=""
			for _,entry:=range entries { if entry.Name()!=fmt.Sprintf("%s.json",checkpoint.Receipt) { candidate=filepath.Join(dir,entry.Name()) } }
			s.Require().NotEmpty(candidate)
			if change=="corrupted" { s.Require().NoError(os.WriteFile(candidate,[]byte("preserve this mismatched evidence"),0o600)) }
			before,err:=os.ReadFile(candidate);s.Require().NoError(err)
			info,err:=os.Stat(candidate);s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"qa",s.Clock.Now()))
			_,err=s.uc.AcceptFixture(s.Ctx,d)
			if change=="identical" { s.Require().NoError(err) } else { s.Require().Error(err) }
			after,readErr:=os.ReadFile(candidate);s.Require().NoError(readErr);s.Equal(before,after)
			current,statErr:=os.Stat(candidate);s.Require().NoError(statErr);s.Equal(info.ModTime(),current.ModTime())
		})
	}
}

type fixtureGateFinalization struct {
	data usecase.FixtureAcceptanceData
	native tests.NativeAuditFixture
	profile *fixtureFinalizationProfile
	steps *socket.Steps
	guard *usecase.Ask
	watch *usecase.ResourceWatch
	sampler *fixtureFinalizationSampler
	accepted domain.FixtureGeneration
}

func (s *GateTestSuite) admittedFixtureGenerationForGate(harness string) fixtureGateFinalization {
	d,fx,checkpoint:=s.rejectedFixture(harness)
	generation,err:=s.uc.ReplaceFixture(s.Ctx,usecase.ReplaceFixtureData{Key:gateKey,Repo:gateRepo,Receipt:checkpoint.Receipt,Review:"reviewer-rejected.md"})
	s.Require().NoError(err)
	_,err=s.uc.PrepareFixture(s.Ctx,gateKey,gateRepo,generation.ID)
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"qa",s.Clock.Now()))
	d.Generation,d.Before=generation.ID,generation.Before
	d.SHA=s.commit("corrected fixture",map[string]string{"tests/fixture.json":`{"layout":"corrected"}`})
	d.QAAudit,d.ReviewerAudit="qa-gate-finalize.json","reviewer-gate-finalize.json"
	s.replacementFixtureAudits(d,fx)
	p:=&fixtureFinalizationProfile{StubProfile:s.stub,reached:make(chan struct{}),proceed:make(chan struct{}),stopAt:"head-again"}
	guard:=usecase.NewAsk(usecase.AskData{})
	steps:=socket.NewSteps()
	sampler:=&fixtureFinalizationSampler{}
	sampler.available.Store(6<<30)
	watch:=usecase.NewResourceWatch(usecase.ResourceWatchData{Limits:domain.ResourceLimits{MemoryCriticalPercent:5,MemoryHighPercent:12},Runs:s.runs,Guard:guard,Steps:steps,Sampler:sampler,Processes:proc.New(),Projects:config.NewProjectStore(s.registry),Tests:testslot.New(s.T().TempDir()),Now:s.Clock.Now})
	s.uc=usecase.NewGate(usecase.GateData{Registry:s.registry,Runs:s.runs,Verdicts:s.verdicts,Fixtures:repository.NewFixture(s.DB),FixtureGit:git.New(),Audits:fx.Activity.VerifyAudits,Review:fx.Activity.VerifyReview,Guard:guard,Now:s.Clock.Now,Checker:gate.New(gate.Data{Timeout:gateTimeout,Detect:func(dir string,overrides map[string]string)(gate.Detected,error){ detected,err:=s.stub.Detect(dir,overrides);detected.Profile=p;return detected,err }})})
	accept:=socket.QALane(watch,steps,s.runs,guard,s.Clock.Now,socket.NewFixtureHandler(s.uc))
	response:=accept(s.Ctx,socket.Request{Verb:socket.VerbFixtureAccept,Key:string(gateKey),Repo:gateRepo,SHA:d.SHA,Before:d.Before,Generation:d.Generation,QAAudit:d.QAAudit,ReviewerAudit:d.ReviewerAudit})
	s.Require().Equal(socket.CodeOK,response.Code,response.Error)
	accepted,err:=repository.NewFixture(s.DB).Latest(s.Ctx,gateKey,gateRepo)
	s.Require().NoError(err)
	s.Require().Equal("accepted",accepted.Stage)
	s.Require().Equal(d.SHA,accepted.Proof.TestsSHA)
	return fixtureGateFinalization{data:d,native:fx,profile:p,steps:steps,guard:guard,watch:watch,sampler:sampler,accepted:accepted}
}

func (s *GateTestSuite) TestFixtureGenerationGateCompletesAdmittedNextStepPauseAndHousekeeping() {
	for _,harness:=range []string{"opencode","claude"} {
		s.proofScenarioParallel(harness,func(s *GateTestSuite) {
			f:=s.admittedFixtureGenerationForGate(harness)
			_,err:=s.runs.Create(s.Ctx,domain.Run{IssueKey:"ACM-1",Product:gateProduct,ChannelID:"C1",RequestTS:"2.1",ThreadTS:"2.1",Phase:"implementing"},s.Clock.Now())
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetPriority(s.Ctx,"ACM-1",domain.PriorityUrgent,s.Clock.Now()))
			handler:=socket.QALane(f.watch,f.steps,s.runs,f.guard,s.Clock.Now,socket.NewGateHandler(s.uc))
			result:=make(chan socket.Response,1)
			go func(){ result<-handler(s.Ctx,socket.Request{Verb:socket.VerbGate,Key:string(gateKey),Repo:gateRepo,SHA:f.data.SHA}) }()
			select { case <-f.profile.reached: case <-time.After(10*time.Second): s.FailNow("gate did not reach its second head suite") }
			s.Require().Equal([]domain.IssueKey{gateKey},f.steps.Running())
			s.Require().NoError(s.runs.SetLastPostAt(s.Ctx,gateKey,s.Clock.Now().Add(time.Minute)))
			s.Require().NoError(s.runs.SetIssueCreatedAt(s.Ctx,gateKey,s.Clock.Now().Add(-time.Hour),s.Clock.Now()))
			s.Require().NoError(s.runs.SetPriority(s.Ctx,gateKey,domain.PriorityLow,s.Clock.Now()))
			f.sampler.available.Store(800<<20)
			s.Require().NoError(f.watch.Tick(s.Ctx))
			paused,err:=s.runs.FindByKey(s.Ctx,gateKey)
			s.Require().NoError(err)
			s.Require().Equal(domain.PauseStep,paused.Pause)
			close(f.profile.proceed)
			var response socket.Response
			select { case response=<-result: case <-time.After(10*time.Second): s.FailNow("gate did not finish") }
			s.Require().Equal(socket.CodeOK,response.Code,response.Error)
			s.Contains(response.Output,fmt.Sprintf("gate PASS for %s at %s",gateRepo,f.data.SHA))
			active,err:=repository.NewFixture(s.DB).Latest(s.Ctx,gateKey,gateRepo)
			s.Require().NoError(err)
			s.Equal("gated",active.Stage)
			s.Equal(f.accepted.Revision+1,active.Revision)
			s.Equal(f.accepted.Proof,active.Proof)
			s.Require().True(active.Gate.Passed(),"%+v",active.Gate.Checks)
			s.Equal(f.data.SHA,active.Gate.SHA)
			verdict,err:=s.verdicts.Latest(s.Ctx,gateKey,gateRepo)
			s.Require().NoError(err)
			s.Equal(verdict,active.Gate)
			current,err:=s.runs.FindByKey(s.Ctx,gateKey)
			s.Require().NoError(err)
			s.Equal(paused,current)
			s.Empty(f.steps.Running())
			s.Contains(s.stub.TestOuts(),"head-again")
		})
	}
}

func (s *GateTestSuite) TestFixtureGenerationGateRefusesProtectedStaleAndRacingCompletion() {
	for _,harness:=range []string{"opencode","claude"} {
		for _,change:=range []string{"phase","session","coordinator","ended","critical","parked","owner","lane","cancelled","criteria","audit","generation race","unadmitted step"} {
			s.proofScenarioParallel(fmt.Sprintf("%s/%s",harness,change),func(s *GateTestSuite) {
				f:=s.admittedFixtureGenerationForGate(harness)
				handler:=socket.QALane(f.watch,f.steps,s.runs,f.guard,s.Clock.Now,socket.NewGateHandler(s.uc))
				if change=="unadmitted step" { handler=socket.NewGateHandler(s.uc) }
				result:=make(chan socket.Response,1)
				go func(){ result<-handler(s.Ctx,socket.Request{Verb:socket.VerbGate,Key:string(gateKey),Repo:gateRepo,SHA:f.data.SHA}) }()
				select { case <-f.profile.reached: case <-time.After(10*time.Second): s.FailNow("gate did not reach its second head suite") }
				switch change {
				case "phase": s.Require().NoError(s.runs.SetPhase(s.Ctx,gateKey,"review",s.Clock.Now()))
				case "session": s.Require().NoError(s.runs.SetSession(s.Ctx,gateKey,"another-session",s.base,s.Clock.Now()))
				case "coordinator": s.Require().NoError(s.runs.SetAgentSession(s.Ctx,gateKey,"another-coordinator",s.Clock.Now()))
				case "ended": s.Require().NoError(s.runs.End(s.Ctx,gateKey,s.Clock.Now()))
				case "critical": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseFrozen,[]int{999999},s.Clock.Now()))
				case "parked": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseParked,nil,s.Clock.Now()))
				case "owner": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseTest,nil,s.Clock.Now()));f.steps.Stop(gateKey)
				case "lane": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseLane,nil,s.Clock.Now()))
				case "cancelled": f.steps.Stop(gateKey)
				case "criteria":
					body,err:=os.ReadFile(filepath.Join(engine.RunFolder(s.base),"criteria.json"));s.Require().NoError(err)
					s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base),"criteria.json"),append(body,'\n'),0o600))
				case "audit": s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base),f.data.QAAudit),[]byte("changed audit"),0o600))
				case "generation race":
					other:=usecase.NewGate(usecase.GateData{Registry:s.registry,Runs:s.runs,Verdicts:s.verdicts,Fixtures:repository.NewFixture(s.DB),FixtureGit:git.New(),Audits:f.native.Activity.VerifyAudits,Review:f.native.Activity.VerifyReview,Guard:f.guard,Now:s.Clock.Now,Checker:gate.New(gate.Data{Timeout:gateTimeout,Detect:s.stub.Detect})})
					verdict,err:=other.Run(s.Ctx,gateKey,gateRepo,f.data.SHA);s.Require().NoError(err);s.Require().True(verdict.Passed())
				case "unadmitted step": s.Require().NoError(s.runs.SetPause(s.Ctx,gateKey,domain.PauseStep,nil,s.Clock.Now()))
				}
				close(f.profile.proceed)
				var response socket.Response
				select { case response=<-result: case <-time.After(10*time.Second): s.FailNow("gate did not finish") }
				s.NotEqual(socket.CodeOK,response.Code,response.Output)
				active,err:=repository.NewFixture(s.DB).Latest(s.Ctx,gateKey,gateRepo)
				s.Require().NoError(err)
				s.Equal(f.accepted.Proof,active.Proof)
				if change=="generation race" {
					s.Equal("gated",active.Stage)
					s.Equal(f.accepted.Revision+1,active.Revision)
					s.Equal(f.data.SHA,active.Gate.SHA)
				} else {
					s.Equal("accepted",active.Stage)
					s.Equal(f.accepted.Revision,active.Revision)
					s.Empty(active.Gate.Checks)
				}
				s.Empty(f.steps.Running())
			})
		}
	}
}

type detachedRuns struct {
	mu    sync.Mutex
	ended bool
}

func (r *detachedRuns) FindByKey(context.Context, domain.IssueKey) (domain.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return domain.Run{IssueKey: gateKey, EndedAt: time.Now()}, nil
	}
	return domain.Run{IssueKey: gateKey}, nil
}

func (r *detachedRuns) SetPauseHit(context.Context, domain.IssueKey, time.Time) error { return nil }

func (r *detachedRuns) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended = true
}

const detachedVerdict = "gate PASS for acme-api at abc1234"

type detachedStep struct {
	starts  atomic.Int32
	release chan struct{}
	stopped chan error
}

func newDetachedStep() *detachedStep {
	return &detachedStep{release: make(chan struct{}), stopped: make(chan error, 1)}
}

func (s *detachedStep) handle(ctx context.Context, _ socket.Request) socket.Response {
	s.starts.Add(1)
	select {
	case <-s.release:
		return socket.Response{Output: detachedVerdict}
	case <-ctx.Done():
		s.stopped <- context.Cause(ctx)
		return socket.Response{Code: socket.CodeError, Error: "stopped"}
	}
}

func detachedGateRequest(sha string) socket.Request {
	return socket.Request{Verb: socket.VerbGate, Key: string(gateKey), Repo: gateRepo, SHA: sha}
}

func TestDetachedGate_ARestartedSessionTakesTheAnswerOfTheGateItsDeadSessionStarted(t *testing.T) {
	step := newDetachedStep()
	handler := socket.NewDetached(context.Background(), &detachedRuns{}, time.Hour).Wrap(step.handle)
	session, die := context.WithCancel(context.Background())
	left := make(chan socket.Response)
	go func() { left <- handler(session, detachedGateRequest("abc1234")) }()
	require.Eventually(t, func() bool { return step.starts.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	die()
	require.Equal(t, socket.CodeError, (<-left).Code)
	close(step.release)
	resp := handler(context.Background(), detachedGateRequest("abc1234"))

	require.Equal(t, detachedVerdict, resp.Output)
	require.Equal(t, int32(1), step.starts.Load())
	require.Empty(t, step.stopped)
}

func TestDetachedGate_ANewSHARunsAgainAfterTheAnswerWasTaken(t *testing.T) {
	step := newDetachedStep()
	close(step.release)
	handler := socket.NewDetached(context.Background(), &detachedRuns{}, time.Hour).Wrap(step.handle)

	handler(context.Background(), detachedGateRequest("abc1234"))
	handler(context.Background(), detachedGateRequest("abc1234"))
	handler(context.Background(), detachedGateRequest("def5678"))

	require.Equal(t, int32(3), step.starts.Load())
}

func TestDetachedGate_TheStepStopsWhenNothingWillReadItsAnswer(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(runs *detachedRuns, service context.CancelFunc)
	}{
		{"the run ended", func(runs *detachedRuns, _ context.CancelFunc) { runs.end() }},
		{"the service stops", func(_ *detachedRuns, service context.CancelFunc) { service() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runs := &detachedRuns{}
			service, stopService := context.WithCancel(context.Background())
			defer stopService()
			step := newDetachedStep()
			handler := socket.NewDetached(service, runs, 10*time.Millisecond).Wrap(step.handle)
			session, die := context.WithCancel(context.Background())
			go handler(session, detachedGateRequest("abc1234"))
			require.Eventually(t, func() bool { return step.starts.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
			die()

			tt.stop(runs, stopService)

			select {
			case <-step.stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("the step went on with no reader")
			}
		})
	}
}
