package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

type LocalReviewData struct { Repo, File, SHA string }
type localReviewSource struct { path string; body []byte; digest string }

var localReviewImage = regexp.MustCompile(`!\[[^\]]*\]\(([^)\s]+)\)`)

func (r *DocumentReviews) localTarget(ctx context.Context, key domain.IssueKey, name, expected string) (domain.Run, config.Repo, string, string, error) {
	run, err := r.d.Runs.FindByKey(ctx, key)
	if err != nil { return domain.Run{}, config.Repo{}, "", "", fmt.Errorf("cannot find local review run: %w", err) }
	if !run.EndedAt.IsZero() || run.WorktreeBase == "" { return domain.Run{}, config.Repo{}, "", "", errors.New("local review requires an active run checkout") }
	project, err := runProject(r.d.Registry, run)
	if err != nil { return domain.Run{}, config.Repo{}, "", "", err }
	repo, ok := project.Repo(name)
	if !ok || !repo.Review.Enabled() || repo.Review.Mode != "local" { return domain.Run{}, config.Repo{}, "", "", errors.New("repo requires review.mode=local and configured review paths") }
	for _, prefix := range repo.Review.Paths {
		clean := strings.TrimSuffix(prefix, "/")
		if clean == "" || clean == "." || path.IsAbs(clean) || path.Clean(clean) != clean || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsAny(clean, "\\\r\n*?[]") {
			return domain.Run{}, config.Repo{}, "", "", errors.New("local review requires valid nonempty protected paths")
		}
		if !strings.HasSuffix(prefix, "/") && !repo.Review.Includes(prefix) {
			return domain.Run{}, config.Repo{}, "", "", errors.New("local review paths must name supported documents or directory prefixes")
		}
	}
	if root := repo.Review.AssetRoot; root != "" && (path.IsAbs(root) || path.Clean(root) != root || root == ".." || strings.HasPrefix(root, "../") || strings.ContainsAny(root, "\\\r\n")) {
		return domain.Run{}, config.Repo{}, "", "", errors.New("local review requires a valid repo-relative asset root")
	}
	checkout := filepath.Join(run.WorktreeBase, repo.Name)
	head, err := exec.CommandContext(ctx, "git", "-C", checkout, "rev-parse", "--verify", "HEAD").Output()
	if err != nil { return domain.Run{}, config.Repo{}, "", "", fmt.Errorf("cannot read local review HEAD: %w", err) }
	sha := strings.TrimSpace(string(head))
	if expected != "" && expected != sha { return domain.Run{}, config.Repo{}, "", "", errors.New("local review SHA must equal the current local HEAD") }
	status, err := exec.CommandContext(ctx, "git", "-C", checkout, "status", "--porcelain").Output()
	if err != nil { return domain.Run{}, config.Repo{}, "", "", fmt.Errorf("cannot check the local review checkout: %w", err) }
	if len(status) != 0 { return domain.Run{}, config.Repo{}, "", "", errors.New("commit the local draft and assets before review; checkout must be clean") }
	return run, repo, checkout, sha, nil
}

func readLocalReviewSource(ctx context.Context, checkout, sha, file string) (localReviewSource, error) {
	if file == "" || path.IsAbs(file) || path.Clean(file) != file || file == ".." || strings.HasPrefix(file, "../") || strings.ContainsAny(file, "\\\r\n") { return localReviewSource{}, errors.New("local review needs a clean repo-relative file path") }
	body, err := exec.CommandContext(ctx, "git", "-C", checkout, "show", fmt.Sprintf("%s:%s", sha, file)).Output()
	if err != nil { return localReviewSource{}, fmt.Errorf("cannot read local committed review file %s: %w", file, err) }
	if len(body) > 20<<20 { return localReviewSource{}, fmt.Errorf("local review file %s exceeds 20 MiB", file) }
	return localReviewSource{path: file, body: body, digest: fmt.Sprintf("%x", sha256.Sum256(body))}, nil
}

type localReviewDraft struct {
	source     localReviewSource
	assets     []localReviewSource
	references map[string]string
}

func readLocalReviewDraft(ctx context.Context, repo config.Repo, checkout, sha, file string) (localReviewDraft, error) {
	source, err := readLocalReviewSource(ctx, checkout, sha, file)
	if err != nil {
		return localReviewDraft{}, err
	}
	if len(source.body) > 2<<20 {
		return localReviewDraft{}, errors.New("local review document exceeds 2 MiB")
	}
	draft := localReviewDraft{source: source, references: map[string]string{}}
	for _, match := range localReviewImage.FindAllStringSubmatch(string(source.body), -1) {
		ref := match[1]
		if strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "data:") {
			continue
		}
		asset := path.Join(path.Dir(file), ref)
		if strings.HasPrefix(ref, "/") {
			if repo.Review.AssetRoot == "" {
				return localReviewDraft{}, errors.New("root-relative images require review.asset_root")
			}
			asset = path.Join(repo.Review.AssetRoot, strings.TrimPrefix(ref, "/"))
		}
		if !slices.ContainsFunc(draft.assets, func(s localReviewSource) bool { return s.path == asset }) {
			image, err := readLocalReviewSource(ctx, checkout, sha, asset)
			if err != nil {
				return localReviewDraft{}, err
			}
			draft.assets = append(draft.assets, image)
		}
		draft.references[ref] = asset
	}
	return draft, nil
}

func (d localReviewDraft) matches(record domain.DocumentReview) bool {
	same := record.Local && len(record.Documents) == 1 && record.Documents[0].Path == d.source.path && record.Documents[0].SHA256 == d.source.digest && len(record.Assets) == len(d.assets)
	for _, asset := range d.assets {
		same = same && slices.ContainsFunc(record.Assets, func(old domain.ReviewedDocument) bool { return old.Path == asset.path && old.SHA256 == asset.digest })
	}
	return same
}

func (r *DocumentReviews) StartLocal(ctx context.Context, key domain.IssueKey, d LocalReviewData) (domain.DocumentReview, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.SHA == "" { return domain.DocumentReview{}, errors.New("local review requires the exact local commit SHA") }
	run, repo, checkout, sha, err := r.localTarget(ctx, key, d.Repo, d.SHA)
	if err != nil { return domain.DocumentReview{}, err }
	if !repo.Review.Includes(d.File) { return domain.DocumentReview{}, errors.New("the local document is outside the configured review paths") }
	draft, err := readLocalReviewDraft(ctx, repo, checkout, sha, d.File)
	if err != nil {
		return domain.DocumentReview{}, err
	}
	source, assets, references := draft.source, draft.assets, draft.references
	current, err := r.store.Current(key, d.Repo)
	if err != nil && !errors.Is(err, domain.ErrNotFound) { return domain.DocumentReview{}, err }
	unchanged := err == nil && draft.matches(current)
	if unchanged && !r.relaunchable(current) && r.known(ctx, current) {
		if current.SHA != sha {
			if err := r.recordEquivalentHead(ctx, current, sha); err != nil { return domain.DocumentReview{}, err }
		}
		if current.SHA != sha && !slices.Contains(current.EquivalentHeads, sha) {
			current.EquivalentHeads = append(current.EquivalentHeads, sha)
			if err := r.store.Save(current, false); err != nil { return domain.DocumentReview{}, err }
			if live := r.live[current.ID]; live != nil { live.record = current }
		}
		return current, nil
	}
	if len(r.live) != 0 { return domain.DocumentReview{}, errors.New("preserve and stop the previous review before reviewing changed local content") }
	id := uuid.NewString()
	record := domain.DocumentReview{ID: id, IssueKey: key, Repo: d.Repo, SHA: sha, Local: true, Dir: filepath.Join(r.d.Dir, id), Decision: "starting"}
	for _, asset := range assets {
		snapshot := filepath.Join(record.Dir, "documents", filepath.FromSlash(asset.path))
		if err := os.MkdirAll(filepath.Dir(snapshot), 0o700); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot create local image snapshot folder: %w", err) }
		if err := os.WriteFile(snapshot, asset.body, 0o400); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot preserve the committed review image: %w", err) }
		record.Assets = append(record.Assets, domain.ReviewedDocument{Path: asset.path, SHA256: asset.digest, Snapshot: snapshot})
	}
	rendered := string(source.body)
	for ref, asset := range references { rendered = strings.ReplaceAll(rendered, fmt.Sprintf("](%s)", ref), fmt.Sprintf("](%s)", filepath.ToSlash(filepath.Join(record.Dir, "documents", filepath.FromSlash(asset))))) }
	snapshot := filepath.Join(record.Dir, "documents", filepath.FromSlash(source.path))
	if err := os.MkdirAll(filepath.Dir(snapshot), 0o700); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot create local document snapshot folder: %w", err) }
	if err := os.WriteFile(snapshot, []byte(rendered), 0o400); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot preserve local document snapshot: %w", err) }
	record.Documents = []domain.ReviewedDocument{{Path: d.File, SHA256: source.digest, Snapshot: snapshot, SnapshotSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(rendered)))}}
	return r.launch(ctx, documentReviewLaunch{run: run, repo: repo, record: record, documents: []string{snapshot}})
}

func (r *DocumentReviews) RequireLocal(ctx context.Context, key domain.IssueKey, name, expected string) error {
	run, repo, checkout, sha, err := r.localTarget(ctx, key, name, expected)
	if err != nil {
		return err
	}
	return r.requireLocalScope(ctx, localReviewScopeData{Run: run, Repo: repo, Checkout: checkout, Head: sha})
}

func (r *DocumentReviews) RequirePublication(ctx context.Context, run domain.Run, name string) error {
	project, err := runProject(r.d.Registry, run)
	if err != nil { return err }
	repo, ok := project.Repo(name)
	if !ok { return errors.New("publication repo is outside the run's project") }
	if repo.Review.Mode != "local" { return nil }
	return r.RequireLocal(ctx, run.IssueKey, name, "")
}
