package gate_test

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

type stubXMLNote struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

type stubXMLCase struct {
	Classname string       `xml:"classname,attr"`
	Name      string       `xml:"name,attr"`
	Failure   *stubXMLNote `xml:"failure"`
	Skipped   *stubXMLNote `xml:"skipped"`
}

type stubXMLSuite struct {
	XMLName xml.Name      `xml:"testsuite"`
	Name    string        `xml:"name,attr"`
	Cases   []stubXMLCase `xml:"testcase"`
}

type stubXMLSuites struct {
	XMLName xml.Name       `xml:"testsuites"`
	Suites  []stubXMLSuite `xml:"testsuite"`
}

type gateFakeProfile struct {
	mu              sync.Mutex
	criticalModules []string
	mutationFiles   [][]string
}

func (p *gateFakeProfile) detect(_ string, _ map[string]string) (gate.Detected, error) {
	return gate.Detected{
		Profile:         p,
		Language:        profile.LanguageGo,
		Floors:          profile.DefaultFloors,
		SkipMarkers:     []*regexp.Regexp{regexp.MustCompile(fmt.Sprintf(`\.%s(f|Now)?\(`, "Skip"))},
		CriticalModules: p.criticalModules,
	}, nil
}

func (p *gateFakeProfile) Probe(context.Context, profile.Dirs) error    { return nil }
func (p *gateFakeProfile) Validate(context.Context, profile.Dirs) error { return nil }

func (p *gateFakeProfile) CountTests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	return p.Tests(ctx, d)
}

func (p *gateFakeProfile) Tests(_ context.Context, d profile.Dirs) (profile.TestRun, error) {
	var cases []stubXMLCase
	err := filepath.WalkDir(d.Repo, func(path string, e fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if e.IsDir() && e.Name() == ".git" {
			return filepath.SkipDir
		}
		if e.IsDir() || !strings.HasSuffix(path, "_test.stub") {
			return nil
		}
		f, openErr := os.Open(path)
		if openErr != nil {
			return openErr
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 3 {
				continue
			}
			c := stubXMLCase{Classname: fields[0], Name: fields[1]}
			rule := fields[2]
			switch {
			case rule == "fail":
				c.Failure = &stubXMLNote{Message: "expected 3, got 0"}
			case rule == "skip":
				c.Skipped = &stubXMLNote{Message: "skipped at runtime"}
			case strings.HasPrefix(rule, "needs:"):
				need := strings.TrimPrefix(rule, "needs:")
				if _, statErr := os.Stat(filepath.Join(d.Repo, need)); statErr != nil {
					c.Failure = &stubXMLNote{Message: "expected 3, got 0"}
				}
			}
			cases = append(cases, c)
		}
		return scanner.Err()
	})
	if err != nil {
		return profile.TestRun{}, err
	}
	exitCode := 0
	for _, c := range cases {
		if c.Failure != nil {
			exitCode = 1
		}
	}
	body, err := xml.Marshal(stubXMLSuites{Suites: []stubXMLSuite{{Name: "stub", Cases: cases}}})
	if err != nil {
		return profile.TestRun{}, err
	}
	junit := filepath.Join(d.Out, "junit.xml")
	if err := os.WriteFile(junit, body, 0o644); err != nil {
		return profile.TestRun{}, err
	}
	cov := filepath.Join(d.Out, "coverage.xml")
	if err := os.WriteFile(cov, []byte("<coverage line-rate=\"1.0\"></coverage>\n"), 0o644); err != nil {
		return profile.TestRun{}, err
	}
	return profile.TestRun{ExitCode: exitCode, JUnit: junit, Coverage: cov, Duration: time.Second}, nil
}

func (p *gateFakeProfile) DiffCoverage(context.Context, profile.Dirs, string, string) (profile.DiffCoverage, error) {
	return profile.DiffCoverage{Status: profile.StatusMeasured, Lines: 10, Percent: 100}, nil
}

func (p *gateFakeProfile) Mutation(_ context.Context, _ profile.Dirs, files []string) (profile.Mutation, error) {
	p.mu.Lock()
	p.mutationFiles = append(p.mutationFiles, append([]string(nil), files...))
	p.mu.Unlock()
	return profile.Mutation{Status: profile.StatusMeasured, Killed: 4, Survived: 6}, nil
}

func (p *gateFakeProfile) recordedMutationFiles() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]string(nil), p.mutationFiles...)
}

func (p *gateFakeProfile) TestID(_ string, c profile.JUnitCase) string {
	return fmt.Sprintf("%s.%s", c.Classname, c.Name)
}

func (p *gateFakeProfile) AssertionFailure(profile.Failure) bool { return true }

func (p *gateFakeProfile) Parent(profile.JUnitCase) (profile.JUnitCase, bool) {
	return profile.JUnitCase{}, false
}

func (p *gateFakeProfile) UnreportedCode(profile.Dirs, string, []string) ([]string, error) {
	return nil, nil
}

type gateTestEnv struct {
	t        *testing.T
	base     string
	checkout string
	mainSHA  string
	prof     *gateFakeProfile
	g        *gate.Gate
}

func newGateTestEnv(t *testing.T, mainFiles map[string]string, criticalModules []string) *gateTestEnv {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	runGateGit(t, root, "init", "--quiet", "--bare", "-b", "main", origin)
	base := filepath.Join(root, "run-base")
	checkout := filepath.Join(base, "repo")
	runGateGit(t, root, "clone", "--quiet", origin, checkout)
	runGateGit(t, checkout, "checkout", "--quiet", "-b", "main")
	env := &gateTestEnv{
		t:        t,
		base:     base,
		checkout: checkout,
		prof:     &gateFakeProfile{criticalModules: criticalModules},
	}
	env.g = gate.New(gate.Data{Detect: env.prof.detect, Timeout: 30 * time.Second})
	env.mainSHA = env.commit("main", mainFiles)
	runGateGit(t, checkout, "push", "--quiet", "origin", "main")
	runGateGit(t, checkout, "checkout", "--quiet", "-b", "feature/test")
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	return env
}

func runGateGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Kim Tester", "GIT_AUTHOR_EMAIL=kim@example.test",
		"GIT_COMMITTER_NAME=Kim Tester", "GIT_COMMITTER_EMAIL=kim@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func (e *gateTestEnv) commit(msg string, files map[string]string) string {
	e.t.Helper()
	for rel, content := range files {
		path := filepath.Join(e.checkout, rel)
		require.NoError(e.t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(e.t, os.WriteFile(path, []byte(content), 0o644))
	}
	runGateGit(e.t, e.checkout, "add", "-A")
	runGateGit(e.t, e.checkout, "commit", "--quiet", "-m", msg)
	return runGateGit(e.t, e.checkout, "rev-parse", "HEAD")
}

func (e *gateTestEnv) writeCriteria(c engine.Criteria) {
	e.t.Helper()
	body, err := json.Marshal(c)
	require.NoError(e.t, err)
	require.NoError(e.t, os.WriteFile(filepath.Join(engine.RunFolder(e.base), "criteria.json"), body, 0o644))
}

func (e *gateTestEnv) writeManifest(q engine.QATests) {
	e.t.Helper()
	body, err := json.Marshal(q)
	require.NoError(e.t, err)
	require.NoError(e.t, os.WriteFile(filepath.Join(engine.RunFolder(e.base), "qa-tests.json"), body, 0o644))
}

func (e *gateTestEnv) writeDeletedTests(raw string) {
	e.t.Helper()
	require.NoError(e.t, os.WriteFile(filepath.Join(engine.RunFolder(e.base), "deleted-tests.json"), []byte(raw), 0o644))
}

func checkNamed(checks []domain.CheckResult, name string) domain.CheckResult {
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	return domain.CheckResult{}
}

func TestGateRed_ManualOnlyCheckpointRejectsPerTestManifestEntries(t *testing.T) {
	manualCriteria := engine.Criteria{
		Criteria: []engine.Criterion{
			{
				ID:     "AC1",
				Text:   "visual check",
				Manual: "inspect page",
				ManualCases: []engine.ManualCase{
					{Kind: engine.KindHappy, Check: "page renders"},
				},
			},
		},
	}

	cases := []struct {
		name      string
		manifest  engine.QATests
		wantError bool
	}{
		{
			name:     "empty four lists allowed",
			manifest: engine.QATests{Files: []string{}},
		},
		{
			name: "non-empty tests refused",
			manifest: engine.QATests{
				Files: []string{},
				Tests: []engine.QATest{{File: "tests/shared_test.stub", Name: "TestAdd"}},
			},
			wantError: true,
		},
		{
			name: "non-empty supplementary_tests refused",
			manifest: engine.QATests{
				Files:              []string{},
				SupplementaryTests: []engine.QATest{{File: "tests/shared_test.stub", Name: "TestKeep"}},
			},
			wantError: true,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			env := newGateTestEnv(t, map[string]string{
				"tests/shared_test.stub": "acme.core TestKeep pass\n",
			}, nil)
			env.writeCriteria(manualCriteria)
			env.writeManifest(tt.manifest)

			res, err := env.g.Red(context.Background(), gate.RedData{
				Checkout:      env.checkout,
				SHA:           env.mainSHA,
				DefaultBranch: "main",
				RunBase:       env.base,
				Out:           filepath.Join(env.base, "red-out"),
			})

			if tt.wantError {
				require.ErrorIs(t, err, gate.ErrRefused)
				return
			}
			require.NoError(t, err)
			assert.True(t, res.Proof.ManualOnly())
		})
	}
}

func TestGateRun_CriticalModulesPrefixBoundaryExcludesSibling(t *testing.T) {
	t.Run("matches critical directory and excludes sibling prefix", func(t *testing.T) {
		env := newGateTestEnv(t, map[string]string{
			"tests/base_test.stub": "acme.core TestBase pass\n",
		}, []string{"src/critical"})
		env.writeCriteria(engine.Criteria{
			Criteria: []engine.Criterion{
				{
					ID:   "AC1",
					Text: "adds feature",
					Tests: []engine.TestRef{
						{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "tests/base_test.stub", JUnitName: "acme.core.TestAdd"},
					},
				},
			},
		})
		env.writeManifest(engine.QATests{
			Files: []string{},
			Tests: []engine.QATest{{File: "tests/base_test.stub", Name: "TestAdd"}},
		})
		qaSHA := env.commit("qa", map[string]string{
			"tests/base_test.stub": "acme.core TestBase pass\nacme.core TestAdd needs:src/critical/a.code\n",
		})
		redRes, err := env.g.Red(context.Background(), gate.RedData{
			Checkout:      env.checkout,
			SHA:           qaSHA,
			DefaultBranch: "main",
			RunBase:       env.base,
			Out:           filepath.Join(env.base, "red-out"),
		})
		require.NoError(t, err)

		head := env.commit("impl", map[string]string{
			"src/critical/a.code":       "critical\n",
			"src/critical_extra/b.code": "sibling\n",
		})
		res, err := env.g.Run(context.Background(), gate.RunData{
			Checkout:      env.checkout,
			SHA:           head,
			RunBase:       env.base,
			DefaultBranch: "main",
			Red:           redRes.Proof,
			Out:           filepath.Join(env.base, "gate-out"),
		})

		require.NoError(t, err)
		assert.Equal(t, domain.CheckDiagnostic, checkNamed(res.Checks, gate.CheckMutation).Status)
		recorded := env.prof.recordedMutationFiles()
		require.Len(t, recorded, 1)
		assert.Equal(t, []string{"src/critical/a.code"}, recorded[0])
	})

	t.Run("sibling prefix alone is n/a without calling mutation", func(t *testing.T) {
		env := newGateTestEnv(t, map[string]string{
			"tests/base_test.stub": "acme.core TestBase pass\n",
		}, []string{"src/critical"})
		env.writeCriteria(engine.Criteria{
			Criteria: []engine.Criterion{
				{
					ID:   "AC1",
					Text: "adds sibling",
					Tests: []engine.TestRef{
						{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: "tests/base_test.stub", JUnitName: "acme.core.TestAdd"},
					},
				},
			},
		})
		env.writeManifest(engine.QATests{
			Files: []string{},
			Tests: []engine.QATest{{File: "tests/base_test.stub", Name: "TestAdd"}},
		})
		qaSHA := env.commit("qa", map[string]string{
			"tests/base_test.stub": "acme.core TestBase pass\nacme.core TestAdd needs:src/critical_extra/b.code\n",
		})
		redRes, err := env.g.Red(context.Background(), gate.RedData{
			Checkout:      env.checkout,
			SHA:           qaSHA,
			DefaultBranch: "main",
			RunBase:       env.base,
			Out:           filepath.Join(env.base, "red-out"),
		})
		require.NoError(t, err)

		head := env.commit("impl", map[string]string{
			"src/critical_extra/b.code": "sibling\n",
		})
		res, err := env.g.Run(context.Background(), gate.RunData{
			Checkout:      env.checkout,
			SHA:           head,
			RunBase:       env.base,
			DefaultBranch: "main",
			Red:           redRes.Proof,
			Out:           filepath.Join(env.base, "gate-out"),
		})

		require.NoError(t, err)
		assert.Equal(t, domain.CheckNotApplicable, checkNamed(res.Checks, gate.CheckMutation).Status)
		assert.Empty(t, env.prof.recordedMutationFiles())
	})
}

func TestGateRed_RetainedPerTestAllowsSiblingEditAndRefusesOwnedEdit(t *testing.T) {
	const sharedFile = "tests/shared_test.stub"
	const baseStub = "acme.core TestRetained pass\nacme.core TestSibling pass\n"

	setup := func(t *testing.T) *gateTestEnv {
		t.Helper()
		env := newGateTestEnv(t, map[string]string{sharedFile: baseStub}, nil)
		env.writeCriteria(engine.Criteria{
			Criteria: []engine.Criterion{
				{
					ID:   "AC1",
					Text: "new behavior",
					Tests: []engine.TestRef{
						{ID: "T-red", Level: engine.LevelUnit, Kind: engine.KindHappy, File: sharedFile, JUnitName: "acme.core.TestNew"},
					},
				},
				{
					ID:   "AC2",
					Text: "existing behavior retained",
					Tests: []engine.TestRef{
						{ID: "T-ret", Level: engine.LevelUnit, Kind: engine.KindHappy, File: sharedFile, JUnitName: "acme.core.TestRetained", Proof: "retained"},
					},
				},
			},
		})
		env.writeManifest(engine.QATests{
			Files:              []string{},
			Tests:              []engine.QATest{{File: sharedFile, Name: "TestNew"}},
			SupplementaryTests: []engine.QATest{{File: sharedFile, Name: "TestRetained"}},
		})
		return env
	}

	t.Run("sibling edit in retained per-test file succeeds", func(t *testing.T) {
		env := setup(t)
		qaSHA := env.commit("qa adds red test in same file as retained test", map[string]string{
			sharedFile: "acme.core TestRetained pass\nacme.core TestSibling pass\nacme.core TestNew needs:src/new.txt\n",
		})

		res, err := env.g.Red(context.Background(), gate.RedData{
			Checkout:      env.checkout,
			SHA:           qaSHA,
			DefaultBranch: "main",
			RunBase:       env.base,
			Out:           filepath.Join(env.base, "red-out"),
		})

		require.NoError(t, err)
		var retained domain.CriterionTest
		for _, ct := range res.Proof.CriteriaTests {
			if ct.ID == "T-ret" {
				retained = ct
			}
		}
		assert.Equal(t, "TestRetained", retained.OwnedTest)
		assert.Equal(t, env.mainSHA, retained.BaselineSHA)
	})

	t.Run("editing retained per-test entry returns ErrRefused", func(t *testing.T) {
		env := setup(t)
		qaSHA := env.commit("qa modifies retained test", map[string]string{
			sharedFile: "acme.core TestRetained needs:src/new.txt\nacme.core TestSibling pass\nacme.core TestNew needs:src/new.txt\n",
		})

		_, err := env.g.Red(context.Background(), gate.RedData{
			Checkout:      env.checkout,
			SHA:           qaSHA,
			DefaultBranch: "main",
			RunBase:       env.base,
			Out:           filepath.Join(env.base, "red-out"),
		})

		require.ErrorIs(t, err, gate.ErrRefused)
	})
}

// red refused a table whose automated refs were all retained, with no red ref
func TestGateRed_RetainedOnlyTableStoresBaselineWithoutRedTests(t *testing.T) {
	const sharedFile = "tests/shared_test.stub"
	const missingFile = "tests/missing_test.stub"
	manualCriterion := engine.Criterion{
		ID:          "AC2",
		Text:        "visual check",
		Manual:      "inspect page",
		ManualCases: []engine.ManualCase{{Kind: engine.KindHappy, Check: "page renders"}},
	}

	cases := []struct {
		name    string
		file    string
		wantErr string
	}{
		{
			name: "retained and manual criteria accepted",
			file: sharedFile,
		},
		{
			name:    "no red, retained or manual-only table refused",
			file:    missingFile,
			wantErr: "no criterion test of run/criteria.json is in a QA test file",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			env := newGateTestEnv(t, map[string]string{sharedFile: "acme.core TestRetained pass\n"}, nil)
			env.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
				{ID: "AC1", Text: "existing behavior retained", Tests: []engine.TestRef{
					{ID: "T-ret", Level: engine.LevelUnit, Kind: engine.KindHappy, File: tt.file, JUnitName: "acme.core.TestRetained", Proof: "retained"},
				}},
				manualCriterion,
			}})
			env.writeManifest(engine.QATests{Files: []string{}, SupplementaryTests: []engine.QATest{{File: tt.file, Name: "TestRetained"}}})
			headSHA := env.commit("product change", map[string]string{"src/product.txt": "v2\n"})

			res, err := env.g.Red(context.Background(), gate.RedData{
				Checkout:      env.checkout,
				SHA:           headSHA,
				DefaultBranch: "main",
				RunBase:       env.base,
				Out:           filepath.Join(env.base, "red-out"),
			})

			if tt.wantErr != "" {
				require.ErrorIs(t, err, gate.ErrRefused)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, res.Proof.TestIDs)
			assert.False(t, res.Proof.ManualOnly())
			var retained domain.CriterionTest
			for _, ct := range res.Proof.CriteriaTests {
				if ct.ID == "T-ret" {
					retained = ct
				}
			}
			assert.Equal(t, env.mainSHA, retained.BaselineSHA)
			assert.FileExists(t, filepath.Join(env.base, "red-out", "retained-0", "junit.xml"))
		})
	}
}

func TestGateRed_PerTestReProofTracksChangedFilesAndPreservesOwnedTest(t *testing.T) {
	const sharedFile = "tests/shared_test.stub"
	env := newGateTestEnv(t, map[string]string{
		sharedFile: "acme.calc TestExisting pass\n",
	}, nil)
	env.writeCriteria(engine.Criteria{
		Criteria: []engine.Criterion{
			{
				ID:        "AC1",
				Text:      "adds two numbers",
				HasInputs: true,
				Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: sharedFile, JUnitName: "acme.calc.TestAdd"},
					{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: sharedFile, JUnitName: "acme.calc.TestAddNeg"},
				},
			},
		},
	})
	env.writeManifest(engine.QATests{
		Files: []string{},
		Tests: []engine.QATest{
			{File: sharedFile, Name: "TestAdd"},
			{File: sharedFile, Name: "TestAddNeg"},
		},
	})
	qaSHA1 := env.commit("initial qa per-test", map[string]string{
		sharedFile: "acme.calc TestExisting pass\nacme.calc TestAdd needs:src/v1.txt\nacme.calc TestAddNeg needs:src/v1.txt\n",
	})
	first, err := env.g.Red(context.Background(), gate.RedData{
		Checkout:      env.checkout,
		SHA:           qaSHA1,
		DefaultBranch: "main",
		RunBase:       env.base,
		Out:           filepath.Join(env.base, "red-1"),
	})
	require.NoError(t, err)

	qaSHA2 := env.commit("corrected qa per-test", map[string]string{
		sharedFile: "acme.calc TestExisting pass\nacme.calc TestAdd needs:src/v2.txt\nacme.calc TestAddNeg needs:src/v2.txt\n",
	})

	t.Run("valid per-test re-proof records changed file and keeps OwnedTest", func(t *testing.T) {
		second, err := env.g.Red(context.Background(), gate.RedData{
			Checkout:      env.checkout,
			SHA:           qaSHA2,
			Previous:      first.Proof,
			DefaultBranch: "main",
			RunBase:       env.base,
			Out:           filepath.Join(env.base, "red-2"),
		})

		require.NoError(t, err)
		assert.Equal(t, []string{sharedFile}, second.ChangedQAFiles)
		owned := map[string]string{}
		for _, ct := range second.Proof.CriteriaTests {
			owned[ct.ID] = ct.OwnedTest
		}
		assert.Equal(t, "TestAdd", owned["T1"])
		assert.Equal(t, "TestAddNeg", owned["T2"])
	})

	t.Run("re-proof dropping or renaming OwnedTest returns ErrRefused", func(t *testing.T) {
		qaSHA3 := env.commit("renamed owned test", map[string]string{
			sharedFile: "acme.calc TestExisting pass\nacme.calc TestAddRenamed needs:src/v2.txt\nacme.calc TestAddNeg needs:src/v2.txt\n",
		})
		env.writeCriteria(engine.Criteria{
			Criteria: []engine.Criterion{
				{
					ID:        "AC1",
					Text:      "adds two numbers",
					HasInputs: true,
					Tests: []engine.TestRef{
						{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: sharedFile, JUnitName: "acme.calc.TestAddRenamed"},
						{ID: "T2", Level: engine.LevelUnit, Kind: engine.KindNegative, File: sharedFile, JUnitName: "acme.calc.TestAddNeg"},
					},
				},
			},
		})
		env.writeManifest(engine.QATests{
			Files: []string{},
			Tests: []engine.QATest{
				{File: sharedFile, Name: "TestAddRenamed"},
				{File: sharedFile, Name: "TestAddNeg"},
			},
		})

		_, err := env.g.Red(context.Background(), gate.RedData{
			Checkout:      env.checkout,
			SHA:           qaSHA3,
			Previous:      first.Proof,
			DefaultBranch: "main",
			RunBase:       env.base,
			Out:           filepath.Join(env.base, "red-3"),
		})

		require.ErrorIs(t, err, gate.ErrRefused)
	})
}

func TestGateRun_TestCountRejectsDynamicallySkippedBaseTest(t *testing.T) {
	const oldFile = "tests/old_test.stub"
	const addFile = "tests/add_test.stub"
	env := newGateTestEnv(t, map[string]string{
		oldFile: "acme.core TestOld1 pass\nacme.core TestOld2 pass\nacme.core TestOld3 pass\nacme.core TestOld4 pass\n",
	}, nil)
	env.writeCriteria(engine.Criteria{
		Criteria: []engine.Criterion{
			{
				ID:   "AC1",
				Text: "adds feature",
				Tests: []engine.TestRef{
					{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addFile, JUnitName: "acme.add.TestAdd"},
				},
			},
		},
	})
	env.writeManifest(engine.QATests{Files: []string{addFile}})
	qaSHA := env.commit("qa", map[string]string{
		addFile: "acme.add TestAdd needs:src/add.txt\n",
	})
	redRes, err := env.g.Red(context.Background(), gate.RedData{
		Checkout:      env.checkout,
		SHA:           qaSHA,
		DefaultBranch: "main",
		RunBase:       env.base,
		Out:           filepath.Join(env.base, "red-out"),
	})
	require.NoError(t, err)

	head := env.commit("impl dynamically skips two base tests", map[string]string{
		"src/add.txt": "add\n",
		oldFile:       "acme.core TestOld1 pass\nacme.core TestOld2 skip\nacme.core TestOld3 skip\nacme.core TestOld4 pass\n",
	})

	t.Run("missing deletions file names dynamically skipped base tests", func(t *testing.T) {
		res, err := env.g.Run(context.Background(), gate.RunData{
			Checkout:      env.checkout,
			SHA:           head,
			RunBase:       env.base,
			DefaultBranch: "main",
			Red:           redRes.Proof,
			Out:           filepath.Join(env.base, "gate-1"),
		})

		require.NoError(t, err)
		check := checkNamed(res.Checks, gate.CheckTestCount)
		assert.Equal(t, domain.CheckFail, check.Status, check.Detail)
		assert.Contains(t, check.Detail, "acme.core.TestOld2")
		assert.Contains(t, check.Detail, "acme.core.TestOld3")
	})

	t.Run("incomplete deletions file names remaining dynamically skipped test", func(t *testing.T) {
		env.writeDeletedTests(`{"deletions":[{"junit_name":"acme.core.TestOld2","reason":"duplicate"}]}`)

		res, err := env.g.Run(context.Background(), gate.RunData{
			Checkout:      env.checkout,
			SHA:           head,
			RunBase:       env.base,
			DefaultBranch: "main",
			Red:           redRes.Proof,
			Out:           filepath.Join(env.base, "gate-2"),
		})

		require.NoError(t, err)
		check := checkNamed(res.Checks, gate.CheckTestCount)
		assert.Equal(t, domain.CheckFail, check.Status, check.Detail)
		assert.Contains(t, check.Detail, "acme.core.TestOld3")
	})

	t.Run("naming every dynamically skipped base test passes test-count", func(t *testing.T) {
		env.writeDeletedTests(`{"deletions":[{"junit_name":"acme.core.TestOld2","reason":"duplicate"},{"junit_name":"acme.core.TestOld3","reason":"duplicate"}]}`)

		res, err := env.g.Run(context.Background(), gate.RunData{
			Checkout:      env.checkout,
			SHA:           head,
			RunBase:       env.base,
			DefaultBranch: "main",
			Red:           redRes.Proof,
			Out:           filepath.Join(env.base, "gate-3"),
		})

		require.NoError(t, err)
		check := checkNamed(res.Checks, gate.CheckTestCount)
		assert.Equal(t, domain.CheckPass, check.Status, check.Detail)
	})
}

func TestGateRun_TestCountNormalizesNetworkAddressesInTestNames(t *testing.T) {
	// fails when a random httptest port in a subtest name makes an unchanged base test look removed
	const oldFile = "tests/old_test.stub"
	const addFile = "tests/add_test.stub"
	const baseTests = "acme.core TestOld pass\n" +
		"acme.core TestOld2 pass\n" +
		"acme.feed TestFeed/http://127.0.0.1:36825/same.xml pass\n" +
		"acme.feed TestFeed/http://127.0.0.1:41111/same.xml pass\n" +
		"acme.feed TestFeed/http://[::1]:43601/feed.xml pass\n" +
		"acme.feed TestFeed/http://localhost:43601/feed.xml pass\n"
	const oldListed = `{"junit_name":"acme.core.TestOld","reason":"duplicate"},{"junit_name":"acme.core.TestOld2","reason":"duplicate"}`

	cases := []struct {
		name       string
		headTests  string
		deletions  string
		wantStatus domain.CheckStatus
	}{
		{
			name: "only ports differ passes",
			headTests: "acme.feed TestFeed/http://127.0.0.1:5001/same.xml pass\n" +
				"acme.feed TestFeed/http://127.0.0.1:5002/same.xml pass\n" +
				"acme.feed TestFeed/http://[::1]:5003/feed.xml pass\n" +
				"acme.feed TestFeed/http://localhost:5003/feed.xml pass\n",
			deletions:  oldListed,
			wantStatus: domain.CheckPass,
		},
		{
			name: "removing one of two same-normalized subtests is refused",
			headTests: "acme.feed TestFeed/http://127.0.0.1:5001/same.xml pass\n" +
				"acme.feed TestFeed/http://[::1]:5003/feed.xml pass\n" +
				"acme.feed TestFeed/http://localhost:5003/feed.xml pass\n",
			deletions:  oldListed,
			wantStatus: domain.CheckFail,
		},
		{
			name: "deletion entry with another port matches",
			headTests: "acme.feed TestFeed/http://127.0.0.1:5001/same.xml pass\n" +
				"acme.feed TestFeed/http://[::1]:5003/feed.xml pass\n" +
				"acme.feed TestFeed/http://localhost:5003/feed.xml pass\n",
			deletions:  oldListed + `,{"junit_name":"acme.feed.TestFeed/http://127.0.0.1:9999/same.xml","reason":"duplicate"}`,
			wantStatus: domain.CheckPass,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			env := newGateTestEnv(t, map[string]string{oldFile: baseTests}, nil)
			env.writeCriteria(engine.Criteria{
				Criteria: []engine.Criterion{
					{
						ID:   "AC1",
						Text: "adds feature",
						Tests: []engine.TestRef{
							{ID: "T1", Level: engine.LevelUnit, Kind: engine.KindHappy, File: addFile, JUnitName: "acme.add.TestAdd"},
						},
					},
				},
			})
			env.writeManifest(engine.QATests{Files: []string{addFile}})
			qaSHA := env.commit("qa", map[string]string{addFile: "acme.add TestAdd needs:src/add.txt\n"})
			redRes, err := env.g.Red(context.Background(), gate.RedData{
				Checkout:      env.checkout,
				SHA:           qaSHA,
				DefaultBranch: "main",
				RunBase:       env.base,
				Out:           filepath.Join(env.base, "red-out"),
			})
			require.NoError(t, err)
			head := env.commit("impl", map[string]string{"src/add.txt": "add\n", oldFile: tt.headTests})
			env.writeDeletedTests(fmt.Sprintf(`{"deletions":[%s]}`, tt.deletions))

			res, err := env.g.Run(context.Background(), gate.RunData{
				Checkout:      env.checkout,
				SHA:           head,
				RunBase:       env.base,
				DefaultBranch: "main",
				Red:           redRes.Proof,
				Out:           filepath.Join(env.base, "gate-out"),
			})

			require.NoError(t, err)
			check := checkNamed(res.Checks, gate.CheckTestCount)
			assert.Equal(t, tt.wantStatus, check.Status, check.Detail)
		})
	}
}

// TECH-184: after a default branch merge, QA must import the merged file whole into supplementary_files; that made
// the retained per-test ref resolve as a whole-file ref and the re-proof refused it as "dropped or changed"
func TestGateRed_RetainedPerTestChangedUpstreamRenewsAfterMergeImport(t *testing.T) {
	const redFile = "tests/new_test.stub"
	const retainedFile = "tests/retained_test.stub"

	setup := func(t *testing.T) (*gateTestEnv, gate.RedResult, string) {
		t.Helper()
		env := newGateTestEnv(t, map[string]string{retainedFile: "acme.core TestRetained pass\n"}, nil)
		env.writeCriteria(engine.Criteria{Criteria: []engine.Criterion{
			{ID: "AC1", Text: "new behavior", Tests: []engine.TestRef{
				{ID: "T-red", Level: engine.LevelUnit, Kind: engine.KindHappy, File: redFile, JUnitName: "acme.core.TestNew"},
			}},
			{ID: "AC2", Text: "existing behavior retained", Tests: []engine.TestRef{
				{ID: "T-ret", Level: engine.LevelUnit, Kind: engine.KindHappy, File: retainedFile, JUnitName: "acme.core.TestRetained", Proof: "retained"},
			}},
		}})
		env.writeManifest(engine.QATests{
			Files:              []string{redFile},
			SupplementaryTests: []engine.QATest{{File: retainedFile, Name: "TestRetained"}},
		})
		qaSHA := env.commit("qa red test", map[string]string{redFile: "acme.core TestNew needs:src/new.txt\n"})
		first, err := env.g.Red(context.Background(), gate.RedData{
			Checkout: env.checkout, SHA: qaSHA, DefaultBranch: "main", RunBase: env.base, Out: filepath.Join(env.base, "red-1"),
		})
		require.NoError(t, err)
		env.commit("impl", map[string]string{"src/new.txt": "new\n"})

		runGateGit(t, env.checkout, "checkout", "--quiet", "main")
		env.commit("upstream changes the retained test body for its new code", map[string]string{
			retainedFile:   "acme.core TestRetained needs:src/main.txt\n",
			"src/main.txt": "main\n",
		})
		runGateGit(t, env.checkout, "push", "--quiet", "origin", "main")
		runGateGit(t, env.checkout, "checkout", "--quiet", "feature/test")
		runGateGit(t, env.checkout, "merge", "--quiet", "--no-edit", "origin/main")
		env.writeManifest(engine.QATests{
			Files:              []string{redFile},
			SupplementaryFiles: []string{retainedFile},
			SupplementaryTests: []engine.QATest{{File: retainedFile, Name: "TestRetained"}},
		})
		return env, first, runGateGit(t, env.checkout, "rev-parse", "HEAD")
	}

	t.Run("upstream change renews the retained baseline and keeps the per-test identity", func(t *testing.T) {
		env, first, mergeSHA := setup(t)

		second, err := env.g.Red(context.Background(), gate.RedData{
			Checkout: env.checkout, SHA: mergeSHA, Previous: first.Proof, DefaultBranch: "main", RunBase: env.base, Out: filepath.Join(env.base, "red-2"),
		})

		require.NoError(t, err)
		var retained domain.CriterionTest
		for _, ct := range second.Proof.CriteriaTests {
			if ct.ID == "T-ret" {
				retained = ct
			}
		}
		assert.Equal(t, "TestRetained", retained.OwnedTest)
		assert.NotEqual(t, env.mainSHA, retained.BaselineSHA)
	})

	t.Run("a run change of the retained test after the merge returns ErrRefused", func(t *testing.T) {
		env, first, _ := setup(t)
		edited := env.commit("run edits the retained test", map[string]string{retainedFile: "acme.core TestRetained pass\n"})

		_, err := env.g.Red(context.Background(), gate.RedData{
			Checkout: env.checkout, SHA: edited, Previous: first.Proof, DefaultBranch: "main", RunBase: env.base, Out: filepath.Join(env.base, "red-2"),
		})

		require.ErrorIs(t, err, gate.ErrRefused)
	})
}
