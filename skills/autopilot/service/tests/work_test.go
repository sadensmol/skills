package tests

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/controller/cli"
)

const qaFile = "src/a/qa_test.go"

type WorkTestSuite struct {
	suite.Suite
	base string
	repo string
	head string
	incoming string
}

func TestWorkTestSuite(t *testing.T) {
	suite.Run(t, new(WorkTestSuite))
}

func (s *WorkTestSuite) git(args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", s.repo}, args...)...).CombinedOutput()
	s.Require().NoError(err, string(out))
	return strings.TrimSpace(string(out))
}

func (s *WorkTestSuite) write(path, content string) {
	s.Require().NoError(os.MkdirAll(filepath.Dir(path), 0o755))
	s.Require().NoError(os.WriteFile(path, []byte(content), 0o644))
}

func (s *WorkTestSuite) runDir() string {
	return filepath.Join(s.base, "run")
}

func (s *WorkTestSuite) SetupTest() {
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		s.T().Setenv(k, v)
	}
	s.base = s.T().TempDir()
	s.repo = filepath.Join(s.base, "api")
	s.Require().NoError(os.MkdirAll(s.repo, 0o755))
	s.git("init", "-b", "main")
	s.write(filepath.Join(s.repo, "src", "a", "x.go"), "package a\n// product\n")
	s.write(filepath.Join(s.repo, qaFile), "package a\n")
	s.git("add", ".")
	s.git("commit", "-m", "first")
	s.head = s.git("rev-parse", "HEAD")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
}

func (s *WorkTestSuite) cli(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := cli.RunEngine(args, cli.Env{}, &out, &errOut)
	return code, out.String(), errOut.String()
}

func (s *WorkTestSuite) check(role string, zones ...string) (int, string, string) {
	args := []string{"work", "check", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--role", role}
	for _, z := range zones {
		args = append(args, "--zone", z)
	}
	return s.cli(args...)
}

func (s *WorkTestSuite) TestBuilderMayChangeEverythingButQATests() {
	s.write(filepath.Join(s.repo, "src", "a", "x.go"), "package a\n// changed\n")
	s.write(filepath.Join(s.repo, "docs", "new.md"), "new\n")

	code, out, errOut := s.check("builder")

	s.Equal(0, code, errOut)
	s.Equal("work ok\n", out)
}

func (s *WorkTestSuite) TestBuilderThatTouchesAQATestFails() {
	changes := map[string]func(){
		"edit":   func() { s.write(filepath.Join(s.repo, qaFile), "package a\n// weakened\n") },
		"delete": func() { s.git("rm", "-q", qaFile) },
		"rename": func() { s.git("mv", qaFile, "src/a/renamed.go") },
		"rename onto": func() {
			s.git("rm", "-q", qaFile)
			s.git("mv", "src/a/x.go", qaFile)
		},
	}
	for name, change := range changes {
		s.Run(name, func() {
			s.SetupTest()
			change()

			code, _, errOut := s.check("builder")

			s.Equal(1, code)
			s.Contains(errOut, "QA test file edited: src/a/qa_test.go")
		})
	}
}

func (s *WorkTestSuite) TestBuilderQATestPathsCompareIgnoringCase() {
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["SRC/A/QA_TEST.GO"]}`)
	s.write(filepath.Join(s.repo, qaFile), "package a\n// weakened\n")

	code, _, errOut := s.check("builder")

	s.Equal(1, code)
	s.Contains(errOut, "QA test file edited")
}

func (s *WorkTestSuite) TestBuilderWithoutTheQATestsFileIsAnError() {
	s.Require().NoError(os.Remove(filepath.Join(s.runDir(), "qa-tests.json")))

	code, _, errOut := s.check("builder")

	s.Equal(1, code)
	s.Contains(errOut, "qa-tests.json")
}

func (s *WorkTestSuite) TestBuilderCannotChangeSupplementaryQAFiles() {
	const regression = "src/a/settings-return.regression.test.ts"
	const helper = "src/a/regression-fixture.json"
	for _, change := range []string{"edit", "delete", "rename", "helper"} {
		s.Run(change, func() {
			s.SetupTest()
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["./SRC/A/SETTINGS-RETURN.REGRESSION.TEST.TS","src/a/regression-fixture.json"]}`)
			s.write(filepath.Join(s.repo, regression), "original assertion\n")
			s.write(filepath.Join(s.repo, helper), "original fixture\n")
			s.git("add", ".")
			s.git("commit", "-m", "qa regression")
			s.head = s.git("rev-parse", "HEAD")
			switch change {
			case "edit":
				s.write(filepath.Join(s.repo, regression), "weakened assertion\n")
			case "delete":
				s.git("rm", "-q", regression)
			case "rename":
				s.git("mv", regression, "src/a/renamed.test.ts")
			case "helper":
				s.write(filepath.Join(s.repo, helper), "weakened fixture\n")
			}

			code, _, errOut := s.check("builder")

			s.Equal(1, code)
			s.Contains(errOut, "QA test file edited")
			if change == "helper" {
				s.Contains(errOut, helper)
			} else {
				s.Contains(errOut, regression)
			}
		})
	}
}

func (s *WorkTestSuite) TestQARegistersSupplementaryFilesBeforeHandoff() {
	const regression = "src/a/settings-return.regression.test.ts"
	s.write(filepath.Join(s.repo, regression), "regression assertion\n")

	code, _, errOut := s.check("qa", "src/a/**")

	s.Equal(1, code)
	s.Contains(errOut, "QA file is not listed in run/qa-tests.json")
	s.Contains(errOut, regression)
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/settings-return.regression.test.ts"]}`)

	code, out, errOut := s.check("qa", "src/a/**")

	s.Equal(0, code, errOut)
	s.Contains(out, "work ok")
}

func (s *WorkTestSuite) TestQAWritesOnlyInsideItsZones() {
	s.write(filepath.Join(s.repo, qaFile), "package a\n// corrected\n")
	s.write(filepath.Join(s.repo, "tests", "deep", "new_test.go"), "package deep\n")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go","tests/deep/new_test.go"]}`)
	code, out, errOut := s.check("qa", "src/a/qa_test.go", "tests/**")
	s.Equal(0, code, errOut)
	s.Contains(out, "work ok")

	s.write(filepath.Join(s.repo, "src", "a", "x.go"), "package a\n// product code\n")
	code, _, errOut = s.check("qa", "src/a/qa_test.go", "tests/**")
	s.Equal(1, code)
	s.Contains(errOut, "file changed outside the write zone: src/a/x.go")
	s.NotContains(errOut, "new_test.go")
}

func (s *WorkTestSuite) TestQAZonesAreRequiredAndNeverTheWholeRepo() {
	code, _, errOut := s.check("qa")
	s.Equal(1, code)
	s.Contains(errOut, "needs at least one zone")

	for _, zone := range []string{"**", "*", "./**"} {
		code, _, errOut = s.check("qa", "tests/**", zone)
		s.Equal(1, code, zone)
		s.Contains(errOut, "cannot cover the whole repo")
	}
}

func (s *WorkTestSuite) TestReaderWritesNothing() {
	code, _, errOut := s.check("reader")
	s.Equal(0, code, errOut)

	s.write(filepath.Join(s.repo, "notes.md"), "x\n")
	code, _, errOut = s.check("reader")
	s.Equal(1, code)
	s.Contains(errOut, "notes.md")
}

func (s *WorkTestSuite) TestACommitOfASubagentFailsAndDoesNotHideItsFiles() {
	s.write(filepath.Join(s.repo, "src", "b", "y.go"), "package b\n")
	s.git("add", ".")
	s.git("commit", "-m", "subagent commit")

	code, _, errOut := s.check("qa", "tests/**")

	s.Equal(1, code)
	s.Contains(errOut, "HEAD moved")
	s.Contains(errOut, "src/b/y.go")
}

func (s *WorkTestSuite) TestUsageAndUnknownRoles() {
	code, _, errOut := s.cli("work", "check", "--repo", s.repo, "--base", s.base, "--role", "builder")
	s.Equal(2, code, "--sha is required")
	s.Contains(errOut, "usage")
	code, _, _ = s.cli("work", "bogus")
	s.Equal(2, code)
	code, _, _ = s.cli("work")
	s.Equal(2, code)
	code, _, errOut = s.check("owner")
	s.Equal(1, code)
	s.Contains(errOut, `unknown role "owner"`)
	code, _, errOut = s.check("builder", "src/**")
	s.Equal(1, code)
	s.Contains(errOut, "takes no zone")
}

func (s *WorkTestSuite) mergeConflict(extra ...string) string {
	s.git("checkout", "-b", "incoming")
	s.write(filepath.Join(s.repo, qaFile), "package a\n// incoming assertion\n")
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// incoming product\n")
	s.write(filepath.Join(s.repo, "src/a/incoming-helper.json"), "incoming fixture\n")
	for _, path := range extra {
		s.write(filepath.Join(s.repo, path), "incoming QA assertion\n")
	}
	s.git("add", ".")
	s.git("commit", "-m", "incoming main")
	incoming := s.git("rev-parse", "HEAD")
	s.incoming = incoming
	s.git("update-ref", "refs/remotes/origin/main", incoming)
	s.git("checkout", "main")
	s.write(filepath.Join(s.repo, qaFile), "package a\n// branch assertion\n")
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// branch product\n")
	s.git("add", ".")
	s.git("commit", "-m", "branch")
	s.head = s.git("rev-parse", "HEAD")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`)
	s.write(filepath.Join(s.base, "incoming-qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`)
	out, err := exec.Command("git", "-C", s.repo, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
	s.Require().Error(err, string(out))
	s.Require().Contains(string(out), "CONFLICT")
	return incoming
}

func (s *WorkTestSuite) mergeHandoff() (int, string, string) {
	return s.cli("work", "merge", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--incoming", "origin/main", "--incoming-sha", s.incoming, "--incoming-qa-tests", filepath.Join(s.base, "incoming-qa-tests.json"))
}

func (s *WorkTestSuite) mergeHandoffIncoming(path string) (int, string, string) {
	return s.cli("work", "merge", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--incoming", "origin/main", "--incoming-sha", s.incoming, "--incoming-qa-tests", path)
}

func (s *WorkTestSuite) TestMergeHandoffRejectsUnboundPreCaptureQARegistration() {
	s.mergeConflict()
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// accidental QA product edit during metadata mission\n")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`)

	code, _, errOut := s.cli("work", "merge", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--incoming", "origin/main", "--incoming-sha", s.incoming)

	s.Equal(2, code, "the old metadata-before-capture protocol must not issue a receipt")
	s.Contains(errOut, "incoming-qa-tests")
}

func (s *WorkTestSuite) TestMergeHandoffCapturesBeforeIncomingQARegistration() {
	s.mergeConflict()
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
	incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.write(incomingManifest, `{"files":["src/a/qa_test.go","src/a/incoming-helper.json"]}`)
	const builderResolution = "package a\n// builder product resolution\n"
	s.write(filepath.Join(s.repo, "src/a/x.go"), builderResolution)
	code, out, errOut := s.mergeHandoffIncoming(incomingManifest)
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`)
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// accidental QA product edit during registration\n")

	code, _, errOut = s.checkMergeQA(token, "src/a/qa_test.go", "src/a/incoming-helper.json")

	s.Equal(1, code)
	s.Contains(errOut, "outside the write zone: src/a/x.go")
	s.write(filepath.Join(s.repo, "src/a/x.go"), builderResolution)
	code, _, errOut = s.checkMergeQA(token, "src/a/qa_test.go", "src/a/incoming-helper.json")
	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffWithRelativePathsKeepsItsReconstructionOutOfTheRepo() {
	// fails when a relative --base puts the merge reconstruction clone inside the repo, where a later handoff refuses it
	s.mergeConflict()
	s.T().Chdir(s.base)

	code, _, errOut := s.cli("work", "merge", "--repo", "api", "--base", ".", "--sha", s.head, "--incoming", "origin/main", "--incoming-sha", s.incoming, "--incoming-qa-tests", "incoming-qa-tests.json")

	s.Require().Equal(0, code, errOut)
	s.Empty(s.git("ls-files", "--others", "--exclude-standard", "--", "run"))
	code, _, errOut = s.mergeHandoff()
	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffRequiresAllIncomingOwnershipInFinalManifest() {
	s.mergeConflict("src/a/incoming.qa.test.ts")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
	incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.write(incomingManifest, `{"files":["src/a/qa_test.go","src/a/incoming.qa.test.ts"],"supplementary_files":["src/a/incoming-helper.json"]}`)
	code, out, errOut := s.mergeHandoffIncoming(incomingManifest)
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	s.write(incomingManifest, `{"files":[]}`)

	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, "incoming QA ownership is missing: src/a/incoming-helper.json")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go","src/a/incoming-helper.json"],"supplementary_files":["src/a/incoming.qa.test.ts"]}`)
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, "new incoming QA file must be supplementary")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`)
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, "incoming QA ownership is missing: src/a/incoming.qa.test.ts")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json","src/a/incoming.qa.test.ts"]}`)
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffDoesNotRequireIncomingPathsTheBranchDeletedAndUpstreamKept() {
	// fails when a path that upstream never changed since the merge base and the branch deleted must re-enter ownership
	const pruned = "src/a/pruned-helper.json"
	s.write(filepath.Join(s.repo, pruned), "shared fixture\n")
	s.git("add", ".")
	s.git("commit", "-m", "helper")
	s.mergeConflict()
	s.git("merge", "--abort")
	s.git("rm", "-q", pruned)
	s.git("commit", "-m", "prune helper")
	s.head = s.git("rev-parse", "HEAD")
	merged, err := exec.Command("git", "-C", s.repo, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
	s.Require().Error(err, string(merged))
	incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.write(incomingManifest, `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json","src/a/pruned-helper.json"]}`)
	code, out, errOut := s.mergeHandoffIncoming(incomingManifest)
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")

	code, _, errOut = s.checkMergeQA(token, "src/a/**")

	s.Equal(0, code, errOut)
	s.write(filepath.Join(s.repo, pruned), "shared fixture\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, "incoming QA ownership is missing: src/a/pruned-helper.json")
}

func (s *WorkTestSuite) TestMergeHandoffKeepsExistingClassificationWhenIncomingDiffers() {
	s.mergeConflict()
	incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.write(incomingManifest, `{"files":["src/a/incoming-helper.json"],"supplementary_files":["src/a/qa_test.go"]}`)

	code, out, errOut := s.mergeHandoffIncoming(incomingManifest)

	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
}

const (
	sharedQAFile        = "src/a/shared_test.go"
	sharedQABase        = "package a\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {}\n\nfunc TestOther(t *testing.T) {}\n"
	sharedQAUpstream    = "package a\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) { t.Log(\"upstream\") }\n\nfunc TestOther(t *testing.T) {}\n"
	incomingWholeFiles  = `{"files":["src/a/shared_test.go"]}`
	incomingWholeSupp   = `{"files":[],"supplementary_files":["src/a/shared_test.go"]}`
	ownedRedTest        = `{"files":[],"tests":[{"file":"src/a/shared_test.go","name":"TestRed"}]}`
	ownedSuppTest       = `{"files":[],"supplementary_tests":[{"file":"src/a/shared_test.go","name":"TestRed"}]}`
	missingSharedQAFile = "incoming QA ownership is missing: src/a/shared_test.go"
)

func (s *WorkTestSuite) mergeIncomingWholeFile(upstream ...string) {
	s.write(filepath.Join(s.repo, sharedQAFile), sharedQABase)
	s.git("add", ".")
	s.git("commit", "-m", "shared test file")
	s.git("checkout", "-b", "incoming")
	for i, body := range upstream {
		s.write(filepath.Join(s.repo, sharedQAFile), body)
		s.git("add", ".")
		s.git("commit", "-m", fmt.Sprintf("upstream shared test edit %d", i))
	}
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// incoming product\n")
	s.git("add", ".")
	s.git("commit", "-m", "incoming product")
	s.incoming = s.git("rev-parse", "HEAD")
	s.git("update-ref", "refs/remotes/origin/main", s.incoming)
	s.git("checkout", "main")
	s.write(filepath.Join(s.repo, sharedQAFile), fmt.Sprintf("%s\nfunc TestRed(t *testing.T) {}\n", sharedQABase))
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// branch product\n")
	s.git("add", ".")
	s.git("commit", "-m", "branch adds its red test")
	s.head = s.git("rev-parse", "HEAD")
	out, err := exec.Command("git", "-C", s.repo, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
	s.Require().Error(err, string(out))
	s.Require().Contains(string(out), "Merge conflict in src/a/x.go")
	s.Require().NotContains(string(out), "Merge conflict in src/a/shared_test.go")
}

func (s *WorkTestSuite) captureIncomingWholeFile(incoming, owned string) string {
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), owned)
	manifest := filepath.Join(s.base, "incoming-qa-tests.json")
	s.write(manifest, incoming)
	code, out, errOut := s.mergeHandoffIncoming(manifest)
	s.Require().Equal(0, code, errOut)
	return strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
}

func (s *WorkTestSuite) TestMergeHandoffAcceptsCapturedPerTestOwnershipOfAnUnchangedIncomingWholeFile() {
	// fails when an incoming whole-file entry that upstream left unchanged refuses the merging run's captured per-test ownership
	cases := map[string]struct{ incoming, owned string }{
		"incoming files with merging tests":                             {incoming: incomingWholeFiles, owned: ownedRedTest},
		"incoming files with merging supplementary_tests":               {incoming: incomingWholeFiles, owned: ownedSuppTest},
		"incoming supplementary_files with merging tests":               {incoming: incomingWholeSupp, owned: ownedRedTest},
		"incoming supplementary_files with merging supplementary_tests": {incoming: incomingWholeSupp, owned: ownedSuppTest},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			s.SetupTest()
			s.mergeIncomingWholeFile()
			token := s.captureIncomingWholeFile(tc.incoming, tc.owned)

			code, _, errOut := s.checkMergeQA(token, "src/a/**")

			s.Equal(0, code, errOut)
		})
	}
}

func (s *WorkTestSuite) TestMergeHandoffTreatsAnIncomingWholeFileRevertedUpstreamAsUnchanged() {
	s.mergeIncomingWholeFile(sharedQAUpstream, sharedQABase)
	token := s.captureIncomingWholeFile(incomingWholeFiles, ownedRedTest)

	code, _, errOut := s.checkMergeQA(token, "src/a/**")

	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffRefusesPerTestOwnershipOfAnIncomingWholeFileChangedUpstream() {
	cases := []struct {
		name     string
		upstream []string
		incoming string
		owned    string
		wantErr  string
	}{
		{name: "unchanged upstream", incoming: incomingWholeFiles, owned: ownedRedTest},
		{name: "changed upstream in incoming files", upstream: []string{sharedQAUpstream}, incoming: incomingWholeFiles, owned: ownedRedTest, wantErr: missingSharedQAFile},
		{name: "changed upstream in incoming supplementary_files", upstream: []string{sharedQAUpstream}, incoming: incomingWholeSupp, owned: ownedSuppTest, wantErr: missingSharedQAFile},
	}
	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.SetupTest()
			s.mergeIncomingWholeFile(tc.upstream...)
			token := s.captureIncomingWholeFile(tc.incoming, tc.owned)

			code, _, errOut := s.checkMergeQA(token, "src/a/**")

			if tc.wantErr == "" {
				s.Equal(0, code, errOut)
				return
			}
			s.Equal(1, code)
			s.Contains(errOut, tc.wantErr)
		})
	}
}

func (s *WorkTestSuite) TestMergeHandoffRefusesPerTestOwnershipOfAnIncomingWholeFileAddedAfterCapture() {
	cases := []struct {
		name     string
		captured string
		final    string
		wantErr  string
	}{
		{name: "owned at capture", captured: ownedRedTest, final: ownedRedTest},
		{name: "tests entry added after capture", captured: `{"files":[]}`, final: ownedRedTest, wantErr: missingSharedQAFile},
		{name: "supplementary_tests entry added after capture", captured: `{"files":[]}`, final: ownedSuppTest, wantErr: missingSharedQAFile},
	}
	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.SetupTest()
			s.mergeIncomingWholeFile()
			token := s.captureIncomingWholeFile(incomingWholeFiles, tc.captured)
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), tc.final)

			code, _, errOut := s.checkMergeQA(token, "src/a/**")

			if tc.wantErr == "" {
				s.Equal(0, code, errOut)
				return
			}
			s.Equal(1, code)
			s.Contains(errOut, tc.wantErr)
		})
	}
}

func (s *WorkTestSuite) TestMergeHandoffRefusesTheUnchangedExemptionWhenTheUpstreamCompareFails() {
	// fails when a git failure while comparing the incoming whole file with the merge base counts as unchanged upstream
	s.mergeIncomingWholeFile()
	token := s.captureIncomingWholeFile(incomingWholeFiles, ownedRedTest)
	tree := s.git("rev-parse", fmt.Sprintf("%s^{tree}", s.incoming))
	s.Require().NoError(os.Remove(filepath.Join(s.git("rev-parse", "--absolute-git-dir"), "objects", tree[:2], tree[2:])))

	code, _, errOut := s.checkMergeQA(token, "src/a/**")

	s.Equal(1, code)
	s.Contains(errOut, "cannot compare incoming QA path src/a/shared_test.go with the merge base")
}

func (s *WorkTestSuite) TestMergeHandoffRefusesBogusIncomingOwnership() {
	s.mergeConflict()
	incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
	for _, path := range []string{"src/a/missing.json", "src/a/", "src/a/**", "../outside.json"} {
		s.Run(path, func() {
			s.write(incomingManifest, fmt.Sprintf(`{"files":[%q]}`, path))

			code, _, errOut := s.mergeHandoffIncoming(incomingManifest)

			s.Equal(1, code)
			s.Contains(errOut, "incoming QA")
		})
	}
}

func (s *WorkTestSuite) TestMergeHandoffProtectsIncomingFilesBeforeRegistration() {
	for _, path := range []string{"src/a/incoming-helper.json", "src/a/incoming.qa.test.ts"} {
		s.Run(path, func() {
			s.SetupTest()
			s.mergeConflict("src/a/incoming.qa.test.ts")
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
			incomingManifest := filepath.Join(s.base, "incoming-qa-tests.json")
			s.write(incomingManifest, `{"files":["src/a/qa_test.go","src/a/incoming.qa.test.ts"],"supplementary_files":["src/a/incoming-helper.json"]}`)
			s.write(filepath.Join(s.repo, path), "builder changed incoming QA\n")

			code, _, errOut := s.mergeHandoffIncoming(incomingManifest)

			s.Equal(1, code)
			s.Contains(errOut, "merge provenance")
			s.Contains(errOut, path)
		})
	}
}

func (s *WorkTestSuite) checkMergeQA(token string, zones ...string) (int, string, string) {
	args := []string{"work", "check", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--role", "qa", "--baseline", token}
	for _, zone := range zones {
		args = append(args, "--zone", zone)
	}
	return s.cli(args...)
}

func (s *WorkTestSuite) TestMergeHandoffAllowsOnlyQAToResolveGeneratedConflict() {
	incoming := s.mergeConflict()
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// builder resolution\n")
	index := s.git("ls-files", "--stage")
	code, _, errOut := s.check("builder")
	s.Equal(1, code, "an ordinary SHA check cannot authorize an active merge")

	code, out, errOut := s.mergeHandoff()

	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	s.Len(token, 64)
	s.Equal(index, s.git("ls-files", "--stage"), "handoff must not stage resolutions")
	s.Equal(incoming, s.git("rev-parse", "MERGE_HEAD"))
	s.write(filepath.Join(s.repo, qaFile), "package a\n// QA retains both assertions\n")
	code, out, errOut = s.checkMergeQA(token, "src/a/qa_test.go")
	s.Equal(0, code, errOut)
	s.Contains(out, "work ok")
	s.Equal(index, s.git("ls-files", "--stage"))

	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// QA changed product\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/qa_test.go")
	s.Equal(1, code)
	s.Contains(errOut, "file changed outside the write zone: src/a/x.go")
}

func (s *WorkTestSuite) TestMergeHandoffSupportsALinkedRunWorktree() {
	s.mergeConflict()
	linked := filepath.Join(s.base, "linked")
	s.git("worktree", "add", "--detach", linked, s.head)
	s.repo = linked
	out, err := exec.Command("git", "-C", s.repo, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
	s.Require().Error(err, string(out))
	s.Require().Contains(string(out), "CONFLICT")
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// builder resolution\n")

	code, text, errOut := s.mergeHandoff()

	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(text), "work baseline ")
	s.write(filepath.Join(s.repo, qaFile), "package a\n// QA resolution\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffKeepsPinnedParentsWhenSharedRemoteAdvances() {
	for _, timing := range []string{"after QA edits", "before capture"} {
		s.Run(timing, func() {
			s.SetupTest()
			s.mergeConflict()
			active := filepath.Join(s.base, "active")
			s.git("worktree", "add", "--detach", active, s.head)
			s.repo = active
			out, err := exec.Command("git", "-C", active, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
			s.Require().Error(err, string(out))
			s.Require().Contains(string(out), "CONFLICT")
			s.write(filepath.Join(active, "src/a/x.go"), "package a\n// builder resolution\n")
			index := s.git("ls-files", "--stage")
			var token string
			var receipt []byte
			if timing == "after QA edits" {
				code, text, errOut := s.mergeHandoff()
				s.Require().Equal(0, code, errOut)
				token = strings.TrimPrefix(strings.TrimSpace(text), "work baseline ")
				receipt, err = os.ReadFile(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token)))
				s.Require().NoError(err)
				s.write(filepath.Join(active, qaFile), "package a\n// QA resolution\n")
			}
			upstream := filepath.Join(s.base, "upstream")
			s.git("worktree", "add", "--detach", upstream, s.incoming)
			s.repo = upstream
			s.write(filepath.Join(upstream, qaFile), "package a\n// later main assertion\n")
			s.write(filepath.Join(upstream, "src/a/incoming-helper.json"), "later main fixture\n")
			s.git("add", ".")
			s.git("commit", "-m", "another run advances main")
			tip := s.git("rev-parse", "HEAD")
			s.git("update-ref", "refs/remotes/origin/main", tip)
			s.repo = active
			s.git("merge-base", "--is-ancestor", s.incoming, "origin/main")
			if timing == "before capture" {
				code, text, errOut := s.mergeHandoff()
				s.Require().Equal(0, code, errOut)
				token = strings.TrimPrefix(strings.TrimSpace(text), "work baseline ")
				receipt, err = os.ReadFile(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token)))
				s.Require().NoError(err)
				s.write(filepath.Join(active, qaFile), "package a\n// QA resolution\n")
			}

			code, text, errOut := s.checkMergeQA(token, "src/a/**")

			s.Equal(0, code, errOut)
			s.Contains(text, "work ok")
			s.Equal(s.head, s.git("rev-parse", "HEAD"))
			s.Equal(s.incoming, s.git("rev-parse", "MERGE_HEAD"))
			s.Equal(tip, s.git("rev-parse", "origin/main"))
			s.Equal(index, s.git("ls-files", "--stage"))
			after, err := os.ReadFile(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token)))
			s.Require().NoError(err)
			s.True(bytes.Equal(receipt, after), "the original signed receipt must remain unchanged")
			working, err := os.ReadFile(filepath.Join(active, qaFile))
			s.Require().NoError(err)
			s.Equal("package a\n// QA resolution\n", string(working))
		})
	}
}

func (s *WorkTestSuite) TestMergeHandoffRejectsSubstitutedConflictLabelAtCapture() {
	s.mergeConflict()
	s.git("update-ref", "refs/remotes/origin/other", s.incoming)

	code, _, errOut := s.cli("work", "merge", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--incoming", "origin/other", "--incoming-sha", s.incoming, "--incoming-qa-tests", filepath.Join(s.base, "incoming-qa-tests.json"))

	s.Equal(1, code)
	s.Contains(errOut, "merge provenance")
	s.Contains(errOut, qaFile)
}

func (s *WorkTestSuite) TestMergeHandoffRejectsMutableAliasAsPinnedCommit() {
	s.mergeConflict()
	const alias = "refs/remotes/origin/incoming"
	s.git("update-ref", alias, s.incoming)
	path := s.git("rev-parse", "--git-path", "MERGE_HEAD")
	s.write(filepath.Join(s.repo, path), fmt.Sprintf("%s\n", alias))

	code, _, errOut := s.cli("work", "merge", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--incoming", "origin/main", "--incoming-sha", alias, "--incoming-qa-tests", filepath.Join(s.base, "incoming-qa-tests.json"))

	s.Equal(1, code)
	s.Contains(errOut, "requested parents")
}

func (s *WorkTestSuite) TestMergeHandoffRefusesBuilderProtectedEdits() {
	for _, change := range []string{"marker", "assertion", "index", "index flags", "incoming helper", "untracked protected", "ignored protected"} {
		s.Run(change, func() {
			s.SetupTest()
			s.mergeConflict()
			switch change {
			case "marker":
				body, err := os.ReadFile(filepath.Join(s.repo, qaFile))
				s.Require().NoError(err)
				s.write(filepath.Join(s.repo, qaFile), strings.ReplaceAll(string(body), "<<<<<<< HEAD", "<<<<<<< builder"))
			case "assertion":
				s.write(filepath.Join(s.repo, qaFile), "package a\n// builder selected an assertion\n")
			case "index":
				s.git("add", qaFile)
			case "index flags":
				s.git("update-index", "--assume-unchanged", "src/a/incoming-helper.json")
			case "incoming helper":
				s.write(filepath.Join(s.repo, "src/a/incoming-helper.json"), "builder fixture\n")
			case "untracked protected":
				s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json","src/a/new-qa.json"]}`)
				s.write(filepath.Join(s.repo, "src/a/new-qa.json"), "not generated by Git\n")
			case "ignored protected":
				s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json","src/a/ignored-qa.json"]}`)
				s.write(filepath.Join(s.repo, ".git/info/exclude"), "ignored-qa.json\n")
				s.write(filepath.Join(s.repo, "src/a/ignored-qa.json"), "not generated by Git\n")
			}

			code, _, errOut := s.mergeHandoff()

			s.Equal(1, code)
			s.Contains(errOut, "merge provenance")
		})
	}
}

func (s *WorkTestSuite) TestMergeHandoffBindsUntrackedFilesAndNewQAOwnership() {
	s.mergeConflict()
	s.write(filepath.Join(s.repo, "product-notes.md"), "builder notes\n")
	code, out, errOut := s.mergeHandoff()
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	code, out, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
	s.Contains(out, "work ok")
	s.write(filepath.Join(s.repo, "src/a/later-regression.json"), "QA fixture\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, "QA file is not listed")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json","src/a/later-regression.json"]}`)
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
	s.write(filepath.Join(s.repo, "product-notes.md"), "QA product edit\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, "outside the write zone: product-notes.md")
}

func (s *WorkTestSuite) TestMergeHandoffKeepsImportedQAHelpersProtectedAfterCommit() {
	s.mergeConflict()
	s.write(filepath.Join(s.repo, "src/a/x.go"), "package a\n// builder resolution\n")
	code, out, errOut := s.mergeHandoff()
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	s.write(filepath.Join(s.repo, qaFile), "package a\n// QA retains both assertions\n")
	s.write(filepath.Join(s.repo, "src/a/incoming-helper.json"), "QA fixture correction\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Require().Equal(0, code, errOut)
	s.git("add", ".")
	s.git("commit", "-m", "parent commits checked merge")
	s.head = s.git("rev-parse", "HEAD")
	s.write(filepath.Join(s.repo, "src/a/incoming-helper.json"), "builder changed QA fixture\n")

	code, _, errOut = s.check("builder")

	s.Equal(1, code)
	s.Contains(errOut, "QA test file edited: src/a/incoming-helper.json")
}

// fails when a merge handoff accepts absent owned tests or helpers as preserved evidence.
func (s *WorkTestSuite) TestMergeHandoffRequiresExistingOwnedInputsAfterAutomaticDeletion() {
	const helper = "src/a/helper.json"
	const redTest = "src/a/red_test.go"
	const retainedTest = "src/a/retained_test.go"
	const originalTest = "package a\n"
	const originalHelper = "{\"value\":1}\n"
	const originalRed = "package a\n\nimport \"testing\"\n\nfunc TestRed(t *testing.T) {}\n"
	const originalRetained = "package a\n\nimport \"testing\"\n\nfunc TestRetained(t *testing.T) {}\n"
	s.write(filepath.Join(s.repo, helper), originalHelper)
	s.write(filepath.Join(s.repo, redTest), originalRed)
	s.write(filepath.Join(s.repo, retainedTest), originalRetained)
	s.git("add", ".")
	s.git("commit", "-m", "original QA helper")
	s.head = s.git("rev-parse", "HEAD")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/helper.json"],"tests":[{"file":"src/a/red_test.go","name":"TestRed"}],"supplementary_tests":[{"file":"src/a/retained_test.go","name":"TestRetained"}]}`)
	s.git("checkout", "-b", "incoming")
	s.git("rm", qaFile, helper, redTest, retainedTest)
	s.git("commit", "-m", "upstream removes old QA paths")
	s.incoming = s.git("rev-parse", "HEAD")
	s.git("update-ref", "refs/remotes/origin/main", s.incoming)
	s.git("checkout", "main")
	s.git("merge", "--no-commit", "--no-ff", "origin/main")
	s.write(filepath.Join(s.base, "incoming-qa-tests.json"), `{"files":[],"supplementary_files":[],"tests":[],"supplementary_tests":[]}`)
	index := s.git("ls-files", "--stage")
	code, out, errOut := s.mergeHandoff()
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	receiptPath := filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token))
	receipt, err := os.ReadFile(receiptPath)
	s.Require().NoError(err)

	code, _, errOut = s.checkMergeQA(token, "src/a/**")

	s.Equal(1, code)
	s.Contains(errOut, qaFile)
	s.Contains(errOut, helper)
	s.Contains(errOut, redTest)
	s.Contains(errOut, retainedTest)
	s.write(filepath.Join(s.repo, qaFile), originalTest)
	s.write(filepath.Join(s.repo, redTest), originalRed)
	s.write(filepath.Join(s.repo, retainedTest), originalRetained)
	s.write(filepath.Join(s.repo, helper), "{\"value\":2}\n")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, helper)
	s.write(filepath.Join(s.repo, helper), originalHelper)
	s.Require().NoError(os.Chmod(filepath.Join(s.repo, helper), 0o755))
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(1, code)
	s.Contains(errOut, helper)
	s.Require().NoError(os.Chmod(filepath.Join(s.repo, helper), 0o644))
	code, out, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
	s.Contains(out, "work ok")
	s.Equal(index, s.git("ls-files", "--stage"))
	s.Equal(s.head, s.git("rev-parse", "HEAD"))
	s.Equal(s.incoming, s.git("rev-parse", "MERGE_HEAD"))
	after, err := os.ReadFile(receiptPath)
	s.Require().NoError(err)
	s.Equal(receipt, after)
}

// fails when case-normalized ownership mistakes an existing conflict for an automatic deletion.
func (s *WorkTestSuite) TestMergeHandoffKeepsCaseNormalizedConflictResolution() {
	s.mergeConflict()
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["SRC/A/QA_TEST.GO"],"supplementary_files":["src/a/incoming-helper.json"]}`)
	code, out, errOut := s.mergeHandoff()
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	s.write(filepath.Join(s.repo, qaFile), "package a\n// QA resolution\n")

	code, out, errOut = s.checkMergeQA(token, "src/a/**")

	s.Equal(0, code, errOut)
	s.Contains(out, "work ok")
}

func (s *WorkTestSuite) TestMergeHandoffCannotCaptureAfterQAResolution() {
	s.mergeConflict()
	code, out, errOut := s.mergeHandoff()
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	s.write(filepath.Join(s.repo, qaFile), "package a\n// QA resolution\n")

	code, _, errOut = s.mergeHandoff()

	s.Equal(1, code)
	s.Contains(errOut, "merge provenance")
	code, _, errOut = s.checkMergeQA(token, "src/a/**")
	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffRefusesAnArbitraryAfterTheFactSnapshot() {
	s.mergeConflict()
	code, out, errOut := s.mergeHandoff()
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
	body, err := os.ReadFile(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token)))
	s.Require().NoError(err)
	forged := append(body, '\n')
	forgedToken := fmt.Sprintf("%x", sha256.Sum256(forged))
	s.write(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", forgedToken)), string(forged))

	code, _, errOut = s.checkMergeQA(forgedToken, "src/a/**")

	s.Equal(1, code)
	s.Contains(errOut, "authentication token")
}

func (s *WorkTestSuite) TestMergeHandoffRefusesWrongParentsAtCapture() {
	s.mergeConflict()
	head := s.head
	s.head = s.git("rev-parse", "origin/main")
	code, _, errOut := s.mergeHandoff()
	s.Equal(1, code)
	s.Contains(errOut, "requested parents")
	s.head = head
	s.git("update-ref", "refs/remotes/origin/main", head)
	code, _, errOut = s.mergeHandoff()
	s.Equal(1, code)
	s.Contains(errOut, "requested parents")
	path := s.git("rev-parse", "--git-path", "MERGE_HEAD")
	s.write(filepath.Join(s.repo, path), fmt.Sprintf("%s\n", head))
	code, _, errOut = s.mergeHandoff()
	s.Equal(1, code)
	s.Contains(errOut, "requested parents", "switching both incoming ref and MERGE_HEAD must not bypass the recorded SHA")
}

func (s *WorkTestSuite) TestMergeHandoffRejectsStaleParentsIndexAndReceipt() {
	for _, change := range []string{"head", "merge parent", "incoming ref", "deleted ref", "rewound ref", "repo", "index", "receipt", "receipt label", "ownership", "proof ownership moved", "supplementary ownership moved", "zone"} {
		s.Run(change, func() {
			s.SetupTest()
			s.mergeConflict()
			code, out, errOut := s.mergeHandoff()
			s.Require().Equal(0, code, errOut)
			token := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")
			zones := []string{"src/a/**"}
			switch change {
			case "head":
				s.git("update-ref", "HEAD", s.git("rev-parse", "origin/main"))
			case "merge parent":
				path := s.git("rev-parse", "--git-path", "MERGE_HEAD")
				s.write(filepath.Join(s.repo, path), fmt.Sprintf("%s\n", s.head))
			case "incoming ref":
				s.git("update-ref", "refs/remotes/origin/main", s.head)
			case "deleted ref":
				s.git("update-ref", "-d", "refs/remotes/origin/main")
			case "rewound ref":
				s.git("update-ref", "refs/remotes/origin/main", s.git("rev-parse", fmt.Sprintf("%s^", s.incoming)))
			case "repo":
				other := filepath.Join(s.base, "substituted")
				s.git("worktree", "add", "--detach", other, s.head)
				out, err := exec.Command("git", "-C", other, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
				s.Require().Error(err, string(out))
				s.Require().Contains(string(out), "CONFLICT")
				s.repo = other
			case "index":
				s.git("add", qaFile)
			case "receipt":
				s.write(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token)), "{}")
			case "receipt label":
				s.git("update-ref", "refs/remotes/origin/other", s.incoming)
				path := filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token))
				body, err := os.ReadFile(path)
				s.Require().NoError(err)
				s.Require().Contains(string(body), "refs/remotes/origin/main")
				s.write(path, strings.ReplaceAll(string(body), "refs/remotes/origin/main", "refs/remotes/origin/other"))
			case "ownership":
				s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
			case "proof ownership moved":
				s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":[],"supplementary_files":["src/a/qa_test.go","src/a/incoming-helper.json"]}`)
			case "supplementary ownership moved":
				s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go","src/a/incoming-helper.json"]}`)
			case "zone":
				s.write(filepath.Join(s.repo, "src/a/incoming-helper.json"), "QA fixture correction\n")
				zones = []string{qaFile}
			}

			code, _, errOut = s.checkMergeQA(token, zones...)

			s.Equal(1, code, errOut)
			if change == "receipt label" {
				s.Contains(errOut, "authentication token")
			}
			if change == "repo" {
				s.Contains(errOut, "different parents or repo")
			}
			if change == "rewound ref" || change == "incoming ref" {
				s.Contains(errOut, "ancestry")
			}
		})
	}
}

func (s *WorkTestSuite) writeCriteria(body string) string {
	path := filepath.Join(s.T().TempDir(), "criteria.json")
	s.Require().NoError(os.WriteFile(path, []byte(body), 0o644))
	return path
}

func (s *WorkTestSuite) TestCLI_CriteriaCheckUsesTheRepoLanguage() {
	s.write(filepath.Join(s.repo, "go.mod"), "module example.com/x\n")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["a_test.go"]}`)
	good := s.writeCriteria(`{"criteria":[{"id":"c1","text":"x","has_inputs":true,"tests":[` +
		`{"id":"t1","level":"unit","kind":"happy","file":"a_test.go","junit_name":"example.com/x.TestA"},` +
		`{"id":"t2","level":"unit","kind":"negative","file":"a_test.go","junit_name":"example.com/x.TestB"}]}]}`)
	wrongShape := s.writeCriteria(`{"criteria":[{"id":"c1","text":"x","tests":[` +
		`{"id":"t1","level":"unit","kind":"happy","file":"a.test.ts","junit_name":"a.test.ts > suite > works"}]}]}`)

	code, out, errOut := s.cli("criteria", "check", good, "--repo", s.repo, "--base", s.base)
	s.Equal(0, code, errOut)
	s.Contains(out, "criteria ok")

	code, _, errOut = s.cli("criteria", "check", wrongShape, "--repo", s.repo, "--base", s.base)
	s.Equal(1, code)
	s.Contains(errOut, "CRITERIA PROBLEMS")
	s.Contains(errOut, "c1: test t1 JUnit name")
}

func (s *WorkTestSuite) TestCLI_CriteriaCheckUsesTheProfileOfTheTestFilesFolder() {
	s.write(filepath.Join(s.repo, "go.mod"), "module example.com/x\n")
	s.write(filepath.Join(s.repo, "web", "package.json"), `{"scripts":{"test":"vitest run"},"devDependencies":{"vitest":"^5.1.2"}}`)
	s.write(filepath.Join(s.repo, "web", "src", "assets.qa.test.ts"), "")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["web/src/assets.qa.test.ts"]}`)
	file := s.writeCriteria(`{"criteria":[{"id":"c1","text":"x","has_inputs":true,"tests":[` +
		`{"id":"t1","level":"unit","kind":"happy","file":"web/src/assets.qa.test.ts","junit_name":"src/assets.qa.test.ts > logo > is saved"},` +
		`{"id":"t2","level":"unit","kind":"negative","file":"web/src/assets.qa.test.ts","junit_name":"src/assets.qa.test.ts > logo > keeps the name"}]}]}`)

	code, out, errOut := s.cli("criteria", "check", file, "--repo", s.repo, "--base", s.base)

	s.Equal(0, code, errOut)
	s.Contains(out, "criteria ok")
}

func (s *WorkTestSuite) TestCLI_CriteriaCheckUsageAndMissingRepoProfile() {
	file := s.writeCriteria(`{"criteria":[]}`)

	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":[]}`)
	code, _, _ := s.cli("criteria", "check", file, "--base", s.base)
	s.Equal(2, code, "--repo is required")

	code, _, _ = s.cli("criteria", "check", file, "--repo", s.repo)
	s.Equal(2, code, "--base is required")

	code, _, errOut := s.cli("criteria", "check", file, "--repo", s.repo, "--base", s.base)
	s.Equal(1, code, "no marker file: no language to check names against")
	s.Contains(errOut, "no usable test profile")
}

func (s *WorkTestSuite) TestCLI_CriteriaCheckRefusesATestQADoesNotOwn() {
	s.write(filepath.Join(s.repo, "go.mod"), "module example.com/x\n")
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["a_test.go"]}`)
	table := s.writeCriteria(`{"criteria":[{"id":"c1","text":"x","tests":[` +
		`{"id":"t1","level":"unit","kind":"happy","file":"impl_test.go","junit_name":"example.com/x.TestA"}]}]}`)

	code, _, errOut := s.cli("criteria", "check", table, "--repo", s.repo, "--base", s.base)

	s.Equal(1, code)
	s.Contains(errOut, `c1: test t1 file "impl_test.go" is not a QA test file`)
}

func (s *WorkTestSuite) TestCLI_CriteriaCheckMissingQATestsFileIsAnError() {
	s.Require().NoError(os.Remove(filepath.Join(s.runDir(), "qa-tests.json")))
	s.write(filepath.Join(s.repo, "go.mod"), "module example.com/x\n")
	table := s.writeCriteria(`{"criteria":[{"id":"c1","text":"x","manual":"look"}]}`)

	code, _, errOut := s.cli("criteria", "check", table, "--repo", s.repo, "--base", s.base)

	s.Equal(1, code)
	s.Contains(errOut, "qa-tests.json")
}

func (s *WorkTestSuite) TestMergeHandoffPreservesIncomingGranularityAndBlocksProofEscalation() {
	s.write(filepath.Join(s.repo, "src/shared_test.go"), "package src\n\nimport \"testing\"\n\nfunc TestBranch(t *testing.T) {}\n")
	s.git("add", ".")
	s.git("commit", "-m", "branch shared test")
	branchBase := s.git("rev-parse", "HEAD")

	s.git("checkout", "-b", "incoming")
	s.write(filepath.Join(s.repo, "src/shared_test.go"), "package src\n\nimport \"testing\"\n\nfunc TestBranch(t *testing.T) {}\nfunc TestIncoming(t *testing.T) {}\n")
	s.write(filepath.Join(s.repo, "src/new_whole_test.go"), "package src\n\nimport \"testing\"\n\nfunc TestWhole(t *testing.T) {}\n")
	s.git("add", ".")
	s.git("commit", "-m", "incoming adds per-test and whole-file qa")
	incoming := s.git("rev-parse", "HEAD")
	s.git("update-ref", "refs/remotes/origin/main", incoming)

	s.git("checkout", "main")
	s.git("reset", "--hard", branchBase)
	s.write(filepath.Join(s.repo, "src/shared_test.go"), "package src\n\nimport \"testing\"\n\nfunc TestBranch(t *testing.T) { t.Log(\"branch\") }\n")
	s.git("add", ".")
	s.git("commit", "-m", "branch edits shared")
	s.head = s.git("rev-parse", "HEAD")

	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":[],"tests":[{"file":"src/shared_test.go","name":"TestBranch"}]}`)
	incomingManifest := filepath.Join(s.base, "incoming-qa.json")
	s.write(incomingManifest, `{"files":["src/new_whole_test.go"],"tests":[{"file":"src/shared_test.go","name":"TestIncoming"}]}`)

	cmd := exec.Command("git", "-C", s.repo, "merge", "--no-commit", "--no-ff", "origin/main")
	out, err := cmd.CombinedOutput()
	s.Require().Error(err, string(out))

	code, stdout, errOut := s.cli("work", "merge", "--repo", s.repo, "--base", s.base, "--sha", s.head, "--incoming", "origin/main", "--incoming-sha", incoming, "--incoming-qa-tests", incomingManifest)
	s.Require().Equal(0, code, errOut)
	token := strings.TrimPrefix(strings.TrimSpace(stdout), "work baseline ")

	// Resolve shared_test.go cleanly for QA checks.
	s.write(filepath.Join(s.repo, "src/shared_test.go"), "package src\n\nimport \"testing\"\n\nfunc TestBranch(t *testing.T) { t.Log(\"branch\") }\nfunc TestIncoming(t *testing.T) {}\n")

	// 1. Downgrading incoming whole file to a single supplementary_tests entry must fail.
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{
		"files": [],
		"tests": [{"file":"src/shared_test.go","name":"TestBranch"}],
		"supplementary_tests": [
			{"file":"src/shared_test.go","name":"TestIncoming"},
			{"file":"src/new_whole_test.go","name":"TestWhole"}
		]
	}`)
	code, _, errOut = s.checkMergeQA(token, "src/**")
	s.Equal(1, code)
	s.Contains(errOut, "incoming QA ownership is missing: src/new_whole_test.go")

	// 2. Putting new incoming per-test entry into proof qa.Tests instead of supplementary_tests must fail.
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{
		"files": [],
		"supplementary_files": ["src/new_whole_test.go"],
		"tests": [
			{"file":"src/shared_test.go","name":"TestBranch"},
			{"file":"src/shared_test.go","name":"TestIncoming"}
		]
	}`)
	code, _, errOut = s.checkMergeQA(token, "src/**")
	s.Equal(1, code)
	s.Contains(errOut, "new incoming QA test must be supplementary: TestIncoming in src/shared_test.go")

	// 3. Dropping incoming per-test entry in an already-owned file must fail.
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{
		"files": [],
		"supplementary_files": ["src/new_whole_test.go"],
		"tests": [{"file":"src/shared_test.go","name":"TestBranch"}]
	}`)
	code, _, errOut = s.checkMergeQA(token, "src/**")
	s.Equal(1, code)
	s.Contains(errOut, "incoming QA test ownership is missing: TestIncoming in src/shared_test.go")

	// 4. Registering new incoming whole file in supplementary_files and new incoming test in supplementary_tests passes.
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{
		"files": [],
		"supplementary_files": ["src/new_whole_test.go"],
		"tests": [{"file":"src/shared_test.go","name":"TestBranch"}],
		"supplementary_tests": [{"file":"src/shared_test.go","name":"TestIncoming"}]
	}`)
	code, _, errOut = s.checkMergeQA(token, "src/**")
	s.Equal(0, code, errOut)
}

func (s *WorkTestSuite) TestMergeHandoffAcceptsAnIncomingTestFoldedIntoASuccessorFile() {
	// fails when an incoming QA test that QA folded into a feature file, and registered there by name, still counts as missing
	const shared = "src/test_shared.py"
	const folded = "src/test_folded_qa.py"
	const branchTest = "def test_branch():\n    assert 'branch'\n"
	const missing = "incoming QA test ownership is missing: test_incoming in src/test_folded_qa.py"
	cases := []struct {
		name      string
		keepFile  bool
		successor string
		body      string
		wantErr   string
	}{
		{name: "same name", successor: "test_incoming", body: "def test_incoming():\n    assert True\n"},
		{name: "class-qualified name", successor: "TestFolded.test_incoming", body: "class TestFolded:\n    def test_incoming(self):\n        assert True\n"},
		{name: "other name", successor: "test_other", body: "def test_other():\n    assert True\n", wantErr: missing},
		{name: "original file kept", keepFile: true, successor: "test_incoming", body: "def test_incoming():\n    assert True\n", wantErr: missing},
	}
	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.SetupTest()
			s.write(filepath.Join(s.repo, shared), "def test_branch():\n    assert True\n")
			s.git("add", ".")
			s.git("commit", "-m", "branch shared test")
			branchBase := s.git("rev-parse", "HEAD")
			s.git("checkout", "-b", "incoming")
			s.write(filepath.Join(s.repo, shared), "def test_branch():\n    assert 'incoming'\n")
			s.write(filepath.Join(s.repo, folded), "def test_incoming():\n    assert True\n")
			s.git("add", ".")
			s.git("commit", "-m", "incoming adds a qa-named test file")
			s.incoming = s.git("rev-parse", "HEAD")
			s.git("update-ref", "refs/remotes/origin/main", s.incoming)
			s.git("checkout", "main")
			s.git("reset", "--hard", branchBase)
			s.write(filepath.Join(s.repo, shared), branchTest)
			s.git("add", ".")
			s.git("commit", "-m", "branch edits shared")
			s.head = s.git("rev-parse", "HEAD")
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":[],"tests":[{"file":"src/test_shared.py","name":"test_branch"}]}`)
			incomingManifest := filepath.Join(s.base, "incoming-qa.json")
			s.write(incomingManifest, `{"files":[],"supplementary_tests":[{"file":"src/test_folded_qa.py","name":"test_incoming"}]}`)
			out, err := exec.Command("git", "-C", s.repo, "merge", "--no-commit", "--no-ff", "origin/main").CombinedOutput()
			s.Require().Error(err, string(out))
			code, stdout, errOut := s.mergeHandoffIncoming(incomingManifest)
			s.Require().Equal(0, code, errOut)
			token := strings.TrimPrefix(strings.TrimSpace(stdout), "work baseline ")

			s.write(filepath.Join(s.repo, shared), fmt.Sprintf("%s\n\n%s", branchTest, tc.body))
			if !tc.keepFile {
				s.Require().NoError(os.Remove(filepath.Join(s.repo, folded)))
			}
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), fmt.Sprintf(`{
				"files": [],
				"tests": [{"file":"src/test_shared.py","name":"test_branch"}],
				"supplementary_tests": [{"file":"src/test_shared.py","name":%q}]
			}`, tc.successor))

			code, _, errOut = s.checkMergeQA(token, "src/**")

			if tc.wantErr == "" {
				s.Equal(0, code, errOut)
				return
			}
			s.Equal(1, code)
			s.Contains(errOut, tc.wantErr)
		})
	}
}

func (s *WorkTestSuite) TestQACheckValidatesOwnedTestsOnUnchangedFiles() {
	s.write(filepath.Join(s.repo, "src/existing_test.go"), "package src\n\nimport \"testing\"\n\nfunc TestExisting(t *testing.T) {}\n")
	s.git("add", ".")
	s.git("commit", "-m", "existing test file")
	s.head = s.git("rev-parse", "HEAD")

	// Register a nonexistent owned test in the unchanged repo file (metadata-only QA edit).
	s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{
		"files": [],
		"supplementary_tests": [{"file":"src/existing_test.go","name":"TestMissing"}]
	}`)

	code, _, errOut := s.check("qa", "--zone", "src/**")

	s.Equal(1, code)
	s.Contains(errOut, "TestMissing")
}

// fails when work check rejects a legacy []string IncomingQA merge receipt or accepts invalid IncomingQA JSON
func (s *WorkTestSuite) TestMergeHandoffIncomingQAReceiptCompatibility() {
	cases := map[string]struct {
		incomingQA string
		qaManifest string
		wantCode   int
		wantErr    string
	}{
		"legacy array registered": {
			incomingQA: `["src/a/qa_test.go","src/a/incoming-helper.json"]`,
			qaManifest: `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`,
		},
		"legacy array missing file": {
			incomingQA: `["src/a/qa_test.go","src/a/incoming-helper.json"]`,
			qaManifest: `{"files":["src/a/qa_test.go"]}`,
			wantCode:   1,
			wantErr:    "incoming QA ownership is missing: src/a/incoming-helper.json",
		},
		"legacy array blocks proof escalation": {
			incomingQA: `["src/a/qa_test.go","src/a/incoming-helper.json"]`,
			qaManifest: `{"files":["src/a/qa_test.go","src/a/incoming-helper.json"]}`,
			wantCode:   1,
			wantErr:    "new incoming QA file must be supplementary: src/a/incoming-helper.json",
		},
		"legacy empty array": {
			incomingQA: `[]`,
			qaManifest: `{"files":["src/a/qa_test.go"]}`,
		},
		"new object format": {
			incomingQA: `{"Files":["src/a/qa_test.go","src/a/incoming-helper.json"],"Tests":[]}`,
			qaManifest: `{"files":["src/a/qa_test.go"],"supplementary_files":["src/a/incoming-helper.json"]}`,
		},
		"null incoming qa rejected": {
			incomingQA: `null`,
			qaManifest: `{"files":["src/a/qa_test.go"]}`,
			wantCode:   1,
			wantErr:    "lacks verified incoming QA ownership",
		},
		"invalid number rejected": {
			incomingQA: `123`,
			qaManifest: `{"files":["src/a/qa_test.go"]}`,
			wantCode:   1,
			wantErr:    "cannot parse merge baseline",
		},
		"invalid string rejected": {
			incomingQA: `"src/a/qa_test.go"`,
			qaManifest: `{"files":["src/a/qa_test.go"]}`,
			wantCode:   1,
			wantErr:    "cannot parse merge baseline",
		},
		"invalid array element rejected": {
			incomingQA: `[123]`,
			qaManifest: `{"files":["src/a/qa_test.go"]}`,
			wantCode:   1,
			wantErr:    "cannot parse merge baseline",
		},
	}

	for name, tc := range cases {
		s.Run(name, func() {
			s.SetupTest()
			s.mergeConflict()
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), `{"files":["src/a/qa_test.go"]}`)
			code, out, errOut := s.mergeHandoff()
			s.Require().Equal(0, code, errOut)
			origToken := strings.TrimPrefix(strings.TrimSpace(out), "work baseline ")

			raw, err := os.ReadFile(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", origToken)))
			s.Require().NoError(err)
			var doc map[string]json.RawMessage
			s.Require().NoError(json.Unmarshal(raw, &doc))
			doc["IncomingQA"] = json.RawMessage(tc.incomingQA)
			rewritten, err := json.Marshal(doc)
			s.Require().NoError(err)

			gitDir := s.git("rev-parse", "--absolute-git-dir")
			key, err := os.ReadFile(filepath.Join(gitDir, "autopilot-work-merge.key"))
			s.Require().NoError(err)
			mac := hmac.New(sha256.New, key)
			mac.Write(rewritten)
			token := hex.EncodeToString(mac.Sum(nil))
			s.write(filepath.Join(s.runDir(), "work-merge", fmt.Sprintf("%s.json", token)), string(rewritten))
			s.write(filepath.Join(s.runDir(), "qa-tests.json"), tc.qaManifest)

			gotCode, _, gotErr := s.checkMergeQA(token, "src/a/**")

			s.Equal(tc.wantCode, gotCode, gotErr)
			if tc.wantErr != "" {
				s.Contains(gotErr, tc.wantErr)
			}
		})
	}
}
