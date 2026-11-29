package usecase

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rs/zerolog/log"
)

const attachmentsFolder = "attachments"

// maxNameRunes keeps a name of 4-byte runes under the 255-byte limit of a file name.
const maxNameRunes = 60

var (
	markdownLinkPattern = regexp.MustCompile(`\[([^\]]*)\]\(<?([^\s<>]+?)>?\)`)
	unsafeNamePattern   = regexp.MustCompile(`[^\p{L}\p{M}\p{N}._-]+`)
)

// downloadAttachments saves the Linear files that the description links into dir and returns one
// issue-file line per file: the local path, or why it is missing.
func (s *RunStarter) downloadAttachments(ctx context.Context, dir, description string) []string {
	var lines []string
	seen := map[string]bool{}
	for _, found := range markdownLinkPattern.FindAllStringSubmatch(description, -1) {
		label, link := found[1], found[2]
		if seen[link] || !s.d.Linear.IsAsset(link) {
			continue
		}
		seen[link] = true
		file := filepath.Join(dir, fmt.Sprintf("%d-%s", len(seen), attachmentName(label, link)))
		if err := s.saveAttachment(ctx, file, link); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot download attachment %s", link)
			lines = append(lines, fmt.Sprintf("%s: not downloaded (%s)", link, err))
			continue
		}
		lines = append(lines, file)
	}
	return lines
}

func (s *RunStarter) saveAttachment(ctx context.Context, file, link string) error {
	content, err := s.d.Linear.Download(ctx, link)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("cannot make the attachments folder: %w", err)
	}
	if err := os.WriteFile(file, content, 0o644); err != nil {
		return fmt.Errorf("cannot write %s: %w", file, err)
	}
	return nil
}

// attachmentName is a safe file name from the link text, or from the link when the text has none.
func attachmentName(label, link string) string {
	name := unsafeNamePattern.ReplaceAllString(strings.TrimSpace(label), "-")
	if runes := []rune(name); len(runes) > maxNameRunes {
		name = string(runes[len(runes)-maxNameRunes:])
	}
	name = strings.Trim(name, "-.")
	if name == "" {
		name = unsafeNamePattern.ReplaceAllString(path.Base(link), "-")
	}
	if name == "" || name == "." {
		name = "file"
	}
	return name
}
