package tests_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const gateBranch = "kim/acm-11"

// reviewedGate is the gate of the suite whose reviewer passed the commits reviewed, and no other.
func (s *GateTestSuite) reviewedGate(reviewed ...string) *usecase.Gate {
	s.Require().NoError(os.WriteFile(filepath.Join(engine.RunFolder(s.base), "reviewer-1.md"), []byte("# review\n"), 0o644))
	return usecase.NewGate(usecase.GateData{
		Registry: s.registry,
		Runs:     s.runs,
		Verdicts: s.verdicts,
		Checker:  gate.New(gate.Data{Detect: s.stub.Detect, Timeout: gateTimeout}),
		Review: func(_ context.Context, d transcript.ReviewData) (domain.NativeAudit, error) {
			if d.Verdict == "PASS" && d.Repo == gateRepo && slices.Contains(reviewed, d.SHA) {
				return domain.NativeAudit{}, nil
			}
			return domain.NativeAudit{}, errors.New("no reviewer PASS")
		},
		Now: s.Clock.Now,
	})
}

func (s *GateTestSuite) gatedHead() string {
	head := s.provenRed(nil)
	s.Require().True(s.runGate(head).Passed())
	return head
}

// mergeInto merges from into the run branch with the files of resolved written over the merge result.
func (s *GateTestSuite) mergeInto(from string, resolved map[string]string) string {
	cmd := exec.Command("git", "merge", "--quiet", "--no-ff", "--no-commit", from)
	cmd.Dir = s.checkout
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Kim Tester", "GIT_AUTHOR_EMAIL=kim@example.test",
		"GIT_COMMITTER_NAME=Kim Tester", "GIT_COMMITTER_EMAIL=kim@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if err := cmd.Run(); err != nil {
		s.T().Logf("the merge of %s stopped for its resolution: %v", from, err)
	}
	for rel, content := range resolved {
		s.Require().NoError(os.MkdirAll(filepath.Dir(filepath.Join(s.checkout, rel)), 0o755))
		s.Require().NoError(os.WriteFile(filepath.Join(s.checkout, rel), []byte(content), 0o644))
	}
	s.git(s.checkout, "add", "-A")
	s.git(s.checkout, "commit", "--quiet", "--no-edit", "-m", "merge the base")
	return s.git(s.checkout, "rev-parse", "HEAD")
}

// catchUp moves origin/main on with files and merges it into the run branch, resolved as resolved says.
func (s *GateTestSuite) catchUp(files, resolved map[string]string) string {
	s.git(s.checkout, "checkout", "--quiet", "main")
	s.commit("main moves on", files)
	s.git(s.checkout, "push", "--quiet", "origin", "main")
	s.git(s.checkout, "checkout", "--quiet", gateBranch)
	return s.mergeInto("origin/main", resolved)
}

func checkNames(v domain.Verdict) []string {
	names := make([]string, 0, len(v.Checks))
	for _, c := range v.Checks {
		names = append(names, c.Name)
	}
	return names
}

func (s *GateTestSuite) requireFullGate(uc *usecase.Gate, head string) {
	verdict, err := uc.Run(s.Ctx, gateKey, gateRepo, head)
	s.Require().NoError(err)
	s.Empty(verdict.MergeParent)
	s.Contains(checkNames(verdict), gate.CheckTestsPass)
	s.NotContains(checkNames(verdict), gate.CheckMergeGate)
}

func (s *GateTestSuite) TestMergeGate_CatchUpMergeRunsOnlyTheBuildAndTheTestsOfTheResolvedFolders() {
	parent := s.gatedHead()
	runs := len(s.stub.TestOuts())
	head := s.catchUp(map[string]string{"tests/notes.txt": "main\n"}, map[string]string{"tests/notes.txt": "main and branch\n"})
	second := s.git(s.checkout, "rev-parse", "HEAD^2")

	verdict, err := s.reviewedGate(parent).Run(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(head, verdict.SHA)
	s.Equal(parent, verdict.MergeParent)
	s.Equal([]string{gate.CheckMergeGate, gate.CheckBuild, gate.CheckResolvedTests}, checkNames(verdict))
	s.Equal("catch-up merge of "+domain.ShortSHA(second)+" onto gated "+domain.ShortSHA(parent)+"; resolved files: 1", checkOf(verdict, gate.CheckMergeGate).Detail)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckResolvedTests).Status)
	s.Equal([]string{"resolved"}, s.stub.TestOuts()[runs:], "only the tests of the resolved folder ran, once")
	stored, err := s.verdicts.FindBySHA(s.Ctx, gateKey, gateRepo, head)
	s.Require().NoError(err)
	s.Equal(parent, stored.MergeParent)
}

func (s *GateTestSuite) TestMergeGate_ResolvedFilesWithoutTestsRunTheBuildOnly() {
	parent := s.gatedHead()
	runs := len(s.stub.TestOuts())
	head := s.catchUp(map[string]string{"src/add.txt": "add on main\n"}, map[string]string{"src/add.txt": "add\nadd on main\n"})

	verdict, err := s.reviewedGate(parent).Run(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(domain.CheckPass, checkOf(verdict, gate.CheckBuild).Status)
	s.Equal(domain.CheckNotApplicable, checkOf(verdict, gate.CheckResolvedTests).Status)
	s.Empty(s.stub.TestOuts()[runs:])
}

func (s *GateTestSuite) TestMergeGate_AFailingResolvedTestFailsTheLightGate() {
	parent := s.gatedHead()
	head := s.catchUp(map[string]string{"tests/notes.txt": "main\n"}, map[string]string{
		"tests/notes.txt": "main and branch\n", "tests/merge_test.stub": "acme.merge TestMerge fail\n",
	})

	verdict, err := s.reviewedGate(parent).Run(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.False(verdict.Passed())
	s.Equal(domain.CheckFail, checkOf(verdict, gate.CheckResolvedTests).Status)
}

func (s *GateTestSuite) TestMergeGate_ACommitThatIsNoMergeRunsTheFullGate() {
	parent := s.gatedHead()
	head := s.commit("more", map[string]string{"src/more.txt": "more\n"})

	s.requireFullGate(s.reviewedGate(parent), head)
}

func (s *GateTestSuite) TestMergeGate_AnUngatedFirstParentRunsTheFullGate() {
	parent := s.provenRed(nil)
	head := s.catchUp(map[string]string{"tests/notes.txt": "main\n"}, map[string]string{"tests/notes.txt": "both\n"})

	s.requireFullGate(s.reviewedGate(parent), head)
}

func (s *GateTestSuite) TestMergeGate_AnUnreviewedFirstParentRunsTheFullGate() {
	s.gatedHead()
	head := s.catchUp(map[string]string{"tests/notes.txt": "main\n"}, map[string]string{"tests/notes.txt": "both\n"})

	s.requireFullGate(s.reviewedGate(), head)
}

func (s *GateTestSuite) TestMergeGate_ASecondParentFromNoBaseBranchRunsTheFullGate() {
	parent := s.gatedHead()
	s.git(s.checkout, "checkout", "--quiet", "-b", "side", "main")
	s.commit("side work", map[string]string{"tests/notes.txt": "side\n"})
	s.git(s.checkout, "checkout", "--quiet", gateBranch)
	head := s.mergeInto("side", map[string]string{"tests/notes.txt": "both\n"})

	s.requireFullGate(s.reviewedGate(parent), head)
}

func (s *GateTestSuite) TestMergeGate_AResolvedQAProofFileRunsTheFullGate() {
	parent := s.gatedHead()
	head := s.catchUp(map[string]string{addTestFile: "acme.main TestMain pass\n"}, map[string]string{addTestFile: qaTestsAdded + "acme.main TestMain pass\n"})

	s.requireFullGate(s.reviewedGate(parent), head)
}

func (s *GateTestSuite) TestMergeGate_ASecondCatchUpMergeBuildsOnTheFirstLightGate() {
	parent := s.gatedHead()
	uc := s.reviewedGate(parent)
	first := s.catchUp(map[string]string{"tests/notes.txt": "main\n"}, map[string]string{"tests/notes.txt": "both\n"})
	light, err := uc.Run(s.Ctx, gateKey, gateRepo, first)
	s.Require().NoError(err)
	s.Require().True(light.Passed())
	head := s.catchUp(map[string]string{"tests/notes.txt": "main again\n"}, map[string]string{"tests/notes.txt": "both again\n"})

	verdict, err := uc.Run(s.Ctx, gateKey, gateRepo, head)

	s.Require().NoError(err)
	s.True(verdict.Passed(), "%+v", verdict.Checks)
	s.Equal(first, verdict.MergeParent)
}
