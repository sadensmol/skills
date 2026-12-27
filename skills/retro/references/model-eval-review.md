# Task model evaluator check

Read this for step 3b of the retro. It checks how the per-harness cheap-model evaluator
(`harness/model_eval.py`, `harness/model-policy.json`) performed over the calendar week:
did routing save net spend after subtracting evaluator cost, stay fast and reliable, and avoid
cheap-model retry or rejection loops?

## Measure

```bash
python3 -I <sadensmol-retro skill dir>/scripts/model-eval-scores.py \
  --base <workspace base dir> --since <window start, ISO UTC> [--json]
```

It reads `${XDG_STATE_HOME:-$HOME/.local/state}/model-eval/decisions.jsonl` on this machine
and, when `<base>/.workspace/autopilot/remote.yaml` exists, also reads the autopilot box's
`decisions.jsonl` over read-only `ssh`. It filters strictly by workspace and `[Monday 00:00,
now]`. Zero evaluations is a result to state, not a finding.

## The numbers

| Column | Meaning |
|---|---|
| Calls | total evaluations for that harness and evaluator model in the window |
| Fallback / invalid | calls that hit `timeout`, `error`, `invalid_json`, or `rules_fallback` |
| Overrides | calls where deterministic post-hoc guardrails altered `raw_pick` |
| Latency p50 / p95 | median and 95th-percentile evaluator wall time |
| Evaluator USD | sum of `evaluator_cost_usd` paid to run the cheap evaluator model |
| Est. delta USD | sum of `est_delta_usd` (`selected - baseline`; negative means savings) |
| Net USD | `est_delta_usd + evaluator_usd` (negative means net savings) |
| Retries / rejects | downgraded picks followed by failure escalations, fix retries, or rejections |

## The flags — each one is a candidate incident

| Flag | Rule | Look for |
|---|---|---|
| `net-negative` | `net_usd >= 0` (`evaluator_cost_usd >= gross_saved_usd`) | evaluator called on trivial paths that do not change picks, or rubric too conservative |
| `high-fallback` | fallback / invalid / timeout rate `> 10%` | CLI auth expiry, timeout too tight, schema drift in OpenCode JSON parsing |
| `high-override` | guardrail override rate `> 25%` | evaluator prompt disagrees with policy traits, floors, or warm-cache break-even |
| `slow-evaluator` | `p95_ms > 4000` | slow cheap-model CLI startup or missing `--standalone` / `--no-session-persistence` |
| `cheap-retry` | downgraded pick followed by retry, failure escalation, or review rejection | capability threshold too low in `harness/model-policy.json` for that task type |

## Judge

1. Correlate flagged rows' `session_id` and `run_id` with session transcripts and
   `skills/autopilot/scripts/run_cost.py runs` to separate true misclassifications from unrelated
   infra failures.
2. In `shadow` mode, verify at least one clean week (`healthy`, zero cross-provider hits,
   positive net savings) before proposing `MODEL_EVAL_MODE=enforce` for a caller.
3. Write each confirmed flag as an incident of step 3 with the harness, numbers, and one
   concrete `session_id` or `run_id` example.

## Fix targets

| Cause | Target |
|---|---|
| wrong capability or criticism ranking | `harness/model-policy.json` (`traits`, `thresholds`) |
| frequent guardrail overrides or poor prompt judgment | `harness/model_eval.py` (`build_prompt` rubric) |
| timeouts or CLI parse failures | `harness/model_eval.py` (`build_cli_command`, `parse_cli_output`, `evaluator_timeout_ms`) |
| shadow-to-enforce promotion or rollback | `harness/model-policy.json` (`mode`) or caller env `MODEL_EVAL_MODE` |

Every fix goes through step 5 (*Apply learning*). When the base skills live outside this
workspace, policy and evaluator edits are `needs user decision` items decided in step 7.
