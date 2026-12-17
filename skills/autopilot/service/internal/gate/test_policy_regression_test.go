package gate

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
)

func TestManualCriteriaOnly_RejectsPerTestManifestEntries(t *testing.T) {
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

	assert.True(t, manualCriteriaOnly(manualCriteria, engine.QATests{}))
	assert.False(t, manualCriteriaOnly(manualCriteria, engine.QATests{
		Tests: []engine.QATest{{File: "pkg/a_test.go", Name: "TestAdd"}},
	}))
	assert.False(t, manualCriteriaOnly(manualCriteria, engine.QATests{
		SupplementaryTests: []engine.QATest{{File: "pkg/a_test.go", Name: "TestOld"}},
	}))
}

func TestDroppedFromProof_PreservesOwnedTestOnReProof(t *testing.T) {
	previous := domain.RedBase{
		CriteriaTests: []domain.CriterionTest{
			{
				ID:          "T1",
				JUnitName:   "acme.calc.TestAdd",
				File:        "tests/calc_test.stub",
				OwnedTest:   "TestAdd",
				CriterionID: "AC1",
			},
		},
	}

	assert.Empty(t, droppedFromProof(previous, nil, previous.CriteriaTests))
	assert.NotEmpty(t, droppedFromProof(previous, nil, []domain.CriterionTest{
		{
			ID:          "T1",
			JUnitName:   "acme.calc.TestAdd",
			File:        "tests/calc_test.stub",
			OwnedTest:   "TestRenamed",
			CriterionID: "AC1",
		},
	}))
}

func TestFilterCriticalFiles_PrefixBoundaryDoesNotMatchSibling(t *testing.T) {
	files := []string{
		"internal/gate/red.go",
		"internal/gate",
		"internal/gateway/handler.go",
		"./internal/engine/qa.go",
	}

	got := filterCriticalFiles(files, []string{"internal/gate"})
	assert.Equal(t, []string{"internal/gate/red.go", "internal/gate"}, got)
	assert.Equal(t, files, filterCriticalFiles(files, []string{"*"}))
}
