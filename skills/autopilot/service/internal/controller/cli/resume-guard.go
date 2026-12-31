package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
)

// ownerVerbs are the verbs only the owner runs, from the control room; a run's own agents work in a run worktree.
var ownerVerbs = []string{socket.VerbRequestTestRetry, socket.VerbMerge, socket.VerbLocalReviewAdopt, socket.VerbLocalReviewApprove, socket.VerbLocalReviewStop, socket.VerbLocalReview, socket.VerbLocalReviewStatus, socket.VerbManualPolicyRefresh, socket.VerbPostDeploy, socket.VerbPostDeployDone, socket.VerbPRReview, socket.VerbPRReviewStatus, socket.VerbResume, socket.VerbCancel, socket.VerbFix, socket.VerbTestAnswer, socket.VerbTestBug,
	socket.VerbCardsReconcile, socket.VerbBugCorrect, socket.VerbRequestAnswer, socket.VerbRequestTest, socket.VerbRequestIssue, socket.VerbRequestIssues, socket.VerbRequestReopen, socket.VerbChannelHistory, socket.VerbStart, socket.VerbPriority, socket.VerbRelate, socket.VerbIssueNew, socket.VerbProjectPriority, socket.VerbRestart, socket.VerbTell, socket.VerbHostWait, socket.VerbAside, socket.VerbAsideEnd, socket.VerbPRTest, socket.VerbTestStop, socket.VerbWhatsAppGroup}

func IsOwnerVerb(name string) bool {
	return slices.Contains(ownerVerbs, name)
}

// refuseInRunWorktree stops an owner verb in the worktree of a run. It is a guard against a mistake, not against a
// caller outside the worktree; the service also bounds the resumes of one run.
func refuseInRunWorktree(env Env, verb string) error {
	cwd, err := env.Getwd()
	if err != nil {
		return fmt.Errorf("cannot read the working folder: %w", err)
	}
	for _, part := range strings.Split(filepath.ToSlash(cwd), "/") {
		if part == domain.RunsFolder {
			return fmt.Errorf("refused in a run worktree (%s): only the owner runs %s, from the control room", domain.RunsFolder, verb)
		}
	}
	return nil
}

// refuseOtherRunSwitch lets a run worktree switch the harness of its own run only: the key must be the folder that
// follows the runs folder in the working folder. Outside a run worktree it refuses nothing.
func refuseOtherRunSwitch(env Env, key string) error {
	cwd, err := env.Getwd()
	if err != nil {
		return fmt.Errorf("cannot read the working folder: %w", err)
	}
	parts := strings.Split(filepath.ToSlash(cwd), "/")
	i := slices.Index(parts, domain.RunsFolder)
	if i < 0 {
		return nil
	}
	if i+1 >= len(parts) || parts[i+1] == "" || parts[i+1] != key {
		return fmt.Errorf("refused in a run worktree (%s): a run switches only its own harness, not %s", domain.RunsFolder, key)
	}
	return nil
}
