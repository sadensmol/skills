package usecase

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
)

type localReviewScopeData struct {
	Run      domain.Run
	Repo     config.Repo
	Checkout string
	Head     string
	Base     string
}

func (r *DocumentReviews) localReviewScope(ctx context.Context, d localReviewScopeData) ([]string, error) {
	repoGit := git.New()
	diff, err := repoGit.ReviewDiff(ctx, git.ReviewDiffData{Dir: d.Checkout, Head: d.Head, Base: d.Base, DefaultBranch: d.Repo.DefaultBranch})
	if err != nil {
		return nil, fmt.Errorf("cannot determine local review applicability: %w", err)
	}
	changed := map[string]bool{}
	required := map[string]bool{}
	for _, file := range diff.Files {
		if path.IsAbs(file) || path.Clean(file) != file || file == ".." || strings.HasPrefix(file, "../") || strings.ContainsAny(file, "\\\r\n") {
			return nil, errors.New("the pinned review diff contains an invalid path")
		}
		changed[file] = true
		if d.Repo.Review.Includes(file) || d.Repo.Review.AssetRoot != "" && (d.Repo.Review.AssetRoot == "." || file == d.Repo.Review.AssetRoot || strings.HasPrefix(file, fmt.Sprintf("%s/", d.Repo.Review.AssetRoot))) {
			required[file] = true
		}
		for _, prefix := range d.Repo.Review.Paths {
			if strings.HasSuffix(prefix, "/") && strings.HasPrefix(file, prefix) {
				required[file] = true
			}
		}
	}
	previous, err := r.store.Current(d.Run.IssueKey, d.Repo.Name)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("cannot inspect previously protected assets: %w", err)
	}
	if err == nil {
		for _, asset := range previous.Assets {
			if changed[asset.Path] {
				required[asset.Path] = true
			}
		}
	}
	for _, revision := range []string{diff.Base, diff.Head} {
		files, err := repoGit.ReviewFiles(ctx, d.Checkout, revision)
		if err != nil {
			return nil, fmt.Errorf("cannot inspect protected review assets: %w", err)
		}
		if len(files) > 50000 {
			return nil, errors.New("review scope tree exceeds its inspection limit")
		}
		for _, file := range files {
			if !d.Repo.Review.Includes(file) {
				continue
			}
			source, err := readLocalReviewSource(ctx, d.Checkout, revision, file)
			if err != nil {
				return nil, fmt.Errorf("cannot inspect a protected article: %w", err)
			}
			if len(source.body) > 2<<20 {
				return nil, errors.New("protected article exceeds its review inspection limit")
			}
			for _, match := range localReviewImage.FindAllStringSubmatch(string(source.body), -1) {
				ref := match[1]
				if strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "data:") {
					continue
				}
				asset := path.Join(path.Dir(file), ref)
				if strings.HasPrefix(ref, "/") {
					if d.Repo.Review.AssetRoot == "" {
						return nil, errors.New("protected root-relative images require review.asset_root")
					}
					asset = path.Join(d.Repo.Review.AssetRoot, strings.TrimPrefix(ref, "/"))
				}
				if path.IsAbs(asset) || path.Clean(asset) != asset || asset == ".." || strings.HasPrefix(asset, "../") || strings.ContainsAny(asset, "\\\r\n?#%") {
					return nil, errors.New("cannot determine protection of an invalid local image reference")
				}
				if changed[asset] {
					required[asset] = true
					required[file] = true
				}
				if required[file] && revision == diff.Head {
					required[asset] = true
				}
			}
		}
	}
	var paths []string
	for file := range required {
		paths = append(paths, file)
	}
	slices.Sort(paths)
	return paths, nil
}

func (r *DocumentReviews) requireLocalScope(ctx context.Context, d localReviewScopeData) error {
	files, err := r.localReviewScope(ctx, d)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	record, err := r.store.Current(d.Run.IssueKey, d.Repo.Name)
	if err != nil {
		return fmt.Errorf("local owner approval is required before push or PR registration: %w", err)
	}
	if record.IssueKey != d.Run.IssueKey || record.Repo != d.Repo.Name || !record.Local || record.Decision != "approved" || len(record.Documents) == 0 || record.SHA != d.Head && !slices.Contains(record.EquivalentHeads, d.Head) {
		return errors.New("the current local draft has no owner approval; do not push or register a PR")
	}
	if err := r.recorded(ctx, record, domain.ReviewApproved); err != nil {
		return fmt.Errorf("the current local draft has no owner approval recorded by the service; do not push or register a PR: %w", err)
	}
	approvedDiff, err := git.New().ReviewDiff(ctx, git.ReviewDiffData{Dir: d.Checkout, Head: d.Head, Base: record.SHA})
	if err != nil {
		return fmt.Errorf("cannot verify approved review ancestry: %w", err)
	}
	if approvedDiff.Base != record.SHA {
		return errors.New("approved review commit is not an ancestor of this head")
	}
	for _, doc := range record.Documents {
		if !d.Repo.Review.Includes(doc.Path) {
			return errors.New("local approval document is outside the protected review scope")
		}
	}
	covered := append(append([]domain.ReviewedDocument{}, record.Documents...), record.Assets...)
	for _, file := range files {
		if !slices.ContainsFunc(covered, func(doc domain.ReviewedDocument) bool { return doc.Path == file }) {
			return fmt.Errorf("owner approval does not cover changed protected path %s", file)
		}
	}
	for _, file := range covered {
		source, err := readLocalReviewSource(ctx, d.Checkout, d.Head, file.Path)
		if err != nil {
			return err
		}
		if source.digest != file.SHA256 {
			return errors.New("local draft or images changed after review; owner approval is required again")
		}
	}
	return nil
}
