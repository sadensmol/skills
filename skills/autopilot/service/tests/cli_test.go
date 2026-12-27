package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/proc"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type CLISuite struct {
	Suite
	workspace string
	sockPath  string
	cancel    context.CancelFunc
	done      chan error
}

func TestCLISuite(t *testing.T) {
	suite.Run(t, new(CLISuite))
}

func (s *CLISuite) SetupTest() {
	s.Suite.SetupTest()
	// the unix socket path limit is 103 bytes on macOS, so the base is short
	base, err := os.MkdirTemp("/tmp", "ap")
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(os.RemoveAll(base)) })
	s.workspace = base
	dir := filepath.Join(base, ".workspace", "autopilot")
	s.Require().NoError(os.MkdirAll(dir, 0o700))
	s.sockPath = filepath.Join(dir, "autopilot.sock")
}

func (s *CLISuite) TearDownTest() {
	s.stop()
	s.Suite.TearDownTest()
}

func (s *CLISuite) start(h socket.IHandler, opts ...socket.ServerOption) {
	server, err := socket.NewServer(s.sockPath, h, opts...)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	s.cancel = cancel
	s.done = make(chan error, 1)
	go func() { s.done <- server.Serve(ctx) }()
}

func (s *CLISuite) stop() {
	if s.cancel == nil {
		return
	}
	s.cancel()
	s.Require().NoError(<-s.done)
	s.cancel = nil
}

func (s *CLISuite) store() *socket.Mux {
	mux := socket.NewMux()
	mux.Register(socket.VerbPing, socket.PingHandler)
	mux.Register(socket.VerbRuns, socket.NewRunsHandler(repository.NewRun(s.DB), config.NewProjectStore(config.Registry{})))
	return mux
}

func (s *CLISuite) cliRun(env map[string]string, cwd string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := cli.Run(args, cli.Env{
		Getenv: func(k string) string { return env[k] },
		Getwd:  func() (string, error) { return cwd, nil },
	}, &out, &errOut)
	return code, out.String(), errOut.String()
}

func (s *CLISuite) viaEnv(args ...string) (int, string, string) {
	return s.cliRun(map[string]string{"AUTOPILOT_SOCKET": s.sockPath}, "/", args...)
}

func (s *CLISuite) TestSocketIsMode600() {
	s.start(s.store())
	info, err := os.Stat(s.sockPath)
	s.Require().NoError(err)
	s.Equal(os.FileMode(0o600), info.Mode().Perm())
	s.NotZero(info.Mode() & os.ModeSocket)
	entries, err := os.ReadDir(filepath.Dir(s.sockPath))
	s.Require().NoError(err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	s.ElementsMatch([]string{"autopilot.sock", "autopilot.sock.lock"}, names, "no temp folder stays behind")
}

func (s *CLISuite) TestPingRoundTrip() {
	s.start(s.store())
	code, out, errOut := s.viaEnv("ping")
	s.Equal(0, code, errOut)
	s.Equal("pong", strings.TrimSpace(out))
}

func (s *CLISuite) TestFixtureAcceptanceCLIRequiresAnExplicitPinnedRequest() {
	s.start(socket.HandlerFunc(func(_ context.Context, req socket.Request) socket.Response {
		s.Equal(socket.VerbFixtureAccept, req.Verb)
		s.Equal("ABC-1", req.Key)
		s.Equal("repo", req.Repo)
		s.Equal("after", req.SHA)
		s.Equal("before", req.Before)
		s.Equal("qa.json", req.QAAudit)
		s.Equal("reviewer.json", req.ReviewerAudit)
		return socket.Response{Output:"fixture-migration acceptance checkpoint"}
	}))
	code, out, errOut := s.viaEnv("fixture-accept", "ABC-1", "--repo", "repo", "--sha", "after", "--before", "before", "--qa-audit", "qa.json", "--reviewer-audit", "reviewer.json")
	s.Equal(0, code, errOut)
	s.Contains(out, "fixture-migration acceptance checkpoint")
	code, _, _ = s.viaEnv("fixture-accept", "ABC-1", "--repo", "repo", "--sha", "after")
	s.Equal(2, code)
	code, _, _ = s.viaEnv("fixture-accept", "ABC-1", "--repo", "repo", "--sha", "after", "--before", "before", "--qa-audit", "qa.json", "--reviewer-audit", "reviewer.json", "--role", "qa")
	s.Equal(2, code)
}

func (s *CLISuite) TestCardsReconcileNativeRoundTripForBothHarnesses() {
	const key = domain.IssueKey("ABC-123")
	const ts = "1700002000.000100"
	const threadTS = "1700002000.000001"
	runs := repository.NewRun(s.DB)
	_, err := runs.Create(s.Ctx, domain.Run{IssueKey: key, ChannelID: "C1", ThreadTS: threadTS, RequestTS: threadTS, Phase: "done"}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(runs.SetPR(s.Ctx, key, "acme-api", prURL, s.Clock.Now()))
	s.Require().NoError(runs.SetPRCard(s.Ctx, key, "acme-api", domain.PRCard{TS: ts, Text: "Complete manual acceptance obligations."}, s.Clock.Now()))
	s.Require().NoError(runs.End(s.Ctx, key, s.Clock.Now()))
	dir := s.T().TempDir()
	s.T().Setenv("FAKE_GH_DIR", dir)
	s.Require().NoError(os.WriteFile(filepath.Join(dir, "view-7.json"), []byte(`{"state":"MERGED"}`), 0o600))
	bin, err := filepath.Abs(filepath.Join("testdata", "fake-gh.sh"))
	s.Require().NoError(err)
	fake := newCardReconciliationSlack(s.T(), []SlackPost{{Channel: "C1", TS: ts, ThreadTS: threadTS, Text: "Complete manual acceptance obligations.", Blocks: `[]`}})
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: runs, Slack: slackpost.NewPoster(fake.API()), GH: gh.New(bin, time.Second), Guard: usecase.NewAsk(usecase.AskData{}), Now: s.Clock.Now,
	})
	mux := s.store()
	mux.Register(socket.VerbCardsReconcile, socket.NewCardReconciliationHandler(cards))
	s.start(mux)
	for _, harness := range []string{"claude", "opencode"} {
		var requestedBefore, receiptBefore, requestedAfter, receiptAfter string
		s.Require().NoError(s.DB.QueryRowContext(s.Ctx, `SELECT COALESCE(cards_reconciliation_requested_at, ''), COALESCE(cards_reconciled_at, '') FROM run WHERE issue_key = ?`, key).Scan(&requestedBefore, &receiptBefore))
		code, diagnostic, errOut := s.cliRun(map[string]string{"AUTOPILOT_SOCKET": s.sockPath, "AUTOPILOT_HARNESS": harness}, s.workspace, "cards-reconcile", string(key), "--diagnose")
		s.Equal(cli.ExitOK, code, errOut)
		s.Contains(diagnostic, "PR card 0: source=")
		s.NotContains(diagnostic, "manual acceptance obligations")
		s.Require().NoError(s.DB.QueryRowContext(s.Ctx, `SELECT COALESCE(cards_reconciliation_requested_at, ''), COALESCE(cards_reconciled_at, '') FROM run WHERE issue_key = ?`, key).Scan(&requestedAfter, &receiptAfter))
		s.Equal(requestedBefore, requestedAfter)
		s.Equal(receiptBefore, receiptAfter)
		code, out, errOut := s.cliRun(map[string]string{"AUTOPILOT_SOCKET": s.sockPath, "AUTOPILOT_HARNESS": harness}, s.workspace, "cards-reconcile", string(key))
		s.Equal(cli.ExitOK, code, errOut)
		s.Contains(out, "1 cards; readback verified final states, zero action buttons, and complete retained text")
		s.T().Logf("%s: %s", harness, strings.TrimSpace(out))
		s.NotContains(out, "manual acceptance obligations")
	}
	code, out, errOut := s.cliRun(nil, filepath.Join(s.workspace, domain.RunsFolder, string(key)), "cards-reconcile", string(key))
	s.Equal(cli.ExitError, code)
	s.Empty(out)
	s.Contains(errOut, "control room")
	for _, args := range [][]string{{"cards-reconcile"}, {"cards-reconcile", "bad/key"}, {"cards-reconcile", string(key), "extra"}} {
		code, _, _ := s.viaEnv(args...)
		s.Equal(cli.ExitUsage, code)
	}
}

func (s *CLISuite) TestBugCorrectionIsControlRoomOnlyAndBindsItsArguments() {
	const source = "https://acme.slack.com/archives/CWIDGETS/p1700005000000200"
	const reason = "Owner confirmed this was a question"
	args := []string{socket.VerbBugCorrect, "ABC-123", "--bug", "1", "--message", source, "--reason", reason}
	code, out, errOut := s.cliRun(nil, filepath.Join(s.workspace, domain.RunsFolder, "ABC-123"), args...)
	s.Equal(cli.ExitError, code)
	s.Empty(out)
	s.Contains(errOut, "control room")
	var requests []socket.Request
	mux := s.store()
	mux.Register(socket.VerbBugCorrect, socket.HandlerFunc(func(_ context.Context, req socket.Request) socket.Response {
		requests = append(requests, req)
		return socket.Response{Output: "correction receipt"}
	}))
	s.start(mux)
	code, _, errOut = s.viaEnv(args...)
	s.Equal(cli.ExitOK, code, errOut)
	code, _, errOut = s.viaEnv(append(args, "--receipt", strings.Repeat("a", 64))...)
	s.Equal(cli.ExitOK, code, errOut)
	s.stop()
	s.Require().Len(requests, 2)
	for _, req := range requests {
		s.Equal("ABC-123", req.Key)
		s.Equal(int64(1), req.ID)
		s.Equal(source, req.URL)
		s.Equal(reason, req.Text)
	}
	s.Empty(requests[0].Body)
	s.Equal(strings.Repeat("a", 64), requests[1].Body)
	for _, invalid := range [][]string{{socket.VerbBugCorrect, "ABC-123"}, {socket.VerbBugCorrect, "ABC-123", "--bug", "0", "--message", source, "--reason", reason}, append(args, "--receipt", "bad")} {
		code, _, _ := s.viaEnv(invalid...)
		s.Equal(cli.ExitUsage, code)
	}
}

func (s *CLISuite) TestManualPolicyRefreshRefusesRunWorktreeBeforeSocket() {
	code, out, errOut := s.cliRun(nil, filepath.Join(s.workspace, domain.RunsFolder, "ABC-123", "acme"),
		"manual-policy-refresh", "ABC-123", "--repo", "acme", "--sha", strings.Repeat("a", 40), "--reason", "Owner changed the review delivery policy")
	s.Equal(cli.ExitError, code, errOut)
	s.Empty(out)
	s.Contains(errOut, "control room")
}

func (s *CLISuite) TestManualPolicyRefreshRoundTripAndRequiredReason() {
	const reason = "Owner changed staging review to local review"
	sha, receipt := strings.Repeat("a", 40), strings.Repeat("b", 64)
	mux := s.store()
	var requests []socket.Request
	mux.Register(socket.VerbManualPolicyRefresh, socket.HandlerFunc(func(_ context.Context, req socket.Request) socket.Response {
		requests = append(requests, req)
		return socket.Response{Output: "receipt bound"}
	}))
	s.start(mux)
	for _, token := range []string{"", receipt} {
		args := []string{socket.VerbManualPolicyRefresh, "ABC-123", "--repo", "docs-site", "--sha", sha, "--reason", reason}
		if token != "" { args = append(args, "--receipt", token) }
		code, out, errOut := s.viaEnv(args...)
		s.Equal(cli.ExitOK, code, errOut)
		s.Equal("receipt bound", strings.TrimSpace(out))
	}
	s.stop()
	s.Require().Len(requests, 2)
	for _, req := range requests {
		s.Equal("ABC-123", req.Key)
		s.Equal("docs-site", req.Repo)
		s.Equal(sha, req.SHA)
		s.Equal(reason, req.Text)
	}
	s.Empty(requests[0].Body)
	s.Equal(receipt, requests[1].Body)
	for _, extra := range [][]string{nil, {"--reason", " "}, {"--reason", reason, "--receipt", "stale"}} {
		args := append([]string{socket.VerbManualPolicyRefresh, "ABC-123", "--repo", "docs-site", "--sha", sha}, extra...)
		code, _, _ := s.viaEnv(args...)
		s.Equal(cli.ExitUsage, code)
	}
}

func (s *CLISuite) TestMixedManualScopeCorrectionKeepsBothHarnessControlRoomBoundary() {
	mux := s.store()
	var requests []socket.Request
	mux.Register(socket.VerbManualPolicyRefresh, socket.HandlerFunc(func(_ context.Context, req socket.Request) socket.Response {
		requests = append(requests, req)
		return socket.Response{Output: "source-bound preview"}
	}))
	s.start(mux)
	args := []string{"manual-policy-refresh", "ABC-123", "--repo", "acme-api", "--sha", strings.Repeat("a", 40), "--reason", "Explicit provenance adjudication",
		"--owner-ask", "7", "--qa-proposal", "run/qa.md", "--corrections", "run/corrections.json"}
	for _, harness := range []string{"claude", "opencode"} {
		env := map[string]string{"AUTOPILOT_SOCKET": s.sockPath, "AUTOPILOT_HARNESS": harness}
		code, _, errOut := s.cliRun(env, filepath.Join(s.workspace, domain.RunsFolder, "ABC-123", "acme-api"), args...)
		s.Equal(cli.ExitError, code)
		s.Contains(errOut, "control room")
		s.Len(requests, 0)
		code, out, errOut := s.cliRun(env, s.workspace, args...)
		s.Equal(cli.ExitOK, code, errOut)
		s.Contains(out, "source-bound preview")
		last := requests[len(requests)-1]
		s.Equal(int64(7), last.ID)
		s.Equal("run/qa.md", last.QAAudit)
		s.Equal("run/corrections.json", last.File)
		requests = nil
	}
	for _, suffix := range [][]string{
		{"--owner-ask", "7"}, {"--owner-ask", "0", "--qa-proposal", "run/qa.md", "--corrections", "run/patch.json"},
		{"--qa-proposal", "run/qa.md", "--corrections", "run/patch.json"},
	} {
		code, _, _ := s.viaEnv(append(args[:8:8], suffix...)...)
		s.Equal(cli.ExitUsage, code)
	}
}

func (s *CLISuite) TestChannelHistoryRoundTrip() {
	const project = "widgets"
	const response = `{"ok":true,"has_more":true,"response_metadata":{"next_cursor":"older"},"messages":[
		{"ts":"1796979000.000001","user":"U1","subtype":"file_share","text":"","thread_ts":"1796979000.000001","reply_count":2,"latest_reply":"1796980000.000002","files":[{"id":"F1","name":"voice.ogg","mimetype":"audio/ogg","url_private":"private-file-url","url_private_download":"private-download-url"}]},
		{"ts":"1796978999.000001","user":"UBOT","bot_id":"B1","text":"bot"},
		{"ts":"1796978998.000001","user":"U2","subtype":"channel_join","text":"joined"},
		{"ts":"1796978997.000001","text":"system"},
		{"ts":"1796978996.000001","user":"U2","text":"earlier request"}
	]}`
	var reads int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		s.Require().NoError(r.ParseForm())
		switch r.URL.Path {
		case "/conversations.list":
			s.Require().NoError(json.NewEncoder(w).Encode(json.RawMessage(`{"ok":true,"channels":[{"id":"C1","name":"widgets","is_member":true}]}`)))
		case "/conversations.history":
			reads++
			s.Equal("C1", r.Form.Get("channel"))
			if reads == 1 {
				s.Equal("100", r.Form.Get("limit"))
				s.Empty(r.Form.Get("cursor"))
				s.Require().NoError(json.NewEncoder(w).Encode(json.RawMessage(response)))
			} else {
				s.Equal("2", r.Form.Get("limit"))
				s.Equal("older", r.Form.Get("cursor"))
				s.Require().NoError(json.NewEncoder(w).Encode(json.RawMessage(`{"ok":true,"messages":[]}`)))
			}
		default:
			s.Fail("history must not write or download", r.URL.Path)
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer api.Close()
	mux := socket.NewMux()
	mux.Register(socket.VerbChannelHistory, socket.NewChannelHistoryHandler(
		slackpost.NewPoster(slack.New("test-token", slack.OptionAPIURL(fmt.Sprintf("%s/", api.URL)))),
		config.Registry{Projects: []config.Project{{SlackChannel: project}}},
	))
	s.start(mux)

	code, out, errOut := s.viaEnv("channel-history", project)

	s.Equal(0, code, errOut)
	s.JSONEq(`{"channel_id":"C1","has_more":true,"next_cursor":"older","messages":[
		{"ts":"1796979000.000001","thread_ts":"1796979000.000001","user_id":"U1","text":"","reply_count":2,"latest_reply":"1796980000.000002","files":[{"id":"F1","name":"voice.ogg","mimetype":"audio/ogg","audio":true}]},
		{"ts":"1796978996.000001","user_id":"U2","text":"earlier request","files":[]}
	]}`, out)
	s.NotContains(out, "private-")
	s.NotContains(out, "test-token")
	code, out, errOut = s.viaEnv("channel-history", project, "--limit", "2", "--cursor", "older")
	s.Equal(0, code, errOut)
	s.JSONEq(`{"channel_id":"C1","has_more":false,"next_cursor":"","messages":[]}`, out)
	s.Equal(2, reads)
}

func (s *CLISuite) TestChannelHistoryReadsThreadRepliesAndPropagatesSlackErrors() {
	const project = "widgets"
	const threadTS = "1796979000.000001"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		s.Require().NoError(r.ParseForm())
		switch r.URL.Path {
		case "/conversations.list":
			s.Require().NoError(json.NewEncoder(w).Encode(json.RawMessage(`{"ok":true,"channels":[{"id":"C1","name":"widgets","is_member":true}]}`)))
		case "/conversations.replies":
			s.Equal("C1", r.Form.Get("channel"))
			s.Equal(threadTS, r.Form.Get("ts"))
			s.Equal("2", r.Form.Get("limit"))
			switch r.Form.Get("cursor") {
			case "next":
				s.Require().NoError(json.NewEncoder(w).Encode(json.RawMessage(`{"ok":true,"messages":[{"ts":"1796980000.000002","thread_ts":"1796979000.000001","user":"U2","text":"reply"}],"has_more":true,"response_metadata":{"next_cursor":"last"}}`)))
			case "last":
				s.Require().NoError(json.NewEncoder(w).Encode(json.RawMessage(`{"ok":false,"error":"missing_scope"}`)))
			default:
				s.Fail("unexpected cursor", r.Form.Get("cursor"))
			}
		default:
			s.Fail("history must only read the requested thread", r.URL.Path)
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer api.Close()
	mux := socket.NewMux()
	mux.Register(socket.VerbChannelHistory, socket.NewChannelHistoryHandler(
		slackpost.NewPoster(slack.New("test-token", slack.OptionAPIURL(fmt.Sprintf("%s/", api.URL)))),
		config.Registry{Projects: []config.Project{{SlackChannel: project}}},
	))
	s.start(mux)

	code, out, errOut := s.viaEnv("channel-history", project, "--thread", threadTS, "--cursor", "next", "--limit", "2")

	s.Equal(0, code, errOut)
	s.JSONEq(`{"channel_id":"C1","has_more":true,"next_cursor":"last","messages":[{"ts":"1796980000.000002","thread_ts":"1796979000.000001","user_id":"U2","text":"reply","files":[]}]}`, out)
	code, out, errOut = s.viaEnv("channel-history", project, "--thread", threadTS, "--cursor", "last", "--limit", "2")
	s.Equal(1, code)
	s.Empty(out)
	s.Contains(errOut, "missing_scope")
	s.NotContains(errOut, "test-token")
}

func (s *CLISuite) TestChannelHistoryRefusesUnservedProjectsWithoutSlackCalls() {
	mux := socket.NewMux()
	mux.Register(socket.VerbChannelHistory, socket.NewChannelHistoryHandler(nil, config.Registry{}))
	s.start(mux)

	code, out, errOut := s.viaEnv("channel-history", "other")

	s.Equal(1, code)
	s.Empty(out)
	s.Contains(errOut, "not served")
}

func (s *CLISuite) TestChannelHistoryFromRunIsRefusedWithoutCallingService() {
	code, _, errOut := s.cliRun(map[string]string{}, "/ws/.autopilot-runs/ACM-7/api", "channel-history", "widgets")

	s.Equal(1, code)
	s.Contains(errOut, "owner")
}

func (s *CLISuite) TestPreviewControlsRoundTrip() {
	rec := new(recorder)
	s.start(rec)

	code, _, errOut := s.viaEnv("pr-test", "ACM-7", "--repo", "acme-api")

	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: "pr-test", Key: "ACM-7", Repo: "acme-api"}, rec.last())
	code, _, errOut = s.viaEnv("test-stop")
	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: "test-stop"}, rec.last())
}

func (s *CLISuite) TestDocumentReviewControlsRoundTrip() {
	rec := new(recorder)
	s.start(rec)
	for _, verb := range []string{"pr-review", "pr-review-status"} {
		code, _, errOut := s.viaEnv(verb, "ACM-7", "--repo", "acme-api")

		s.Require().Equal(0, code, errOut)
		s.Equal(socket.Request{Verb: verb, Key: "ACM-7", Repo: "acme-api"}, rec.last())
	}
}

func (s *CLISuite) TestLocalReviewControlsRoundTrip() {
	rec := new(recorder)
	s.start(rec)
	head := strings.Repeat("a", 40)
	code, _, errOut := s.viaEnv("local-review", "ACM-7", "--repo", "acme-api", "--file", "content/article.md", "--sha", head)
	s.Require().Equal(0, code, errOut)
	body, err := json.Marshal(rec.last())
	s.Require().NoError(err)
	s.JSONEq(fmt.Sprintf(`{"verb":"local-review","key":"ACM-7","repo":"acme-api","file":"content/article.md","sha":%q}`, head), string(body))
	for _, verb := range []string{"local-review-status", "local-review-stop"} {
		code, _, errOut = s.viaEnv(verb, "ACM-7", "--repo", "acme-api")
		s.Require().Equal(0, code, errOut)
		s.Equal(socket.Request{Verb: verb, Key: "ACM-7", Repo: "acme-api"}, rec.last())
	}
	code, _, errOut = s.viaEnv("local-review-check", "ACM-7", "--repo", "acme-api", "--sha", head)
	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: "local-review-check", Key: "ACM-7", Repo: "acme-api", SHA: head}, rec.last())
}

func (s *CLISuite) TestNativeApprovalAdoptionAndPublicationControlsRoundTrip() {
	rec := new(recorder)
	s.start(rec)
	code, _, errOut := s.viaEnv("local-review-adopt", "ACM-7", "--repo", "acme-api", "--binding", "binding.json", "--result", "result.json", "--exit-code", "0", "--reason", "Owner approved the completed native review and requested publication")
	s.Require().Equal(0, code, errOut)
	s.Equal("local-review-adopt", rec.last().Verb)
	s.Equal("binding.json", rec.last().File)
	s.Equal("result.json", rec.last().Body)
	s.Require().NotNil(rec.last().ExitCode)
	s.Equal(0, *rec.last().ExitCode)
	code, _, errOut = s.viaEnv("merge", "ACM-7", "--repo", "acme-api", "--sha", strings.Repeat("a", 40))
	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: "merge", Key: "ACM-7", Repo: "acme-api", SHA: strings.Repeat("a", 40)}, rec.last())
}

func (s *CLISuite) TestNativeAdoptionAndPublicationAreControlRoomOnly() {
	rec := new(recorder)
	s.start(rec)
	for _, args := range [][]string{
		{"local-review-adopt", "ACM-7", "--repo", "acme-api", "--binding", "binding.json", "--result", "result.json", "--exit-code", "0", "--reason", "Owner authorized publication"},
		{"merge", "ACM-7", "--repo", "acme-api", "--sha", strings.Repeat("a", 40)},
	} {
		code, _, errOut := s.cliRun(map[string]string{"AUTOPILOT_SOCKET": s.sockPath}, "/ws/.autopilot-runs/ACM-7/acme-api", args...)
		s.Equal(1, code, errOut)
		s.Contains(errOut, "control room")
	}
	s.Empty(rec.reqs)
}

func (s *CLISuite) TestPostDeployControlsRoundTrip() {
	rec := new(recorder)
	s.start(rec)
	code, _, errOut := s.viaEnv("post-deploy")
	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: "post-deploy"}, rec.last())
	id := strings.Repeat("a", 64)
	code, _, errOut = s.viaEnv("post-deploy-done", id)
	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: "post-deploy-done", Key: id}, rec.last())
}

func (s *CLISuite) TestPostDeployAcknowledgementSurvivesServiceRestart() {
	registry := deployRegistry(config.RepoDeploy{Check: "true", Timeout: time.Hour})
	registry.Projects[0].Repos[0].PostDeploy = config.RepoPostDeploy{Handoff: "draft-text"}
	dir := s.T().TempDir()
	handoffs := usecase.NewPostDeploy(usecase.PostDeployData{Dir: dir, Registry: registry, Now: s.Clock.Now})
	run := domain.Run{IssueKey: statusRunKey, Product: "widgets", ChannelID: statusChannelID, ThreadTS: statusThreadTS}
	repo := domain.RunRepo{Repo: prRepo, PRURL: prURL, Watch: domain.PRWatch{State: "merged"}, Merge: domain.Merge{SHA: mergeSHA}}
	event, err := handoffs.Plan(run, repo)
	s.Require().NoError(err)
	mux := socket.NewMux()
	mux.Register(socket.VerbPostDeploy, socket.NewPostDeployHandler(handoffs, false))
	mux.Register(socket.VerbPostDeployDone, socket.NewPostDeployHandler(handoffs, true))
	s.start(mux)
	code, _, errOut := s.viaEnv("post-deploy-done", event.ID)
	s.Equal(1, code)
	s.Contains(errOut, "before deployment")
	s.Require().NoError(handoffs.Confirm(run, repo, mergeSHA))
	code, _, errOut = s.viaEnv("post-deploy-done", event.ID)
	s.Require().Equal(0, code, errOut)
	s.stop()
	recovered := usecase.NewPostDeploy(usecase.PostDeployData{Dir: dir, Registry: registry, Now: s.Clock.Now})
	mux = socket.NewMux()
	mux.Register(socket.VerbPostDeploy, socket.NewPostDeployHandler(recovered, false))
	s.start(mux)

	code, out, errOut := s.viaEnv("post-deploy")

	s.Require().Equal(0, code, errOut)
	var events []domain.PostDeploy
	s.Require().NoError(json.Unmarshal([]byte(out), &events))
	s.Require().Len(events, 1)
	s.True(events[0].Acknowledged)
	s.Equal(mergeSHA, events[0].DeployedSHA)
}

func (s *CLISuite) TestPreviewControlsRefuseRunWorktreesWithoutCallingService() {
	rec := new(recorder)
	s.start(rec)
	for _, args := range [][]string{{"pr-test", "ACM-7", "--repo", "acme-api"}, {"test-stop"}, {"pr-review", "ACM-7", "--repo", "acme-api"}, {"pr-review-status", "ACM-7", "--repo", "acme-api"}, {"post-deploy"}, {"post-deploy-done", strings.Repeat("a", 64)}} {
		code, _, errOut := s.cliRun(map[string]string{"AUTOPILOT_SOCKET": s.sockPath}, "/ws/.autopilot-runs/ACM-7/acme-api", args...)

		s.Equal(1, code, errOut)
		s.Contains(errOut, "control room")
	}
	s.Empty(rec.reqs)
}

func (s *CLISuite) TestRunsRoundTrip() {
	s.start(s.store())
	_, err := repository.NewRun(s.DB).Create(s.Ctx, domain.Run{IssueKey: "ACM-7", Product: "widgets", ChannelID: "C1", RequestTS: "1.1", Phase: "Todo"}, s.Clock.Now())
	s.Require().NoError(err)
	code, out, errOut := s.viaEnv("runs")
	s.Equal(0, code, errOut)
	s.Contains(out, "ACM-7")
	s.Contains(out, "Todo")
}

func (s *CLISuite) TestNoServiceExits3() {
	code, _, errOut := s.viaEnv("ping")
	s.Equal(3, code)
	s.Contains(errOut, "service not running")
}

func (s *CLISuite) TestStaleSocketFileExits3() {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.sockPath, Net: "unix"})
	s.Require().NoError(err)
	l.SetUnlinkOnClose(false)
	s.Require().NoError(l.Close())
	code, _, errOut := s.viaEnv("ping")
	s.Equal(3, code)
	s.Contains(errOut, "service not running")
}

func (s *CLISuite) TestWalkUpDiscovery() {
	s.start(s.store())
	deep := filepath.Join(s.workspace, ".autopilot-runs", "ACM-7", "api", "internal")
	s.Require().NoError(os.MkdirAll(deep, 0o755))
	code, out, errOut := s.cliRun(map[string]string{}, deep, "ping")
	s.Equal(0, code, errOut)
	s.Equal("pong", strings.TrimSpace(out))
}

func (s *CLISuite) TestNoWorkspaceFolderExits1() {
	other, err := os.MkdirTemp("/tmp", "ap")
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(os.RemoveAll(other)) })
	code, _, errOut := s.cliRun(map[string]string{}, other, "ping")
	s.Equal(1, code)
	s.Contains(errOut, "AUTOPILOT_SOCKET")
	s.Contains(errOut, ".workspace/autopilot")
}

func (s *CLISuite) TestEnvWinsOverWalkUp() {
	s.start(s.store())
	code, _, errOut := s.cliRun(map[string]string{"AUTOPILOT_SOCKET": filepath.Join(s.workspace, "none.sock")}, filepath.Join(s.workspace, ".workspace", "autopilot"), "ping")
	s.Equal(3, code)
	s.Contains(errOut, "service not running")
}

func (s *CLISuite) TestSocketPathOver103BytesRefused() {
	long := filepath.Join(s.workspace, strings.Repeat("d", 100), "autopilot.sock")
	s.Require().NoError(os.MkdirAll(filepath.Dir(long), 0o700))
	_, err := socket.NewServer(long, s.store())
	s.Require().Error(err)
	s.Contains(err.Error(), long)
	s.Contains(err.Error(), "103")
}

func (s *CLISuite) TestStaleSocketDoesNotBlockStart() {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.sockPath, Net: "unix"})
	s.Require().NoError(err)
	l.SetUnlinkOnClose(false)
	s.Require().NoError(l.Close())
	_, statErr := os.Stat(s.sockPath)
	s.Require().NoError(statErr, "the crashed service left its file")
	s.start(s.store())
	code, _, errOut := s.viaEnv("ping")
	s.Equal(0, code, errOut)
}

func (s *CLISuite) TestLiveSocketBlocksSecondStart() {
	s.start(s.store())
	_, err := socket.NewServer(s.sockPath, s.store())
	s.Require().Error(err)
	s.Contains(err.Error(), "already running")
}

func (s *CLISuite) TestRegularFileAtPathRefused() {
	s.Require().NoError(os.WriteFile(s.sockPath, []byte("x"), 0o600))
	_, err := socket.NewServer(s.sockPath, s.store())
	s.Require().Error(err)
	s.Contains(err.Error(), "not a socket")
}

func (s *CLISuite) TestSocketRemovedOnShutdown() {
	s.start(s.store())
	s.stop()
	_, err := os.Stat(s.sockPath)
	s.True(os.IsNotExist(err))
}

func (s *CLISuite) TestUnimplementedVerbExits1() {
	s.start(s.store())
	code, _, errOut := s.viaEnv("cancel", "ACM-7")
	s.Equal(1, code)
	s.Contains(errOut, "not implemented yet")
}

func (s *CLISuite) TestPendingExits75() {
	mux := socket.NewMux()
	mux.Register(socket.VerbAskWait, func(context.Context, socket.Request) socket.Response {
		return socket.Response{Code: socket.CodePending, Output: "ask 4 is still open"}
	})
	s.start(mux)
	code, out, _ := s.viaEnv("ask", "--wait", "4")
	s.Equal(75, code)
	s.Contains(out, "still open")
}

func (s *CLISuite) TestHandlerErrorExits1() {
	mux := socket.NewMux()
	mux.Register(socket.VerbPost, func(context.Context, socket.Request) socket.Response {
		return socket.Response{Code: socket.CodeError, Error: "run ACM-9: not found"}
	})
	s.start(mux)
	code, _, errOut := s.viaEnv("post", "ACM-9", "hello")
	s.Equal(1, code)
	s.Contains(errOut, "run ACM-9: not found")
}

type recorder struct {
	mu   sync.Mutex
	reqs []socket.Request
}

func (r *recorder) Handle(_ context.Context, req socket.Request) socket.Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	return socket.Response{Output: "ok"}
}

func (r *recorder) last() socket.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

func (s *CLISuite) TestEveryVerbRoundTripsItsArguments() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	file := filepath.Join(s.workspace, "note.md")
	s.Require().NoError(os.WriteFile(file, []byte("# body\n"), 0o600))

	tests := []struct {
		name string
		args []string
		want socket.Request
	}{
		{"ping", []string{"ping"}, socket.Request{Verb: socket.VerbPing}},
		{"runs", []string{"runs"}, socket.Request{Verb: socket.VerbRuns}},
		{"post", []string{"post", "ACM-7", "a note"}, socket.Request{Verb: socket.VerbPost, Key: "ACM-7", Text: "a note"}},
		{"status", []string{"status", "ACM-7", "In QA"}, socket.Request{Verb: socket.VerbStatus, Key: "ACM-7", Phase: "In QA"}},
		{"ask", []string{"ask", "ACM-7", "which?"}, socket.Request{Verb: socket.VerbAsk, Key: "ACM-7", Text: "which?"}},
		{"ask options", []string{"ask", "ACM-7", "which?", "--option", "a=Alpha", "--option=b=Beta=2"}, socket.Request{
			Verb: socket.VerbAsk, Key: "ACM-7", Text: "which?",
			Options: []socket.Option{{ID: "a", Label: "Alpha"}, {ID: "b", Label: "Beta=2"}},
		}},
		{"ask wait", []string{"ask", "--wait", "12"}, socket.Request{Verb: socket.VerbAskWait, ID: 12}},
		{"red", []string{"red", "ACM-7", "--repo", "api", "--sha", "abc123"}, socket.Request{Verb: socket.VerbRed, Key: "ACM-7", Repo: "api", SHA: "abc123"}},
		{"gate", []string{"gate", "ACM-7", "--sha", "abc123", "--repo=api"}, socket.Request{Verb: socket.VerbGate, Key: "ACM-7", Repo: "api", SHA: "abc123"}},
		{"comment", []string{"comment", "ACM-7", "--file", file}, socket.Request{Verb: socket.VerbComment, Key: "ACM-7", Body: "# body\n"}},
		{"subtask", []string{"subtask", "ACM-7", "Split the parser", "--file", file}, socket.Request{Verb: socket.VerbSubtask, Key: "ACM-7", Text: "Split the parser", Body: "# body\n"}},
		{"issue-new", []string{"issue-new", "widgets", "Rename show", "--file", file, "--related", "ACM-3", "--after", "ACM-4"},
			socket.Request{Verb: socket.VerbIssueNew, Project: "widgets", Text: "Rename show", Body: "# body\n", Related: []string{"ACM-3"}, After: []string{"ACM-4"}}},
		{"pr", []string{"pr", "ACM-7", "https://example.test/pr/1"}, socket.Request{Verb: socket.VerbPR, Key: "ACM-7", URL: "https://example.test/pr/1"}},
		{"rework", []string{"rework", "ACM-7", "https://github.com/acme/acme-api/pull/7", "blue button"}, socket.Request{Verb: socket.VerbRework, Key: "ACM-7", URL: "https://github.com/acme/acme-api/pull/7", Text: "blue button"}},
		{"manual", []string{"manual", "ACM-7", "--file", file}, socket.Request{Verb: socket.VerbManual, Key: "ACM-7", Body: "# body\n"}},
		{"cancel", []string{"cancel", "ACM-7"}, socket.Request{Verb: socket.VerbCancel, Key: "ACM-7"}},
		{"resume", []string{"resume", "ACM-7"}, socket.Request{Verb: socket.VerbResume, Key: "ACM-7"}},
		{"merge-fix", []string{"merge-fix", "ACM-7", "https://example.test/pr/2"}, socket.Request{Verb: socket.VerbFix, Key: "ACM-7", URL: "https://example.test/pr/2"}},
		{"test-answer", []string{"test-answer", "1700003000123", "It means no voice model."}, socket.Request{Verb: socket.VerbTestAnswer, ID: 1700003000123, Text: "It means no voice model."}},
		{"test-bug", []string{"test-bug", "1700003000123", "Login button does nothing", "the button has no handler"}, socket.Request{Verb: socket.VerbTestBug, ID: 1700003000123, Text: "Login button does nothing", Body: "the button has no handler"}},
		{"start", []string{"start", "ABC-80"}, socket.Request{Verb: socket.VerbStart, Key: "ABC-80"}},
		{"priority", []string{"priority", "ABC-80", "high"}, socket.Request{Verb: socket.VerbPriority, Key: "ABC-80", Text: "high"}},
		{"relate", []string{"relate", "ABC-80", "related", "ABC-81"}, socket.Request{Verb: socket.VerbRelate, Key: "ABC-80", Text: "related", After: []string{"ABC-81"}}},
		{"restart", []string{"restart"}, socket.Request{Verb: socket.VerbRestart}},
		{"request-answer", []string{"request-answer", "1700004000123", "One photo per day."}, socket.Request{Verb: socket.VerbRequestAnswer, ID: 1700004000123, Text: "One photo per day."}},
		{"request-issue", []string{"request-issue", "1700004000123", "Show every photo"}, socket.Request{Verb: socket.VerbRequestIssue, ID: 1700004000123, Text: "Show every photo"}},
		{"request-issue after blockers", []string{"request-issue", "1700004000123", "Russian voice", "--after", "ABC-80", "--after=ABC-81", "--more"},
			socket.Request{Verb: socket.VerbRequestIssue, ID: 1700004000123, Text: "Russian voice", After: []string{"ABC-80", "ABC-81"}, More: true}},
		{"request-issues", []string{"request-issues", "1700004000123"}, socket.Request{Verb: socket.VerbRequestIssues, ID: 1700004000123}},
		{"request-issues with a word", []string{"request-issues", "1700004000123", "voice"}, socket.Request{Verb: socket.VerbRequestIssues, ID: 1700004000123, Text: "voice"}},
		{"issue", []string{"issue", "ABC-80"}, socket.Request{Verb: socket.VerbIssue, Key: "ABC-80"}},
		{"request-test", []string{"request-test", "1700004000123"}, socket.Request{Verb: socket.VerbRequestTest, ID: 1700004000123}},
		{"request-test of a repo", []string{"request-test", "1700004000123", "web"}, socket.Request{Verb: socket.VerbRequestTest, ID: 1700004000123, Repo: "web"}},
	}
	for _, tt := range tests {
		code, _, errOut := s.viaEnv(tt.args...)
		s.Equal(0, code, "%s: %s", tt.name, errOut)
		s.Equal(tt.want, rec.last(), tt.name)
	}
}

func (s *CLISuite) TestResumeFromARunWorktreeIsRefusedWithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	env := map[string]string{"AUTOPILOT_SOCKET": s.sockPath}

	code, _, errOut := s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api", "resume", "ACM-7")

	s.Equal(1, code)
	s.Contains(errOut, "owner")
	s.Empty(rec.reqs)
	code, _, errOut = s.cliRun(env, "/ws", "resume", "ACM-7")
	s.Equal(0, code, errOut)
	code, _, errOut = s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api", "post", "ACM-7", "a note")
	s.Equal(0, code, "a run's own verbs still work in a run worktree: %s", errOut)
}

func (s *CLISuite) TestCancelFromARunFolderIsRefusedWithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	env := map[string]string{"AUTOPILOT_SOCKET": s.sockPath}

	baseCode, _, baseErr := s.cliRun(env, "/ws/.autopilot-runs/ACM-7", "cancel", "ACM-7")
	repoCode, _, repoErr := s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api", "cancel", "ACM-7")

	s.Equal(1, baseCode)
	s.Contains(baseErr, "owner")
	s.Equal(1, repoCode)
	s.Contains(repoErr, "owner")
	s.Empty(rec.reqs)
	code, _, errOut := s.cliRun(env, "/ws", "cancel", "ACM-7")
	s.Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: socket.VerbCancel, Key: "ACM-7"}, rec.last())
}

const whatsAppGroupRefusal = "only the owner runs whatsapp-group, from the control room"

func (s *CLISuite) TestWhatsAppGroupFromARunWorktreeIsRefusedWithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	env := map[string]string{"AUTOPILOT_SOCKET": s.sockPath}

	baseCode, _, baseErr := s.cliRun(env, "/ws/.autopilot-runs/ACM-7", "whatsapp-group", "acme")
	repoCode, _, repoErr := s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api", "whatsapp-group", "acme")

	s.Equal(1, baseCode, baseErr)
	s.Contains(baseErr, whatsAppGroupRefusal)
	s.Equal(1, repoCode, repoErr)
	s.Contains(repoErr, whatsAppGroupRefusal)
	s.Empty(rec.reqs)
	code, _, errOut := s.cliRun(env, "/ws", "whatsapp-group", "acme")
	s.Equal(0, code, errOut)
	s.Require().Len(rec.reqs, 1)
	s.Equal(socket.Request{Verb: socket.VerbWhatsAppGroup, Key: "acme"}, rec.last())
}

func (s *CLISuite) TestWhatsAppGroupWithAHashFromADeepRunWorktreeFolderIsRefusedWithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	env := map[string]string{"AUTOPILOT_SOCKET": s.sockPath}

	code, _, errOut := s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api/internal/controller", "whatsapp-group", "#acme")

	s.Equal(1, code, errOut)
	s.Contains(errOut, whatsAppGroupRefusal)
	s.Empty(rec.reqs)
	code, _, errOut = s.cliRun(env, "/ws/.autopilot-runs-old/acme-api", "whatsapp-group", "#acme")
	s.Equal(0, code, "a folder that only starts like the runs folder is no run worktree: %s", errOut)
	s.Require().Len(rec.reqs, 1)
	s.Equal(socket.Request{Verb: socket.VerbWhatsAppGroup, Key: "acme"}, rec.last())
}

func (s *CLISuite) TestWhatsAppGroupFromARunWorktreeIsRefusedEvenWithTheServiceDown() {
	env := map[string]string{"AUTOPILOT_SOCKET": filepath.Join(s.workspace, "none.sock")}

	code, out, errOut := s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api", "whatsapp-group", "acme")

	s.Equal(cli.ExitError, code, errOut)
	s.Contains(errOut, whatsAppGroupRefusal)
	s.NotContains(errOut, "service not running")
	s.Empty(out)
}

func TestEveryVerbIsAnOwnerOrARunVerb(t *testing.T) {
	runVerbs := []string{
		"proof-migration-state", "proof-migration-reserve", "proof-migration-accept", "proof-migration-review",
		"fixture-replace", "fixture-prepare", "fixture-review", "fixture-accept", "local-review-check",
		"ping", "post", "status", "ask", "ask-wait", "red", "gate", "comment", "subtask", "pr", "manual", "rework",
		"runs", "finish", "issue", "inbox", "fault",
	}
	for _, v := range socket.Verbs {
		owner := cli.IsOwnerVerb(v)
		run := slices.Contains(runVerbs, v)
		if owner == run {
			t.Errorf("verb %q must be exactly one of owner or run: owner=%t run=%t", v, owner, run)
		}
	}
}

func (s *CLISuite) TestBadArgumentsExit2WithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	file := filepath.Join(s.workspace, "note.md")
	s.Require().NoError(os.WriteFile(file, []byte("x"), 0o600))
	bad := [][]string{
		{"local-review-adopt", "ACM-7", "--repo", "api", "--binding", "binding.json", "--result", "result.json", "--reason", "Owner approved"},
		{"local-review-adopt", "ACM-7", "--repo", "api", "--binding", "binding.json", "--result", "result.json", "--exit-code", "1", "--reason", "Owner approved"},
		{"merge", "ACM-7", "--repo", "api"},
		{"local-review", "ACM-7", "--repo", "api", "--file", "content/article.md"},
		{"local-review", "ACM-7", "--repo", "api", "--sha", "head"},
		{"local-review-check", "ACM-7", "--repo", "api"},
		{"post-deploy", "extra"},
		{"post-deploy-done"},
		{"post-deploy-done", "../not-an-id"},
		{"post-deploy-done", strings.Repeat("a", 64), "extra"},
		{"pr-review"},
		{"pr-review", "ACM-7"},
		{"pr-review", "ACM-7", "--repo", "api", "--sha", "untrusted"},
		{"pr-review-status", "ACM-7"},
		{"pr-review-status", "ACM-7", "--repo", "api", "--decision", "approved"},
		{"pr-test"},
		{"pr-test", "ACM-7"},
		{"pr-test", "ACM-7", "--repo", ""},
		{"pr-test", "ACM-7", "--repo", "acme-api", "--repo", "other"},
		{"pr-test", "ACM-7", "--repo", "acme-api", "--sha", "untrusted"},
		{"pr-test", "ACM-7", "--repo", "acme-api", "extra"},
		{"test-stop", "extra"},
		{"test-stop", "--repo", "other"},
		{"channel-history"},
		{"channel-history", "widgets", "extra"},
		{"channel-history", "widgets", "--limit", "0"},
		{"channel-history", "widgets", "--limit", "201"},
		{"channel-history", "widgets", "--limit", "no"},
		{"channel-history", "widgets", "--limit", "2", "--limit", "3"},
		{"channel-history", "widgets", "--cursor", ""},
		{"channel-history", "widgets", "--cursor", "a", "--cursor", "b"},
		{"channel-history", "widgets", "--thread", "12:50"},
		{"ping", "extra"},
		{"runs", "extra"},
		{"post"},
		{"post", "ACM-7"},
		{"post", "ACM-7", "a", "b"},
		{"status", "ACM-7"},
		{"ask"},
		{"ask", "ACM-7"},
		{"ask", "ACM-7", "q", "--option", "noequals"},
		{"ask", "ACM-7", "q", "--option", "=label"},
		{"ask", "ACM-7", "q", "--option"},
		{"ask", "--wait"},
		{"ask", "--wait", "x"},
		{"ask", "--wait", "1", "ACM-7"},
		{"red", "ACM-7", "--repo", "api"},
		{"red", "ACM-7", "--sha", "abc"},
		{"gate", "ACM-7"},
		{"comment", "ACM-7"},
		{"comment", "ACM-7", "--file", filepath.Join(s.workspace, "missing.md")},
		{"subtask", "ACM-7", "--file", file},
		{"subtask", "ACM-7", "  ", "--file", file},
		{"subtask", "ACM-7", "a title"},
		{"manual", "--file", file},
		{"pr", "ACM-7"},
		{"cancel"},
		{"cancel", "ACM-7", "x"},
		{"resume"},
		{"resume", "ACM-7", "x"},
		{"post", "ACM-7", "a", "--bogus", "1"},
		{"test-answer", "12"},
		{"test-answer", "x", "an answer"},
		{"test-answer", "0", "an answer"},
		{"test-bug", "12", "  "},
		{"test-bug", "12", "summary", "why", "extra"},
		{"test-bug", "12", "summary only"},
		{"start"},
		{"start", "ABC-80", "extra"},
		{"priority", "ABC-80"},
		{"priority", "ABC-80", "high", "extra"},
		{"request-answer", "12"},
		{"request-issue", "12", "  "},
		{"request-issue", "x", "a title"},
		{"request-issue", "12", "a title", "--after"},
		{"request-issue", "12", "a title", "--after", " "},
		{"request-issues"},
		{"request-issues", "0"},
		{"request-issues", "12", "voice", "extra"},
		{"issue"},
		{"issue", "ABC-80", "extra"},
		{"request-test"},
		{"request-test", "0"},
		{"request-test", "12", "web", "extra"},
	}
	for _, args := range bad {
		code, _, errOut := s.viaEnv(args...)
		s.Equal(2, code, "%v: %s", args, errOut)
		s.Contains(errOut, "usage", "%v", args)
	}
	s.Empty(rec.reqs)
}

func (s *CLISuite) TestUnknownVerbIsNotAVerb() {
	s.False(cli.IsVerb("serve"))
	s.True(cli.IsVerb("ping"))
}

func (s *CLISuite) TestServerAnswersUnknownVerbWithError() {
	s.start(s.store())
	resp, err := socket.Call(s.Ctx, s.sockPath, socket.Request{Verb: "frobnicate"})
	s.Require().NoError(err)
	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "unknown verb")
}

func (s *CLISuite) TestCallToMissingSocketIsServiceDown() {
	ctx, cancel := context.WithTimeout(s.Ctx, time.Second)
	defer cancel()
	_, err := socket.Call(ctx, s.sockPath, socket.Request{Verb: socket.VerbPing})
	s.ErrorIs(err, socket.ErrServiceDown)
}

func (s *CLISuite) TestSocketPathWhosePrivateFolderPassesLimitRefused() {
	// the final path fits in 103 bytes, the bind path with its private folder does not
	dir := filepath.Join(s.workspace, strings.Repeat("d", 95-len(s.workspace)-1))
	s.Require().NoError(os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "a.sock")
	s.Require().LessOrEqual(len(path), 103)
	_, err := socket.NewServer(path, s.store())
	s.Require().Error(err)
	s.Contains(err.Error(), path)
	s.Contains(err.Error(), "may be at most")
}

func (s *CLISuite) TestUnreadableLiveSocketIsNotReplaced() {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.sockPath, Net: "unix"})
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = l.Close() })
	s.Require().NoError(os.Chmod(s.sockPath, 0o000))
	before, err := os.Stat(s.sockPath)
	s.Require().NoError(err)
	_, err = socket.NewServer(s.sockPath, s.store())
	s.Require().Error(err)
	after, statErr := os.Stat(s.sockPath)
	s.Require().NoError(statErr)
	s.True(os.SameFile(before, after), "the live socket file stays")
}

func (s *CLISuite) TestSecondStartFailsWhileTheFirstHoldsTheLock() {
	s.start(s.store())
	// a probe alone would pass: the file is gone, yet the first service lives
	s.Require().NoError(os.Remove(s.sockPath))
	_, err := socket.NewServer(s.sockPath, s.store())
	s.Require().Error(err)
	s.Contains(err.Error(), "already running")
}

func (s *CLISuite) TestOversizedFileRefusedByCLI() {
	s.start(s.store())
	big := filepath.Join(s.workspace, "big.md")
	s.Require().NoError(os.WriteFile(big, bytes.Repeat([]byte("a"), socket.MaxBodyBytes+1), 0o600))
	code, _, errOut := s.viaEnv("comment", "ACM-7", "--file", big)
	s.Equal(2, code)
	s.Contains(errOut, "larger than")
	ok := filepath.Join(s.workspace, "ok.md")
	s.Require().NoError(os.WriteFile(ok, bytes.Repeat([]byte("a"), socket.MaxBodyBytes), 0o600))
	rec := new(recorder)
	mux := socket.NewMux()
	mux.Register(socket.VerbComment, rec.Handle)
	s.stop()
	s.start(mux)
	code, _, errOut = s.viaEnv("comment", "ACM-7", "--file", ok)
	s.Equal(0, code, errOut)
	s.Len(rec.last().Body, socket.MaxBodyBytes)
}

func (s *CLISuite) TestNonRegularFileRefusedByCLI() {
	fifo := filepath.Join(s.workspace, "pipe.md")
	s.Require().NoError(syscall.Mkfifo(fifo, 0o600))
	code, _, errOut := s.viaEnv("manual", "ACM-7", "--file", fifo)
	s.Equal(2, code)
	s.Contains(errOut, "not a regular file")
	code, _, errOut = s.viaEnv("manual", "ACM-7", "--file", "/dev/zero")
	s.Equal(2, code)
	s.Contains(errOut, "not a regular file")
}

func (s *CLISuite) rawDial() *net.UnixConn {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: s.sockPath, Net: "unix"})
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = conn.Close() })
	return conn
}

func (s *CLISuite) requireStillServing() {
	code, out, errOut := s.viaEnv("ping")
	s.Equal(0, code, errOut)
	s.Equal("pong", strings.TrimSpace(out))
}

func (s *CLISuite) TestOversizedRequestNeverReachesHandler() {
	rec := new(recorder)
	mux := socket.NewMux()
	mux.Register(socket.VerbPost, rec.Handle)
	mux.Register(socket.VerbPing, socket.PingHandler)
	s.start(mux)
	conn := s.rawDial()
	payload := append([]byte(`{"verb":"post","key":"ACM-7","text":"`), bytes.Repeat([]byte("a"), socket.MaxRequestBytes+1024)...)
	payload = append(payload, []byte(`"}`)...)
	_, _ = conn.Write(payload) // the server may close first; the write error is expected
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.ReadAll(conn)
	s.Empty(rec.reqs, "an oversized request is never handled")
	s.requireStillServing()
}

func (s *CLISuite) TestMalformedRequestAnswersBadRequest() {
	s.start(s.store())
	conn := s.rawDial()
	_, err := conn.Write([]byte("{not json"))
	s.Require().NoError(err)
	s.Require().NoError(conn.CloseWrite())
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var resp socket.Response
	s.Require().NoError(json.NewDecoder(conn).Decode(&resp))
	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "bad request")
	s.requireStillServing()
}

func (s *CLISuite) TestSilentClientIsCutAtTheReadDeadline() {
	s.start(s.store(), socket.WithReadTimeout(200*time.Millisecond))
	conn := s.rawDial()
	started := time.Now()
	_ = conn.SetReadDeadline(started.Add(3 * time.Second))
	_, err := io.ReadAll(conn)
	s.Require().NoError(err, "the server closes the connection; the client deadline must not fire")
	s.Less(time.Since(started), 2*time.Second)
	s.requireStillServing()
}

func (s *CLISuite) TestTricklingClientIsCutAtTheReadDeadline() {
	s.start(s.store(), socket.WithReadTimeout(300*time.Millisecond))
	conn := s.rawDial()
	started := time.Now()
	_, err := conn.Write([]byte(`{"verb":"`))
	s.Require().NoError(err)
	cut := false
	for time.Since(started) < 3*time.Second {
		time.Sleep(50 * time.Millisecond)
		if _, err := conn.Write([]byte(" ")); err != nil {
			cut = true
			break
		}
	}
	s.True(cut, "the server closes a client that keeps the request open past the deadline")
	s.Less(time.Since(started), 2*time.Second)
	s.requireStillServing()
}

func (s *CLISuite) TestHandlerPanicAnswersErrorAndServiceKeepsServing() {
	mux := socket.NewMux()
	mux.Register(socket.VerbPing, socket.PingHandler)
	mux.Register(socket.VerbPost, func(context.Context, socket.Request) socket.Response { panic("boom") })
	s.start(mux)
	code, _, errOut := s.viaEnv("post", "ACM-7", "x")
	s.Equal(1, code)
	s.Contains(errOut, "internal error")
	s.requireStillServing()
}

type cannedGate struct {
	verdict domain.Verdict
}

func (g cannedGate) Red(context.Context, domain.IssueKey, string, string) (domain.RedBase, error) {
	return domain.RedBase{}, errors.New("red not proven: acme.add.TestAdd passes on the red base")
}

func (g cannedGate) Run(context.Context, domain.IssueKey, string, string) (domain.Verdict, error) {
	return g.verdict, nil
}

func (s *CLISuite) TestGateVerdictRoundTripsWithItsExitCode() {
	failing := domain.Verdict{Repo: "acme-api", SHA: "abc1234", Checks: []domain.CheckResult{
		{Name: "tests-pass", Status: domain.CheckPass},
		{Name: "mutation", Status: domain.CheckFail, Detail: "mutation timed out after 15m0s"},
	}, Manual: []string{"AC2: open the page"}}
	passing := domain.Verdict{Repo: "acme-api", SHA: "abc1234", Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}
	for _, tt := range []struct {
		name    string
		verdict domain.Verdict
		code    int
		want    []string
	}{
		{"fail", failing, 1, []string{"gate FAIL for acme-api at abc1234", "mutation\tfail\tmutation timed out", "manual\tAC2: open the page"}},
		{"pass", passing, 0, []string{"gate PASS for acme-api at abc1234"}},
	} {
		mux := socket.NewMux()
		mux.Register(socket.VerbGate, socket.NewGateHandler(cannedGate{verdict: tt.verdict}))
		mux.Register(socket.VerbRed, socket.NewRedHandler(cannedGate{}))
		s.start(mux)
		code, out, _ := s.viaEnv("gate", "ACM-7", "--repo", "acme-api", "--sha", "abc1234")
		s.Equal(tt.code, code, tt.name)
		for _, w := range tt.want {
			s.Contains(out, w, tt.name)
		}
		code, _, errOut := s.viaEnv("red", "ACM-7", "--repo", "acme-api", "--sha", "abc1234")
		s.Equal(1, code, tt.name)
		s.Contains(errOut, "passes on the red base", tt.name)
		s.stop()
	}
}

const cliHostRequest = "add the Linear app to the project channel; needs the browser"

func (s *CLISuite) startHostWaitService() *repository.HostWait {
	waits := repository.NewHostWait(s.DB)
	mux := socket.NewMux()
	mux.Register(socket.VerbHostWait, socket.NewHostWaitHandler(repository.NewRun(s.DB), waits, s.Clock.Now))
	s.start(mux)
	return waits
}

func (s *CLISuite) createHostWaitRun(key domain.IssueKey, ts string) {
	_, err := repository.NewRun(s.DB).Create(s.Ctx, domain.Run{IssueKey: key, Product: "widgets", ChannelID: "C1", RequestTS: ts, ThreadTS: ts, Phase: "implementing"}, s.Clock.Now())
	s.Require().NoError(err)
}

func (s *CLISuite) TestHostWaitRecordsTheWaitOfAnActiveRun() {
	waits := s.startHostWaitService()
	s.createHostWaitRun("ACM-7", "1.1")

	code, out, errOut := s.viaEnv("host-wait", "ACM-7", cliHostRequest)

	s.Require().Equal(0, code, errOut)
	s.Contains(out, "autopilot tell ACM-7")
	wait, err := waits.FindOpen(s.Ctx, "ACM-7")
	s.Require().NoError(err)
	s.Equal(cliHostRequest, wait.Request)
	s.True(s.Clock.Now().Equal(wait.CreatedAt), "created at %s", wait.CreatedAt)
	s.True(wait.EscalatedAt.IsZero())
}

func (s *CLISuite) TestHostWaitOfAnUnknownOrEndedRunIsRefused() {
	waits := s.startHostWaitService()
	s.createHostWaitRun("ACM-8", "2.2")
	s.Require().NoError(repository.NewRun(s.DB).End(s.Ctx, "ACM-8", s.Clock.Now()))

	for _, key := range []string{"ACM-404", "ACM-8"} {
		code, _, errOut := s.viaEnv("host-wait", key, cliHostRequest)

		s.Equal(1, code, key)
		s.Contains(errOut, key)
		_, err := waits.FindOpen(s.Ctx, domain.IssueKey(key))
		s.ErrorIs(err, domain.ErrNotFound, key)
	}
}

func (s *CLISuite) TestHostWaitFromARunWorktreeIsRefusedWithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)
	env := map[string]string{"AUTOPILOT_SOCKET": s.sockPath}

	code, _, errOut := s.cliRun(env, "/ws/.autopilot-runs/ACM-7/acme-api", "host-wait", "ACM-7", cliHostRequest)

	s.Equal(1, code)
	s.Contains(errOut, "owner")
	s.Empty(rec.reqs)
	code, _, errOut = s.cliRun(env, "/ws", "host-wait", "ACM-7", cliHostRequest)
	s.Require().Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: socket.VerbHostWait, Key: "ACM-7", Text: cliHostRequest}, rec.last())
}

func (s *CLISuite) TestHostWaitWithWrongArgumentsExits2WithoutCallingService() {
	rec := new(recorder)
	mux := socket.NewMux()
	for _, v := range socket.Verbs {
		mux.Register(v, rec.Handle)
	}
	s.start(mux)

	for _, args := range [][]string{{"host-wait"}, {"host-wait", "ACM-7"}, {"host-wait", "ACM-7", "a", "b"}} {
		code, _, errOut := s.viaEnv(args...)
		s.Equal(2, code, "%v: %s", args, errOut)
		s.Contains(errOut, "usage", "%v", args)
	}
	s.Empty(rec.reqs)
}

// hostScript runs scripts/host-request.sh with fake agtermctl and autopilot commands that log their arguments.
type hostScript struct {
	t    *testing.T
	dir  string
	bin  string
	exit map[string]int
}

func newHostScript(t *testing.T) *hostScript {
	dir, err := os.MkdirTemp("/tmp", "host-request")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	bin := filepath.Join(dir, "home", ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := `#!/usr/bin/env bash
name="$(basename "$0")"
(IFS=$'\t'; printf '%s\n' "$*") >> "$FAKE_DIR/$name.log"
code="FAKE_EXIT_$name"
exit "${!code:-0}"
`
	for _, name := range []string{"agtermctl", "autopilot"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &hostScript{t: t, dir: dir, bin: bin, exit: map[string]int{}}
}

func (h *hostScript) run(args ...string) (int, string) {
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "host-request.sh"))
	if err != nil {
		h.t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = h.dir
	cmd.Env = []string{
		fmt.Sprintf("HOME=%s", filepath.Join(h.dir, "home")),
		fmt.Sprintf("PATH=%s:%s", h.bin, os.Getenv("PATH")),
		"AGTERM_SESSION_ID=box-session-1",
		fmt.Sprintf("AGTERM_SOCKET=%s", filepath.Join(h.dir, "agterm.sock")),
		fmt.Sprintf("FAKE_DIR=%s", h.dir),
	}
	for name, code := range h.exit {
		cmd.Env = append(cmd.Env, fmt.Sprintf("FAKE_EXIT_%s=%d", name, code))
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stderr.String()
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return 0, stderr.String()
}

// calls returns the argument lists of every call of the named fake.
func (h *hostScript) calls(name string) [][]string {
	body, err := os.ReadFile(filepath.Join(h.dir, fmt.Sprintf("%s.log", name)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	var calls [][]string
	for _, line := range strings.Split(strings.TrimRight(string(body), "\n"), "\n") {
		calls = append(calls, strings.Split(line, "\t"))
	}
	return calls
}

func TestHostRequestScript_NamesTheRunAndRecordsItsHostWait(t *testing.T) {
	t.Parallel()
	h := newHostScript(t)

	code, stderr := h.run("--run", "ACM-9", cliHostRequest)

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	notes := h.calls("agtermctl")
	if len(notes) != 1 || len(notes[0]) < 2 || notes[0][0] != "notify" || notes[0][1] != fmt.Sprintf("run ACM-9: %s", cliHostRequest) {
		t.Fatalf("want one notification with the text %q, got %q", fmt.Sprintf("run ACM-9: %s", cliHostRequest), notes)
	}
	records := h.calls("autopilot")
	if len(records) != 1 || len(records[0]) != 3 || records[0][0] != "host-wait" || records[0][1] != "ACM-9" || !strings.Contains(records[0][2], cliHostRequest) {
		t.Fatalf("want one autopilot host-wait ACM-9 call with the request, got %q", records)
	}
}

func TestHostRequestScript_AFailedRecordExitsNonZeroWithTheCommandToRunAgain(t *testing.T) {
	t.Parallel()
	h := newHostScript(t)
	h.exit["autopilot"] = 1

	code, stderr := h.run("--run", "ACM-9", cliHostRequest)

	if code == 0 {
		t.Fatalf("a host wait that was not recorded must fail the script, stderr: %s", stderr)
	}
	if !strings.Contains(stderr, "autopilot host-wait ACM-9") {
		t.Errorf("stderr must name the command to run again, got %q", stderr)
	}
	if notes := h.calls("agtermctl"); len(notes) != 1 {
		t.Errorf("the notification still goes out once, got %q", notes)
	}
}

func TestHostRequestScript_RecordsAHostWaitOnlyWhenTheRunIsNamed(t *testing.T) {
	t.Parallel()
	h := newHostScript(t)

	code, stderr := h.run(cliHostRequest)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if notes := h.calls("agtermctl"); len(notes) != 1 || len(notes[0]) < 2 || notes[0][1] != cliHostRequest {
		t.Fatalf("without --run the text goes out as given, got %q", notes)
	}
	if records := h.calls("autopilot"); len(records) != 0 {
		t.Fatalf("without --run nothing is recorded, got %q", records)
	}

	code, stderr = h.run("--run", "ACM-9", cliHostRequest)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if records := h.calls("autopilot"); len(records) != 1 || len(records[0]) < 2 || records[0][1] != "ACM-9" {
		t.Errorf("with --run the host wait of ACM-9 is recorded, got %q", records)
	}
}

func TestHostRequestScript_AFailedNotificationRecordsNoHostWait(t *testing.T) {
	// fails when the script records a host wait for a request that never reached the host
	t.Parallel()
	h := newHostScript(t)
	h.exit["agtermctl"] = 1

	code, stderr := h.run("--run", "ACM-9", cliHostRequest)

	if code == 0 {
		t.Fatalf("a notification that did not go out must fail the script, stderr: %s", stderr)
	}
	if records := h.calls("autopilot"); len(records) != 0 {
		t.Errorf("no host wait may be recorded for an unsent request, got %q", records)
	}
}

const peerClient = `import os, socket, sys
os.chdir(sys.argv[2])
client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
client.connect(sys.argv[1])
client.sendall(sys.argv[3].encode())
answer = b""
while True:
    chunk = client.recv(65536)
    if not chunk:
        break
    answer += chunk
sys.stdout.write(answer.decode())
`

type peerCall struct {
	Socket string
	Harness string
	Worktree string
	ClientDir string
	Request socket.Request
}

func callAsPeer(t *testing.T, c peerCall) socket.Response {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("the peer client needs python3: %v", err)
	}
	script := filepath.Join(t.TempDir(), "peer.py")
	if err := os.WriteFile(script, []byte(peerClient), 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(c.Request)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, script, c.Socket, c.ClientDir, string(body))
	if c.Harness != "" {
		program := filepath.Join(t.TempDir(), c.Harness)
		if out, err := exec.Command("cp", "/bin/sh", program).CombinedOutput(); err != nil {
			t.Fatalf("cannot copy the harness helper: %v: %s", err, out)
		}
		cmd = exec.Command(program, "-c", `"$0" "$1" "$2" "$3" "$4"; exit $?`, python, script, c.Socket, c.ClientDir, string(body))
	}
	cmd.Dir = c.Worktree
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the peer client failed: %v", err)
	}
	var answer socket.Response
	if err := json.Unmarshal(out, &answer); err != nil {
		t.Fatalf("cannot read the answer %q: %v", out, err)
	}
	return answer
}

type callerFolders struct {
	mu sync.Mutex
	works bool
	err error
	asked []string
}

func (c *callerFolders) WorksIn(_ context.Context, pid int, dir string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, fmt.Sprintf("%d %s", pid, dir))
	return c.works, c.err
}

func (s *CLISuite) runWorktree() (string, string) {
	runs := filepath.Join(s.workspace, domain.RunsFolder)
	worktree := filepath.Join(runs, "ACM-7", "acme-api")
	s.Require().NoError(os.MkdirAll(worktree, 0o700))
	return runs, worktree
}

func (s *CLISuite) refusesRunWorktreeCallers(req socket.Request) {
	rec := new(recorder)
	runs, worktree := s.runWorktree()
	mux := socket.NewMux()
	mux.Register(req.Verb, socket.OutsideRunFolders(proc.New(), runs, rec.Handle))
	s.start(mux)
	for _, caller := range []struct {
		name string
		harness string
		dir string
	}{
		{name: "a process in the worktree", dir: worktree},
		{name: "a claude session child that left the worktree", harness: "claude", dir: "/"},
		{name: "an opencode session child that left the worktree", harness: "opencode", dir: "/"},
		{name: "an agy session child that left the worktree", harness: "agy", dir: "/"},
	} {
		s.Run(caller.name, func() {
			answer := callAsPeer(s.T(), peerCall{Socket: s.sockPath, Harness: caller.harness, Worktree: worktree, ClientDir: caller.dir, Request: req})

			s.Equal(socket.CodeError, answer.Code, answer.Output)
		})
	}
	s.Empty(rec.reqs, "a refused request never reaches the approval handler")
	answer := callAsPeer(s.T(), peerCall{Socket: s.sockPath, Worktree: s.workspace, ClientDir: s.workspace, Request: req})
	s.Equal(socket.CodeOK, answer.Code, answer.Error)
	s.Len(rec.reqs, 1, "the control room still reaches the approval handler")
}

func (s *CLISuite) TestRunWorktreeProcessCannotAdoptAnApproval() {
	exit := 0
	s.refusesRunWorktreeCallersButAdmitsTheControlRoom(socket.Request{Verb: socket.VerbLocalReviewAdopt, Key: "ACM-7", Repo: "acme-api", File: "binding.json", Body: "result.json", Text: "Owner approved the native review", ExitCode: &exit})
}

func (s *CLISuite) TestRunWorktreeProcessCannotApproveInTheThread() {
	s.refusesRunWorktreeCallersButAdmitsTheControlRoom(socket.Request{Verb: socket.VerbLocalReviewApprove, Key: "ACM-7", Repo: "acme-api", SHA: strings.Repeat("a", 40), ThreadTS: "1700002100.000100"})
}

func (s *CLISuite) TestApprovalVerbsRefuseARequestWithNoPeerProcess() {
	runs, _ := s.runWorktree()
	exit := 0
	for _, req := range []socket.Request{
		{Verb: socket.VerbLocalReviewAdopt, Key: "ACM-7", Repo: "acme-api", File: "binding.json", Body: "result.json", Text: "Owner approved", ExitCode: &exit},
		{Verb: socket.VerbLocalReviewApprove, Key: "ACM-7", Repo: "acme-api", SHA: strings.Repeat("a", 40), ThreadTS: "1700002100.000100"},
	} {
		rec := new(recorder)
		callers := new(callerFolders)

		answer := socket.OutsideRunFolders(callers, runs, rec.Handle)(s.Ctx, req)

		s.Equal(socket.CodeError, answer.Code, "%s with no peer process: %s", req.Verb, answer.Output)
		s.Empty(rec.reqs, req.Verb)
	}
}

func (s *CLISuite) TestApprovalVerbsRefuseACallerWhoseProcessChainCannotBeRead() {
	runs, _ := s.runWorktree()
	rec := new(recorder)
	callers := &callerFolders{err: errors.New("cannot list the processes")}
	mux := socket.NewMux()
	mux.Register(socket.VerbLocalReviewAdopt, socket.OutsideRunFolders(callers, runs, rec.Handle))
	mux.Register(socket.VerbLocalReviewApprove, socket.OutsideRunFolders(callers, runs, rec.Handle))
	s.start(mux)
	for _, args := range [][]string{
		{"local-review-adopt", "ACM-7", "--repo", "acme-api", "--binding", "binding.json", "--result", "result.json", "--exit-code", "0", "--reason", "Owner approved the native review"},
		{"local-review-approve", "ACM-7", "--repo", "acme-api", "--sha", strings.Repeat("a", 40), "--message-ts", "1700002100.000100"},
	} {
		code, _, errOut := s.viaEnv(args...)

		s.Equal(1, code, "%s: %s", args[0], errOut)
	}
	s.Empty(rec.reqs)
}

func (s *CLISuite) TestApprovalVerbGuardAsksAboutTheSocketPeerProcess() {
	runs, _ := s.runWorktree()
	rec := new(recorder)
	callers := new(callerFolders)
	mux := socket.NewMux()
	mux.Register(socket.VerbLocalReviewApprove, socket.OutsideRunFolders(callers, runs, rec.Handle))
	s.start(mux)

	code, _, errOut := s.viaEnv("local-review-approve", "ACM-7", "--repo", "acme-api", "--sha", strings.Repeat("a", 40), "--message-ts", "1700002100.000100")

	s.Require().Equal(0, code, errOut)
	s.Len(rec.reqs, 1)
	s.Equal([]string{fmt.Sprintf("%d %s", os.Getpid(), runs)}, callers.asked)
}
