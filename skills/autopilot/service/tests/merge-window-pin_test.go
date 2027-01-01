package tests

// The tests of this file use the persisted head pin of the merge wish (Run.SetOwnerMergeWanted), which the contract
// stubs of the red base lack: they stay out of the red-proof files, so the red base compiles.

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
