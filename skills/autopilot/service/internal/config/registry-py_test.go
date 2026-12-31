package config_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
)

// registryPy is the registry reader of the project skill; it owns the registry schema. The service lives in the
// autopilot skill, so the script is in the same skills tree.
var registryPy = filepath.Join("..", "..", "..", "..", "project", "scripts", "registry.py")

func registryPython(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat(registryPy); err != nil {
		t.Skipf("registry.py is not at %s", registryPy)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on PATH")
	}
	return python
}

func runRegistryPy(t *testing.T, folder string, args ...string) (bool, string) {
	t.Helper()
	cmd := exec.Command(registryPython(t), append([]string{"-I", registryPy}, args...)...)
	cmd.Env = append(os.Environ(), "SADENSMOL_DIR="+folder)
	out, err := cmd.CombinedOutput()
	return err == nil, string(out)
}

const checkRegistries = `
import contextlib
import io
import json
import os
import runpy
import sys
import traceback

script, *folders = sys.argv[1:]
check = runpy.run_path(script)["main"]
results = []
for folder in folders:
    os.environ["SADENSMOL_DIR"] = folder
    sys.argv = [script, "check"]
    output = io.StringIO()
    ok = True
    with contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
        try:
            check()
        except SystemExit as exc:
            ok = exc.code == 0
        except Exception:
            traceback.print_exc()
            ok = False
    results.append({"ok": ok, "output": output.getvalue()})
print(json.dumps(results))
`

func TestLoadRegistry_AcceptsWhatRegistryPyAccepts(t *testing.T) {
	python := registryPython(t)
	cases := registryCases()
	type fixture struct {
		name   string
		folder string
		test   registryCase
	}
	fixtures := make([]fixture, 0, len(cases))
	args := []string{"-I", "-c", checkRegistries, registryPy}
	for name, tc := range cases {
		folder := tc.write(t)
		fixtures = append(fixtures, fixture{name: name, folder: folder, test: tc})
		args = append(args, folder)
	}
	output, err := exec.CommandContext(t.Context(), python, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("registry.py checks: %v: %s", err, output)
	}
	var results []struct {
		OK     bool   `json:"ok"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(output, &results); err != nil || len(results) != len(fixtures) {
		t.Fatalf("invalid registry results: %d for %d cases: %v", len(results), len(fixtures), err)
	}
	for i, fixture := range fixtures {
		name, tc := fixture.name, fixture.test
		t.Run(name, func(t *testing.T) {
			pyOK, out := results[i].OK, results[i].Output
			_, err := config.LoadRegistry(fixture.folder)

			if tc.stricter {
				if !pyOK || err == nil {
					t.Fatalf("stricter case: registry.py check ok=%v (%s), LoadRegistry error = %v; want py ok and a Go error", pyOK, out, err)
				}
				return
			}
			if pyOK != (err == nil) {
				t.Fatalf("registry.py check ok=%v (%s), LoadRegistry error = %v", pyOK, out, err)
			}
			if pyOK != (tc.wantErr == "") {
				t.Fatalf("registry.py check ok=%v (%s), the case expects ok=%v", pyOK, out, tc.wantErr == "")
			}
		})
	}
}

func TestLoadRegistry_LoadsWhatRegistryPyAddProductWrites(t *testing.T) {
	folder := writeRegistry(t, validRegistrySettings(), nil)

	ok, out := runRegistryPy(t, folder, "add-product", "--channel", "blog", "--team", "ABC", "--repo", "blog-api:main",
		"--deploy", `blog-api={"job": "deploy"}`)
	if !ok {
		t.Fatalf("add-product: %s", out)
	}
	reg, err := config.LoadRegistry(folder)

	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	p, found := reg.Project("blog")
	if !found || p.LinearTeam != "ABC" || p.LinearProject != "" || len(p.Repos) != 1 || p.Repos[0].DefaultBranch != "main" ||
		p.Repos[0].Deploy.Job != "deploy" {
		t.Fatalf("blog = %+v", p)
	}
}

func TestRegistryPyAddProductRefusesARepoWithoutDeploy(t *testing.T) {
	folder := writeRegistry(t, validRegistrySettings(), nil)

	ok, out := runRegistryPy(t, folder, "add-product", "--channel", "blog", "--team", "ABC", "--repo", "blog-api:main")

	if ok || !strings.Contains(out, "repos[0].deploy is missing") {
		t.Fatalf("add-product without deploy: ok=%v, %s", ok, out)
	}
}
