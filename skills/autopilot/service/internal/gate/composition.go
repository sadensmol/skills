package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type mergedBaseData struct {
	checkout string
	merged string
	previous string
	sha string
	files []string
	overrides map[string]string
	out string
}

func (g *Gate) mergedBase(ctx context.Context, d mergedBaseData) (string, error) {
	if _, err := git(ctx, d.checkout, "merge-base", "--is-ancestor", "--end-of-options", d.previous, d.merged); err == nil {
		return d.merged, nil
	}
	common, err := git(ctx, d.checkout, "merge-base", "--all", d.previous, d.merged)
	if err != nil {
		return "", fmt.Errorf("cannot find the baseline composition ancestor: %w", err)
	}
	if len(strings.Fields(common)) != 1 {
		return "", fmt.Errorf("%w: baseline composition needs one common ancestor", ErrRefused)
	}
	trees, err := newScratch(d.checkout)
	if err != nil {
		return "", err
	}
	defer trees.remove(ctx)
	dir, err := trees.add(ctx, "composition", d.merged)
	if err != nil {
		return "", err
	}
	_, mergeErr := git(ctx, dir, "-c", "user.name=autopilot", "-c", "user.email=autopilot@localhost", "-c", "rerere.enabled=false", "merge", "--no-commit", "--no-ff", d.previous)
	var exit *exec.ExitError
	if mergeErr != nil && (!errors.As(mergeErr, &exit) || exit.ExitCode() != 1) {
		return "", fmt.Errorf("cannot compose the red baseline: %w", mergeErr)
	}
	unmerged, err := gitRaw(ctx, dir, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return "", fmt.Errorf("cannot inspect baseline conflicts: %w", err)
	}
	if mergeErr != nil && unmerged == "" {
		return "", fmt.Errorf("cannot compose the red baseline: %w", mergeErr)
	}
	contract := d.previous
	if builtRedBase(ctx, d.checkout, d.previous) {
		if contract, err = git(ctx, d.checkout, "rev-parse", "--verify", "--end-of-options", fmt.Sprintf("%s^2", d.previous)); err != nil {
			return "", fmt.Errorf("cannot read the original neutral contract: %w", err)
		}
	}
	adaptation, unusable, err := contractAdaptation(ctx, d.checkout, d.merged, contract)
	if err != nil {
		return "", err
	}
	for _, file := range splitZ(unmerged) {
		if adaptation != "" {
			if _, err := git(ctx, dir, "checkout", "--no-overlay", adaptation, "--", file); err != nil {
				return "", fmt.Errorf("cannot take %s from the neutral contract adaptation %s: %w", file, adaptation, err)
			}
			continue
		}
		body, err := composeFile(ctx, compositionFileData{checkout: d.checkout, common: common, previous: d.previous, merged: d.merged, file: file})
		if err != nil {
			if errors.Is(err, ErrRefused) {
				return "", fmt.Errorf("%w; %s", err, adaptationHint(d.merged, contract, unusable))
			}
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			return "", fmt.Errorf("cannot write composed file %s: %w", file, err)
		}
		if _, err := git(ctx, dir, "add", "--", file); err != nil {
			return "", fmt.Errorf("cannot stage composed file %s: %w", file, err)
		}
	}
	tree, err := git(ctx, dir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("cannot bind the composed tree: %w", err)
	}
	// the composed base is validated with QA's red-proof files of sha applied, as the red run builds it: an existing
	// test file that only QA's version fixes does not refuse the base
	validated := tree
	if len(d.files) > 0 {
		args := append([]string{"checkout", "--quiet", d.sha, "--"}, d.files...)
		if _, err := git(ctx, dir, args...); err != nil {
			return "", fmt.Errorf("cannot apply QA's test files to the composed tree: %w", err)
		}
		if validated, err = git(ctx, dir, "write-tree"); err != nil {
			return "", fmt.Errorf("cannot bind the composed tree with QA's test files: %w", err)
		}
	}
	dirs, err := testDirs(dir, filepath.Join(d.out, "composition"), d.overrides, d.files)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dirs.Out, 0o755); err != nil {
		return "", fmt.Errorf("cannot create baseline validation logs: %w", err)
	}
	detected, err := g.d.Detect(dirs.Repo, d.overrides)
	if err != nil {
		return "", fmt.Errorf("cannot detect the baseline compiler: %w", err)
	}
	if err := detected.Profile.Validate(ctx, dirs); err != nil {
		return "", fmt.Errorf("%w: baseline composition validation: %w", ErrRefused, err)
	}
	if _, err := git(ctx, dir, "diff", "--exit-code", "--"); err != nil {
		return "", fmt.Errorf("%w: baseline compiler changed tracked source: %w", ErrRefused, err)
	}
	again, err := git(ctx, dir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("cannot recheck the composed tree: %w", err)
	}
	if again != validated {
		return "", fmt.Errorf("%w: baseline compiler changed the candidate index", ErrRefused)
	}
	others, err := gitRaw(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", fmt.Errorf("cannot recheck untracked candidate files: %w", err)
	}
	if others != "" {
		return "", fmt.Errorf("%w: baseline compiler created untracked candidate files", ErrRefused)
	}
	commit, err := git(ctx, d.checkout, "-c", "user.name=autopilot", "-c", "user.email=autopilot@localhost", "commit-tree", tree, "-p", d.merged, "-p", contract,
		"-m", fmt.Sprintf("%s %s with the contract of %s", redBaseSubject, d.merged, contract))
	if err != nil {
		return "", fmt.Errorf("cannot write the validated red baseline: %w", err)
	}
	return commit, nil
}

const contractAdaptationRef = "refs/autopilot/contract-adaptation/"

// contractAdaptation is the commit that refs/autopilot/contract-adaptation/<contract> names when its parents are
// exactly merged and contract: the run's own resolution of the conflicted files of merged plus the neutral contract.
// The red base takes only the conflicted files from it. unusable says why an existing ref does not apply.
func contractAdaptation(ctx context.Context, checkout, merged, contract string) (commit, unusable string, err error) {
	ref := contractAdaptationRef + contract
	if _, err := git(ctx, checkout, "rev-parse", "--verify", "--quiet", "--end-of-options", ref); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", "", nil
		}
		return "", "", fmt.Errorf("cannot read %s: %w", ref, err)
	}
	parents, err := git(ctx, checkout, "rev-list", "--no-walk", "--parents", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("cannot read the neutral contract adaptation %s: %w", ref, err)
	}
	fields := strings.Fields(parents)
	if len(fields) != 3 || fields[1] != merged || fields[2] != contract {
		return "", fmt.Sprintf("%s names %s with parents %s, not %s %s", ref, fields[0], strings.Join(fields[1:], " "), merged, contract), nil
	}
	return fields[0], "", nil
}

func adaptationHint(merged, contract, unusable string) string {
	hint := fmt.Sprintf("commit the resolution of the conflicted files with parents %s %s and point %s%s at it", merged, contract, contractAdaptationRef, contract)
	if unusable != "" {
		hint = unusable + "; " + hint
	}
	return hint
}

type compositionFileData struct {
	checkout string
	common string
	previous string
	merged string
	file string
}

type compositionEdit struct {
	start int
	end int
	lines []string
}

var compositionHunk = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

func composeFile(ctx context.Context, d compositionFileData) (string, error) {
	var bodies []string
	for _, rev := range []string{d.common, d.previous, d.merged} {
		entry, err := git(ctx, d.checkout, "ls-tree", rev, "--", d.file)
		if err != nil {
			return "", fmt.Errorf("cannot inspect baseline file %s: %w", d.file, err)
		}
		if !strings.HasPrefix(entry, "100644 blob ") {
			return "", fmt.Errorf("%w: baseline composition needs an existing regular text file on all parents: %s", ErrRefused, d.file)
		}
		body, err := gitRaw(ctx, d.checkout, "show", fmt.Sprintf("%s:%s", rev, d.file))
		if err != nil {
			return "", fmt.Errorf("cannot read baseline file %s: %w", d.file, err)
		}
		if strings.ContainsRune(body, '\x00') {
			return "", fmt.Errorf("%w: cannot compose binary baseline file %s", ErrRefused, d.file)
		}
		bodies = append(bodies, body)
	}
	var edits []compositionEdit
	for i, rev := range []string{d.previous, d.merged} {
		diff, err := gitRaw(ctx, d.checkout, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--diff-algorithm=minimal", "--unified=0", d.common, rev, "--", d.file)
		if err != nil {
			return "", fmt.Errorf("cannot read baseline edits of %s: %w", d.file, err)
		}
		lines := strings.SplitAfter(bodies[i+1], "\n")
		hunks := compositionHunk.FindAllStringSubmatch(diff, -1)
		if len(hunks) == 0 && bodies[i+1] != bodies[0] {
			return "", fmt.Errorf("%w: baseline edits are not a textual diff: %s", ErrRefused, d.file)
		}
		for _, hunk := range hunks {
			positions := [4]int{0, 1, 0, 1}
			for n, text := range hunk[1:] {
				if text == "" {
					continue
				}
				value, err := strconv.Atoi(text)
				if err != nil {
					return "", fmt.Errorf("cannot parse baseline edit range: %w", err)
				}
				positions[n] = value
			}
			start := positions[0]
			if positions[1] != 0 {
				start--
			}
			added := positions[2]
			if positions[3] != 0 {
				added--
			}
			if start < 0 || start+positions[1] > len(strings.SplitAfter(bodies[0], "\n")) || added < 0 || added+positions[3] > len(lines) {
				return "", fmt.Errorf("%w: invalid baseline edit range in %s", ErrRefused, d.file)
			}
			edits = append(edits, compositionEdit{start: start, end: start+positions[1], lines: lines[added:added+positions[3]]})
		}
	}
	slices.SortStableFunc(edits, func(a, b compositionEdit) int {
		if a.start != b.start {
			return a.start-b.start
		}
		return a.end-b.end
	})
	lines := strings.SplitAfter(bodies[0], "\n")
	var result strings.Builder
	cursor := 0
	for i, edit := range edits {
		if i > 0 && edit.start == edits[i-1].start && edit.end == edits[i-1].end && slices.Equal(edit.lines, edits[i-1].lines) {
			continue
		}
		if edit.start < cursor {
			return "", fmt.Errorf("%w: overlapping baseline replacements in %s; a neutral contract adaptation is required", ErrRefused, d.file)
		}
		result.WriteString(strings.Join(lines[cursor:edit.start], ""))
		result.WriteString(strings.Join(edit.lines, ""))
		cursor = edit.end
	}
	result.WriteString(strings.Join(lines[cursor:], ""))
	return result.String(), nil
}
