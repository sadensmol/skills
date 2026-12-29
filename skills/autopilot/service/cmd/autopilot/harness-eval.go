package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	modelEvalScriptRel = "harness/model_eval.py"
	modelEvalScriptEnv = "AUTOPILOT_MODEL_EVAL_SCRIPT"
	modelEvalTimeout   = 20 * time.Second
)

func modelEvalScript() (string, error) {
	if path := os.Getenv(modelEvalScriptEnv); path != "" {
		return path, nil
	}
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("cannot locate autopilot binary: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	for dir := filepath.Dir(self); ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, modelEvalScriptRel)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		if filepath.Dir(dir) == dir {
			return "", fmt.Errorf("cannot locate %s above %s", modelEvalScriptRel, self)
		}
	}
}

func runModelEval(ctx context.Context, req usecase.HarnessEvalRequest) (usecase.HarnessEvalResult, error) {
	script, err := modelEvalScript()
	if err != nil {
		return usecase.HarnessEvalResult{}, err
	}
	payload := map[string]any{
		"caller":         req.Caller,
		"scope":          req.Scope,
		"harness":        "auto",
		"provider":       "auto",
		"workspace_base": req.WorkspaceBase,
		"run_id":         req.RunID,
		"phase":          req.Phase,
		"task_domain":    req.TaskDomain,
		"task_summary":   req.TaskSummary,
		"capability":     req.Capability,
		"complexity":     req.Complexity,
		"risk":           req.Risk,
	}
	if req.BaselineHarness != "" {
		payload["baseline"] = map[string]any{
			"harness":  req.BaselineHarness,
			"provider": req.BaselineProvider,
		}
	}
	if req.CurrentHarness != "" {
		payload["current_run"] = map[string]any{
			"harness":        req.CurrentHarness,
			"provider":       req.CurrentProvider,
			"context_tokens": req.ContextTokens,
			"lineage_locked": req.LineageLocked,
		}
	}
	rawIn, err := json.Marshal(payload)
	if err != nil {
		return usecase.HarnessEvalResult{}, fmt.Errorf("cannot encode evaluator request: %w", err)
	}
	evalCtx, cancel := context.WithTimeout(ctx, modelEvalTimeout)
	defer cancel()
	cmd := exec.CommandContext(evalCtx, "python3", "-I", script, "eval")
	cmd.Stdin = bytes.NewReader(rawIn)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return usecase.HarnessEvalResult{}, fmt.Errorf("model_eval eval failed: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	var out struct {
		DecisionID        string `json:"decision_id"`
		Mode              string `json:"mode"`
		SelectedHarness   string `json:"selected_harness"`
		SelectedProvider  string `json:"selected_provider"`
		EffectiveHarness  string `json:"effective_harness"`
		EffectiveProvider string `json:"effective_provider"`
		SwitchRecommended bool   `json:"switch_recommended"`
		Reason            string `json:"reason"`
		Effective         struct {
			Model    string `json:"model"`
			Effort   string `json:"effort"`
			AgyModel string `json:"agy_model"`
		} `json:"effective"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return usecase.HarnessEvalResult{}, fmt.Errorf("cannot decode evaluator output: %w", err)
	}
	model := out.Effective.AgyModel
	if model == "" && out.Effective.Model != "" {
		model = out.Effective.Model
		if out.Effective.Effort != "" && strings.Contains(model, "/") {
			model = fmt.Sprintf("%s#%s", model, out.Effective.Effort)
		}
	}
	return usecase.HarnessEvalResult{
		DecisionID:        out.DecisionID,
		Mode:              out.Mode,
		SelectedHarness:   out.SelectedHarness,
		SelectedProvider:  out.SelectedProvider,
		EffectiveHarness:  out.EffectiveHarness,
		EffectiveProvider: out.EffectiveProvider,
		EffectiveModel:    model,
		SwitchRecommended: out.SwitchRecommended,
		Reason:            out.Reason,
	}, nil
}

func recordSwitchLedger(ctx context.Context, rec usecase.SwitchRecord) error {
	script, err := modelEvalScript()
	if err != nil {
		return err
	}
	payload := map[string]any{
		"decision_id":    rec.DecisionID,
		"workspace_base": rec.WorkspaceBase,
		"run_id":         rec.RunID,
		"from_harness":   rec.FromHarness,
		"to_harness":     rec.ToHarness,
		"from_provider":  rec.FromProvider,
		"to_provider":    rec.ToProvider,
		"phase":          rec.Phase,
		"trigger":        rec.Trigger,
		"reason":         rec.Reason,
		"ok":             rec.OK,
	}
	rawIn, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	evalCtx, cancel := context.WithTimeout(ctx, modelEvalTimeout)
	defer cancel()
	cmd := exec.CommandContext(evalCtx, "python3", "-I", script, "record-switch")
	cmd.Stdin = bytes.NewReader(rawIn)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("model_eval record-switch failed: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

func markQuotaExhaustedCache(ctx context.Context, lane string, resetAt time.Time) error {
	script, err := modelEvalScript()
	if err != nil {
		return err
	}
	evalCtx, cancel := context.WithTimeout(ctx, modelEvalTimeout)
	defer cancel()
	args := []string{"-I", script, "mark-quota-exhausted", "--lane", lane}
	if !resetAt.IsZero() {
		args = append(args, "--reset-at", strconv.FormatInt(resetAt.Unix(), 10))
	}
	cmd := exec.CommandContext(evalCtx, "python3", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("model_eval mark-quota-exhausted failed: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}
