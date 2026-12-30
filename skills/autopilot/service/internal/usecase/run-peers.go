package usecase

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

// announce tells every other active run with a run base that the run started, and gives the run the list of them in
// scheduling order. A failed inbox write is skipped: the start never fails for it.
func (s *RunStarter) announce(ctx context.Context, key domain.IssueKey) {
	run, err := s.d.Runs.FindByKey(ctx, key)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot announce run %s to the other active runs", key)
		return
	}
	active, err := s.d.Runs.ListActive(ctx)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot announce run %s to the other active runs", key)
		return
	}
	others := slices.DeleteFunc(active, func(other domain.Run) bool {
		return other.WorktreeBase == "" || strings.EqualFold(string(other.IssueKey), string(key))
	})
	if len(others) == 0 {
		return
	}
	slices.SortStableFunc(others, runOrder(others, s.d.Projects))
	title := runTitle(run)
	named := string(run.IssueKey)
	if title != "" {
		named = fmt.Sprintf("%s: %s", run.IssueKey, title)
	}
	started := fmt.Sprintf("autopilot run started %s; session %q; project %s", named, runSessionName(run.IssueKey, title), run.Product)
	listed := make([]string, 0, len(others))
	told := 0
	for _, other := range others {
		otherTitle := runTitle(other)
		otherNamed := string(other.IssueKey)
		if otherTitle != "" {
			otherNamed = fmt.Sprintf("%s %q", other.IssueKey, otherTitle)
		}
		listed = append(listed, fmt.Sprintf("%s (session %q, project %s, phase %s)",
			otherNamed, runSessionName(other.IssueKey, otherTitle), other.Product, other.Phase))
		if err := s.d.Inbox.Put(other, started); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot announce run %s to run %s", key, other.IssueKey)
			continue
		}
		told++
	}
	if err := s.d.Inbox.Put(run, fmt.Sprintf("autopilot active runs for %s: %s", key, strings.Join(listed, "; "))); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot give run %s the list of the other active runs", key)
	}
	log.Info().Ctx(ctx).Msgf("announced run %s to %d of %d other active runs", key, told, len(others))
}

// runTitle reads the issue title from the heading of the run's issue file; only the first line is read, as the rest
// is issue data. A missing or unreadable file gives an empty title. The title is tracker text that goes into the inbox
// lines of other runs, so it loses every line break, control character and field separator, and it is shortened.
func runTitle(run domain.Run) string {
	f, err := os.Open(filepath.Join(run.WorktreeBase, runFolder, issueFile))
	if err != nil {
		return ""
	}
	defer f.Close() //nolint:errcheck // a read-only file
	heading, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	title, found := strings.CutPrefix(strings.TrimSpace(heading), fmt.Sprintf("# %s:", run.IssueKey))
	if !found {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == ';' {
			return ' '
		}
		return r
	}, title)
	return shortTitle(strings.Join(strings.Fields(clean), " "))
}

func runSessionName(key domain.IssueKey, title string) string {
	if title == "" {
		return fmt.Sprintf("auto %s", key)
	}
	return fmt.Sprintf("auto %s · %s", key, shortTitle(title))
}
