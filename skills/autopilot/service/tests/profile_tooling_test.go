//go:build tooling

package tests_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/gate/profile"
)

// toolingFixture is a tiny repo: base holds the first commit on main, change the
// feature commit. changed is the covered, fully tested file the mutation run gets;
// the change also adds an untested file, so diff coverage is below 100 % and any
// mutant of that file would show as survived or not covered.
type toolingFixture struct {
	runtime []string
	base    map[string]string
	change  map[string]string
	changed string
	testIDs []string
}

var toolingFixtures = map[string]toolingFixture{
	"go": {
		runtime: []string{"go", "uvx"},
		base: map[string]string{
			"go.mod":       "module example.com/acmecalc\n\ngo 1.27\n",
			"calc.go":      "package acmecalc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
			"calc_test.go": "package acmecalc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"add\")\n\t}\n}\n",
		},
		change: map[string]string{
			"calc.go": "package acmecalc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\nfunc Triple(a int) int {\n\treturn a * 3\n}\n",
			"calc_test.go": "package acmecalc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"add\")\n\t}\n}\n\n" +
				"func TestTriple(t *testing.T) {\n\tt.Run(\"of two\", func(t *testing.T) {\n\t\tif Triple(2) != 6 {\n\t\t\tt.Fatal(\"triple\")\n\t\t}\n\t})\n}\n",
			"other.go": "package acmecalc\n\nfunc Neg(a int) int {\n\tif a > 0 {\n\t\treturn -a\n\t}\n\treturn a\n}\n",
		},
		changed: "calc.go",
		testIDs: []string{"example.com/acmecalc.TestAdd", "example.com/acmecalc.TestTriple", "example.com/acmecalc.TestTriple/of_two"},
	},
	"python": {
		runtime: []string{"uv", "uvx"},
		base: map[string]string{
			"pyproject.toml":       "[project]\nname = \"acmecalc\"\nversion = \"0.1.0\"\nrequires-python = \">=3.10\"\n\n[tool.pytest.ini_options]\npythonpath = [\".\"]\n\n[tool.mutmut]\nsource_paths = [\"acmecalc\"]\n",
			"acmecalc/__init__.py": "",
			"acmecalc/core.py":     "def add(a, b):\n    return a + b\n",
			"tests/test_core.py":   "from acmecalc.core import add\n\n\ndef test_add():\n    assert add(2, 3) == 5\n",
		},
		change: map[string]string{
			"acmecalc/core.py":   "def add(a, b):\n    return a + b\n\n\ndef triple(a):\n    return a * 3\n",
			"acmecalc/other.py":  "def neg(a):\n    if a > 0:\n        return -a\n    return a\n",
			"tests/test_core.py": "import acmecalc.other\nfrom acmecalc.core import add, triple\n\n\ndef test_add():\n    assert add(2, 3) == 5\n\n\nclass TestTriple:\n    def test_of_two(self):\n        assert triple(2) == 6\n",
		},
		changed: "acmecalc/core.py",
		testIDs: []string{"tests.test_core.test_add", "tests.test_core.TestTriple.test_of_two"},
	},
	"node test": {
		runtime: []string{"node", "npm", "npx", "uvx"},
		base: map[string]string{
			"package.json":      "{\"name\": \"acmecalc\", \"version\": \"0.1.0\", \"type\": \"module\", \"scripts\": {\"test\": \"node --test\"}}\n",
			"src/calc.js":       "export function add(a, b) {\n  return a + b;\n}\n",
			"test/calc.test.js": "import { test } from 'node:test';\nimport assert from 'node:assert/strict';\nimport { add } from '../src/calc.js';\n\ntest('add', () => {\n  assert.equal(add(2, 3), 5);\n});\n",
		},
		change: map[string]string{
			"src/calc.js":  "export function add(a, b) {\n  return a + b;\n}\n\nexport function triple(a) {\n  return a * 3;\n}\n",
			"src/other.js": "export function neg(a) {\n  if (a > 0) {\n    return -a;\n  }\n  return a;\n}\n",
			"test/calc.test.js": "import { test, describe } from 'node:test';\nimport assert from 'node:assert/strict';\nimport { add, triple } from '../src/calc.js';\nimport '../src/other.js';\n\n" +
				"test('add', () => {\n  assert.equal(add(2, 3), 5);\n});\n\ndescribe('triple', () => {\n  test('of two', () => {\n    assert.equal(triple(2), 6);\n  });\n});\n",
		},
		changed: "src/calc.js",
		testIDs: []string{"test/calc.test.js > add", "test/calc.test.js > triple > of two"},
	},
	"node vitest": {
		runtime: []string{"node", "npm", "npx", "uvx"},
		base: map[string]string{
			"package.json":      "{\"name\": \"acmecalc\", \"version\": \"0.1.0\", \"type\": \"module\", \"devDependencies\": {\"vitest\": \"5.1.0\", \"@vitest/coverage-v8\": \"5.1.0\"}}\n",
			"src/calc.js":       "export function add(a, b) {\n  return a + b;\n}\n",
			"test/calc.test.js": "import { test, expect } from 'vitest';\nimport { add } from '../src/calc.js';\n\ntest('add', () => {\n  expect(add(2, 3)).toBe(5);\n});\n",
		},
		change: map[string]string{
			"src/calc.js":  "export function add(a, b) {\n  return a + b;\n}\n\nexport function triple(a) {\n  return a * 3;\n}\n",
			"src/other.js": "export function neg(a) {\n  if (a > 0) {\n    return -a;\n  }\n  return a;\n}\n",
			"test/calc.test.js": "import { test, describe, expect } from 'vitest';\nimport { add, triple } from '../src/calc.js';\nimport '../src/other.js';\n\n" +
				"test('add', () => {\n  expect(add(2, 3)).toBe(5);\n});\n\ndescribe('triple', () => {\n  test('of two', () => {\n    expect(triple(2)).toBe(6);\n  });\n});\n",
		},
		changed: "src/calc.js",
		testIDs: []string{"test/calc.test.js > add", "test/calc.test.js > triple > of two"},
	},
}

func TestProfileTooling(t *testing.T) {
	for name, fx := range toolingFixtures {
		t.Run(name, func(t *testing.T) {
			for _, bin := range fx.runtime {
				if _, err := exec.LookPath(bin); err != nil {
					t.Skipf("base runtime %q is not on PATH", bin)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			repo := toolingRepo(t, fx)
			dirs := profile.Dirs{Repo: repo, Out: t.TempDir()}

			p, err := profile.Usable(repo, nil)
			require.NoError(t, err)
			require.NoError(t, p.Probe(ctx, dirs))

			run, err := p.Tests(ctx, dirs)
			require.NoError(t, err)
			assert.Zero(t, run.ExitCode)
			assert.ElementsMatch(t, fx.testIDs, junitTestIDs(t, p, repo, run.JUnit))

			cover, err := p.DiffCoverage(ctx, dirs, run.Coverage, "main")
			require.NoError(t, err)
			assert.Equal(t, profile.StatusMeasured, cover.Status)
			assert.Positive(t, cover.Missing)
			assert.Greater(t, cover.Lines, cover.Missing)

			unreported, err := p.UnreportedCode(dirs, run.Coverage, []string{fx.changed})
			require.NoError(t, err)
			assert.Empty(t, unreported, "the real coverage report must hold the changed file")

			mutation, err := p.Mutation(ctx, dirs, []string{fx.changed, "README.md"})
			require.NoError(t, err)
			assert.Equal(t, profile.StatusMeasured, mutation.Status)
			assert.Positive(t, mutation.Killed)
			assert.Zero(t, mutation.Survived)
			assert.Zero(t, mutation.NoCoverage)
			t.Logf("diff coverage %+v, mutation %+v", cover, mutation)
		})
	}
}

func toolingRepo(t *testing.T, fx toolingFixture) string {
	t.Helper()
	repo := t.TempDir()
	writeTree(t, repo, fx.base)
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	git(t, repo, "checkout", "-q", "-b", "feature")
	writeTree(t, repo, fx.change)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "feature")
	return repo
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	base := []string{"-c", "user.name=autopilot-test", "-c", "user.email=autopilot-test@example.com", "-c", "commit.gpgsign=false"}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

type junitNode struct {
	Cases  []junitCase `xml:"testcase"`
	Suites []junitNode `xml:"testsuite"`
}

type junitCase struct {
	Classname string    `xml:"classname,attr"`
	Name      string    `xml:"name,attr"`
	File      string    `xml:"file,attr"`
	Failure   *struct{} `xml:"failure"`
	Error     *struct{} `xml:"error"`
}

func junitTestIDs(t *testing.T, p profile.Profile, repo, path string) []string {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var root junitNode
	require.NoError(t, xml.Unmarshal(body, &root))
	var ids []string
	var walk func(n junitNode)
	walk = func(n junitNode) {
		for _, c := range n.Cases {
			assert.Nil(t, c.Failure, c.Name)
			assert.Nil(t, c.Error, c.Name)
			ids = append(ids, p.TestID(repo, profile.JUnitCase{Classname: c.Classname, Name: c.Name, File: c.File}))
		}
		for _, s := range n.Suites {
			walk(s)
		}
	}
	walk(root)
	return ids
}

// A repo whose module sits in a subfolder (the dir override) must still match its changed lines with the
// coverage report and with the mutation run.
func TestProfileTooling_GoModuleInASubfolder(t *testing.T) {
	fx := toolingFixtures["go"]
	for _, bin := range fx.runtime {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("base runtime %q is not on PATH", bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sub := func(files map[string]string) map[string]string {
		out := map[string]string{"README.md": "acme\n"}
		for name, body := range files {
			out[filepath.Join("svc", name)] = body
		}
		return out
	}
	repo := toolingRepo(t, toolingFixture{base: sub(fx.base), change: sub(fx.change)})
	dirs := profile.Dirs{Repo: filepath.Join(repo, "svc"), Out: t.TempDir(), Base: "main"}
	p, err := profile.Usable(dirs.Repo, nil)
	require.NoError(t, err)
	require.NoError(t, p.Probe(ctx, dirs))
	run, err := p.Tests(ctx, dirs)
	require.NoError(t, err)

	cover, err := p.DiffCoverage(ctx, dirs, run.Coverage, "main")
	require.NoError(t, err)
	mutation, err := p.Mutation(ctx, dirs, []string{fx.changed})
	require.NoError(t, err)

	assert.Equal(t, profile.StatusMeasured, cover.Status)
	assert.Greater(t, cover.Lines, cover.Missing, "the changed lines of the subfolder must match the coverage report")
	assert.Equal(t, profile.StatusMeasured, mutation.Status)
	assert.Positive(t, mutation.Killed, "the mutation run must find the changed lines of the subfolder")
}

type managedIntentFixture struct {
	Dirs profile.Dirs
	Root string
	Authorization string
	Stage string
	Binding profile.ManagedIntentAuthorization
}

const managedIntentFlow = `export function observeFlow(mode) {
  const socket = { readyState: 1 };
  const session = {};
  const browser = { session };
  const sockets = [socket];
  let view = { generation: 2, sequence: 20, appliedRequest: 0, entry: 1 };
  const queue = [];
  let current;
  let nextRequest = 12;
  const waitingResults = [];
  const sentTimes = [];
  const state = { kind: 'ready' };
  const header = { request: 11, generation: 2, entry: 1, bytes: new Uint8Array([1]) };
  let bytes;
  let value;
  let result;
  const request = 11;
  if (mode !== 'no-target') {
    globalThis.__observerSite = 0;
  }
  globalThis.__observerSite = 1;
  queue.push(header);
  globalThis.__observerSite = 2;
  if (mode === 'sent') {
    current = queue.shift();
    bytes = current.bytes;
    globalThis.__observerSite = 3;
  }
  globalThis.__observerSite = 4;
  globalThis.__observerSite = 5;
  globalThis.__observerSite = 6;
  current = mode === 'absent' ? undefined : view;
  if (mode === 'owner-null') current = null;
  if (mode === 'owner-false') current = false;
  for (let sample = 0; sample < (mode === 'overflow' ? 160 : mode === 'byte-flood' ? 100 : 1); sample++) {
    globalThis.__observerSite = 7;
  }
  if (globalThis.__observerResolved) {
    globalThis.__observerSite = 8;
  }
  if (globalThis.__observerDisconnect) {
    globalThis.__observerSite = 9;
  }
  globalThis.__observerSite = 10;
  return Boolean(result && current && current.appliedRequest >= request);
}
`

func managedIntentRepo(t *testing.T, mode string) managedIntentFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	source := filepath.Join(root, ".autopilot-runs", "RUN-1", "widget")
	flow := managedIntentFlow
	if mode == "missing-local" {
		flow = strings.Replace(flow, "  let value;\n", "", 1)
	}
	if mode == "private-scalar" {
		flow = strings.Replace(flow, "generation: 2, sequence: 20", "generation: 'fixture-private-canary', sequence: 20", 1)
	}
	for name, expression := range map[string]string{"object":"({payload:'fixture-private-canary'})","negative":"-1","not-a-number":"Number.NaN","unsafe-integer":"(Number.MAX_SAFE_INTEGER + 1)"} {
		if mode==name {flow=strings.Replace(flow,"generation: 2, sequence: 20",fmt.Sprintf("generation: %s, sequence: 20",expression),1)}
	}
	if mode=="null" {
		flow=strings.Replace(flow,"generation: 2, sequence: 20, appliedRequest: 0, entry: 1","generation: null, sequence: null, appliedRequest: null, entry: null",1)
	}
	if mode=="result-present" {
		flow=strings.Replace(flow,"  let result;","  let result = { generation: 0, request: 0, status: 2, refusal: 1, ownerSequence: 0 };",1)
	}
	for name, expression:=range map[string]string{"result-null":"null","result-false":"false","result-zero":"0"} {
		if mode==name {flow=strings.Replace(flow,"  let result;",fmt.Sprintf("  let result = %s;",expression),1)}
	}
	if mode=="zero" {flow=strings.Replace(flow,"generation: 2, sequence: 20, appliedRequest: 0, entry: 1","generation: 0, sequence: 0, appliedRequest: 0, entry: 0",1)}
	testBody:=fmt.Sprintf("import { test, expect } from 'vitest';\nimport { observeFlow } from './flow.js';\ntest('deliberate', () => expect(observeFlow(%q)).toBe(true));\ntest('control', () => expect(1).toBe(1));\n",mode)
	if mode=="multi-socket" {
		testBody="import { test, expect } from 'vitest';\nimport { observeFlow } from './flow.js';\ntest('deliberate', () => { observeFlow('unsent'); expect(observeFlow('no-target')).toBe(true); });\ntest('control', () => expect(1).toBe(1));\n"
	}
	if mode=="stale-source" {
		testBody="import { test, expect } from 'vitest';\nimport { readFileSync, writeFileSync } from 'node:fs';\nconst source = new URL('./flow.js', import.meta.url);\nwriteFileSync(source, `${readFileSync(source,'utf8')}\\n// changed after authorization\\n`);\nconst { observeFlow } = await import('./flow.js');\ntest('deliberate', () => expect(observeFlow('unsent')).toBe(true));\ntest('control', () => expect(1).toBe(1));\n"
	}
	if mode=="rebound" {
		testBody=`import { test, expect, vi } from 'vitest';
import { Session } from 'node:inspector';
import { writeFileSync } from 'node:fs';
import { observeFlow } from './flow.js';
const inspector = new Session();
inspector.connect();
let scripts = 0;
inspector.on('Debugger.scriptParsed', ({params}) => { if (params.url.endsWith('/flow.js')) scripts++; });
inspector.post('Debugger.enable');
observeFlow('unsent');
vi.resetModules();
const rebound = await import('./flow.js');
writeFileSync('.observer-mapping-witness', JSON.stringify({scripts}));
test('deliberate', () => expect(rebound.observeFlow('unsent')).toBe(true));
test('control', () => expect(1).toBe(1));
inspector.disconnect();
`
	}
	if mode=="ambiguous-mapping" {
		testBody=`import { test, expect } from 'vitest';
import { Session } from 'node:inspector';
import { SourceMap } from 'node:module';
import { fileURLToPath } from 'node:url';
import { writeFileSync } from 'node:fs';
import { observeFlow } from './flow.js';
const filename = fileURLToPath(new URL('./flow.js',import.meta.url));
const inspector = new Session();
inspector.connect();
const parsed = [];
inspector.on('Debugger.scriptParsed', ({params}) => { if (params.url.endsWith('/flow.js')) parsed.push(params); });
const post = (method,args={}) => new Promise((resolve,reject) => inspector.post(method,args,(err,result)=>err?reject(err):resolve(result)));
await post('Debugger.enable');
const script = parsed.at(-1);
const module = globalThis.__vitest_worker__.evaluatedModules.getModuleById(filename);
const map = new SourceMap(JSON.parse(module.meta.sourceMap));
writeFileSync('.observer-mapping-probe',JSON.stringify({start_line:script.startLine,start_column:script.startColumn}));
const result = await post('Debugger.getPossibleBreakpoints', {
  start: {scriptId:script.scriptId,lineNumber:script.startLine,columnNumber:Math.max(0,script.startColumn)},
  end: {scriptId:script.scriptId,lineNumber:script.endLine,columnNumber:script.endColumn},
});
const groups = new Map();
for (const location of result.locations) {
  const entry = map.findEntry(location.lineNumber,location.columnNumber);
  if (typeof entry.originalSource !== 'string' || !entry.originalSource.endsWith('/flow.js')) continue;
  const key = JSON.stringify([entry.originalLine,entry.originalColumn]);
  groups.set(key,(groups.get(key)||0)+1);
}
const ambiguous = [...groups.entries()].find(([,count])=>count>1);
writeFileSync('.observer-mapping-witness',JSON.stringify(ambiguous ?
  {line:JSON.parse(ambiguous[0])[0],column:JSON.parse(ambiguous[0])[1],candidates:ambiguous[1]} : {candidates:0}));
inspector.disconnect();
test('deliberate', () => expect(observeFlow('unsent')).toBe(true));
test('control', () => expect(1).toBe(1));
`
	}
	if mode=="sockets-limit"||mode=="bytes-limit" {
		inner:="unsent";iterations:=17
		if mode=="bytes-limit" {inner="byte-flood";iterations=3}
		testBody=fmt.Sprintf("import { test, expect } from 'vitest';\nimport { observeFlow } from './flow.js';\ntest('deliberate', () => { for (let n=0;n<%d;n++) observeFlow(%q); expect(false).toBe(true); });\ntest('control', () => expect(1).toBe(1));\n",iterations,inner)
	}
	if mode=="worker-crash" {
		testBody="import { test, expect, afterAll } from 'vitest';\nimport { writeFileSync } from 'node:fs';\nimport { observeFlow } from './flow.js';\ntest('deliberate', () => expect(observeFlow('unsent')).toBe(true));\ntest('control', () => expect(1).toBe(1));\nafterAll(() => new Promise(() => setImmediate(() => { writeFileSync('.observer-crash-reached','ready'); process.kill(process.pid, 'SIGKILL'); })));\n"
	}
	if mode=="cancel" {
		testBody="import { test } from 'vitest';\nimport { writeFileSync } from 'node:fs';\nimport { spawn } from 'node:child_process';\nimport { observeFlow } from './flow.js';\ntest('wait', async () => { observeFlow('unsent'); const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{stdio:'ignore'}); writeFileSync('.observer-child',String(child.pid)); await new Promise(()=>{}); });\n"
	}
	if mode=="workers-limit" {
		testBody="import { test, expect } from 'vitest';\nimport { observeFlow } from './flow.js';\ntest('deliberate', () => expect(observeFlow('unsent')).toBe(true));\ntest('control', () => expect(1).toBe(1));\n"
	}
	writeTree(t, source, map[string]string{
		"package.json": `{"type":"module","devDependencies":{"vitest":"5.1.2"}}`,
		"flow.js": flow,
		"flow.test.js": testBody,
		"vitest.config.mjs": "export default { test: { maxWorkers: 4, fileParallelism: true } };\n",
	})
	if mode=="multiworker" {
		writeTree(t,source,map[string]string{"second.test.js":testBody,"third.test.js":testBody,"fourth.test.js":testBody})
	}
	if mode=="workers-limit" {
		for n:=1;n<17;n++ {writeTree(t,source,map[string]string{fmt.Sprintf("worker-%02d.test.js",n):testBody})}
	}
	git(t, source, "init", "-q", "-b", "main")
	git(t, source, "add", "-A")
	git(t, source, "commit", "-q", "-m", "fixture")
	head, err := exec.Command("git", "-C", source, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	clone := filepath.Join(root, "autopilot-gate-fixture", "head")
	require.NoError(t, os.MkdirAll(filepath.Dir(clone), 0o700))
	git(t, source, "worktree", "add", "--detach", "-q", clone)
	out := filepath.Join(root, ".autopilot-runs", "RUN-1", "run", "gate", "widget", "head-again")
	require.NoError(t, os.MkdirAll(out, 0o700))
	writeTree(t, clone, map[string]string{"node_modules/vitest/package.json": `{"version":"5.1.2"}`})
	_, filename, _, ok := runtime.Caller(0)
	require.True(t, ok)
	preset, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "..", "internal", "gate", "profile", "observers", "managed-intent.cjs"))
	require.NoError(t, err)
	authorization := filepath.Join(root, ".workspace", "autopilot", "diagnostic-releases", "RUN-1", "widget.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(authorization), 0o700))
	binding := profile.ManagedIntentAuthorization{
		Version: 1, Preset: "managed-intent-v1", PresetSHA256: fmt.Sprintf("%x", sha256.Sum256(preset)),
		Run: "RUN-1", Repo: "widget", Head: strings.TrimSpace(string(head)), TestDir: ".", Output: out,
		Attempt: "attempt-one", ExpiresAt: time.Now().Add(30*time.Minute), VitestVersion: "5.1.2",
		Sources: []profile.ManagedIntentSource{{Path:"flow.js", SHA256:fmt.Sprintf("%x", sha256.Sum256([]byte(flow)))}},
	}
	for n, kind := range []string{"target","action","enqueued","transmitted","incoming-result","queue","request","predicate","resolved","disconnect","cleanup"} {
		index := strings.Index(flow, fmt.Sprintf("globalThis.__observerSite = %d;", n))
		require.NotEqual(t, -1, index)
		prefix := flow[:index]
		binding.Sites = append(binding.Sites, profile.ManagedIntentSite{
			Kind:kind, Source:"flow.js", Line:strings.Count(prefix,"\n"), Column:len(prefix)-strings.LastIndex(prefix,"\n")-1,
		})
	}
	return managedIntentFixture{Dirs:profile.Dirs{Repo:clone, Out:out}, Root:root, Authorization:authorization,
		Stage:filepath.Join(root,".workspace","autopilot","diagnostic-captures","RUN-1","widget","attempt-one"), Binding:binding}
}

func saveManagedIntentAuthorization(t *testing.T, fx managedIntentFixture) {
	t.Helper()
	body, err := json.Marshal(fx.Binding)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(fx.Authorization, body, 0o600))
}

// fails when invalid or reused observer authority launches a native command.
func TestProfileTooling_ManagedIntentAuthorization(t *testing.T) {
	if fixturePath:=os.Getenv("AUTOPILOT_METADATA_FIXTURE");fixturePath!="" {
		body,readErr:=os.ReadFile(fixturePath);require.NoError(t,readErr)
		var fx managedIntentFixture;require.NoError(t,json.Unmarshal(body,&fx))
		p,detectErr:=profile.Detect(fx.Dirs.Repo,nil);require.NoError(t,detectErr)
		require.Equal(t,profile.LanguageNode,p.Language)
		ctx,cancel:=context.WithTimeout(t.Context(),2*time.Second);defer cancel()
		watched:=make(chan error,1)
		go func(){
			<-ctx.Done()
			if errors.Is(ctx.Err(),context.DeadlineExceeded) {
				watched<-os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-metadata-deadline"),[]byte("deadline"),0o600)
			} else {watched<-nil}
		}()
		require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-metadata-started"),[]byte("CountTests"),0o600))
		start:=time.Now()
		result,callErr:=p.CountTests(ctx,fx.Dirs)
		cancel();require.NoError(t,<-watched)
		status,marshalErr:=json.Marshal(struct {
			Returned bool `json:"returned"`
			Refused bool `json:"authorization_refused"`
			ContextEnded bool `json:"context_ended"`
			UnexpectedError bool `json:"unexpected_error"`
			NativeExit int `json:"native_exit"`
			WallMillis int64 `json:"wall_millis"`
		}{Returned:true,Refused:errors.Is(callErr,profile.ErrObserverAuthorization),ContextEnded:ctx.Err()==context.DeadlineExceeded,
			UnexpectedError:callErr!=nil&&!errors.Is(callErr,profile.ErrObserverAuthorization),NativeExit:result.ExitCode,WallMillis:time.Since(start).Milliseconds()})
		require.NoError(t,marshalErr)
		require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-metadata-result.json"),status,0o600))
		return
	}
	bin := t.TempDir()
	gitTool,lookupErr:=exec.LookPath("git");require.NoError(t,lookupErr)
	writeTree(t, bin, map[string]string{
		"npm": "#!/bin/sh\nexit 0\n",
		"git":fmt.Sprintf("#!/bin/sh\ncheckout=\nprevious=\nfor arg in \"$@\"; do if [ \"$previous\" = -C ]; then checkout=$arg; fi; previous=$arg; done\ncase \" $* \" in *' symbolic-ref -q HEAD '*) %q \"$@\"; code=$?; if [ -f \"$checkout/.observer-metadata-watch\" ]; then printf 'detached-check-complete' > \"$checkout/.observer-metadata-git-stage\"; fi; exit \"$code\";; esac\nexec %q \"$@\"\n",gitTool,gitTool),
		"npx": `#!/bin/sh
if [ -n "${AUTOPILOT_MANAGED_INTENT_MANIFEST:-}" ]; then printf observed >> observer-launch; else printf native >> observer-launch; fi
for arg in "$@"; do case "$arg" in --outputFile.junit=*) printf '<testsuites tests="1" failures="1"><testsuite><testcase name="deliberate"><failure type="AssertionError"/></testcase></testsuite></testsuites>' > "${arg#*=}";; esac; done
exit 1
`,
	})
	for _, name := range []string{"npm","npx","git"} { require.NoError(t, os.Chmod(filepath.Join(bin,name),0o755)) }
	t.Setenv("PATH",fmt.Sprintf("%s:%s",bin,os.Getenv("PATH")))
	for _, change := range []string{"valid","absent","file mode","directory mode","symlink","FIFO","oversized","unknown field","trailing JSON",
		"version","preset","preset hash","run","repo","HEAD","test directory","output","expired","future expiry","installed version",
		"source hash","source dirty","source path","duplicate site","attached HEAD","coverage command","filtered command","override","rearm","staging failure",
		"hard links","component symlink","malformed JSON","foreign common directory","concurrent claims","wrong owner",
		"Vitest metadata FIFO","oversized Vitest metadata","Vitest metadata file symlink"} {
		t.Run(change,func(t *testing.T) {
			t.Parallel()
			fx:=managedIntentRepo(t,"unsent")
			var overrides map[string]string
			switch change {
			case "version": fx.Binding.Version=2
			case "preset": fx.Binding.Preset="unknown"
			case "preset hash": fx.Binding.PresetSHA256=strings.Repeat("0",64)
			case "run": fx.Binding.Run="RUN-2"
			case "repo": fx.Binding.Repo="other"
			case "HEAD": fx.Binding.Head=strings.Repeat("0",40)
			case "test directory": fx.Binding.TestDir="other"
			case "output": fx.Binding.Output=filepath.Dir(fx.Dirs.Out)
			case "expired": fx.Binding.ExpiresAt=time.Now().Add(-time.Second)
			case "future expiry": fx.Binding.ExpiresAt=time.Now().Add(2*time.Hour)
			case "installed version": fx.Binding.VitestVersion="5.0.0"
			case "source hash": fx.Binding.Sources[0].SHA256=strings.Repeat("0",64)
			case "source path": fx.Binding.Sources[0].Path="../flow.js"
			case "duplicate site": fx.Binding.Sites[1]=fx.Binding.Sites[0]
			case "override": overrides=map[string]string{"test":"false"}
			}
			saveManagedIntentAuthorization(t,fx)
			if change=="Vitest metadata FIFO"||change=="oversized Vitest metadata"||change=="Vitest metadata file symlink" {
				installed:=filepath.Join(fx.Root,"installed-vitest")
				require.NoError(t,os.Rename(filepath.Join(fx.Dirs.Repo,"node_modules","vitest"),installed))
				require.NoError(t,os.Symlink(installed,filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
				metadata:=filepath.Join(installed,"package.json")
				require.NoError(t,os.Remove(metadata))
				if change=="Vitest metadata FIFO" {
					require.NoError(t,syscall.Mkfifo(metadata,0o600))
				} else if change=="Vitest metadata file symlink" {
					require.NoError(t,os.WriteFile(filepath.Join(installed,"version.json"),[]byte(`{"version":"5.1.2"}`),0o600))
					require.NoError(t,os.Symlink("version.json",metadata))
				} else {
					payload:=append([]byte(`{"version":"5.1.2"}`),bytes.Repeat([]byte(" "),2*1024*1024-len(`{"version":"5.1.2"}`))...)
					require.NoError(t,os.WriteFile(metadata,payload,0o600))
				}
				require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-metadata-watch"),nil,0o600))
				body,marshalErr:=json.Marshal(fx);require.NoError(t,marshalErr)
				authorizationBody,readErr:=os.ReadFile(fx.Authorization);require.NoError(t,readErr)
				projectBody,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,"package.json"));require.NoError(t,readErr)
				linkInfo,linkErr:=os.Lstat(filepath.Join(fx.Dirs.Repo,"node_modules","vitest"));require.NoError(t,linkErr)
				descriptor:=filepath.Join(fx.Root,"metadata-fixture.json");require.NoError(t,os.WriteFile(descriptor,body,0o600))
				executable,exeErr:=os.Executable();require.NoError(t,exeErr)
				childLog:=filepath.Join(fx.Root,"metadata-child.log")
				logFile,openErr:=os.OpenFile(childLog,os.O_WRONLY|os.O_CREATE|os.O_EXCL,0o600);require.NoError(t,openErr)
				defer func(){require.NoError(t,logFile.Close())}()
				cmd:=exec.Command(executable,"-test.run=^TestProfileTooling_ManagedIntentAuthorization$","-test.parallel=4","-test.v")
				cmd.Env=append(os.Environ(),fmt.Sprintf("AUTOPILOT_METADATA_FIXTURE=%s",descriptor))
				cmd.Stdout=logFile;cmd.Stderr=logFile;cmd.SysProcAttr=&syscall.SysProcAttr{Setpgid:true}
				start:=time.Now();require.NoError(t,cmd.Start())
				done:=make(chan error,1);go func(){done<-cmd.Wait()}()
				finished:=false
				defer func(){if !finished {killErr:=syscall.Kill(-cmd.Process.Pid,syscall.SIGKILL);require.NoError(t,killErr);<-done}}()
				watchdog:=time.NewTimer(6*time.Second);defer watchdog.Stop()
				killed:=false;fifoWait:=false
				var waitErr error
				select {
				case waitErr=<-done:finished=true
				case <-watchdog.C:
					killed=true
					channels,globErr:=filepath.Glob(fmt.Sprintf("/proc/%d/task/*/wchan",cmd.Process.Pid));require.NoError(t,globErr)
					for _, channel:=range channels {
						state,readErr:=os.ReadFile(channel)
						if readErr==nil&&strings.TrimSpace(string(state))=="wait_for_partner" {fifoWait=true}
					}
					require.NoError(t,syscall.Kill(-cmd.Process.Pid,syscall.SIGKILL))
					waitErr=<-done;finished=true
				}
				wall:=time.Since(start)
				_,deadlineErr:=os.Stat(filepath.Join(fx.Dirs.Repo,".observer-metadata-deadline"))
				_,stageErr:=os.Stat(filepath.Join(fx.Dirs.Repo,".observer-metadata-git-stage"))
				_,launchErr:=os.Stat(filepath.Join(fx.Dirs.Repo,"observer-launch"))
				_,startedErr:=os.Stat(filepath.Join(fx.Dirs.Repo,".observer-metadata-started"))
				resultBody,resultErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-metadata-result.json"))
				var result struct {Returned bool `json:"returned"`;Refused bool `json:"authorization_refused"`;NativeExit int `json:"native_exit"`}
				if resultErr==nil {require.NoError(t,json.Unmarshal(resultBody,&result))} else {require.ErrorIs(t,resultErr,os.ErrNotExist)}
				info,statErr:=os.Stat(metadata);require.NoError(t,statErr)
				metadataInfo,metadataErr:=os.Lstat(metadata);require.NoError(t,metadataErr)
				witness,marshalErr:=json.Marshal(struct {
					Watchdog bool `json:"watchdog_killed"`
					ChildExit int `json:"child_exit"`
					WallMillis int64 `json:"wall_millis"`
					DeadlineObserved bool `json:"public_context_deadline_observed"`
					FIFOWait bool `json:"kernel_fifo_wait_observed"`
					DetachedCheck bool `json:"detached_check_completed"`
					CountStarted bool `json:"public_CountTests_started"`
					VitestLaunched bool `json:"vitest_command_launched"`
					Returned bool `json:"public_call_returned"`
					AuthorizationRefused bool `json:"authorization_refused"`
					NativeExit int `json:"native_exit"`
					MetadataBytes int64 `json:"metadata_bytes"`
					FIFO bool `json:"metadata_is_fifo"`
					MetadataSymlink bool `json:"metadata_file_symlink"`
					PackageDirectoryLink bool `json:"package_directory_symlink"`
					ChildReaped bool `json:"child_reaped"`
					AuthorizationPresent bool `json:"authorization_present"`
					TombstonePresent bool `json:"tombstone_present"`
				}{Watchdog:killed,ChildExit:cmd.ProcessState.ExitCode(),WallMillis:wall.Milliseconds(),DeadlineObserved:deadlineErr==nil,
					FIFOWait:fifoWait,DetachedCheck:stageErr==nil,CountStarted:startedErr==nil,VitestLaunched:launchErr==nil,
					Returned:result.Returned,AuthorizationRefused:result.Refused,NativeExit:result.NativeExit,
					MetadataBytes:info.Size(),FIFO:info.Mode()&os.ModeNamedPipe!=0,MetadataSymlink:metadataInfo.Mode()&os.ModeSymlink!=0,
					PackageDirectoryLink:linkInfo.Mode()&os.ModeSymlink!=0,ChildReaped:finished,
					AuthorizationPresent:func()bool{_,statErr:=os.Stat(fx.Authorization);return statErr==nil}(),
					TombstonePresent:func()bool{_,statErr:=os.Stat(fmt.Sprintf("%s.%s.consumed",fx.Authorization,fx.Binding.Attempt));return statErr==nil}()})
				require.NoError(t,marshalErr)
				if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
					folder:=filepath.Join(evidence,strings.ReplaceAll(change," ","-"));require.NoError(t,os.MkdirAll(folder,0o700))
					require.NoError(t,os.WriteFile(filepath.Join(folder,"witness.json"),witness,0o600))
					nativeLog,readErr:=os.ReadFile(childLog);require.NoError(t,readErr)
					require.NoError(t,os.WriteFile(filepath.Join(folder,"child-native.log"),nativeLog,0o600))
					require.NoError(t,os.WriteFile(filepath.Join(folder,"fixture.json"),body,0o600))
					require.NoError(t,os.WriteFile(filepath.Join(folder,"authorization-before.json"),authorizationBody,0o600))
					require.NoError(t,os.WriteFile(filepath.Join(folder,"project-package.json"),projectBody,0o600))
					if resultErr==nil {require.NoError(t,os.WriteFile(filepath.Join(folder,"public-result.json"),resultBody,0o600))}
					if launchErr==nil {
						junit,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Out,"junit.xml"));require.NoError(t,readErr)
						require.NoError(t,os.WriteFile(filepath.Join(folder,"native.junit.xml"),junit,0o600))
					}
				}
				require.NoError(t,startedErr)
				if killed {
					require.NoError(t,stageErr)
					require.NoError(t,deadlineErr)
					require.True(t,fifoWait,"the owned child must independently show an actual kernel FIFO wait")
				}
				t.Logf("metadata watchdog=%t; child exit=%d; public returned=%t; refused=%t; native launch=%t; wall_ms=%d",killed,cmd.ProcessState.ExitCode(),result.Returned,result.Refused,launchErr==nil,wall.Milliseconds())
				require.False(t,killed,"version metadata must refuse without escaping the public context deadline")
				require.NoError(t,waitErr);require.True(t,result.Refused,"oversized version metadata must refuse before Vitest starts")
				require.ErrorIs(t,launchErr,os.ErrNotExist)
				return
			}
			switch change {
			case "absent": require.NoError(t,os.Remove(fx.Authorization))
			case "file mode": require.NoError(t,os.Chmod(fx.Authorization,0o644))
			case "directory mode": require.NoError(t,os.Chmod(filepath.Dir(fx.Authorization),0o755))
			case "symlink":
				require.NoError(t,os.Rename(fx.Authorization,fmt.Sprintf("%s.saved",fx.Authorization)))
				require.NoError(t,os.Symlink(fmt.Sprintf("%s.saved",fx.Authorization),fx.Authorization))
			case "FIFO":
				require.NoError(t,os.Remove(fx.Authorization));require.NoError(t,syscall.Mkfifo(fx.Authorization,0o600))
			case "oversized": require.NoError(t,os.WriteFile(fx.Authorization,bytes.Repeat([]byte(" "),65537),0o600))
			case "unknown field","trailing JSON":
				body,err:=os.ReadFile(fx.Authorization);require.NoError(t,err)
				if change=="unknown field" { body=append([]byte(`{"unexpected":true,`),body[1:]...) } else { body=append(body,[]byte(` {}`)...) }
				require.NoError(t,os.WriteFile(fx.Authorization,body,0o600))
			case "source dirty": require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,"flow.js"),[]byte("changed\n"),0o644))
			case "attached HEAD": git(t,fx.Dirs.Repo,"switch","-q","-c","attached")
			case "staging failure": require.NoError(t,os.MkdirAll(fx.Stage,0o700))
			case "hard links": require.NoError(t,os.Link(fx.Authorization,fmt.Sprintf("%s.link",fx.Authorization)))
			case "component symlink":
				parent:=filepath.Dir(fx.Authorization);saved:=fmt.Sprintf("%s.saved",parent)
				require.NoError(t,os.Rename(parent,saved));require.NoError(t,os.Symlink(saved,parent))
			case "malformed JSON": require.NoError(t,os.WriteFile(fx.Authorization,[]byte(`{"version":`),0o600))
			case "foreign common directory":
				require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,".git")))
				git(t,fx.Dirs.Repo,"init","-q","-b","foreign")
				git(t,fx.Dirs.Repo,"add","-A");git(t,fx.Dirs.Repo,"commit","-q","-m","foreign fixture")
				git(t,fx.Dirs.Repo,"checkout","--detach","-q")
				body,readErr:=exec.Command("git","-C",fx.Dirs.Repo,"rev-parse","HEAD").Output();require.NoError(t,readErr)
				fx.Binding.Head=strings.TrimSpace(string(body));saveManagedIntentAuthorization(t,fx)
			case "wrong owner":
				foreign:=0
				if os.Geteuid()==0 {foreign=1}
				ownerErr:=os.Chown(fx.Authorization,foreign,-1)
				if ownerErr!=nil {
					require.ErrorIs(t,ownerErr,syscall.EPERM)
					t.Log("OWNER_NEGATIVE_PLATFORM_BLOCKER: chown denied with EPERM")
					return
				}
			}
			p,err:=profile.Detect(fx.Dirs.Repo,overrides);require.NoError(t,err)
			ctx,cancel:=context.WithTimeout(t.Context(),10*time.Second);defer cancel()
			if change=="concurrent claims" {
				start:=make(chan struct{});finished:=make(chan error,2)
				for range 2 {go func(){<-start;_,callErr:=p.CountTests(ctx,fx.Dirs);finished<-callErr}()}
				close(start);<-finished;<-finished
				body,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,"observer-launch"));require.NoError(t,readErr)
				require.Equal(t,1,strings.Count(string(body),"observed"))
				require.FileExists(t,fmt.Sprintf("%s.%s.consumed",fx.Authorization,fx.Binding.Attempt))
				return
			}
			var result profile.TestRun
			switch change {
			case "coverage command": result,err=p.Tests(ctx,fx.Dirs)
			case "filtered command": result,err=p.StabilityTests(ctx,fx.Dirs,[]string{"flow.test.js"})
			default: result,err=p.CountTests(ctx,fx.Dirs)
			}
			if change=="valid"||change=="absent"||change=="rearm" {
				require.NoError(t,err);require.Equal(t,1,result.ExitCode);require.Empty(t,result.Coverage)
				launch,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,"observer-launch"));require.NoError(t,readErr)
				if change=="absent" {require.Equal(t,"native",string(launch))} else {require.Equal(t,"observed",string(launch))}
			} else {
				require.ErrorIs(t,err,profile.ErrObserverAuthorization)
				require.NoFileExists(t,filepath.Join(fx.Dirs.Repo,"observer-launch"))
			}
			if change=="rearm"||change=="staging failure" {
				require.FileExists(t,fmt.Sprintf("%s.%s.consumed",fx.Authorization,fx.Binding.Attempt))
				saveManagedIntentAuthorization(t,fx)
				_,err=p.CountTests(ctx,fx.Dirs);require.ErrorIs(t,err,profile.ErrObserverAuthorization)
			}
		})
	}
}

// fails when real transformed worker locations cannot produce a complete capture without changing the assertion.
func TestProfileTooling_ManagedIntentRealWorker(t *testing.T) {
	cli:=os.Getenv("AUTOPILOT_TEST_VITEST_CLI")
	require.NotEmpty(t,cli,"offline installed Vitest CLI must be supplied")
	node,err:=exec.LookPath("node");require.NoError(t,err)
	bin:=t.TempDir()
	writeTree(t,bin,map[string]string{
		"npm":"#!/bin/sh\nexit 0\n",
		"npx":fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --no-install ] && shift\n[ \"$1\" = vitest ] && shift\nexec %q %q \"$@\"\n",node,cli),
	})
	for _, name:=range []string{"npm","npx"} {require.NoError(t,os.Chmod(filepath.Join(bin,name),0o755))}
	t.Setenv("PATH",fmt.Sprintf("%s:%s",bin,os.Getenv("PATH")))
	for _, mode:=range []string{"unsent","overflow","no-target","missing-mapping","missing-local","private-scalar","absent","sent",
		"object","negative","not-a-number","unsafe-integer","null","result-present","multi-socket","sockets-limit","bytes-limit","workers-limit","multiworker","worker-crash",
		"stale-source","rebound","ambiguous-mapping","owner-null","owner-false","result-null","result-false","result-zero","zero"} {
	t.Run(mode,func(t *testing.T) {
	t.Parallel()
	fx:=managedIntentRepo(t,mode)
	if mode=="missing-mapping" {fx.Binding.Sites[7].Line=99999}
	require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,"node_modules","vitest","package.json")))
	require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
	require.NoError(t,os.Symlink(filepath.Dir(cli),filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
	p,err:=profile.Detect(fx.Dirs.Repo,nil);require.NoError(t,err)
	ctx,cancel:=context.WithTimeout(t.Context(),30*time.Second);defer cancel()
	originalSource,err:=os.ReadFile(filepath.Join(fx.Dirs.Repo,"flow.js"));require.NoError(t,err)
	baseline,baselineErr:=p.CountTests(ctx,fx.Dirs)
	baselineBody,baselineReadErr:=os.ReadFile(filepath.Join(fx.Dirs.Out,"junit.xml"))
	baselineLog,err:=os.ReadFile(filepath.Join(fx.Dirs.Out,"test.log"));require.NoError(t,err)
	if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
		folder:=filepath.Join(evidence,mode);require.NoError(t,os.MkdirAll(folder,0o700))
		require.NoError(t,os.WriteFile(filepath.Join(folder,"baseline.native.log"),baselineLog,0o600))
		if baselineReadErr==nil {require.NoError(t,os.WriteFile(filepath.Join(folder,"baseline.junit.xml"),baselineBody,0o600))}
		status,marshalErr:=json.Marshal(struct {Exit int `json:"exit"`;RunError bool `json:"run_error"`;JUnitAvailable bool `json:"junit_available"`}{Exit:baseline.ExitCode,RunError:baselineErr!=nil,JUnitAvailable:baselineReadErr==nil})
		require.NoError(t,marshalErr);require.NoError(t,os.WriteFile(filepath.Join(folder,"baseline-result.json"),status,0o600))
	}
	if mode!="worker-crash" {require.NoError(t,baselineErr);require.Equal(t,1,baseline.ExitCode)} else if baselineErr!=nil {require.ErrorIs(t,baselineErr,profile.ErrCouldNotRun)}
	require.Empty(t,baseline.Coverage)
	if mode!="worker-crash" {require.NoError(t,baselineReadErr)}
	if mode=="worker-crash" {
		require.FileExists(t,filepath.Join(fx.Dirs.Repo,".observer-crash-reached"))
		require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,".observer-crash-reached")))
	}
	if mode=="stale-source" {require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,"flow.js"),originalSource,0o644))}
	if mode=="ambiguous-mapping" {
		witness,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-mapping-witness"));require.NoError(t,readErr)
		var mapping struct {Line int `json:"line"`;Column int `json:"column"`;Candidates int `json:"candidates"`}
		require.NoError(t,json.Unmarshal(witness,&mapping))
		if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
			folder:=filepath.Join(evidence,mode);require.NoError(t,os.MkdirAll(folder,0o700))
			require.NoError(t,os.WriteFile(filepath.Join(folder,"baseline-mapping-witness.json"),witness,0o600))
			probe,probeErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-mapping-probe"));require.NoError(t,probeErr)
			require.NoError(t,os.WriteFile(filepath.Join(folder,"baseline-mapping-probe.json"),probe,0o600))
		}
		if mapping.Candidates<2 {t.Log("AMBIGUOUS_MAPPING_UNVERIFIED: actual generated map has no duplicated candidate");return}
		fx.Binding.Sites[7].Line=mapping.Line;fx.Binding.Sites[7].Column=mapping.Column
	}
	saveManagedIntentAuthorization(t,fx)
	observed,observedErr:=p.CountTests(ctx,fx.Dirs)
	if mode!="worker-crash" {require.NoError(t,observedErr)} else if observedErr!=nil {require.ErrorIs(t,observedErr,profile.ErrCouldNotRun)}
	require.Equal(t,baselineErr!=nil,observedErr!=nil)
	require.Equal(t,baseline.ExitCode,observed.ExitCode);require.Empty(t,observed.Coverage)
	observedBody,observedReadErr:=os.ReadFile(filepath.Join(fx.Dirs.Out,"junit.xml"))
	require.Equal(t,baselineReadErr!=nil,observedReadErr!=nil)
	if mode!="worker-crash" {require.NoError(t,observedReadErr)}
	if mode=="worker-crash" {require.FileExists(t,filepath.Join(fx.Dirs.Repo,".observer-crash-reached"))}
	if mode=="rebound" {
		witness,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-mapping-witness"));require.NoError(t,readErr)
		var mapping struct {Scripts int `json:"scripts"`};require.NoError(t,json.Unmarshal(witness,&mapping))
		require.GreaterOrEqual(t,mapping.Scripts,2,"the dependency must actually recompile the authorized module")
	}
	for _, body:=range [][]byte{baselineBody,observedBody} {
		if mode=="worker-crash" {break}
		require.Contains(t,string(body),`name="deliberate"`);require.Contains(t,string(body),`name="control"`)
		require.Contains(t,string(body),"AssertionError")
	}
	if baselineReadErr==nil&&observedReadErr==nil {
		type failure struct {Type string `xml:"type,attr"`;Message string `xml:"message,attr"`}
		type nativeCase struct {Name string `xml:"name,attr"`;Class string `xml:"classname,attr"`;Failures []failure `xml:"failure"`}
		var baselineJUnit,observedJUnit struct {Cases []nativeCase `xml:"testsuite>testcase"`}
		require.NoError(t,xml.Unmarshal(baselineBody,&baselineJUnit));require.NoError(t,xml.Unmarshal(observedBody,&observedJUnit))
		require.ElementsMatch(t,baselineJUnit.Cases,observedJUnit.Cases,"native identities and failure attributes must remain unchanged")
	}
	outcomeBody,err:=os.ReadFile(filepath.Join(fx.Stage,"outcome.json"));require.NoError(t,err)
	var outcome struct {CaptureComplete bool `json:"capture_complete"`;CaptureFiles int `json:"capture_files"`}
	require.NoError(t,json.Unmarshal(outcomeBody,&outcome))
	if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
		evidence=filepath.Join(evidence,mode)
		require.NoError(t,os.MkdirAll(evidence,0o700))
		for name,body:=range map[string][]byte{"baseline.junit.xml":baselineBody,"observed.junit.xml":observedBody,"outcome.json":outcomeBody} {
			require.NoError(t,os.WriteFile(filepath.Join(evidence,name),body,0o600))
		}
		require.NoError(t,os.WriteFile(filepath.Join(evidence,"baseline.native.log"),baselineLog,0o600))
		observedLog,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Out,"test.log"));require.NoError(t,readErr)
		require.NoError(t,os.WriteFile(filepath.Join(evidence,"observed.native.log"),observedLog,0o600))
		files,readErr:=os.ReadDir(filepath.Join(fx.Stage,"capture"));require.NoError(t,readErr)
		for _, file:=range files {
			body,readErr:=os.ReadFile(filepath.Join(fx.Stage,"capture",file.Name()));require.NoError(t,readErr)
			require.NoError(t,os.WriteFile(filepath.Join(evidence,file.Name()),body,0o600))
		}
		for _, marker:=range []string{".observer-crash-reached",".observer-mapping-witness",".observer-mapping-probe"} {
			body,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,marker))
			if readErr==nil {require.NoError(t,os.WriteFile(filepath.Join(evidence,fmt.Sprintf("%s.json",strings.TrimPrefix(marker,"."))),body,0o600))} else {require.ErrorIs(t,readErr,os.ErrNotExist)}
		}
	}
	t.Logf("native exit=%d; capture files=%d; complete=%t",observed.ExitCode,outcome.CaptureFiles,outcome.CaptureComplete)
	if mode=="object"||mode=="negative"||mode=="not-a-number"||mode=="unsafe-integer"||mode=="null"||mode=="result-present"||
		mode=="multi-socket"||mode=="sockets-limit"||mode=="bytes-limit"||mode=="workers-limit"||mode=="multiworker"||mode=="worker-crash"||
		mode=="stale-source"||mode=="rebound"||mode=="ambiguous-mapping"||mode=="owner-null"||mode=="owner-false"||
		mode=="result-null"||mode=="result-false"||mode=="result-zero"||mode=="zero" {
		files,readErr:=filepath.Glob(filepath.Join(fx.Stage,"capture","worker-*.json"));require.NoError(t,readErr)
		require.NotEmpty(t,files);require.LessOrEqual(t,len(files),16)
		total:=int64(0)
		for _, file:=range files {
			body,readErr:=os.ReadFile(file);require.NoError(t,readErr)
			require.False(t,bytes.Contains(body,[]byte("fixture-private-canary")),"private input must not enter scalar capture")
			require.LessOrEqual(t,len(body),56*1024);total+=int64(len(body))
			var capture struct {
				Health struct {Complete bool `json:"complete"`;Overflow bool `json:"output_overflow"`;Errors []string `json:"errors"`;Pauses int `json:"unexpected_pauses"`;Port bool `json:"inspector_port_open"`} `json:"health"`
				Sockets []struct {Target bool `json:"target"`;Frozen bool `json:"frozen"`;Actual int `json:"actual_request"`;Latest map[string]json.RawMessage `json:"latest_predicate"`} `json:"sockets"`
			}
			require.NoError(t,json.Unmarshal(body,&capture))
			require.Zero(t,capture.Health.Pauses);require.False(t,capture.Health.Port)
			switch mode {
			case "object","negative","not-a-number","unsafe-integer":
				require.False(t,outcome.CaptureComplete);require.Contains(t,capture.Health.Errors,"scalar_schema_invalid")
			case "stale-source":
				require.False(t,outcome.CaptureComplete);require.Contains(t,capture.Health.Errors,"source_hash_mismatch")
			case "ambiguous-mapping":
				require.False(t,outcome.CaptureComplete,"multiple real generated candidates must not retain complete capture")
			case "rebound":
				require.True(t,outcome.CaptureComplete,"two verified module evaluations do not imply a relocated breakpoint")
				require.Len(t,capture.Sockets,2)
				for _, socket:=range capture.Sockets {require.True(t,socket.Target);require.True(t,socket.Frozen);require.Equal(t,11,socket.Actual)}
			case "null":
				require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
				require.Equal(t,"true",string(capture.Sockets[0].Latest["owner_present"]))
				require.Equal(t,"null",string(capture.Sockets[0].Latest["applied_request"]))
			case "owner-null","owner-false":
				require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
				require.Equal(t,"true",string(capture.Sockets[0].Latest["owner_present"]))
				require.Equal(t,"null",string(capture.Sockets[0].Latest["owner_generation"]))
			case "result-null","result-false","result-zero":
				require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
				require.Equal(t,"true",string(capture.Sockets[0].Latest["result_present"]))
				require.Equal(t,"null",string(capture.Sockets[0].Latest["result_request"]))
			case "zero":
				require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
				require.Equal(t,"true",string(capture.Sockets[0].Latest["owner_present"]))
				for _, field:=range []string{"owner_generation","owner_sequence","applied_request"} {require.Equal(t,"0",string(capture.Sockets[0].Latest[field]))}
			case "result-present":
				require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
				require.Equal(t,"true",string(capture.Sockets[0].Latest["result_present"]))
				require.Equal(t,"0",string(capture.Sockets[0].Latest["result_request"]))
				require.Equal(t,"11",string(capture.Sockets[0].Latest["request"]))
			case "multi-socket":
				require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,2)
				require.True(t,capture.Sockets[0].Target);require.True(t,capture.Sockets[0].Frozen)
				require.False(t,capture.Sockets[1].Target);require.False(t,capture.Sockets[1].Frozen)
				require.Equal(t,"6",string(capture.Sockets[0].Latest["order"]))
			case "sockets-limit":
				require.False(t,outcome.CaptureComplete);require.Contains(t,capture.Health.Errors,"socket_limit")
				require.LessOrEqual(t,len(capture.Sockets),16)
			case "bytes-limit":
				require.False(t,outcome.CaptureComplete);require.True(t,capture.Health.Overflow)
				require.Contains(t,capture.Health.Errors,"capture_byte_limit")
			case "multiworker":
				require.True(t,outcome.CaptureComplete);require.Len(t,files,4)
				require.True(t,capture.Health.Complete);require.Len(t,capture.Sockets,1)
				require.Equal(t,11,capture.Sockets[0].Actual)
			}
		}
		require.Less(t,total,int64(1024*1024))
		stageBytes:=int64(0)
		require.NoError(t,filepath.WalkDir(fx.Stage,func(path string,entry os.DirEntry,walkErr error)error{
			if walkErr!=nil{return walkErr}
			info,statErr:=entry.Info();if statErr!=nil{return statErr}
			if entry.IsDir(){require.Equal(t,os.FileMode(0o700),info.Mode().Perm())}else{
				require.True(t,info.Mode().IsRegular());require.Equal(t,os.FileMode(0o600),info.Mode().Perm());stageBytes+=info.Size()
			}
			return nil
		}))
		require.Less(t,stageBytes,int64(1024*1024))
		if mode=="workers-limit" {
			require.False(t,outcome.CaptureComplete);require.Len(t,files,16)
			require.FileExists(t,filepath.Join(fx.Stage,"capture","incomplete"))
		}
		if mode=="worker-crash" {
			require.FileExists(t,fmt.Sprintf("%s.%s.consumed",fx.Authorization,fx.Binding.Attempt))
			saveManagedIntentAuthorization(t,fx);_,claimErr:=p.CountTests(ctx,fx.Dirs)
			require.ErrorIs(t,claimErr,profile.ErrObserverAuthorization)
			t.Log("CRASH_NO_REFUND: durable tombstone and same-attempt refusal verified")
			require.False(t,outcome.CaptureComplete,"a crashed real Vitest worker must invalidate capture even after target cleanup")
		}
		return
	}
	if mode=="no-target"||mode=="missing-mapping"||mode=="missing-local"||mode=="private-scalar"||mode=="absent"||mode=="sent" {
		files,readErr:=filepath.Glob(filepath.Join(fx.Stage,"capture","worker-*.json"));require.NoError(t,readErr);require.Len(t,files,1)
		body,readErr:=os.ReadFile(files[0]);require.NoError(t,readErr)
		for _, artifact:=range [][]byte{body,baselineBody,observedBody,outcomeBody} {
			require.False(t,bytes.Contains(artifact,[]byte("fixture-private-canary")),"private scalar must not enter diagnostic or native result artifacts")
		}
		var capture struct {
			Health struct {Complete bool `json:"complete"`;Target bool `json:"target_observed"`;Mapping bool `json:"mapping_failure"`;Unavailable bool `json:"unavailable_locals"`;Errors []string `json:"errors"`} `json:"health"`
			Sockets []struct {Target bool `json:"target"`;Transmitted int `json:"transmitted_intents"`;Latest map[string]json.RawMessage `json:"latest_predicate"`} `json:"sockets"`
		}
		require.NoError(t,json.Unmarshal(body,&capture))
		switch mode {
		case "no-target":
			require.False(t,outcome.CaptureComplete,"cleanup must not promote an unrelated socket into an observed target")
			require.False(t,capture.Health.Target)
		case "missing-mapping":
			require.False(t,outcome.CaptureComplete);require.True(t,capture.Health.Mapping)
			require.Contains(t,capture.Health.Errors,"mapping_unavailable_or_ambiguous")
		case "missing-local":
			require.False(t,outcome.CaptureComplete);require.True(t,capture.Health.Unavailable)
			require.Contains(t,capture.Health.Errors,"local_unavailable")
		case "private-scalar":
			require.False(t,outcome.CaptureComplete);require.Contains(t,capture.Health.Errors,"scalar_schema_invalid")
		case "absent":
			require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
			require.Equal(t,"false",string(capture.Sockets[0].Latest["owner_present"]))
			require.Equal(t,"null",string(capture.Sockets[0].Latest["applied_request"]))
			require.Equal(t,"false",string(capture.Sockets[0].Latest["result_present"]))
			require.Equal(t,"null",string(capture.Sockets[0].Latest["result_request"]))
		case "sent":
			require.True(t,outcome.CaptureComplete);require.Len(t,capture.Sockets,1)
			require.Equal(t,1,capture.Sockets[0].Transmitted)
			require.Equal(t,"11",string(capture.Sockets[0].Latest["request"]))
			require.Equal(t,"0",string(capture.Sockets[0].Latest["applied_request"]))
		}
		return
	}
	if mode=="overflow" {
		files,readErr:=filepath.Glob(filepath.Join(fx.Stage,"capture","worker-*.json"));require.NoError(t,readErr);require.Len(t,files,1)
		body,readErr:=os.ReadFile(files[0]);require.NoError(t,readErr)
		var capture struct {Sockets []struct {Overflow bool `json:"overflow"`;EventCount int `json:"event_count"`;Events []json.RawMessage `json:"events"`;Latest json.RawMessage `json:"latest_predicate"`} `json:"sockets"`}
		require.NoError(t,json.Unmarshal(body,&capture));require.Len(t,capture.Sockets,1)
		require.True(t,capture.Sockets[0].Overflow);require.Greater(t,capture.Sockets[0].EventCount,128)
		require.LessOrEqual(t,len(capture.Sockets[0].Events),128);require.NotEmpty(t,capture.Sockets[0].Latest)
		require.False(t,outcome.CaptureComplete,"retention overflow must invalidate capture while retaining the native assertion failure")
		return
	}
	require.True(t,outcome.CaptureComplete,"real installed worker must bind all approved logpoints before the synthetic action")
	})
	}
}

// fails when expiry or cancellation permits execution or preserves a complete interrupted capture.
func TestProfileTooling_ManagedIntentExecutionBoundaries(t *testing.T) {
	cli:=os.Getenv("AUTOPILOT_TEST_VITEST_CLI");require.NotEmpty(t,cli)
	node,err:=exec.LookPath("node");require.NoError(t,err)
	gitTool,err:=exec.LookPath("git");require.NoError(t,err)
	bin:=t.TempDir()
	writeTree(t,bin,map[string]string{
		"npm":"#!/bin/sh\nexit 0\n",
		"npx":fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --no-install ] && shift\n[ \"$1\" = vitest ] && shift\nexec %q %q \"$@\"\n",node,cli),
		"git":fmt.Sprintf("#!/bin/sh\ncheckout=\nprevious=\nfor arg in \"$@\"; do if [ \"$previous\" = -C ]; then checkout=$arg; fi; previous=$arg; done\ncase \" $* \" in *' rev-parse --git-common-dir '*) if [ -e \"$checkout/.observer-expiry\" ]; then printf ready > \"$checkout/.observer-validation\"; while [ ! -e \"$checkout/.observer-allow-git\" ]; do /bin/sleep 0.01; done; fi;; esac\nexec %q \"$@\"\n",gitTool),
	})
	for _, name:=range []string{"npm","npx","git"} {require.NoError(t,os.Chmod(filepath.Join(bin,name),0o755))}
	t.Setenv("PATH",fmt.Sprintf("%s:%s",bin,os.Getenv("PATH")))
	for _, mode:=range []string{"postvalidation expiry","cancel"} {
		t.Run(mode,func(t *testing.T) {
			t.Parallel()
			fx:=managedIntentRepo(t,mode)
			p,detectErr:=profile.Detect(fx.Dirs.Repo,nil);require.NoError(t,detectErr)
			if mode=="postvalidation expiry" {
				fx.Binding.ExpiresAt=time.Now().Add(2*time.Second);saveManagedIntentAuthorization(t,fx)
				require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-expiry"),nil,0o600))
				ctx,cancel:=context.WithTimeout(t.Context(),8*time.Second);defer cancel()
				done:=make(chan error,1);go func(){_,callErr:=p.CountTests(ctx,fx.Dirs);done<-callErr}()
				require.Eventually(t,func()bool{_,statErr:=os.Stat(filepath.Join(fx.Dirs.Repo,".observer-validation"));return statErr==nil},2*time.Second,5*time.Millisecond)
				timer:=time.NewTimer(time.Until(fx.Binding.ExpiresAt)+20*time.Millisecond);defer timer.Stop();<-timer.C
				require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-allow-git"),nil,0o600))
				callErr:=<-done
				require.ErrorIs(t,callErr,profile.ErrObserverAuthorization)
				require.ErrorContains(t,callErr,"authorization_expired_after_consumption")
				require.FileExists(t,fmt.Sprintf("%s.%s.consumed",fx.Authorization,fx.Binding.Attempt))
				require.NoFileExists(t,filepath.Join(fx.Dirs.Out,"test.log"))
				fx.Binding.ExpiresAt=time.Now().Add(30*time.Minute);saveManagedIntentAuthorization(t,fx)
				_,claimErr:=p.CountTests(ctx,fx.Dirs);require.ErrorIs(t,claimErr,profile.ErrObserverAuthorization)
				if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
					folder:=filepath.Join(evidence,"postvalidation-expiry");require.NoError(t,os.MkdirAll(folder,0o700))
					require.NoError(t,os.WriteFile(filepath.Join(folder,"result.json"),[]byte(`{"expired_after_consumption":true,"native_command_started":false,"tombstone_retained":true,"rearm_refused":true}`),0o600))
				}
				return
			}
			require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,"node_modules","vitest","package.json")))
			require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
			require.NoError(t,os.Symlink(filepath.Dir(cli),filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
			for _, observed:=range []bool{false,true} {
				if observed {saveManagedIntentAuthorization(t,fx)}
				marker:=filepath.Join(fx.Dirs.Repo,".observer-child")
				if removeErr:=os.Remove(marker);removeErr!=nil {require.ErrorIs(t,removeErr,os.ErrNotExist)}
				ctx,cancel:=context.WithCancel(t.Context())
				defer cancel()
				done:=make(chan error,1);go func(){_,callErr:=p.CountTests(ctx,fx.Dirs);done<-callErr}()
				require.Eventually(t,func()bool{_,statErr:=os.Stat(marker);return statErr==nil},5*time.Second,5*time.Millisecond)
				body,readErr:=os.ReadFile(marker);require.NoError(t,readErr)
				pid,parseErr:=strconv.Atoi(string(body));require.NoError(t,parseErr)
				cancel();require.ErrorIs(t,<-done,context.Canceled)
				require.Eventually(t,func()bool{
					stat,statErr:=os.ReadFile(fmt.Sprintf("/proc/%d/stat",pid))
					if errors.Is(statErr,os.ErrNotExist){return true}
					if statErr!=nil{return false}
					_,tail,found:=strings.Cut(string(stat),") ");return found&&strings.HasPrefix(tail,"Z ")
				},2*time.Second,10*time.Millisecond)
				if observed {
					outcomeBody,readErr:=os.ReadFile(filepath.Join(fx.Stage,"outcome.json"));require.NoError(t,readErr)
					var outcome struct {Stopped bool `json:"stopped"`;Complete bool `json:"capture_complete"`}
					require.NoError(t,json.Unmarshal(outcomeBody,&outcome));require.True(t,outcome.Stopped);require.False(t,outcome.Complete)
					require.FileExists(t,fmt.Sprintf("%s.%s.consumed",fx.Authorization,fx.Binding.Attempt))
					if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
						folder:=filepath.Join(evidence,"cancel");require.NoError(t,os.MkdirAll(folder,0o700))
						require.NoError(t,os.WriteFile(filepath.Join(folder,"outcome.json"),outcomeBody,0o600))
						require.NoError(t,os.WriteFile(filepath.Join(folder,"result.json"),[]byte(`{"baseline_cancelled":true,"observed_cancelled":true,"spawned_children_terminated":true,"capture_complete":false,"tombstone_retained":true}`),0o600))
					}
				}
			}
		})
	}
}

// fails when incomplete external runner evidence can authorize a complete observed result.
func TestProfileTooling_ManagedIntentRunnerCompletion(t *testing.T) {
	cli:=os.Getenv("AUTOPILOT_TEST_VITEST_CLI");require.NotEmpty(t,cli)
	node,err:=exec.LookPath("node");require.NoError(t,err)
	bin:=t.TempDir()
	runner:=`'use strict';
const fs = require('node:fs');
const path = require('node:path');
const {spawnSync} = require('node:child_process');
const [cli,...args] = process.argv.slice(2);
const result = spawnSync(process.execPath,[cli,...args],{stdio:'inherit'});
if (result.status === null) process.exit(97);
const output = args.find(arg=>arg.startsWith('--outputFile.junit=')).slice('--outputFile.junit='.length);
const original = fs.readFileSync(output);
fs.writeFileSync('.observer-original-junit',original);
const mode = fs.readFileSync('.observer-report-mode','utf8');
const valid = '<testsuites tests="2" errors="0" failures="1"><testsuite tests="2" errors="0" failures="1"><testcase classname="fixture" name="deliberate"><failure type="AssertionError" message="deliberate"/></testcase><testcase classname="fixture" name="control"/></testsuite></testsuites>';
let body = valid;
switch (mode) {
case 'malformed': body=valid.slice(0,-12); break;
case 'wrong-root': body='<report tests="2" errors="0"/>'; break;
case 'missing-count': body=valid.replace(' tests="2"',''); break;
case 'missing-root-errors': body=valid.replace(' errors="0"',''); break;
case 'missing-suite-errors': body=valid.replace('<testsuite tests="2" errors="0"','<testsuite tests="2"'); break;
case 'zero-tests': body=valid.replace('tests="2"','tests="0"'); break;
case 'contradictory-count': body=valid.replace('tests="2"','tests="3"'); break;
case 'root-error': body=valid.replace('errors="0"','errors="1"'); break;
case 'suite-error': body=valid.replace('<testsuite tests="2" errors="0"','<testsuite tests="2" errors="1"'); break;
case 'testcase-error': body=valid.replace('<failure type="AssertionError" message="deliberate"/>','<error type="WorkerError"/>'); break;
case 'multiple-XML': body=valid+valid; break;
case 'trailing-data': body=valid+'unexpected'; break;
case 'at-size-limit': body=valid+' '.repeat(16*1024*1024-Buffer.byteLength(valid)); break;
case 'oversized': body=valid+' '.repeat(16*1024*1024+1-Buffer.byteLength(valid)); break;
case 'trailing-whitespace': body=valid+' \n\t'; break;
}
fs.writeFileSync('.observer-emitted-junit',body);
fs.unlinkSync(output);
if(mode==='symlink') fs.symlinkSync(path.join(process.cwd(),'.observer-emitted-junit'),output);
else if(mode!=='missing') fs.writeFileSync(output,body,{mode:mode==='unreadable'?0:0o600});
const exit = mode==='ordinary-exit-seven' ? 7 : result.status;
fs.writeFileSync('.observer-runner-result',JSON.stringify({args,exit,native_exit:result.status,bytes:Buffer.byteLength(body),mode}));
process.exit(exit);
`
	writeTree(t,bin,map[string]string{
		"npm":"#!/bin/sh\nexit 0\n",
		"npx":fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --no-install ] && shift\n[ \"$1\" = vitest ] && shift\nexec %q %q %q \"$@\"\n",node,filepath.Join(bin,"runner.cjs"),cli),
		"runner.cjs":runner,
	})
	for _, name:=range []string{"npm","npx"} {require.NoError(t,os.Chmod(filepath.Join(bin,name),0o755))}
	t.Setenv("PATH",fmt.Sprintf("%s:%s",bin,os.Getenv("PATH")))
	for _, mode:=range []string{"ordinary-assertion","ordinary-exit-seven","trailing-whitespace","at-size-limit",
		"missing","unreadable","symlink","oversized","malformed","wrong-root","missing-count","missing-root-errors",
		"missing-suite-errors","zero-tests","contradictory-count","root-error","suite-error","testcase-error","multiple-XML","trailing-data"} {
		t.Run(mode,func(t *testing.T) {
			t.Parallel()
			fx:=managedIntentRepo(t,"unsent")
			require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,"node_modules","vitest","package.json")))
			require.NoError(t,os.Remove(filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
			require.NoError(t,os.Symlink(filepath.Dir(cli),filepath.Join(fx.Dirs.Repo,"node_modules","vitest")))
			require.NoError(t,os.WriteFile(filepath.Join(fx.Dirs.Repo,".observer-report-mode"),[]byte(mode),0o600))
			p,detectErr:=profile.Detect(fx.Dirs.Repo,nil);require.NoError(t,detectErr)
			ctx,cancel:=context.WithTimeout(t.Context(),30*time.Second);defer cancel()
			var baselineEmitted,baselineOriginal []byte
			for _, observed:=range []bool{false,true} {
				if observed {saveManagedIntentAuthorization(t,fx)}
				run,runErr:=p.CountTests(ctx,fx.Dirs)
				emitted,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-emitted-junit"));require.NoError(t,readErr)
				original,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-original-junit"));require.NoError(t,readErr)
				nativeLog,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Out,"test.log"));require.NoError(t,readErr)
				witness,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Repo,".observer-runner-result"));require.NoError(t,readErr)
				label:="baseline";if observed {label="observed"}
				if evidence:=os.Getenv("AUTOPILOT_OBSERVER_TEST_EVIDENCE");evidence!="" {
					folder:=filepath.Join(evidence,fmt.Sprintf("completion-%s",mode));require.NoError(t,os.MkdirAll(folder,0o700))
					for name,body:=range map[string][]byte{"emitted.junit.xml":emitted,"original.junit.xml":original,"native.log":nativeLog,"runner-result.json":witness} {
						require.NoError(t,os.WriteFile(filepath.Join(folder,fmt.Sprintf("%s.%s",label,name)),body,0o600))
					}
					if observed {
						outcome,readErr:=os.ReadFile(filepath.Join(fx.Stage,"outcome.json"));require.NoError(t,readErr)
						require.NoError(t,os.WriteFile(filepath.Join(folder,"outcome.json"),outcome,0o600))
						capture,readErr:=os.ReadFile(filepath.Join(fx.Stage,"capture","worker-0.json"));require.NoError(t,readErr)
						require.NoError(t,os.WriteFile(filepath.Join(folder,"worker-0.json"),capture,0o600))
					}
				}
				var native struct {Exit int `json:"exit"`;NativeExit int `json:"native_exit"`}
				require.NoError(t,json.Unmarshal(witness,&native));require.Equal(t,1,native.NativeExit)
				if mode=="missing" {require.ErrorIs(t,runErr,profile.ErrCouldNotRun)} else {require.NoError(t,runErr);require.Equal(t,native.Exit,run.ExitCode)}
				if mode=="unreadable" {_,readErr:=os.ReadFile(filepath.Join(fx.Dirs.Out,"junit.xml"));require.ErrorIs(t,readErr,os.ErrPermission)}
				if !observed {baselineEmitted=emitted;baselineOriginal=original;continue}
				require.Equal(t,baselineEmitted,emitted,"completion checks must not rewrite the external report")
				type testCase struct {Name string `xml:"name,attr"`;Class string `xml:"classname,attr"`;Failure []struct {Type string `xml:"type,attr"`;Message string `xml:"message,attr"`} `xml:"failure"`}
				var before,after struct {Cases []testCase `xml:"testsuite>testcase"`}
				require.NoError(t,xml.Unmarshal(baselineOriginal,&before));require.NoError(t,xml.Unmarshal(original,&after));require.Equal(t,before.Cases,after.Cases)
				outcomeBody,readErr:=os.ReadFile(filepath.Join(fx.Stage,"outcome.json"));require.NoError(t,readErr)
				var outcome struct {Exit int `json:"exit_code"`;Complete bool `json:"capture_complete"`}
				require.NoError(t,json.Unmarshal(outcomeBody,&outcome));require.Equal(t,native.Exit,outcome.Exit)
				captureBody,readErr:=os.ReadFile(filepath.Join(fx.Stage,"capture","worker-0.json"));require.NoError(t,readErr)
				var capture struct {Health struct {Complete bool `json:"complete"`;BindingCount int `json:"binding_count"`} `json:"health"`}
				require.NoError(t,json.Unmarshal(captureBody,&capture));require.True(t,capture.Health.Complete);require.Equal(t,11,capture.Health.BindingCount)
				expected:=mode=="ordinary-assertion"||mode=="ordinary-exit-seven"||mode=="trailing-whitespace"||mode=="at-size-limit"
				require.Equal(t,expected,outcome.Complete,"only bounded, completed, error-free runner evidence may keep capture complete")
			}
		})
	}
}
