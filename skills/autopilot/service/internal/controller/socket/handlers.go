package socket

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

func PingHandler(context.Context, Request) Response {
	return Response{Output: "pong"}
}

type IRunLister interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
}

// IProjectLevels reads the project priorities.
type IProjectLevels interface {
	Project(channel string) (config.ProjectLoad, bool)
}

// NewRunsHandler lists the active runs, one line each: key, phase, project, project priority, the pause of a paused
// run, and the aside of a run set aside.
func NewRunsHandler(runs IRunLister, projects IProjectLevels) HandlerFunc {
	return func(ctx context.Context, _ Request) Response {
		active, err := runs.ListActive(ctx)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot list runs: %v", err)}
		}
		var b strings.Builder
		for _, run := range active {
			load, _ := projects.Project(run.Product)
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s", run.IssueKey, run.Phase, run.Product, load.Priority)
			if run.Pause != domain.PauseNone {
				fmt.Fprintf(&b, "\tpaused (%s)", run.Pause)
			}
			switch {
			case run.Aside.ForOwner():
				fmt.Fprintf(&b, "\taside until the owner replies: %s", run.Aside.Reason)
			case run.Aside.Set():
				fmt.Fprintf(&b, "\taside until %s: %s", run.Aside.Until.UTC().Format(time.RFC3339), run.Aside.Reason)
			}
			b.WriteString("\n")
		}
		return Response{Output: b.String()}
	}
}
