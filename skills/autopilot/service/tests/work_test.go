package tests

import (
	"bytes"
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

func (s *WorkTestSuite) TestQAWritesOnlyInsideItsZones() {
	s.write(filepath.Join(s.repo, qaFile), "package a\n// corrected\n")
	s.write(filepath.Join(s.repo, "tests", "deep", "new_test.go"), "package deep\n")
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
