package tests

import (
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
