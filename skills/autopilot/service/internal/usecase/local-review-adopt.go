package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sadensmol/autopilot/internal/domain"
)

type AdoptLocalReviewData struct { Repo, Binding, Result, Reason string; ExitCode *int }

type nativeReviewBinding struct {
	Issue string `json:"issue"`
	Mode string `json:"mode"`
	LocalCommit string `json:"local_commit"`
	ApprovedCommit string `json:"approved_local_commit"`
	Article string `json:"product_article"`
	ArticleSHA256 string `json:"product_article_sha256"`
	ApprovedSHA256 string `json:"approved_product_sha256"`
	Document string `json:"review_document"`
	ResultFile string `json:"result_file"`
	Approval string `json:"approval"`
	Exited bool `json:"review_process_exited"`
	DataDir string `json:"persistent_data_dir"`
	URL string `json:"url"`
}

func canonicalReviewMarkdown(text string) string {
	var lines []string
	fence := ""
	blank := false
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[:3]
			if fence == "" { fence = marker } else if fence == marker { fence = "" }
		}
		if fence == "" && strings.HasPrefix(trimmed, "<!--") && strings.HasSuffix(trimmed, "-->") { continue }
		if fence == "" && trimmed == "" {
			if blank { continue }
			blank = true
		} else { blank = false }
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func (r *DocumentReviews) AdoptLocal(ctx context.Context, key domain.IssueKey, d AdoptLocalReviewData) (domain.DocumentReview, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.ExitCode == nil || *d.ExitCode != 0 || strings.TrimSpace(d.Reason) == "" { return domain.DocumentReview{}, errors.New("adoption requires the completed native process exit code 0 and an owner-authorization audit reason") }
	if len(r.live) != 0 { return domain.DocumentReview{}, errors.New("a service review still runs; adoption never stops or replaces an active review") }
	if r.d.Events == nil { return domain.DocumentReview{}, errNoReviewEvents }
	_, repo, checkout, head, err := r.localTarget(ctx, key, d.Repo, "")
	if err != nil { return domain.DocumentReview{}, err }
	bindingBytes, err := os.ReadFile(d.Binding)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot read native review binding: %w", err) }
	resultBytes, err := os.ReadFile(d.Result)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot read native review result: %w", err) }
	var binding nativeReviewBinding
	if err := json.Unmarshal(bindingBytes, &binding); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot decode native review binding: %w", err) }
	var result struct { Decision string `json:"decision"`; Feedback string `json:"feedback"` }
	if err := json.Unmarshal(resultBytes, &result); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot decode native review result: %w", err) }
	if result.Decision != "approved" || binding.Approval != "approved" || !binding.Exited || binding.Issue != string(key) || binding.Mode != "local-only" || binding.LocalCommit == "" || binding.ApprovedCommit != binding.LocalCommit || binding.ApprovedSHA256 != binding.ArticleSHA256 {
		return domain.DocumentReview{}, errors.New("native approval binding is incomplete, unapproved, or belongs to another run/revision")
	}
	if len(binding.LocalCommit) != 40 && len(binding.LocalCommit) != 64 || strings.IndexFunc(binding.LocalCommit, func(c rune) bool { return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') }) >= 0 { return domain.DocumentReview{}, errors.New("native approval binding requires a full commit SHA") }
	boundResult, err := filepath.EvalSymlinks(binding.ResultFile)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot resolve the bound result: %w", err) }
	actualResult, err := filepath.EvalSymlinks(d.Result)
	if err != nil || boundResult != actualResult { return domain.DocumentReview{}, errors.New("native result path does not match its binding") }
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot resolve local checkout: %w", err) }
	article, err := filepath.EvalSymlinks(binding.Article)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot resolve the approved article: %w", err) }
	file, err := filepath.Rel(root, article)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot bind approved article to checkout: %w", err) }
	file = filepath.ToSlash(file)
	if !repo.Review.Includes(file) { return domain.DocumentReview{}, errors.New("approved article is outside the configured review paths") }
	source, err := readLocalReviewSource(ctx, checkout, binding.LocalCommit, file)
	if err != nil { return domain.DocumentReview{}, err }
	current, err := readLocalReviewSource(ctx, checkout, head, file)
	if err != nil { return domain.DocumentReview{}, err }
	if source.digest != binding.ArticleSHA256 || current.digest != source.digest { return domain.DocumentReview{}, errors.New("current article bytes differ from the native approved product hash") }
	reviewBytes, err := os.ReadFile(binding.Document)
	if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot read the native reviewed document: %w", err) }
	productRefs := localReviewImage.FindAllStringSubmatch(string(source.body), -1)
	reviewRefs := localReviewImage.FindAllStringSubmatch(string(reviewBytes), -1)
	if len(productRefs) != len(reviewRefs) { return domain.DocumentReview{}, errors.New("native reviewed images do not match the committed article") }
	productText, reviewText := string(source.body), string(reviewBytes)
	var assets []localReviewSource
	for i, ref := range productRefs {
		asset := path.Join(path.Dir(file), ref[1])
		if strings.HasPrefix(ref[1], "/") {
			if repo.Review.AssetRoot == "" { return domain.DocumentReview{}, errors.New("approved root-relative images require review.asset_root") }
			asset = path.Join(repo.Review.AssetRoot, strings.TrimPrefix(ref[1], "/"))
		}
		approvedImage, err := readLocalReviewSource(ctx, checkout, binding.LocalCommit, asset)
		if err != nil { return domain.DocumentReview{}, err }
		currentImage, err := readLocalReviewSource(ctx, checkout, head, asset)
		if err != nil { return domain.DocumentReview{}, err }
		reviewImage := reviewRefs[i][1]
		if !filepath.IsAbs(reviewImage) { reviewImage = filepath.Join(filepath.Dir(binding.Document), filepath.FromSlash(reviewImage)) }
		image, err := os.ReadFile(reviewImage)
		if err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot read a native reviewed image: %w", err) }
		if approvedImage.digest != currentImage.digest || fmt.Sprintf("%x", sha256.Sum256(image)) != approvedImage.digest { return domain.DocumentReview{}, errors.New("native reviewed image bytes differ from the approved commit or current draft") }
		if !slices.ContainsFunc(assets, func(old localReviewSource) bool { return old.path == approvedImage.path }) { assets = append(assets, approvedImage) }
		marker := fmt.Sprintf("reviewed-image-%d", i)
		productText = strings.Replace(productText, fmt.Sprintf("](%s)", ref[1]), fmt.Sprintf("](%s)", marker), 1)
		reviewText = strings.Replace(reviewText, fmt.Sprintf("](%s)", reviewRefs[i][1]), fmt.Sprintf("](%s)", marker), 1)
	}
	if canonicalReviewMarkdown(productText) != canonicalReviewMarkdown(reviewText) { return domain.DocumentReview{}, errors.New("native reviewed text differs from the approved article; adoption refuses unreviewed text") }
	bindingHash, resultHash := fmt.Sprintf("%x", sha256.Sum256(bindingBytes)), fmt.Sprintf("%x", sha256.Sum256(resultBytes))
	old, err := r.store.Current(key, d.Repo)
	if err != nil && !errors.Is(err, domain.ErrNotFound) { return domain.DocumentReview{}, err }
	if err == nil && old.Adoption != nil && old.Adoption.BindingSHA256 == bindingHash && old.Adoption.ResultSHA256 == resultHash && old.SHA == binding.LocalCommit && (old.SHA == head || slices.Contains(old.EquivalentHeads, head)) && r.recorded(ctx, old, domain.ReviewApproved) == nil { return old, nil }
	id := uuid.NewString()
	record := domain.DocumentReview{ID: id, IssueKey: key, Repo: d.Repo, SHA: binding.LocalCommit, Local: true, Dir: filepath.Join(r.d.Dir, id), Decision: "approved", Feedback: result.Feedback, URL: binding.URL, Delivered: true, StatusReported: true,
		Adoption: &domain.NativeReviewAdoption{BindingFile: d.Binding, BindingSHA256: bindingHash, ResultFile: d.Result, ResultSHA256: resultHash, ReviewDocument: binding.Document, ReviewSHA256: fmt.Sprintf("%x", sha256.Sum256(reviewBytes)), PersistentDataDir: binding.DataDir, Reason: d.Reason, ExitCode: *d.ExitCode, RecordedAt: time.Now().UTC()},
	}
	if head != record.SHA { record.EquivalentHeads = []string{head} }
	for _, item := range append([]localReviewSource{source}, assets...) {
		snapshot := filepath.Join(record.Dir, "documents", filepath.FromSlash(item.path))
		if err := os.MkdirAll(filepath.Dir(snapshot), 0o700); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot create adopted snapshot folder: %w", err) }
		if err := os.WriteFile(snapshot, item.body, 0o400); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot preserve adopted review snapshot: %w", err) }
		doc := domain.ReviewedDocument{Path: item.path, SHA256: item.digest, Snapshot: snapshot}
		if item.path == file { record.Documents = []domain.ReviewedDocument{doc} } else { record.Assets = append(record.Assets, doc) }
	}
	for name, body := range map[string][]byte{"native-binding.json": bindingBytes, "native-result.json": resultBytes, "native-review.md": reviewBytes} {
		if err := os.WriteFile(filepath.Join(record.Dir, name), body, 0o600); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot preserve native approval evidence: %w", err) }
	}
	if err := r.recordApproval(ctx, record, domain.ApprovedByAdoption, bindingHash); err != nil { return domain.DocumentReview{}, fmt.Errorf("cannot record the adopted approval: %w", err) }
	if err := r.store.Save(record, true); err != nil { return domain.DocumentReview{}, err }
	return record, nil
}
