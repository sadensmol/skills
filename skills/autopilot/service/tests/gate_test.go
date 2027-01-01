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
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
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

// noRunProcesses is a device with no run processes, so a resource watch never signals a real process.
type noRunProcesses struct{}

func (noRunProcesses) Under(context.Context, string) ([]int, error)     { return nil, nil }
func (noRunProcesses) Stop([]int) error                                { return nil }
func (noRunProcesses) Continue([]int) error                            { return nil }
func (noRunProcesses) Kill([]int) error                                { return nil }
func (noRunProcesses) Tools(context.Context, string) ([]int, error)     { return nil, nil }
func (noRunProcesses) Execution(context.Context, string) ([]int, error) { return nil, nil }
func (noRunProcesses) Memory(context.Context, []int) (uint64, error)    { return 0, nil }

func TestGateTestSuite(t *testing.T) {
	seed := new(GateTestSuite)
	seed.SetT(t)
	seed.SetupSuite()
	t.Cleanup(seed.TearDownSuite)

	// Keep tests that mutate process env vars or assert tight wall-clock time boxes sequential.
	sequential := map[string]bool{
		"TestFixtureAcceptanceRefusesEveryTrustBoundaryChange":                   true,
		"TestGate_TimeBoxFailsAndRemovesWorktrees":                               true,
		"TestGate_CancelDuringLockedWorktreeAddRemovesWorktree":                  true,
		"TestGate_CancelDuringLockedWorktreeWithoutDirectoryRemovesWorktree":     true,
		"TestGate_WorktreeFailureLabelsSubcommand":                               true,
		"TestGate_WorktreeCleanupFailureAfterAddLabelsSubcommands":               true,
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
	out := s.git(s.checkout, "worktree", "list", "--porcelain")
	s.Equal(1, strings.Count(out, "worktree "), "the gate left a temporary worktree behind:\n%s", out)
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
		Processes: noRunProcesses{}, Projects: config.NewProjectStore(registry), Tests: testslot.New(s.T().TempDir()), Now: s.Clock.Now,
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
	for h, harness := range []string{"claude", "opencode"} {
		for row, runner := range []struct { name string; language profile.Language; folder string }{
			{name: "nested Vitest", language: profile.LanguageNode, folder: "web"},
			{name: "Vitest dir override", language: profile.LanguageNode, folder: "web"},
			{name: "root Vitest", language: profile.LanguageNode},
			{name: "Go", language: profile.LanguageGo},
			{name: "Python", language: profile.LanguagePython},
		} {
			if row%2 != h {
				continue
			}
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
	for h, harness := range []string{"claude", "opencode"} {
		for row, invalid := range []string{"malformed name", "Go grammar", "retained file", "missing working evidence", "missing index evidence", "changed evidence", "missing profile", "mixed folders", "missing source"} {
			if row%2 != h {
				continue
			}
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
	for h, harness := range []string{"claude", "opencode"} {
		for row, changed := range []string{"issue", "proposal", "corrections", "HEAD", "working evidence"} {
			if row%2 != h {
				continue
			}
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
	for h, harness := range []string{"claude", "opencode"} {
		for row, changed := range []string{"unstaged red", "unstaged retained", "staged red", "staged retained", "assume unchanged", "skip worktree", "symlink file", "symlink directory", "deleted working", "deleted index", "index symlink mode", "working executable mode", "new registered input", "committed evidence"} {
			if row%2 != h {
				continue
			}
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
	for h, harness := range []string{"claude", "opencode"} {
		for row, change := range []string{"nested web", "node root", "go root", "python root", "dir override",
			"remote SHA", "latest FAIL", "missing verdict", "dropped ID", "swapped ID", "swapped file", "swapped class", "ownership",
			"manual summary", "manual case", "reproofs", "pending integration", "malformed Node", "wrong Node grammar",
			"unrelated retained file", "mixed selected folders", "missing profile", "invalid dir", "Go rejects Node", "Python rejects Node"} {
			if row%2 != h {
				continue
			}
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
	for h, harness := range []string{"claude", "opencode"} {
		for row, mode := range []string{"pass", "missing", "flaky", "custom"} {
			if row%2 != h {
				continue
			}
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

func (s *GateTestSuite) TestGate_ManualQARepoHasTheLowerDiffCoverageFloor() {
	s.useManualQARepo()
	head := s.provenRed(map[string]string{".stub/diff-cover.json": `{"lines":10,"missing":4,"percent":60}`})

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Contains(checkOf(verdict, gate.CheckDiffCoverage).Detail, "floor 50%")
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

func (s *GateTestSuite) TestGate_CancelRemovesWorktrees() {
	head := s.provenRed(map[string]string{".stub/sleep": "x\n"})
	// The deadline fires once the gate starts its test run, which the stub's sleep holds: a fixed deadline can fire
	// in the gate's pre-checks under load, before any worktree exists.
	ctx := &firedDeadline{Context: s.Ctx, done: make(chan struct{})}
	defer ctx.fire()
	testRun := filepath.Join(engine.RunFolder(s.base), "gate", gateRepo, "head")
	go func() {
		defer ctx.fire()
		for range 600 {
			if _, err := os.Stat(testRun); err == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	_, err := s.uc.Run(ctx, gateKey, gateRepo, head)

	s.Require().ErrorIs(err, context.DeadlineExceeded)
	s.Equal(0, s.CountRows("verdict"))
}

// firedDeadline is a context whose deadline the test fires: after fire, Done is closed and Err is
// context.DeadlineExceeded, as when a real deadline passes.
type firedDeadline struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func (c *firedDeadline) Done() <-chan struct{} { return c.done }

func (c *firedDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *firedDeadline) fire() { c.once.Do(func() { close(c.done) }) }
func (s *GateTestSuite) installGitWrapper(body string) (string, string) {
	realGit, err := exec.LookPath("git")
	s.Require().NoError(err)
	binDir := s.T().TempDir()
	logPath := filepath.Join(binDir, "git.log")
	script := fmt.Sprintf("#!/bin/sh\nreal_git=%q\nlog=%q\nsub=\"\"\nprev=\"\"\nfor a in \"$@\"; do\n  if [ \"$prev\" = \"worktree\" ] && [ -z \"$sub\" ]; then sub=\"$a\"; fi\n  prev=\"$a\"\ndone\n%s\n", realGit, logPath, body)
	s.Require().NoError(os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755))
	s.T().Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return realGit, logPath
}

func (s *GateTestSuite) lockedWorktreeCancelCheck(removeDir bool) {
	head := s.provenRed(nil)
	locked := filepath.Join(s.checkout, ".git", "worktrees", "head", "locked")
	extraAction := ""
	if removeDir {
		extraAction = `
      wt=""
      after_dash=0
      for a in "$@"; do
        if [ "$after_dash" = 1 ] && [ -z "$wt" ]; then wt="$a"; fi
        if [ "$a" = "--" ]; then after_dash=1; fi
      done
      case "$wt" in */head) rm -rf "$wt" ;; esac`
	}
	ready := filepath.Join(s.T().TempDir(), "ready")
	body := fmt.Sprintf(`is_head=0
for a in "$@"; do
  case "$a" in */head) is_head=1 ;; esac
done
if [ "$sub" = "add" ] && [ "$is_head" = 1 ]; then
  "$real_git" "$@"
  code=$?
  printf 'worktree %%s\t%%s\texit=%%d\n' "$sub" "$*" "$code" >> "$log"
  if [ "$code" -eq 0 ]; then
    printf 'initializing\n' > %q%s
    : > %q
    exec sleep 30
  fi
  exit "$code"
fi
if [ "$sub" = "remove" ] || [ "$sub" = "prune" ]; then
  "$real_git" "$@"
  code=$?
  printf 'worktree %%s\t%%s\texit=%%d\n' "$sub" "$*" "$code" >> "$log"
  exit "$code"
fi
exec "$real_git" "$@"`, locked, extraAction, ready)
	_, logPath := s.installGitWrapper(body)
	ctx, cancel := context.WithCancel(s.Ctx)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, runErr := s.uc.Run(ctx, gateKey, gateRepo, head)
		errCh <- runErr
	}()
	waitDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(waitDeadline) {
		if _, statErr := os.Stat(ready); statErr == nil {
			break
		}
		select {
		case runErr := <-errCh:
			s.Require().FailNowf("gate exited before ready marker appeared", "err=%v", runErr)
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	_, statErr := os.Stat(ready)
	s.Require().NoError(statErr, "ready marker did not appear within 30s")
	cancel()
	err := <-errCh

	s.Require().ErrorIs(err, context.Canceled)
	s.Equal(0, s.CountRows("verdict"))
	raw, readErr := os.ReadFile(logPath)
	s.Require().NoError(readErr)
	logLines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var addOK, doubleForceRemoveOK, pruneOK bool
	for _, line := range logLines {
		if strings.HasPrefix(line, "worktree add\t") && strings.HasSuffix(line, "\texit=0") {
			addOK = true
		}
		if strings.HasPrefix(line, "worktree remove\t") && strings.Contains(line, "worktree remove --force --force") && strings.HasSuffix(line, "\texit=0") {
			doubleForceRemoveOK = true
		}
		if strings.HasPrefix(line, "worktree prune\t") && strings.HasSuffix(line, "\texit=0") {
			pruneOK = true
		}
	}
	s.True(addOK, "wrapper did not log a completed head worktree add:\n%s", string(raw))
	s.True(doubleForceRemoveOK, "wrapper did not log worktree remove --force --force exiting 0:\n%s", string(raw))
	s.True(pruneOK, "wrapper did not log worktree prune exiting 0:\n%s", string(raw))
	s.NoFileExists(locked)
	out := s.git(s.checkout, "worktree", "list", "--porcelain")
	s.Equal(1, strings.Count(out, "worktree "), "the gate left a temporary worktree behind:\n%s", out)
}

func (s *GateTestSuite) TestGate_CancelDuringLockedWorktreeAddRemovesWorktree() {
	// prevents single --force removal from leaving locked initializing gate worktrees behind
	s.lockedWorktreeCancelCheck(false)
}

func (s *GateTestSuite) TestGate_CancelDuringLockedWorktreeWithoutDirectoryRemovesWorktree() {
	// prevents locked worktree entries whose checkout folder is already gone from surviving cleanup
	s.lockedWorktreeCancelCheck(true)
}

func (s *GateTestSuite) TestGate_WorktreeFailureLabelsSubcommand() {
	// prevents git worktree errors from hiding whether add, remove or prune failed
	head := s.provenRed(nil)
	s.installGitWrapper(`case "$sub" in
  add) echo "add boom" >&2; exit 128 ;;
  remove) echo "remove boom" >&2; exit 128 ;;
  prune) echo "prune boom" >&2; exit 128 ;;
esac
exec "$real_git" "$@"`)
	var buf bytes.Buffer
	logger := zerolog.New(&buf).Level(zerolog.TraceLevel)
	previous := log.Logger
	log.Logger = logger
	defer func() { log.Logger = previous }()

	verdict := s.runGate(head)

	check := checkOf(verdict, gate.CheckTestsPass)
	s.Equal(domain.CheckCouldNotRun, check.Status)
	s.Contains(check.Detail, "git worktree add:")
	s.Contains(check.Detail, "add boom")
	logs := buf.String()
	s.Contains(logs, "git worktree remove:")
	s.Contains(logs, "remove boom")
	s.Contains(logs, "git worktree prune:")
	s.Contains(logs, "prune boom")
}

func (s *GateTestSuite) TestGate_WorktreeCleanupFailureAfterAddLabelsSubcommands() {
	// prevents cleanup warning logs from hiding remove or prune subcommands after a real worktree add
	head := s.provenRed(nil)
	wtFile := filepath.Join(s.T().TempDir(), "wt.path")
	body := fmt.Sprintf(`if [ "$sub" = "add" ]; then
  after_dash=0
  wt=""
  for a in "$@"; do
    if [ "$after_dash" = 1 ] && [ -z "$wt" ]; then wt="$a"; fi
    if [ "$a" = "--" ]; then after_dash=1; fi
  done
  printf '%%s\n' "$wt" >> %q
  exec "$real_git" "$@"
fi
case "$sub" in
  remove) echo "remove boom" >&2; exit 128 ;;
  prune) echo "prune boom" >&2; exit 128 ;;
esac
exec "$real_git" "$@"`, wtFile)
	realGit, _ := s.installGitWrapper(body)
	defer func() {
		raw, err := os.ReadFile(wtFile)
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if line == "" {
					continue
				}
				clean := exec.Command(realGit, "-C", s.checkout, "worktree", "remove", "--force", "--force", "--", line)
				s.NoError(clean.Run())
			}
		}
		prune := exec.Command(realGit, "-C", s.checkout, "worktree", "prune")
		s.NoError(prune.Run())
	}()
	var buf bytes.Buffer
	logger := zerolog.New(&buf).Level(zerolog.TraceLevel)
	previous := log.Logger
	log.Logger = logger
	defer func() { log.Logger = previous }()

	verdict := s.runGate(head)

	s.True(verdict.Passed(), "%+v", verdict.Checks)
	logs := buf.String()
	s.Contains(logs, "git worktree remove:")
	s.Contains(logs, "remove boom")
	s.Contains(logs, "git worktree prune:")
	s.Contains(logs, "prune boom")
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

// fails when assertion proof executes tests outside its selected cases or starts coverage tools.
func TestRed_BaseSelection(t *testing.T) {
	type runnerCase struct {
		File     string
		Class    string
		Name     string
		Selected bool `json:"-"`
		Skipped  bool `json:",omitempty"`
	}
	goMarker := "module example.test/app\n"
	pyMarker := "[project]\nname = 'app'\nversion = '1.0'\n"
	const (
		goA = "a/calc_test.go"
		goB = "b/calc_test.go"
		goC = "c/calc_test.go"
		pkgA = "example.test/app/a"
		pkgB = "example.test/app/b"
		pkgC = "example.test/app/c"
	)
	goCases := []runnerCase{
		{File: goA, Class: pkgA, Name: "TestAdd", Selected: true},
		{File: goA, Class: pkgA, Name: "TestAddMore"},
		{File: goB, Class: pkgB, Name: "TestSubtract", Selected: true},
		{File: goB, Class: pkgB, Name: "TestAdd"},
		{File: goC, Class: pkgC, Name: "TestAdd"},
	}
	nodeCases := []runnerCase{
		{File: "a.test.js", Class: "math", Name: "adds [x].", Selected: true},
		{File: "a.test.js", Class: "math", Name: "adds xZ"},
		{File: "a.test.js", Class: "other math", Name: "adds [x]."},
		{File: "a.test.js", Class: "math", Name: "subtracts (y)?"},
		{File: "b.test.js", Class: "math", Name: "adds [x]."},
		{File: "b.test.js", Class: "math", Name: "subtracts (y)?", Selected: true},
		{File: "extra/a.test.js", Class: "math", Name: "adds [x]."},
	}
	for _, tc := range []struct {
		name     string
		runner   string
		marker   string
		content  string
		cases    []runnerCase
		override bool
	}{
		{name: "GoPackages", runner: "go", marker: "go.mod", content: goMarker, cases: goCases},
		{name: "GoSubtests", runner: "go", marker: "go.mod", content: goMarker, cases: []runnerCase{
			{File: goA, Class: pkgA, Name: "TestTree/alpha[1]/leaf.a", Selected: true},
			{File: goA, Class: pkgA, Name: "TestTree/alpha[1]/leaf.b"},
			{File: goA, Class: pkgA, Name: "TestTree/beta/leaf.a"},
			{File: goA, Class: pkgA, Name: "TestTree/beta/leaf.b", Selected: true},
			{File: goA, Class: pkgA, Name: "TestTree/alpha1/leaf.a"},
			{File: goA, Class: pkgA, Name: "TestTree/alpha[1]/leafZa"},
		}},
		{name: "Pytest", runner: "uv", marker: "pyproject.toml", content: pyMarker, cases: []runnerCase{
			{File: "test_a.py", Class: "test_a.TestMath", Name: "test_add[x+1]", Selected: true},
			{File: "test_a.py", Class: "test_a.TestMath", Name: "test_add[x+2]"},
			{File: "test_a.py", Class: "test_a.TestOtherMath", Name: "test_add[x+1]"},
			{File: "test_b.py", Class: "test_b.TestMath", Name: "test_add[x+1]"},
			{File: "test_b.py", Class: "test_b.TestMath", Name: "test_subtract", Selected: true},
		}},
		{name: "Vitest", runner: "vitest", marker: "package.json", content: `{"devDependencies":{"vitest":"5.1.0"}}`, cases: nodeCases},
		{name: "NodeTest", runner: "node", marker: "package.json", content: `{}`, cases: nodeCases},
		{name: "SkippedCase", runner: "go", marker: "go.mod", content: goMarker, cases: []runnerCase{
			{File: goA, Class: pkgA, Name: "TestAdd", Selected: true, Skipped: true},
			{File: goA, Class: pkgA, Name: "TestAddMore"},
		}},
		{name: "CustomOverride", runner: "go", marker: "go.mod", content: goMarker, cases: goCases, override: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := new(GateTestSuite)
			s.SetT(t)
			s.SetupTest()
			defer s.TearDownTest()

			tools := t.TempDir()
			trace := filepath.Join(tools, "executed")
			require.NoError(t, os.WriteFile(trace, nil, 0o600))
			body, err := json.Marshal(tc.cases)
			require.NoError(t, err)
			var nativeRunner string
			if tc.runner == "go" || tc.runner == "node" {
				nativeRunner, err = exec.LookPath(tc.runner)
				require.NoError(t, err)
			}
			runner := fmt.Sprintf(`#!/usr/bin/env python3
import json
import os
import pathlib
import re
import sys
import xml.etree.ElementTree as xml

tools = pathlib.Path(__file__).parent
tool = pathlib.Path(__file__).name
args = sys.argv[1:]
cases = json.loads(%q)
runner = %q
native_runner = %q
cwd = pathlib.Path.cwd()

if tool == "node" and args[:1] == ["--expose-internals"]:
    os.execv(native_runner, [native_runner, *args])
if tool == "go" and (args in (["env", "GOFLAGS"], ["env", "GOVERSION"]) or
                     args[:3] == ["list", "-e", "-json=ImportPath,TestGoFiles,XTestGoFiles"]):
    os.execv(native_runner, [native_runner, *args])

def trace(line):
    with (tools / "executed").open("a") as f:
        print(line, file=f)

def option(*names):
    for i, arg in enumerate(args):
        for name in names:
            if arg == name and i + 1 < len(args):
                return args[i + 1]
            if arg.startswith(name + "="):
                return arg[len(name) + 1:]
    return ""

if any("gocover-cobertura" in arg or "pytest-cov" in arg or "c8@" in arg
       or arg.startswith(("-cover", "--cov")) for arg in args):
    trace("coverage")

junit = option("--junitfile", "--junitxml", "--outputFile.junit")
if not junit:
    destinations = []
    for i, arg in enumerate(args):
        if arg == "--test-reporter-destination":
            destinations.append(args[i + 1])
        elif arg.startswith("--test-reporter-destination="):
            destinations.append(arg.split("=", 1)[1])
    junit = next((d for d in destinations if d not in ("stdout", "stderr")), "")
if not junit:
    sys.exit(0)
if tool == "owner-test":
    trace("custom override")

def go_matches(case):
    if not any(arg == "./..." or arg == case["Class"]
               or (arg.startswith("./") and (cwd / arg).resolve() == (cwd / case["File"]).parent)
               for arg in args):
        return False
    pattern = option("-run", "--run")
    actual = case["Name"].split("/")
    for branch in re.split(r"(?<!\\)\|", pattern):
        parts = re.split(r"(?<!\\)/", branch)
        if len(parts) <= len(actual) and all(re.search(p, a) for p, a in zip(parts, actual)):
            return True
    return False

def pytest_matches(case):
    nodes = [arg for arg in args if ".py" in arg and (arg.endswith(".py") or ".py::" in arg)]
    file = (cwd / case["File"]).resolve()
    class_name = case["Class"].split(".")[1:]
    case_path = "::".join(class_name + [case["Name"]])
    for node in nodes:
        filename, _, selected = node.partition("::")
        if (cwd / filename).resolve() == file and (
            not selected or case_path == selected or case_path.startswith((selected + "[", selected + "::"))
        ):
            return True
    return not nodes

def node_matches(case):
    files = [a for a in args if a.endswith(".js")]
    absolute = str((cwd / case["File"]).resolve())
    if files and not any((f in absolute if runner == "vitest" else absolute == str((cwd / f).resolve())) for f in files):
        return False
    pattern = option("--testNamePattern", "--test-name-pattern", "-t")
    if runner == "node" and pattern.startswith("/") and pattern.endswith("/"):
        pattern = pattern[1:-1]
    separator = " > " if runner == "vitest" else " "
    full_name = case["Class"] + separator + case["Name"]
    return not pattern or re.search(pattern, full_name) or (runner == "node" and re.search(pattern, case["Name"]))

suite = xml.Element("testsuite")
failed = False
for case in cases:
    file, classname, name = case["File"], case["Class"], case["Name"]
    if not (cwd / file).is_file():
        continue
    matches = {"go": go_matches, "uv": pytest_matches}.get(runner, node_matches)
    if tool != "owner-test" and not matches(case):
        continue
    trace(file + ": " + classname + " " + name)
    if runner == "vitest":
        element = xml.SubElement(suite, "testcase", classname=file, name=classname + " > " + name)
    elif runner == "node":
        element = xml.SubElement(suite, "testcase", file=str(cwd / file), classname=classname, name=name)
    else:
        element = xml.SubElement(suite, "testcase", classname=classname, name=name)
    if case.get("Skipped"):
        xml.SubElement(element, "skipped")
    else:
        xml.SubElement(element, "failure", type="AssertionError", message="AssertionError: wrong total")
        failed = True
xml.ElementTree(suite).write(junit, encoding="utf-8")
sys.exit(int(failed))
`, string(body), tc.runner, nativeRunner)
			for _, tool := range []string{"go", "uv", "node", "npm", "npx", "owner-test"} {
				require.NoError(t, os.WriteFile(filepath.Join(tools, tool), []byte(runner), 0o700))
			}
			t.Setenv("PATH", fmt.Sprintf("%s%c%s", tools, os.PathListSeparator, os.Getenv("PATH")))

			const folder = "app"
			overrides := map[string]string{"dir": folder}
			if tc.override {
				overrides["test"] = "owner-test --junitfile {junit}"
			}
			s.registry.Projects[0].Repos[0].ProfileOverrides = overrides
			s.uc = usecase.NewGate(usecase.GateData{
				Registry: s.registry, Runs: s.runs, Verdicts: s.verdicts,
				Checker: gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: gateTimeout}), Now: s.Clock.Now,
			})
			baseline := s.commit("nested test project", map[string]string{filepath.Join(folder, tc.marker): tc.content})
			files := make(map[string]string)
			var owned, executed, ids []string
			var refs []engine.TestRef
			var skipped string
			for _, c := range tc.cases {
				file := filepath.Join(folder, c.File)
				if _, exists := files[file]; !exists {
					files[file] = "\n"
					owned = append(owned, file)
					switch tc.runner {
					case "go":
						files[file] = fmt.Sprintf("package %s\n\nimport \"testing\"\n", filepath.Base(filepath.Dir(c.File)))
						if tc.name == "GoSubtests" {
							files[file] = `package a

import "testing"

func TestTree(t *testing.T) {
	for _, group := range []struct {
		branch string
		leaves []string
	}{
		{branch: "alpha[1]", leaves: []string{"leaf.a", "leaf.b", "leafZa"}},
		{branch: "beta", leaves: []string{"leaf.a", "leaf.b"}},
		{branch: "alpha1", leaves: []string{"leaf.a"}},
	} {
		t.Run(group.branch, func(t *testing.T) {
			for _, leaf := range group.leaves {
				t.Run(leaf, func(t *testing.T) { t.Error("wrong total") })
			}
		})
	}
}
`
						}
					case "node":
						source := strings.Builder{}
						source.WriteString("const { describe, it } = require('node:test');\nconst assert = require('node:assert/strict');\n")
						for _, class := range []string{"math", "other math"} {
							var declarations strings.Builder
							for _, test := range tc.cases {
								if test.File == c.File && test.Class == class {
									fmt.Fprintf(&declarations, "  it(%q, () => assert.equal(1, 2));\n", test.Name)
								}
							}
							if declarations.Len() > 0 {
								fmt.Fprintf(&source, "describe(%q, () => {\n%s});\n", class, declarations.String())
							}
						}
						files[file] = source.String()
					}
				}
				if tc.runner == "go" && tc.name != "GoSubtests" {
					files[file] = fmt.Sprintf("%s\nfunc %s(t *testing.T) { t.Error(\"wrong total\") }\n", files[file], c.Name)
				}
				if !c.Selected {
					continue
				}
				id := fmt.Sprintf("%s.%s", c.Class, c.Name)
				if tc.marker == "package.json" {
					id = fmt.Sprintf("%s > %s > %s", c.File, c.Class, c.Name)
				}
				kind := engine.KindHappy
				if len(refs) > 0 {
					kind = engine.KindEdge
				}
				refs = append(refs, engine.TestRef{
					ID: fmt.Sprintf("T%d", len(refs)+1), File: file, JUnitName: id,
					Kind: kind, Level: engine.LevelIntegration,
				})
				ids = append(ids, id)
				executed = append(executed, fmt.Sprintf("%s: %s %s", c.File, c.Class, c.Name))
				if c.Skipped {
					skipped = id
				}
			}
			s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
				{ID: "AC1", Text: "scoped assertions", HasInputs: len(refs) > 1, Tests: refs},
			}})
			s.writeQATests(owned...)
			head := s.commit("owned tests and decoys", files)

			proof, err := s.uc.Red(s.Ctx, gateKey, gateRepo, head)

			output, readErr := os.ReadFile(trace)
			require.NoError(t, readErr)
			stored, storeErr := s.runs.Repos(s.Ctx, gateKey)
			require.NoError(t, storeErr)
			if tc.override {
				require.ErrorContains(t, err, "override")
				require.NotContains(t, string(output), "custom override")
				require.Empty(t, stored)
				return
			}
			if skipped != "" {
				s.requireNotRed(err, skipped, "skipped")
			} else {
				require.NoError(t, err, "executed:\n%s", output)
				require.ElementsMatch(t, ids, proof.TestIDs)
				require.Len(t, stored, 1)
				require.ElementsMatch(t, ids, stored[0].RedTestIDs)
				require.Equal(t, baseline, stored[0].RedBaseSHA)
				require.Equal(t, head, stored[0].RedTestsSHA)
			}
			require.ElementsMatch(t, executed, strings.FieldsFunc(string(output), func(r rune) bool { return r == '\n' }))
		})
	}
}

// fails when ambiguous assertion scope reaches installation or test execution.
func TestRed_AssertionScopeRefusesAmbiguousSelections(t *testing.T) {
	const (
		goModule    = "module example.test/app\n"
		nodePackage = "{}"
	)
	for _, tc := range []struct {
		name       string
		marker     string
		content    string
		assertions []engine.TestRef
		extraFile  string
		reason     string
	}{
		{
			name: "same_identity_in_two_files", marker: "go.mod", content: goModule,
			assertions: []engine.TestRef{
				{File: "a_test.go", JUnitName: "example.test/app.TestAdd"},
				{File: "b_test.go", JUnitName: "example.test/app.TestAdd"},
			},
			reason: `refers to both "a_test.go" and "b_test.go"`,
		},
		{
			name: "go_identity_names_another_package", marker: "go.mod", content: goModule,
			assertions: []engine.TestRef{{File: "calc/add_test.go", JUnitName: "example.test/app/other.TestAdd"}},
			reason: `to package "example.test/app/calc"`,
		},
		{
			name: "go_empty_subtest_segment_would_match_siblings", marker: "go.mod", content: goModule,
			assertions: []engine.TestRef{{File: "a_test.go", JUnitName: "example.test/app.TestAdd//zero"}},
			reason: `empty Go test path segment`,
		},
		{
			name: "pytest_identity_names_another_module", marker: "pyproject.toml", content: "[project]\nname = 'app'\nversion = '1.0'\n",
			assertions: []engine.TestRef{{File: "test_calc.py", JUnitName: "test_other.test_add[item]"}},
			reason: `cannot map pytest identity "test_other.test_add[item]"`,
		},
		{
			name: "node_flat_and_nested_names_collide", marker: "package.json", content: nodePackage,
			assertions: []engine.TestRef{
				{File: "calc.test.js", JUnitName: "calc.test.js > math > adds"},
				{File: "calc.test.js", JUnitName: "calc.test.js > math adds"},
			},
			reason: `ambiguous Node title "math adds"`,
		},
		{
			name: "vitest_decoy_cannot_be_excluded_literally", marker: "package.json", content: `{"devDependencies":{"vitest":"5.1.0"}}`,
			assertions: []engine.TestRef{{File: "calc.test.js", JUnitName: "calc.test.js > math > adds"}},
			extraFile: "extra[1]/calc.test.js",
			reason: `cannot exclude "extra[1]/calc.test.js" exactly`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, out := t.TempDir(), t.TempDir()
			for _, tool := range []string{"go", "uv", "node", "npm", "npx", "uvx"} {
				require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n: > \"${0%/*}/started\"\nexit 99\n"), 0o700))
			}
			t.Setenv("PATH", fmt.Sprintf("%s%c%s", bin, os.PathListSeparator, os.Getenv("PATH")))
			s := new(GateTestSuite)
			s.SetT(t)
			s.SetupTest()
			defer s.TearDownTest()
			baseline := map[string]string{tc.marker: tc.content}
			if tc.extraFile != "" {
				baseline[tc.extraFile] = "\n"
			}
			s.commit("test profile", baseline)
			var files []string
			inputs := make(map[string]string)
			for i, ref := range tc.assertions {
				ref.ID = fmt.Sprintf("T%d", i+1)
				ref.Level, ref.Kind = engine.LevelIntegration, engine.KindHappy
				tc.assertions[i] = ref
				if _, exists := inputs[ref.File]; !exists {
					files = append(files, ref.File)
					inputs[ref.File] = "\n"
				}
			}
			s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
				{ID: "AC1", Text: "refuse ambiguous assertion scope", Tests: tc.assertions},
			}})
			s.writeQATests(files...)
			head := s.commit("ambiguous test selection", inputs)

			_, err := gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: gateTimeout}).Red(s.Ctx, gate.RedData{
				Checkout: s.checkout, SHA: head, RunBase: s.base, Out: out,
			})

			require.ErrorIs(t, err, profile.ErrCouldNotRun)
			require.ErrorContains(t, err, tc.reason)
			require.NoFileExists(t, filepath.Join(out, "red", "junit.xml"))
			require.NoFileExists(t, filepath.Join(bin, "started"))
		})
	}
}

// fails when native discovery broadens a selected assertion case.
func TestRed_AssertionDiscoveryKeepsExactScope(t *testing.T) {
	node, err := exec.LookPath("node")
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		baseline map[string]string
		file     string
		source   string
		identity string
		refusal  string
	}{
		{
			name: "vitest_substring_in_decoy_directory",
			baseline: map[string]string{
				"package.json":                 `{"devDependencies":{"vitest":"5.1.0"}}`,
				"fixtures/a.test.js/b.test.js": "decoy\n",
			},
			file: "a.test.js", source: "selected\n", identity: "a.test.js > math > adds",
		},
		{
			name: "node_unselected_flat_name_collides",
			baseline: map[string]string{"package.json": "{}"},
			file: "a.test.js", identity: "a.test.js > math > adds",
			source: `const { describe, it } = require('node:test');
describe('math', () => { it('adds', () => {}); });
it('math adds', () => {});
`,
			refusal: `ambiguous Node title "math adds"`,
		},
		{
			name: "pytest_bare_function_collects_two_parameters",
			baseline: map[string]string{"pyproject.toml": "[project]\nname = 'app'\nversion = '1.0'\n"},
			file: "test_calc.py", source: "\n", identity: "test_calc.test_add",
			refusal: "Cannot scope pytest assertions exactly",
		},
		{
			name: "go_unowned_external_package_duplicates_root",
			baseline: map[string]string{
				"go.mod":        "module example.test/app\n",
				"decoy_test.go": "package app_test\nimport \"testing\"\nfunc TestAdd(t *testing.T) { t.Error(\"decoy\") }\n",
			},
			file: "owned_test.go", identity: "example.test/app.TestAdd",
			source:  "package app\nimport \"testing\"\nfunc TestAdd(t *testing.T) { t.Error(\"selected\") }\n",
			refusal: `cannot scope Go test root TestAdd`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := new(GateTestSuite)
			s.SetT(t)
			s.SetupTest()
			defer s.TearDownTest()
			s.commit("native project and decoys", tc.baseline)
			s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
				{ID: "AC1", Text: "exact discovery", Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelIntegration, Kind: engine.KindHappy, File: tc.file, JUnitName: tc.identity},
				}},
			}})
			s.writeQATests(tc.file)
			head := s.commit("owned test", map[string]string{tc.file: tc.source})
			bin, out := t.TempDir(), t.TempDir()
			var nativeGo string
			if tc.file == "owned_test.go" {
				var err error
				nativeGo, err = exec.LookPath("go")
				require.NoError(t, err)
			}
			runner := fmt.Sprintf(`#!/usr/bin/env python3
import importlib
import os
from pathlib import Path
import sys
from types import SimpleNamespace as NS
import xml.etree.ElementTree as xml

tool = Path(__file__).name
args = sys.argv[1:]
if tool == "npm":
    sys.exit(0)
if tool == "node" and "-e" in args:
    os.execv(%[1]q, [%[1]q, *args])
if tool == "go" and (args in (["env", "GOFLAGS"], ["env", "GOVERSION"]) or
                     args[:3] == ["list", "-e", "-json=ImportPath,TestGoFiles,XTestGoFiles"]):
    os.execv(%[2]q, [%[2]q, *args])
if tool == "uv" and "-p" in args:
    # Model pytest's collection hook; run the guard delivered to the runner.
    def refuse(message, returncode):
        print(message)
        sys.exit(returncode)
    sys.modules["pytest"] = NS(exit=refuse, ExitCode=NS(USAGE_ERROR=3))
    hook = importlib.import_module(args[args.index("-p") + 1])
    request = args[args.index("--") + 1:]
    hook.pytest_collection_finish(NS(config=NS(args=request), items=[
        NS(nodeid="test_calc.py::test_add[x+1]"), NS(nodeid="test_calc.py::test_add[x+2]")
    ]))
with Path(__file__).with_name("executed").open("a") as trace:
    if tool != "npx":
        print(tool, file=trace)
        sys.exit(99)
    root = Path.cwd()
    suffix = Path(args[-1]).resolve().relative_to(root).as_posix()
    excludes = {arg.removeprefix("--exclude=") for arg in args if arg.startswith("--exclude=")}
    suite = xml.Element("testsuite")
    for file in sorted(root.rglob("*.test.js")):
        rel = file.relative_to(root).as_posix()
        if not file.is_file() or suffix not in rel or str(file) in excludes:
            continue
        print(rel, file=trace)
        case = xml.SubElement(suite, "testcase", classname=rel, name="math > adds")
        xml.SubElement(case, "failure", type="AssertionError")
    junit = next(arg.split("=", 1)[1] for arg in args if arg.startswith("--outputFile.junit="))
    xml.ElementTree(suite).write(junit)
sys.exit(1)
`, node, nativeGo)
			for _, tool := range []string{"npm", "npx", "node", "go", "uv"} {
				require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte(runner), 0o700))
			}
			t.Setenv("PATH", fmt.Sprintf("%s%c%s", bin, os.PathListSeparator, os.Getenv("PATH")))

			result, err := gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: gateTimeout}).Red(s.Ctx, gate.RedData{
				Checkout: s.checkout, SHA: head, RunBase: s.base, Out: out,
			})

			trace := filepath.Join(bin, "executed")
			if tc.refusal == "" {
				require.NoError(t, err)
				require.Equal(t, []string{tc.identity}, result.Proof.TestIDs)
				executed, err := os.ReadFile(trace)
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("%s\n", tc.file), string(executed))
				return
			}
			require.ErrorIs(t, err, profile.ErrCouldNotRun)
			if tc.file == "test_calc.py" {
				report, err := os.ReadFile(filepath.Join(out, "red", "test.log"))
				require.NoError(t, err)
				require.Contains(t, string(report), tc.refusal)
			} else if tc.file == "a.test.js" {
				report, err := os.ReadFile(filepath.Join(out, "red", "node-scope-1.log"))
				require.NoError(t, err)
				require.Contains(t, string(report), tc.refusal)
			} else {
				require.ErrorContains(t, err, tc.refusal)
			}
			require.NoFileExists(t, trace)
		})
	}
}

// fails when discovery rejects a valid helper or allows an extra test to run.
func TestRed_AssertionScopeHonorsNativeDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		baseline map[string]string
		file     string
		source   string
		identity string
		accepted string
		refusal  string
	}{
		{
			name: "vitest_child_project_discovers_decoy",
			baseline: map[string]string{
				"package.json":                 `{"devDependencies":{"vitest":"5.1.0"}}`,
				"vitest.config.mjs":            `export default {test:{projects:["./vitest.child.config.mjs"]}};`,
				"vitest.child.config.mjs":      `export default {test:{name:"child",dir:"."}};`,
				"fixtures/a.test.js/b.test.js": "import { it } from 'vitest';\nit('adds', () => console.log('DECOY_BODY'));\n",
			},
			file: "a.test.js", identity: "a.test.js > adds",
			source:  "import { it } from 'vitest';\nit('adds', () => console.log('SELECTED_BODY'));\n",
			refusal: "Cannot scope Vitest assertions",
		},
		{
			name: "go_uses_only_active_test_files",
			baseline: map[string]string{
				"go.mod":                "module example.test/app\n",
				"check_windows_test.go": "package app_test\nimport \"testing\"\nfunc TestCheck(t *testing.T) { t.Error(\"inactive\") }\n",
			},
			file: "check_linux_test.go", identity: "example.test/app.TestCheck",
			source:   "package app\nimport \"testing\"\nfunc TestCheck(t *testing.T) { t.Error(\"selected\") }\n",
			accepted: "selected",
		},
		{
			name: "node_imported_helper_can_register_hook",
			baseline: map[string]string{
				"package.json": "{}",
				"helper.mjs":  "import { beforeEach as hook } from 'node:test';\nhook(() => console.log('HELPER_HOOK_BODY'));\n",
			},
			file: "a.test.mjs", identity: "a.test.mjs > adds",
			source: "import './helper.mjs';\nimport { it } from 'node:test';\nimport assert from 'node:assert/strict';\nit('adds', () => assert.equal(1, 2));\n",
			accepted: "HELPER_HOOK_BODY",
		},
		{
			name: "node_imported_helper_cannot_register_test",
			baseline: map[string]string{
				"package.json": "{}",
				"helper.mjs":  "import { it as register } from 'node:test';\nregister('adds', () => console.log('DECOY_BODY'));\n",
			},
			file: "a.test.mjs", identity: "a.test.mjs > adds",
			source: "import './helper.mjs';\nimport { it } from 'node:test';\nit('adds', () => console.log('SELECTED_BODY'));\n",
			refusal: "does not provide an export named 'it'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := new(GateTestSuite)
			s.SetT(t)
			s.SetupTest()
			defer s.TearDownTest()
			s.commit("native discovery context", tc.baseline)
			s.writeQATests(tc.file)
			s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
				{ID: "AC1", Text: "exact discovery", Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelIntegration, Kind: engine.KindHappy, File: tc.file, JUnitName: tc.identity},
				}},
			}})
			head := s.commit("selected test", map[string]string{tc.file: tc.source})
			bin, out := t.TempDir(), t.TempDir()
			switch tc.file {
			case "a.test.js":
				require.NoError(t, os.WriteFile(filepath.Join(bin, "npm"), []byte(`#!/bin/sh
mkdir -p node_modules/vitest
printf '{"version":"5.1.0"}' > node_modules/vitest/package.json
`), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), []byte(`#!/usr/bin/env node
const { resolve } = require('node:path');
const reporter = process.argv.find(arg => arg.startsWith('--reporter=') && arg.endsWith('.cjs'));
if (reporter) {
  new (require(reporter.slice('--reporter='.length)))().onTestRunStart([
    { moduleId: resolve('a.test.js') },
    { moduleId: resolve('fixtures/a.test.js/b.test.js') },
  ]);
}
console.log('DECOY_BODY');
process.exitCode = 1;
`), 0o700))
			case "check_linux_test.go":
				nativeGo, err := exec.LookPath("go")
				require.NoError(t, err)
				t.Setenv("GOOS", "linux")
				runner := fmt.Sprintf(`#!/usr/bin/env python3
import os
import sys
from pathlib import Path

args = sys.argv[1:]
if args[:1] in (["env"], ["list"]):
    os.execv(%[1]q, [%[1]q, *args])
junit = Path(args[args.index("--junitfile") + 1])
junit.write_text('<testsuite><testcase classname="example.test/app" name="TestCheck"><failure/></testcase></testsuite>')
print("selected")
sys.exit(1)
`, nativeGo)
				require.NoError(t, os.WriteFile(filepath.Join(bin, "go"), []byte(runner), 0o700))
			}
			t.Setenv("PATH", fmt.Sprintf("%s%c%s", bin, os.PathListSeparator, os.Getenv("PATH")))

			result, err := gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: gateTimeout}).Red(s.Ctx, gate.RedData{
				Checkout: s.checkout, SHA: head, RunBase: s.base, Out: out,
			})

			log, readErr := os.ReadFile(filepath.Join(out, "red", "test.log"))
			require.NoError(t, readErr)
			if tc.refusal == "" {
				require.NoError(t, err)
				require.Equal(t, []string{tc.identity}, result.Proof.TestIDs)
				require.Contains(t, string(log), tc.accepted)
				return
			}
			require.Error(t, err)
			require.Empty(t, result.Proof.TestIDs)
			require.Contains(t, string(log), tc.refusal)
			require.NotRegexp(t, `(?m)^(?:# )?(?:DECOY_BODY|SELECTED_BODY)\r?$`, string(log))
		})
	}
}

func TestRed_NodeSharedHookContextCannotRegisterCases(t *testing.T) {
	const (
		file = "owned.test.mjs"
		id   = "owned.test.mjs > owned"
	)
	s := new(GateTestSuite)
	s.SetT(t)
	s.SetupTest()
	defer s.TearDownTest()
	s.commit("Node hook helper", map[string]string{
		"package.json": "{}",
		"helper.mjs": `import { before, beforeEach, afterEach, after } from 'node:test';
before((context) => context.diagnostic('SHARED_BEFORE'));
beforeEach(async function (context) {
  if (typeof context.test !== 'undefined') throw Error('shared hook argument exposes case registration');
  if (typeof this?.test !== 'undefined') throw Error('shared hook receiver exposes case registration');
  if (this !== context || context.name !== 'owned' || !context.signal) throw Error('hook metadata unavailable');
  await Promise.resolve();
  context.diagnostic('SHARED_BEFORE_EACH');
});
afterEach(function (context, done) {
  queueMicrotask(() => {
    this.log('SHARED_AFTER_EACH');
    done();
  });
});
after((context) => context.diagnostic('SHARED_AFTER'));
`,
	})
	s.writeQATests(file)
	s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
		{ID: "AC1", Text: "shared hooks cannot register tests", Tests: []engine.TestRef{
			{ID: "T1", Level: engine.LevelIntegration, Kind: engine.KindHappy, File: file, JUnitName: id},
		}},
	}})
	head := s.commit("selected assertion", map[string]string{file: `import './helper.mjs';
import { it } from 'node:test';
import assert from 'node:assert/strict';
it('owned', () => {
  console.log('OWNED_ASSERTION_BODY');
  assert.equal(1, 2);
});
`})
	out := t.TempDir()

	result, err := gate.New(gate.Data{Detect: gate.DetectProfile, Timeout: gateTimeout}).Red(s.Ctx, gate.RedData{
		Checkout: s.checkout, SHA: head, RunBase: s.base, Out: out,
	})

	log, readErr := os.ReadFile(filepath.Join(out, "red", "test.log"))
	require.NoError(t, readErr)
	require.NoError(t, err, "%s", log)
	require.Equal(t, []string{id}, result.Proof.TestIDs)
	for _, marker := range []string{"SHARED_BEFORE", "SHARED_BEFORE_EACH", "SHARED_AFTER_EACH", "SHARED_AFTER", "OWNED_ASSERTION_BODY"} {
		require.Regexp(t, fmt.Sprintf(`(?m)^(?:ℹ )?%s\r?$`, marker), string(log))
	}
	report, err := os.ReadFile(filepath.Join(out, "red", "junit.xml"))
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(report), "<testcase "))
	require.Contains(t, string(report), "ERR_ASSERTION")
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

// shipUpstream commits files on main, pushes it and merges main into the run branch, keeping the branch side of a
// conflict; it returns the main commit and moves the run back to QA.
func (s *GateTestSuite) shipUpstream(files map[string]string) string {
	s.git(s.checkout, "checkout", "--quiet", "main")
	upstream := s.commit("main ships the behaviour", files)
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", "kim/acm-11")
	s.git(s.checkout, "merge", "--quiet", "--no-edit", "-X", "ours", "main")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
	return upstream
}

func (s *GateTestSuite) TestRed_ReProofAfterAMergeAcceptsAStoredRedTestThatTheMergedMainSatisfies() {
	s.commit("contract stubs", map[string]string{"src/contract.txt": "stub\n"})
	s.commitQA("acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n", nil)
	_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
	s.Require().NoError(err)
	s.commitImpl(map[string]string{"src/neg.txt": "neg\n"})
	stored, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	upstream := s.shipUpstream(map[string]string{"src/add.txt": "add upstream\n"})
	head := s.git(s.checkout, "rev-parse", "HEAD")
	handler := socket.NewRedHandler(s.uc)

	reply := handler(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(gateKey), Repo: gateRepo, SHA: head})

	s.Require().Equal(socket.CodeOK, reply.Code, reply.Error)
	s.Contains(reply.Output, fmt.Sprintf("for 1 tests:\n  %s\n", testAddNeg))
	s.Contains(reply.Output, fmt.Sprintf("satisfied-by-upstream\t%s\tupstream %s", testAdd, upstream))
	repos, err := s.runs.Repos(s.Ctx, gateKey)
	s.Require().NoError(err)
	s.Equal(stored[0].RedCriteriaTests, repos[0].RedCriteriaTests)
	s.Equal([]string{testAdd, testAddNeg}, repos[0].RedTestIDs)
	verdict := s.runGate(head)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckRedGreen).Status, checkOf(verdict, gate.CheckRedGreen).Detail)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckCriteria).Status, checkOf(verdict, gate.CheckCriteria).Detail)
	again := s.commit("builder fix after the merge", map[string]string{"src/fix.txt": "fix\n"})

	reply = handler(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(gateKey), Repo: gateRepo, SHA: again})

	s.Require().Equal(socket.CodeOK, reply.Code, reply.Error)
	s.Contains(reply.Output, fmt.Sprintf("satisfied-by-upstream\t%s\tupstream %s", testAdd, upstream))
}

func (s *GateTestSuite) TestRed_ReProofRefusesAGreenStoredRedTestThatUpstreamDoesNotSatisfy() {
	cases := []struct {
		name  string
		qa    string
		ship  map[string]string
		after  func(*GateTestSuite)
		id     string
		reason string
	}{
		{
			name: "no stored red proof",
			qa:   "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n",
			ship: map[string]string{"src/add.txt": "add upstream\n"},
			after: func(s *GateTestSuite) {
				s.commit("qa adds a test", map[string]string{addTestFile: "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\nacme.add TestAddZero needs:src/add.txt\n"})
				s.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{{ID: "AC1", Text: "adds two numbers", HasInputs: true, Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addTestFile, JUnitName: testAdd},
					{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: addTestFile, JUnitName: testAddNeg},
					{ID: "T3", Level: engine.LevelUnit, Kind: engine.KindEdge, File: addTestFile, JUnitName: "acme.add.TestAddZero"},
				}}}})
			},
			id: "acme.add.TestAddZero",
		},
		{
			name: "no default branch merge",
			qa:   "acme.add TestAdd needs:src/add.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n",
			after: func(s *GateTestSuite) {
				s.Require().NoError(s.runs.SetPhase(s.Ctx, gateKey, "qa", s.Clock.Now()))
				s.commit("qa weakens a test", map[string]string{addTestFile: "acme.add TestAdd pass\nacme.add TestAddRejectsNegative needs:src/neg.txt\n"})
			},
			id: testAdd,
		},
		{
			name: "red on the upstream commit",
			qa:   "acme.add TestAdd needs:src/add.txt\nacme.add TestAdd needs:src/contract.txt\nacme.add TestAddRejectsNegative needs:src/neg.txt\n",
			ship:   map[string]string{"src/add.txt": "add upstream\n"},
			id:     testAdd,
			reason: "so upstream",
		},
	}
	for _, tt := range cases {
		s.proofScenarioParallel(tt.name, func(s *GateTestSuite) {
			s.commit("contract stubs", map[string]string{"src/contract.txt": "stub\n"})
			s.commitQA(tt.qa, nil)
			_, err := s.uc.Red(s.Ctx, gateKey, gateRepo, s.qaSHA)
			s.Require().NoError(err)
			s.commitImpl(map[string]string{"src/neg.txt": "neg\n"})
			stored, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			if tt.ship != nil {
				s.shipUpstream(tt.ship)
			}
			if tt.after != nil {
				tt.after(s)
			}

			_, err = s.uc.Red(s.Ctx, gateKey, gateRepo, s.git(s.checkout, "rev-parse", "HEAD"))

			s.Require().ErrorIs(err, gate.ErrNotRed)
			s.Contains(err.Error(), fmt.Sprintf("%s passes on the red base", tt.id))
			s.Contains(err.Error(), tt.reason)
			again, err := s.runs.Repos(s.Ctx, gateKey)
			s.Require().NoError(err)
			s.Equal(stored, again)
		})
	}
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

func (s *GateTestSuite) TestRed_ReProofCompositionRefusalPreservesProofAndRefs() {
	for _, failure := range []string{"compiler mutation", "passing red"} {
		s.proofScenarioParallel(failure, func(s *GateTestSuite) {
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
			if failure == "passing red" {
				s.commit("the head drops the implementation", map[string]string{"src/add.txt": ""})
			}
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
	for _, change := range []string{"missing baseline", "dirty tree", "product change", "protected red", "removed test", "skipped test", "skip marker", "head fails", "missing audit", "stale audit", "custom command", "inherited filter", "old proof"} {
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
	for _, change := range []string{"head", "criteria", "proof identity"} {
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

func (f *fixturePublicationGit) ReviewComments(context.Context, gh.PRRef) ([]gh.ReviewComment, error) { return nil, nil }

func (f *fixturePublicationGit) Merge(_ context.Context, d gh.MergeData) error {
	if d.HeadSHA == "" || d.HeadSHA != f.head { return fmt.Errorf("publication head differs from the authorized commit") }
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
	for _, harness := range []string{"opencode", "claude-background"} {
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
	for _, change := range []string{"stale receipt", "changed review", "wrong coordinator", "unpassed gate"} {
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
	for _, change := range []string{"archive", "stale generation"} {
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
	for _, change := range []string{"wrong generation", "stale audits", "changed criteria", "dirty checkout"} {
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
	for _, change := range []string{"ancestor archive"} {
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

func (s *GateTestSuite) TestFixtureFinalizationRetryPreservesAnIdenticalUnselectedArchive() {
	for _,change:=range []string{"identical"} {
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

// fails when the step keeper hands the stored exit 76 of a stopped step to the next request after its pause ended (TECH-262)
func TestDetachedGate_AStoppedStepThatAnsweredPausedRunsAgainForTheNextRequest(t *testing.T) {
	for _, verb := range []string{socket.VerbGate, socket.VerbRed} {
		t.Run(verb, func(t *testing.T) {
			service := tests.NewAnsweredSteps()
			step := tests.NewPausedOnceStep(socket.Response{Output: detachedVerdict})
			handler := socket.NewDetached(service, &detachedRuns{}, time.Hour).Wrap(step.Handle)
			req := socket.Request{Verb: verb, Key: string(gateKey), Repo: gateRepo, SHA: "abc1234"}
			tests.StorePausedAnswer(t, service, handler, step, req)

			resp := handler(context.Background(), req)

			require.Equal(t, socket.CodeOK, resp.Code, resp.Error)
			require.Equal(t, detachedVerdict, resp.Output)
			require.Equal(t, int32(2), step.Starts())
		})
	}
}

func TestDetachedGate_ARerunRefusedAgainAnswersItsOwnRefusalNotTheStoredOne(t *testing.T) {
	service := tests.NewAnsweredSteps()
	step := tests.NewPausedOnceStep(socket.Response{Code: socket.CodePaused, Error: tests.FreshPausedAnswer})
	handler := socket.NewDetached(service, &detachedRuns{}, time.Hour).Wrap(step.Handle)
	tests.StorePausedAnswer(t, service, handler, step, detachedGateRequest("abc1234"))

	resp := handler(context.Background(), detachedGateRequest("abc1234"))

	require.Equal(t, socket.CodePaused, resp.Code)
	require.Equal(t, tests.FreshPausedAnswer, resp.Error)
	require.Equal(t, int32(2), step.Starts())
}

// fails when the step keeper starts the same gate a second time for a session that asks while it still runs
func TestDetachedGate_ARequestWhileTheStepRunsJoinsItAndTakesItsFreshPausedAnswer(t *testing.T) {
	var starts atomic.Int32
	release := make(chan struct{})
	handler := socket.NewDetached(context.Background(), &detachedRuns{}, time.Hour).Wrap(func(context.Context, socket.Request) socket.Response {
		starts.Add(1)
		<-release
		return socket.Response{Code: socket.CodePaused, Error: tests.FreshPausedAnswer}
	})
	waiting := make(chan socket.Response, 1)
	go func() { waiting <- handler(context.Background(), detachedGateRequest("abc1234")) }()
	require.Eventually(t, func() bool { return starts.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	restarted, leave := context.WithCancel(context.Background())
	leave()

	require.Equal(t, socket.CodeError, handler(restarted, detachedGateRequest("abc1234")).Code)
	require.Never(t, func() bool { return starts.Load() != 1 }, 300*time.Millisecond, 10*time.Millisecond)
	close(release)
	resp := <-waiting

	require.Equal(t, socket.CodePaused, resp.Code)
	require.Equal(t, tests.FreshPausedAnswer, resp.Error)
	require.Equal(t, int32(1), starts.Load())
}

func TestPausedAnswers_AnExit76AnswerIsNotedUntilTheNextAnswerOfItsRun(t *testing.T) {
	const otherKey = domain.IssueKey("ACM-12")
	for _, later := range []socket.Response{
		{Output: detachedVerdict},
		{Code: socket.CodeError, Error: "gate FAIL for acme-api at abc1234"},
	} {
		t.Run(fmt.Sprintf("code %d", later.Code), func(t *testing.T) {
			steps := socket.NewSteps()
			now := tests.PausedAnswerAt
			answer := socket.Response{Code: socket.CodePaused, Error: tests.StalePausedAnswer}
			record := socket.RecordPausedAnswers(steps, func() time.Time { return now }, func(context.Context, socket.Request) socket.Response {
				return answer
			})

			require.Equal(t, answer, record(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(gateKey)}))
			now = now.Add(time.Minute)
			record(context.Background(), socket.Request{Verb: socket.VerbRed, Key: string(otherKey)})
			require.Equal(t, map[domain.IssueKey]time.Time{gateKey: tests.PausedAnswerAt, otherKey: tests.PausedAnswerAt.Add(time.Minute)}, steps.PausedAnswers())
			answer = later

			require.Equal(t, later, record(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(gateKey)}))

			require.Equal(t, map[domain.IssueKey]time.Time{otherKey: tests.PausedAnswerAt.Add(time.Minute)}, steps.PausedAnswers())
		})
	}
}

func TestPausedAnswers_ForgettingAnOlderRefusalKeepsANewerOne(t *testing.T) {
	steps := socket.NewSteps()
	now := tests.PausedAnswerAt
	record := socket.RecordPausedAnswers(steps, func() time.Time { return now }, func(context.Context, socket.Request) socket.Response {
		return socket.Response{Code: socket.CodePaused}
	})
	record(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(gateKey)})
	now = now.Add(time.Minute)
	record(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(gateKey)})

	steps.ForgetPausedAnswer(gateKey, tests.PausedAnswerAt)
	require.Equal(t, map[domain.IssueKey]time.Time{gateKey: now}, steps.PausedAnswers())

	steps.ForgetPausedAnswer(gateKey, now)
	require.Equal(t, map[domain.IssueKey]time.Time{}, steps.PausedAnswers())
}

func TestPausedAnswers_ARunWhoseStepRunsOrThatARestartRefusedIsLeftOut(t *testing.T) {
	const strandedKey, otherKey = domain.IssueKey("ACM-21"), domain.IssueKey("ACM-22")
	now := func() time.Time { return tests.PausedAnswerAt }
	for _, tt := range []struct {
		name string
		hold func(t *testing.T, steps *socket.Steps, lane socket.HandlerFunc, started <-chan struct{}, release chan<- struct{})
	}{
		{"its step runs now", func(t *testing.T, _ *socket.Steps, lane socket.HandlerFunc, started <-chan struct{}, release chan<- struct{}) {
			done := make(chan socket.Response, 1)
			go func() { done <- lane(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(otherKey)}) }()
			t.Cleanup(func() {
				close(release)
				<-done
			})
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the step did not start")
			}
		}},
		{"a restart refused its step", func(t *testing.T, steps *socket.Steps, lane socket.HandlerFunc, _ <-chan struct{}, _ chan<- struct{}) {
			require.NoError(t, steps.Drain(context.Background()))
			require.Equal(t, socket.CodePaused, lane(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(otherKey)}).Code)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			steps := socket.NewSteps()
			started, release := make(chan struct{}, 1), make(chan struct{})
			paused := socket.RecordPausedAnswers(steps, now, func(context.Context, socket.Request) socket.Response {
				return socket.Response{Code: socket.CodePaused}
			})
			lane := socket.RecordPausedAnswers(steps, now, socket.QALane(&fixtureAcceptanceLane{}, steps, &detachedRuns{}, usecase.NewAsk(usecase.AskData{}), now,
				func(context.Context, socket.Request) socket.Response {
					started <- struct{}{}
					<-release
					return socket.Response{Output: detachedVerdict}
				}))
			for _, key := range []domain.IssueKey{strandedKey, otherKey} {
				paused(context.Background(), socket.Request{Verb: socket.VerbGate, Key: string(key)})
			}

			tt.hold(t, steps, lane, started, release)

			require.Equal(t, map[domain.IssueKey]time.Time{strandedKey: tests.PausedAnswerAt}, steps.PausedAnswers())
		})
	}
}
