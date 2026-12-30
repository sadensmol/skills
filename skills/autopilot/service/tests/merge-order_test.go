package tests

import (
	"context"
	"fmt"
	"strings"
	"time"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	lowerKey    = domain.IssueKey("ACM-8")
	lowerURL    = "https://github.com/acme/acme-api/pull/5"
	lowerBranch = "acm-8-lower"
	higherKey   = domain.IssueKey("ACM-10")
	higherURL   = "https://github.com/acme/acme-api/pull/9"
	waitLine    = "Merge ACM-8 (" + lowerURL + ") before ACM-9: ACM-9 waits for it."
	mergeLine   = "pr\tmerge\t" + prURL + "\t--merge\t--delete-branch"

	higherBranch = "acm-10-higher"
	thirdKey     = domain.IssueKey("ACM-12")
	thirdURL     = "https://github.com/acme/acme-api/pull/11"
	nextHead     = "low"
	batchMarker  = "\t--body\t[skip ci] batch merge: the build runs after the last merge of the batch"
	windowCard   = `"text":"Merging in 2 minutes, together with any other ready PR of this repo…"`
)

// registerPR gives run key an open registered PR at url whose head branch is branch.
func (s *PRWatchTestSuite) registerPR(key domain.IssueKey, url, branch string) {
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: key, Product: "widgets", ChannelID: statusChannelID, RequestTS: "1700003000." + string(key), ThreadTS: statusThreadTS, Phase: "pr",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPR(s.Ctx, key, prRepo, url, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRWatch(s.Ctx, key, prRepo, domain.PRWatch{State: "open", LastCommentID: prCreated}, s.Clock.Now()))
	number := url[strings.LastIndex(url, "/")+1:]
	s.writeGH("view-"+number+".json", `{"state":"OPEN","headRefName":"`+branch+`","baseRefName":"main","headRefOid":"low","createdAt":"`+prCreated+`","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]}`)
}

func (s *PRWatchTestSuite) newMerger() *usecase.PRMerge {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	return usecase.NewPRMerge(usecase.PRMergeData{
		Registry: s.registry,
		GH:       gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		OwnerID:  statusOwnerID,
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Now:      s.Clock.Now,
	})
}

func (s *PRWatchTestSuite) postTexts() []string {
	var texts []string
	for _, p := range s.slack.Posts() {
		texts = append(texts, p.Text)
	}
	return texts
}

func (s *PRWatchTestSuite) TestMergeOrder_ClickOnAHigherPRWaitsForTheLowerOneAndSaysSoOnce() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	s.Require().NoError(s.newMerger().Merge(s.Ctx, click))
	s.Require().NoError(s.newMerger().Merge(s.Ctx, click))

	s.NotContains(s.ghLog(), "pr\tmerge")
	s.Equal(1, strings.Count(strings.Join(s.postTexts(), "\n"), waitLine))
	updates := s.slack.Updates()
	s.Require().NotEmpty(updates)
	s.Contains(updates[len(updates)-1].Blocks, `"text":"Merging after ACM-8 merges…"`)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(repos[0].MergeWanted)
}

func (s *PRWatchTestSuite) TestMergeOrder_TheWatchMergesTheHigherPROnceTheLowerOneIsGone() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	s.gated("abc")
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))
	s.view("OPEN", `"mergeable":"MERGEABLE","baseRefName":"main","reviews":[],"comments":[],"statusCheckRollup":[]`)
	watch := s.newWatch(ask)

	s.Require().NoError(watch.Tick(s.Ctx))
	s.NotContains(s.ghLog(), mergeLine)
	s.Contains(s.postTexts(), waitLine)

	s.Require().NoError(s.runs.End(s.Ctx, lowerKey, s.Clock.Now()))
	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal(1, strings.Count(s.ghLog(), mergeLine))
}

func (s *PRWatchTestSuite) TestMergeOrder_AStackedPRWaitsForItsParentEvenWithAHigherNumber() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.Require().NoError(s.runs.SetStack(s.Ctx, statusRunKey, prRepo, domain.StackParent{Branch: lowerBranch}, s.Clock.Now()))
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	s.Require().NoError(s.newMerger().Merge(s.Ctx, click))

	s.NotContains(s.ghLog(), "pr\tmerge")
	s.Contains(s.postTexts(), "Merge "+lowerBranch+" before ACM-9: ACM-9 waits for it.")
}

func (s *PRWatchTestSuite) TestMergeOrder_TheMergeOfTheParentMovesTheStackedPRToTheDefaultBranchBeforeItsBranchGoes() {
	ask := s.newAsk()
	s.openPR(ask)
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	s.Require().NoError(s.runs.SetStack(s.Ctx, statusRunKey, prRepo, domain.StackParent{IssueKey: lowerKey, PRURL: lowerURL, Branch: lowerBranch}, s.Clock.Now()))
	s.view("OPEN", `"baseRefName":"`+lowerBranch+`","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.writeGH("view-5.json", `{"state":"MERGED","headRefName":"`+lowerBranch+`","baseRefName":"main","mergeCommit":{"oid":"abc1234def5678"},"reviews":[],"comments":[],"statusCheckRollup":[]}`)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	log := s.ghLog()
	patch := "api\t-X\tPATCH\trepos/acme/acme-api/pulls/7\t-f\tbase=main\n"
	s.Contains(log, patch)
	deleted := strings.Index(log, "DELETE\trepos/acme/acme-api/git/refs/heads/"+lowerBranch)
	s.Require().GreaterOrEqual(deleted, 0)
	s.Less(strings.Index(log, patch), deleted)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.StackParent{}, repos[0].Stack)
}

func (s *PRWatchTestSuite) TestMergeOrder_APRBasedOnAnotherRunsBranchIsRegisteredAsStacked() {
	ask := s.newAsk()
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	s.view("OPEN", `"baseRefName":"`+lowerBranch+`","reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.openPR(ask)

	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.StackParent{IssueKey: lowerKey, PRURL: lowerURL, Branch: lowerBranch}, repos[0].Stack)
	s.Contains(s.lastPost(), "Stacked on ACM-8 ("+lowerURL+"): merge ACM-8 first.")
}

func (s *PRWatchTestSuite) TestStackBase_NamesTheBranchOfTheNewestOpenPROfTheRepo() {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	stack := usecase.NewStack(usecase.StackData{Registry: s.registry, Runs: s.runs, GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second)})

	alone, err := stack.Base(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	s.registerPR(higherKey, higherURL, "acm-10-higher")
	stacked, err := stack.Base(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)

	s.Equal("base: main", alone)
	s.Equal("base: acm-10-higher (ACM-10 "+higherURL+")", stacked)
}

// batchTimer records each batch window that a merge starts and the merge that ends it.
type batchTimer struct {
	waits []time.Duration
	ends  []func()
}

func (t *batchTimer) after(d time.Duration, f func()) {
	t.waits = append(t.waits, d)
	t.ends = append(t.ends, f)
}

// approvalFor asks a document approval for the PR of run key only.
type approvalFor struct {
	key domain.IssueKey
}

func (a approvalFor) Enabled(run domain.Run, _ string) bool { return run.IssueKey == a.key }

func (a approvalFor) Require(context.Context, domain.Run, domain.RunRepo, string) error { return nil }

func (s *PRWatchTestSuite) batchMerger(after func(time.Duration, func()), reviews usecase.IReviewApproval) *usecase.PRMerge {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	return usecase.NewPRMerge(usecase.PRMergeData{
		Registry: s.registry,
		GH:       gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		OwnerID:  statusOwnerID,
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Verdicts: s.verdicts,
		Reviews:  reviews,
		After:    after,
		Now:      s.Clock.Now,
	})
}

func (s *PRWatchTestSuite) gateOf(key domain.IssueKey, sha string, status domain.CheckStatus) {
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: key, Repo: prRepo, SHA: sha, Checks: []domain.CheckResult{{Name: "tests", Status: status}},
	}, s.Clock.Now()))
}

// waitingAbove registers the open PR of run key at url, with a merge wish and a gate PASS at its head.
func (s *PRWatchTestSuite) waitingAbove(key domain.IssueKey, url, branch string) {
	s.registerPR(key, url, branch)
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, key, prRepo, true, s.Clock.Now()))
	s.gateOf(key, nextHead, domain.CheckPass)
}

func (s *PRWatchTestSuite) clickMerge(m *usecase.PRMerge, key domain.IssueKey, url string) {
	s.Require().NoError(m.Merge(s.Ctx, controllerslack.MergeClick{IssueKey: string(key), PRURL: url, ChannelID: statusChannelID}))
}

// tickUntil polls the PRs until the gh log holds line, at most four times.
func (s *PRWatchTestSuite) tickUntil(watch *usecase.PRWatch, line string) {
	for range 4 {
		if strings.Contains(s.ghLog(), line) {
			return
		}
		s.Require().NoError(watch.Tick(s.Ctx))
	}
}

func (s *PRWatchTestSuite) mergedOnGitHub(number, branch string) {
	s.writeGH("view-"+number+".json", `{"state":"MERGED","headRefName":"`+branch+`","baseRefName":"main","mergeCommit":{"oid":"fed8765cba4321"},"reviews":[],"comments":[],"statusCheckRollup":[]}`)
}

func (s *PRWatchTestSuite) mergesOf(url string) []string {
	var lines []string
	for _, line := range strings.Split(s.ghLog(), "\n") {
		if strings.HasPrefix(line, "pr\tmerge\t"+url+"\t") {
			lines = append(lines, line+"\n")
		}
	}
	return lines
}

func mergeCall(url, method, head string, marked bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "pr\tmerge\t%s\t%s\t--delete-branch", url, method)
	if head != "" {
		fmt.Fprintf(&b, "\t--match-head-commit\t%s", head)
	}
	if marked {
		b.WriteString(batchMarker)
	}
	b.WriteString("\n")
	return b.String()
}

func (s *PRWatchTestSuite) TestBatchMerge_AClickMarksTheMergeWhenTheNextPRWaitsAndTheNextMergesWithoutTheMarker() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.waitingAbove(higherKey, higherURL, higherBranch)

	s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)
	s.view("MERGED", mergedView)
	s.tickUntil(s.newWatch(ask), mergeCall(higherURL, "--merge", nextHead, false))

	s.Equal([]string{mergeCall(prURL, "--merge", "", true)}, s.mergesOf(prURL))
	s.Equal([]string{mergeCall(higherURL, "--merge", nextHead, false)}, s.mergesOf(higherURL))
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(repos[0].Merge.BuildSkipped, "the marked merge records its skipped build")
	s.Equal("abc1234def5678", repos[0].Merge.SHA)
}

func (s *PRWatchTestSuite) TestBatchMerge_ThreeWaitingPRsMarkEveryMergeButTheLast() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.gated("abc")
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))
	s.view("OPEN", `"mergeable":"MERGEABLE","baseRefName":"main","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.waitingAbove(higherKey, higherURL, higherBranch)
	s.waitingAbove(thirdKey, thirdURL, "acm-12-third")
	watch := s.newWatch(ask)

	s.tickUntil(watch, mergeCall(prURL, "--merge", "abc", true))
	s.view("MERGED", mergedView)
	s.tickUntil(watch, mergeCall(higherURL, "--merge", nextHead, true))
	s.mergedOnGitHub("9", higherBranch)
	s.tickUntil(watch, mergeCall(thirdURL, "--merge", nextHead, false))

	s.Equal([]string{mergeCall(prURL, "--merge", "abc", true)}, s.mergesOf(prURL))
	s.Equal([]string{mergeCall(higherURL, "--merge", nextHead, true)}, s.mergesOf(higherURL))
	s.Equal([]string{mergeCall(thirdURL, "--merge", nextHead, false)}, s.mergesOf(thirdURL))
}

func (s *PRWatchTestSuite) TestBatchMerge_ANextPRStackedOnThisPRJoinsTheBatch() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.waitingAbove(higherKey, higherURL, higherBranch)
	s.Require().NoError(s.runs.SetStack(s.Ctx, higherKey, prRepo, domain.StackParent{IssueKey: statusRunKey, PRURL: prURL, Branch: prBranch}, s.Clock.Now()))

	s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)

	s.Equal([]string{mergeCall(prURL, "--merge", "", true)}, s.mergesOf(prURL))
}

func (s *PRWatchTestSuite) TestBatchMerge_AFailedMarkedMergeRecordsNoSkippedBuild() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.waitingAbove(higherKey, higherURL, higherBranch)
	s.writeGH("merge-fails", "Pull request acme/acme-api#7 is not mergeable")

	s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)

	s.Equal([]string{mergeCall(prURL, "--merge", "", true)}, s.mergesOf(prURL))
	s.Contains(s.lastPost(), "could not merge "+prURL)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(repos[0].Merge.BuildSkipped)
}

func (s *PRWatchTestSuite) TestBatchMerge_NoMarkerWhenTheNextPRIsNotReady() {
	ask := s.newAsk()
	s.openPR(ask)
	cases := []struct {
		name    string
		method  string
		reviews bool
		unready func(key domain.IssueKey, number int)
	}{
		{name: "no merge wish", unready: func(key domain.IssueKey, _ int) {
			s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, key, prRepo, false, s.Clock.Now()))
		}},
		{name: "gate PASS at another head", unready: func(key domain.IssueKey, _ int) {
			s.Clock.Advance(time.Second)
			s.gateOf(key, "older", domain.CheckPass)
		}},
		{name: "failed gate at its head", unready: func(key domain.IssueKey, _ int) {
			s.Clock.Advance(time.Second)
			s.gateOf(key, nextHead, domain.CheckFail)
		}},
		{name: "pinned head differs", unready: func(key domain.IssueKey, _ int) {
			s.registry.Projects[0].AutoMerge = true
			s.Require().NoError(s.runs.SetAutoMergeWanted(s.Ctx, key, prRepo, "older", s.Clock.Now()))
		}},
		{name: "document approval needed", reviews: true},
		{name: "stacked on another branch", unready: func(key domain.IssueKey, _ int) {
			s.Require().NoError(s.runs.SetStack(s.Ctx, key, prRepo, domain.StackParent{Branch: "acm-4-other"}, s.Clock.Now()))
		}},
		{name: "closed on GitHub", unready: func(_ domain.IssueKey, number int) {
			s.writeGH(fmt.Sprintf("view-%d.json", number), `{"state":"CLOSED","headRefName":"x","baseRefName":"main","headRefOid":"`+nextHead+`","reviews":[],"comments":[],"statusCheckRollup":[]}`)
		}},
		{name: "rebase-only repo", method: "--rebase", unready: func(domain.IssueKey, int) {
			s.writeGH("repo.json", `{"allow_rebase_merge":true}`)
		}},
	}
	for i, c := range cases {
		s.Run(c.name, func() {
			s.registry = testRegistry()
			s.writeGH("repo.json", `{"allow_merge_commit":true}`)
			number := 9 + 2*i
			key := domain.IssueKey(fmt.Sprintf("ACM-%d", 20+i))
			s.waitingAbove(key, fmt.Sprintf("https://github.com/acme/acme-api/pull/%d", number), fmt.Sprintf("acm-%d-next", 20+i))
			s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)
			s.Require().Equal(mergeCall(prURL, "--merge", "", true), s.mergesOf(prURL)[len(s.mergesOf(prURL))-1], "the ready next PR joins the batch")
			if c.unready != nil {
				c.unready(key, number)
			}
			var reviews usecase.IReviewApproval
			if c.reviews {
				reviews = approvalFor{key: key}
			}
			method := "--merge"
			if c.method != "" {
				method = c.method
			}

			s.clickMerge(s.batchMerger(nil, reviews), statusRunKey, prURL)

			merges := s.mergesOf(prURL)
			s.Equal(mergeCall(prURL, method, "", false), merges[len(merges)-1])
			s.Require().NoError(s.runs.End(s.Ctx, key, s.Clock.Now()))
		})
	}
}

// conflictAfterBatch merges the suite's PR in a batch with the PR above it, which then conflicts with main; it
// returns the PR watch after two polls of the conflict and the lines the watch delivered.
func (s *PRWatchTestSuite) conflictAfterBatch() (*usecase.PRWatch, *recordedLines) {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	waker := &recordedLines{}
	s.waker = waker
	s.waitingAbove(higherKey, higherURL, higherBranch)
	s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)
	s.Require().Equal([]string{mergeCall(prURL, "--merge", "", true)}, s.mergesOf(prURL))
	s.view("MERGED", mergedView)
	s.nextHeadIs("CONFLICTING", nextHead)
	watch := s.newWatch(ask)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))
	return watch, waker
}

func (s *PRWatchTestSuite) nextHeadIs(mergeable, head string) {
	s.writeGH("view-9.json", `{"state":"OPEN","headRefName":"`+higherBranch+`","baseRefName":"main","headRefOid":"`+head+`","createdAt":"`+prCreated+`","mergeable":"`+mergeable+`","reviews":[],"comments":[],"statusCheckRollup":[]}`)
}

func (s *PRWatchTestSuite) TestBatchMerge_ANextPRThatConflictsAfterTheBatchMergeGetsTheLightGatePointerAndCarriesTheBuild() {
	watch, waker := s.conflictAfterBatch()

	s.Contains(waker.lines, "ACM-10: PR feedback on "+higherURL+": run the follow-up loop; conflict: the PR conflicts with main, merge origin/main and resolve; a catch-up merge needs only the light merge gate")
	s.Empty(s.mergesOf(higherURL))

	const caughtUp = "caught"
	s.nextHeadIs("MERGEABLE", caughtUp)
	s.gateOf(higherKey, caughtUp, domain.CheckPass)
	s.tickUntil(watch, mergeCall(higherURL, "--merge", caughtUp, false))

	s.Equal([]string{mergeCall(higherURL, "--merge", caughtUp, false)}, s.mergesOf(higherURL))
}

func (s *PRWatchTestSuite) TestBatchMerge_ACaughtUpNextPRDoesNotMergeBeforeTheGatePassesAtItsNewHead() {
	watch, _ := s.conflictAfterBatch()
	const caughtUp = "caught"
	s.nextHeadIs("MERGEABLE", caughtUp)

	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))

	s.Empty(s.mergesOf(higherURL), "the gate PASS of the head before the catch-up does not count")
}

func (s *PRWatchTestSuite) TestBatchWindow_AClickWaitsTwoMinutesAndAHigherClickInsideJoinsTheBatch() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	s.gateOf(higherKey, nextHead, domain.CheckPass)
	timer := &batchTimer{}
	merger := s.batchMerger(timer.after, nil)

	s.clickMerge(merger, statusRunKey, prURL)

	s.Empty(s.mergesOf(prURL))
	s.Equal([]time.Duration{2 * time.Minute}, timer.waits)
	updates := s.slack.Updates()
	s.Require().NotEmpty(updates)
	s.Contains(updates[len(updates)-1].Blocks, windowCard)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(repos[0].MergeWanted)

	s.clickMerge(merger, higherKey, higherURL)
	s.Require().Len(timer.ends, 1)
	timer.ends[0]()

	s.Equal([]string{mergeCall(prURL, "--merge", "abc", true)}, s.mergesOf(prURL))
	s.Empty(s.mergesOf(higherURL), "the higher PR waits for the lower one")
	s.Len(timer.waits, 1)
}

func (s *PRWatchTestSuite) TestBatchWindow_AWindowThatEndsAloneMergesOnceWithoutTheMarker() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	timer := &batchTimer{}

	s.clickMerge(s.batchMerger(timer.after, nil), statusRunKey, prURL)
	s.Empty(s.mergesOf(prURL))
	s.Require().Len(timer.ends, 1)
	timer.ends[0]()

	s.Equal([]string{mergeCall(prURL, "--merge", "abc", false)}, s.mergesOf(prURL))
	s.Len(timer.waits, 1, "a PR waits at most one window")
}

// windowOpen clicks Merge on the suite's PR while an unwished PR is open above it; it returns the window timer.
func (s *PRWatchTestSuite) windowOpen() *batchTimer {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	timer := &batchTimer{}
	s.clickMerge(s.batchMerger(timer.after, nil), statusRunKey, prURL)
	s.Require().Len(timer.ends, 1, "the click starts one batch window")
	return timer
}

func (s *PRWatchTestSuite) TestBatchWindow_EndsWithoutAMergeWhenTheRunEndedMeanwhile() {
	timer := s.windowOpen()
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))

	timer.ends[0]()

	s.Empty(s.mergesOf(prURL))
}

func (s *PRWatchTestSuite) TestBatchWindow_EndsWithoutAMergeWhenTheWishWasDroppedMeanwhile() {
	timer := s.windowOpen()
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, false, s.Clock.Now()))

	timer.ends[0]()

	s.Empty(s.mergesOf(prURL))
}

// fails when the batch window drops the exact head that a merge request authorized (security finding S1).
func (s *PRWatchTestSuite) TestBatchWindow_ARequestedMergeKeepsItsAuthorizedHeadAcrossTheWindow() {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	s.gated("abc")
	timer := &batchTimer{}
	s.Require().NoError(s.batchMerger(timer.after, nil).Request(s.Ctx, statusRunKey, prRepo, "abc"))
	s.Require().Len(timer.ends, 1, "the request starts one batch window")
	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)

	timer.ends[0]()

	for _, line := range s.mergesOf(prURL) {
		s.Contains(line, "\t--match-head-commit\tabc", "a merge after the window stays pinned to the authorized head")
	}
}

// fails when the end of a batch window merges a head that was pushed during the window without a gate (security
// finding S2).
func (s *PRWatchTestSuite) TestBatchWindow_AHeadPushedDuringTheWindowIsNotMergedUngated() {
	timer := s.windowOpen()
	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)

	timer.ends[0]()

	for _, line := range s.mergesOf(prURL) {
		s.Contains(line, "\t--match-head-commit\tabc", "only the clicked head may merge after the window")
	}
}

// fails when a merge skips its build for a next PR that the PR watch cannot merge on its next poll (security
// finding S3).
func (s *PRWatchTestSuite) TestBatchMerge_NoMarkerWhenTheNextPRCannotMergeOnItsNextPoll() {
	s.openPR(s.newAsk())
	cases := []struct {
		name  string
		extra string
		phase domain.Phase
	}{
		{name: "conflicts with main", extra: `"mergeable":"CONFLICTING","reviews":[],"comments":[],"statusCheckRollup":[]`},
		{name: "a failed check", extra: `"mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[{"conclusion":"FAILURE","completedAt":"` + laterThanOpen + `"}]`},
		{name: "new review feedback", extra: `"mergeable":"MERGEABLE","reviews":[{"state":"COMMENTED","submittedAt":"` + laterThanOpen + `"}],"comments":[],"statusCheckRollup":[]`},
		{name: "its run reworks", extra: `"mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`, phase: "implementing"},
	}
	for i, c := range cases {
		s.Run(c.name, func() {
			s.writeGH("repo.json", `{"allow_merge_commit":true}`)
			number := 9 + 2*i
			key := domain.IssueKey(fmt.Sprintf("ACM-%d", 40+i))
			branch := fmt.Sprintf("acm-%d-next", 40+i)
			s.waitingAbove(key, fmt.Sprintf("https://github.com/acme/acme-api/pull/%d", number), branch)
			s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)
			merges := s.mergesOf(prURL)
			s.Require().Equal(mergeCall(prURL, "--merge", "", true), merges[len(merges)-1], "the ready next PR joins the batch")
			s.writeGH(fmt.Sprintf("view-%d.json", number), `{"state":"OPEN","headRefName":"`+branch+`","baseRefName":"main","headRefOid":"`+nextHead+`","createdAt":"`+prCreated+`",`+c.extra+`}`)
			if c.phase != "" {
				s.Require().NoError(s.runs.SetPhase(s.Ctx, key, c.phase, s.Clock.Now()))
			}

			s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)

			merges = s.mergesOf(prURL)
			s.Equal(mergeCall(prURL, "--merge", "", false), merges[len(merges)-1])
			s.Require().NoError(s.runs.End(s.Ctx, key, s.Clock.Now()))
		})
	}
}

// fails when a PR with no other open PR in its repo waits a batch window before its merge.
func (s *PRWatchTestSuite) TestBatchWindow_AClickWithNoPRAboveMergesAtOnceWithoutAWindow() {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	timer := &batchTimer{}

	s.clickMerge(s.batchMerger(timer.after, nil), statusRunKey, prURL)

	s.Equal([]string{mergeCall(prURL, "--merge", "", false)}, s.mergesOf(prURL))
	s.Empty(timer.waits)
}

// fails when an auto merge skips the batch window or loses the head commit it may merge.
func (s *PRWatchTestSuite) TestBatchWindow_AnAutoMergeWaitsTheWindowAndStaysPinnedToItsHead() {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	s.registry.Projects[0].AutoMerge = true
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	repo := repos[0]
	repo.MergeWantedSHA = "abc"
	timer := &batchTimer{}

	s.Require().NoError(s.batchMerger(timer.after, nil).MergeRepo(s.Ctx, run, repo))
	s.Empty(s.mergesOf(prURL))
	s.Require().Len(timer.ends, 1)
	stored, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal("abc", stored[0].MergeWantedSHA)
	timer.ends[0]()

	s.Equal([]string{mergeCall(prURL, "--merge", "abc", false)}, s.mergesOf(prURL))
}

// fails when a read error on the PR above marks the merge, or stops it, instead of a merge that builds.
func (s *PRWatchTestSuite) TestBatchMerge_AnUnreadableNextPRMergesWithoutTheMarker() {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.waitingAbove(higherKey, higherURL, higherBranch)
	s.writeGH("view-fails", "")

	s.clickMerge(s.batchMerger(nil, nil), statusRunKey, prURL)

	s.Equal([]string{mergeCall(prURL, "--merge", "", false)}, s.mergesOf(prURL))
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(repos[0].Merge.BuildSkipped)
}

func (s *PRWatchTestSuite) TestBatchWindow_AFailedPinnedMergeAtAMovedHeadIsNotRetriedAtTheNewHead() {
	timer := s.windowOpen()
	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.gated("def")
	s.writeGH("merge-fails", "Head branch was modified")

	timer.ends[0]()
	s.Require().Equal([]string{mergeCall(prURL, "--merge", "abc", false)}, s.mergesOf(prURL))
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(repos[0].MergeWanted, "a refused merge at a moved head needs a new click")

	s.Require().NoError(s.runs.End(s.Ctx, higherKey, s.Clock.Now()))
	s.Require().NoError(s.newWatch(s.newAsk()).Tick(s.Ctx))
	for _, line := range s.mergesOf(prURL) {
		s.NotContains(line, "\t--match-head-commit\tdef", "the PR watch must not merge a head the owner never authorized")
	}
}

func (s *PRWatchTestSuite) TestBatchWindow_AWindowPinSurvivesARestartAndThePRWatchMergesItsHead() {
	s.windowOpen()
	s.view("OPEN", `"mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.gated("abc")
	s.Require().NoError(s.runs.End(s.Ctx, higherKey, s.Clock.Now()))

	s.Require().NoError(s.newWatch(s.newAsk()).Tick(s.Ctx))

	s.Equal([]string{mergeCall(prURL, "--merge", "abc", false)}, s.mergesOf(prURL))
}

func (s *PRWatchTestSuite) TestBatchWindow_AfterARestartAMovedHeadDropsTheWindowWishAndAsksForANewClick() {
	s.windowOpen()
	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.gated("def")
	s.Require().NoError(s.runs.End(s.Ctx, higherKey, s.Clock.Now()))

	s.Require().NoError(s.newWatch(s.newAsk()).Tick(s.Ctx))

	s.Empty(s.mergesOf(prURL), "a restart lost the timer, not the pin")
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(repos[0].MergeWanted)
	s.Contains(s.lastPost(), "its head changed after the merge was authorized")
}

func (s *PRWatchTestSuite) TestBatchWindow_TheWindowEndChecksTheGateAtThePinnedHeadBeforeItMerges() {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	timer := &batchTimer{}
	var checked []string
	refuse := false
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	merger := usecase.NewPRMerge(usecase.PRMergeData{
		Registry: s.registry, GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second), OwnerID: statusOwnerID,
		Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Verdicts: s.verdicts, After: timer.after, Now: s.Clock.Now,
		FixtureCheck: func(_ context.Context, _ domain.IssueKey, _, sha string) error {
			checked = append(checked, sha)
			if refuse {
				return fmt.Errorf("publication needs actual gate PASS at current HEAD")
			}
			return nil
		},
	})
	s.clickMerge(merger, statusRunKey, prURL)
	s.Require().Len(timer.ends, 1)
	refuse = true

	timer.ends[0]()

	s.Equal([]string{"abc", "abc"}, checked, "the window end checks the gate again, at the pinned head")
	s.Empty(s.mergesOf(prURL), "a head whose gate no longer passes never merges after the window")
}

func (s *PRWatchTestSuite) TestBatchWindow_AnUnreadableHeadAtTheClickMergesAtOnceWithoutAnUnpinnedWindow() {
	s.openPR(s.newAsk())
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(higherKey, higherURL, higherBranch)
	s.writeGH("view-fails", "")
	timer := &batchTimer{}

	s.clickMerge(s.batchMerger(timer.after, nil), statusRunKey, prURL)

	s.Empty(timer.waits, "a window needs a known head to pin")
	s.Equal([]string{mergeCall(prURL, "--merge", "", false)}, s.mergesOf(prURL))
}

func (s *PRWatchTestSuite) TestBatchWindow_AnOldWindowDoesNotMergeForAHeadANewerClickPinned() {
	timer := s.windowOpen()
	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.Require().NoError(s.runs.SetOwnerMergeWanted(s.Ctx, statusRunKey, prRepo, "def", s.Clock.Now()))

	timer.ends[0]()

	s.Empty(s.mergesOf(prURL), "the window of the abc click must not merge for the def pin")
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(repos[0].MergeWanted, "the newer pin keeps its own wish")
}

// fails when a merge request held for a lower PR loses its authorized head, so the PR watch merges a newer head.
func (s *PRWatchTestSuite) TestMergeOrder_AHeldRequestDoesNotMergeAHeadPushedWhileItWaits() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	s.gated("abc")
	s.Require().NoError(s.batchMerger(nil, nil).Request(s.Ctx, statusRunKey, prRepo, "abc"))
	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","baseRefName":"main","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.gated("def")
	s.Require().NoError(s.runs.End(s.Ctx, lowerKey, s.Clock.Now()))

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Empty(s.mergesOf(prURL), "only the authorized head abc may merge")
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(repos[0].MergeWanted, "a moved head needs a new click")
	s.Contains(s.lastPost(), "its head changed after the merge was authorized")
}

func (s *PRWatchTestSuite) TestMergeOrder_AHeldRequestMergesItsAuthorizedHeadOnceTheLowerPRIsGone() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.registerPR(lowerKey, lowerURL, lowerBranch)
	s.gated("abc")
	s.Require().NoError(s.batchMerger(nil, nil).Request(s.Ctx, statusRunKey, prRepo, "abc"))
	s.Require().Empty(s.mergesOf(prURL), "the request waits for the lower PR")
	s.view("OPEN", `"mergeable":"MERGEABLE","baseRefName":"main","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.Require().NoError(s.runs.End(s.Ctx, lowerKey, s.Clock.Now()))

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Equal([]string{mergeCall(prURL, "--merge", "abc", false)}, s.mergesOf(prURL))
}

// fails when a clicked higher PR, pinned by the production gate check, loses its wish at the catch-up merge that the
// light merge gate passed, so the lower batch merge never gets its build.
func (s *PRWatchTestSuite) TestBatchMerge_AClickedHigherPRMergesAtItsLightGatedCatchUpHeadWithTheBuild() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.waker = &recordedLines{}
	s.registerPR(higherKey, higherURL, higherBranch)
	s.gated("abc")
	s.gateOf(higherKey, nextHead, domain.CheckPass)
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	merger := usecase.NewPRMerge(usecase.PRMergeData{
		Registry: s.registry, GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second), OwnerID: statusOwnerID,
		Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
		FixtureCheck: func(ctx context.Context, key domain.IssueKey, repo, sha string) error {
			verdict, err := s.verdicts.FindBySHA(ctx, key, repo, sha)
			if err != nil || !verdict.Passed() {
				return fmt.Errorf("publication needs actual gate PASS at %s", sha)
			}
			return nil
		},
	})
	s.clickMerge(merger, higherKey, higherURL)
	s.Require().Empty(s.mergesOf(higherURL), "the higher PR waits for the lower one")
	s.clickMerge(merger, statusRunKey, prURL)
	s.Require().Equal([]string{mergeCall(prURL, "--merge", "abc", true)}, s.mergesOf(prURL), "the lower merge skips its build for the batch")
	s.view("MERGED", mergedView)
	s.nextHeadIs("CONFLICTING", nextHead)
	watch := s.newWatch(ask)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().Empty(s.mergesOf(higherURL))

	const caughtUp = "caught"
	s.nextHeadIs("MERGEABLE", caughtUp)
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: higherKey, Repo: prRepo, SHA: caughtUp, MergeParent: nextHead,
		Checks: []domain.CheckResult{{Name: "merge-gate", Status: domain.CheckPass}, {Name: "tests", Status: domain.CheckPass}},
	}, s.Clock.Now()))
	s.tickUntil(watch, mergeCall(higherURL, "--merge", caughtUp, false))

	s.Equal([]string{mergeCall(higherURL, "--merge", caughtUp, false)}, s.mergesOf(higherURL), "the caught-up head merges and carries the build")
}

// fails when a clicked wish follows a new head that is no light-gated catch-up of the pinned head.
func (s *PRWatchTestSuite) TestBatchMerge_AClickedHigherPRDropsItsWishAtAPushedHeadThatIsNoCatchUp() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true}`)
	s.waker = &recordedLines{}
	s.registerPR(higherKey, higherURL, higherBranch)
	s.gated("abc")
	s.gateOf(higherKey, nextHead, domain.CheckPass)
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	merger := usecase.NewPRMerge(usecase.PRMergeData{
		Registry: s.registry, GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second), OwnerID: statusOwnerID,
		Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Verdicts: s.verdicts, Now: s.Clock.Now,
		FixtureCheck: func(ctx context.Context, key domain.IssueKey, repo, sha string) error {
			verdict, err := s.verdicts.FindBySHA(ctx, key, repo, sha)
			if err != nil || !verdict.Passed() {
				return fmt.Errorf("publication needs actual gate PASS at %s", sha)
			}
			return nil
		},
	})
	s.clickMerge(merger, higherKey, higherURL)
	s.clickMerge(merger, statusRunKey, prURL)
	s.Require().Len(s.mergesOf(prURL), 1)
	s.view("MERGED", mergedView)
	s.nextHeadIs("CONFLICTING", nextHead)
	watch := s.newWatch(ask)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))

	const pushed = "pushed"
	s.nextHeadIs("MERGEABLE", pushed)
	s.gateOf(higherKey, pushed, domain.CheckPass)
	for range 4 {
		s.Require().NoError(watch.Tick(s.Ctx))
	}

	s.Empty(s.mergesOf(higherURL), "a full-gated push is no catch-up of the clicked head")
	repos, err := s.runs.Repos(s.Ctx, higherKey)
	s.Require().NoError(err)
	s.False(repos[0].MergeWanted, "the owner must click again")
}
