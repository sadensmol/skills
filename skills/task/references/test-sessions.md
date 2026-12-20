<!-- moved from SKILL.md; read on demand -->

## Test sessions — close what is done (MUST FOLLOW)

The user's rule (2026-11-23): "testws should always be closed once done (doesn't matter as
failed or not)." A finished test session is closed, pass or fail. The result lives in the
run's log file, never in an open terminal.

- **The session closes itself.** Start a test run with `--command` and WITHOUT `--wait`:
  agterm then closes the session when the command exits, pass, fail or crash, even when the
  lane that started it stalls or dies. `tee` the output to a log file under the scratch dir
  and read the result from that file.
- Capture each test session id. Before a lane reports, it checks that none of its sessions
  is left in `agtermctl tree` and closes any that is: `agtermctl session close --target
  <id>`. Pass `--socket "$AGTERM_SOCKET"` when set.
- **Stopping or replacing a lane closes its sessions.** The main session lists the lane's
  test sessions in `agtermctl tree` and closes each whose run has ended. Closing an agent
  branch does not close its agterm session.
- A failed run is diagnosed from its log. Name the log path in the report, never an open
  session.
- Never hide a close error. Verify that the id left `agtermctl tree`.
- Close only test sessions that this task opened.
- Infra teardown and lock release happen on pass or fail.
