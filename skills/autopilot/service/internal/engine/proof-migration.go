package engine

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ProofMigrationSourceData struct {
	Repo string
	Base string
	Receipt string
	Accepted string
}

func ProofMigrationSource(ctx context.Context, d ProofMigrationSourceData) (domain.ProofMigrationBinding, map[string][]byte, error) {
	receipt, body, err := proofMigrationReceipt(ctx, d)
	if err != nil { return domain.ProofMigrationBinding{}, nil, err }
	parents, err := readMergeParents(ctx, MergeWorkData{Repo: d.Repo, Base: d.Base, SHA: receipt.Parents.Head,
		Incoming: receipt.Parents.Ref, IncomingSHA: receipt.Parents.Incoming})
	if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot bind original active migration merge: %w", err) }
	if parents != receipt.Parents { return domain.ProofMigrationBinding{}, nil, errors.New("migration merge parents changed") }
	originalOwnership, err := LoadQATestManifest(d.Base)
	if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot read original migration ownership: %w", err) }
	if !reflect.DeepEqual(originalOwnership, receipt.QA) { return domain.ProofMigrationBinding{}, nil, errors.New("original migration ownership changed") }
	snapshot := map[string][]byte{"receipt.json": body}
	binding := domain.ProofMigrationBinding{Receipt: d.Receipt, ReceiptHash: fmt.Sprintf("%x", sha256.Sum256(body)), Head: receipt.Parents.Head,
		Incoming: receipt.Parents.Incoming, ArchiveHashes: map[string]string{}}
	index, err := mergeGit(ctx, d.Repo, "ls-files", "--stage", "-z")
	if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot bind original migration index: %w", err) }
	binding.IndexHash = fmt.Sprintf("%x", sha256.Sum256([]byte(index)))
	snapshot["index-entries"] = []byte(index)
	indexPath, err := mergeGit(ctx, d.Repo, "rev-parse", "--git-path", "index")
	if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot locate original index: %w", err) }
	indexPath = strings.TrimSpace(indexPath)
	if !filepath.IsAbs(indexPath) { indexPath = filepath.Join(d.Repo, indexPath) }
	if snapshot["index.raw"], err = os.ReadFile(indexPath); err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot preserve original index: %w", err) }
	owned := receipt.QA.AllOwnedFiles()
	for _, name := range receipt.IncomingQA.allFiles() {
		if !slices.ContainsFunc(owned, func(path string) bool { return SameFile(path, name) }) { owned = append(owned, name) }
	}
	slices.Sort(owned)
	currentState, err := readMergeWork(ctx, d.Repo, owned)
	if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot inspect original migration inputs: %w", err) }
	if currentState.Index != receipt.State.Index { return domain.ProofMigrationBinding{}, nil, errors.New("original migration index changed") }
	for _, path := range owned {
		current, err := os.Lstat(filepath.Join(d.Repo, path))
		if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot bind migration input %s: %w", path, err) }
		if !current.Mode().IsRegular() { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("migration input must be a regular file: %s", path) }
		bytes, err := os.ReadFile(filepath.Join(d.Repo, path))
		if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot preserve migration input %s: %w", path, err) }
		mode, source := "100644", "merge"
		if current.Mode()&0o111 != 0 { mode = "100755" }
		expected := receipt.State.Files[path]
		if expected.Mode == "" {
			source = "head"
			original, err := mergeGit(ctx, d.Repo, "show", "--no-textconv", fmt.Sprintf("%s:%s", receipt.Parents.Head, path))
			if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot bind exact original migration bytes: %w", err) }
			meta, err := mergeGit(ctx, d.Repo, "ls-tree", receipt.Parents.Head, "--", path)
			if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot bind original migration mode: %w", err) }
			fields := strings.Fields(meta)
			if len(fields) < 3 { return domain.ProofMigrationBinding{}, nil, errors.New("original migration input has no Git mode") }
			expected = workFile{Mode: fields[0], Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(original)))}
		}
		if mode != expected.Mode || fmt.Sprintf("%x", sha256.Sum256(bytes)) != expected.Digest {
			return domain.ProofMigrationBinding{}, nil, fmt.Errorf("original protected migration bytes or mode changed: %s", path)
		}
		binding.Files = append(binding.Files, domain.ProofMigrationFile{Path: path, Mode: mode, Digest: fmt.Sprintf("%x", sha256.Sum256(bytes)), Source: source})
		snapshot[fmt.Sprintf("inputs/%s", path)] = bytes
	}
	for name, state := range receipt.State.Files {
		if state.Mode == "" || slices.ContainsFunc(owned, func(path string) bool { return SameFile(name, path) }) { continue }
		if currentState.Files[name] != state { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("automatic merge file changed before migration: %s", name) }
	}
	for name, state := range currentState.Files {
		if _, recorded := receipt.State.Files[name]; !recorded && state.Mode != "" {
			return domain.ProofMigrationBinding{}, nil, fmt.Errorf("unbound input appeared before migration: %s", name)
		}
	}
	for _, name := range []string{"criteria.json", "qa-tests.json"} {
		data, err := os.ReadFile(filepath.Join(RunFolder(d.Base), name))
		if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot freeze migration metadata: %w", err) }
		snapshot[name] = data
	}
	binding.CriteriaHash = fmt.Sprintf("%x", sha256.Sum256(snapshot["criteria.json"]))
	binding.OwnershipHash = fmt.Sprintf("%x", sha256.Sum256(snapshot["qa-tests.json"]))
	root := RunFolder(d.Base)
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil { return walkErr }
		if entry.IsDir() {
			if entry.Name() == "proof-migrations" || entry.Name() == "gate" { return filepath.SkipDir }
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil { return err }
		if !strings.HasSuffix(relative, ".tar") && !strings.HasPrefix(relative, fmt.Sprintf("red%c", filepath.Separator)) { return nil }
		info, err := entry.Info()
		if err != nil { return err }
		if !info.Mode().IsRegular() || info.Size() > 64<<20 { return errors.New("historical proof input is not a bounded regular file") }
		data, err := os.ReadFile(path)
		if err != nil { return err }
		relative = filepath.ToSlash(relative)
		binding.ArchiveHashes[relative] = fmt.Sprintf("%x", sha256.Sum256(data))
		snapshot[fmt.Sprintf("history/%s", relative)] = data
		return nil
	})
	if err != nil { return domain.ProofMigrationBinding{}, nil, fmt.Errorf("cannot preserve migration proof history: %w", err) }
	return binding, snapshot, nil
}

func ProofMigrationHistory(ctx context.Context, d ProofMigrationSourceData, binding domain.ProofMigrationBinding) error {
	receipt, body, err := proofMigrationReceipt(ctx, d)
	if err != nil { return fmt.Errorf("cannot authenticate migration predecessor: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(body)) != binding.ReceiptHash || receipt.Parents.Head != binding.Head || receipt.Parents.Incoming != binding.Incoming {
		return errors.New("migration predecessor receipt or source changed")
	}
	for _, item := range []struct { name string; hash string }{
		{name: "criteria.json", hash: binding.CriteriaHash}, {name: "qa-tests.json", hash: binding.OwnershipHash},
	} {
		body, err := os.ReadFile(filepath.Join(RunFolder(d.Base), item.name))
		if err != nil { return fmt.Errorf("cannot read original migration metadata: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != item.hash { return errors.New("original migration metadata changed") }
	}
	for name, hash := range binding.ArchiveHashes {
		if !cleanFilePath(name) { return errors.New("unsafe historical migration path") }
		body, err := os.ReadFile(filepath.Join(RunFolder(d.Base), name))
		if err != nil { return fmt.Errorf("cannot read original migration history: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != hash { return errors.New("original migration proof archive changed") }
	}
	return nil
}

func proofMigrationReceipt(ctx context.Context, d ProofMigrationSourceData) (mergeReceipt, []byte, error) {
	token, err := hex.DecodeString(d.Receipt)
	if err != nil || len(token) != sha256.Size { return mergeReceipt{}, nil, errors.New("migration needs a complete original merge receipt") }
	body, err := os.ReadFile(filepath.Join(RunFolder(d.Base), "work-merge", fmt.Sprintf("%s.json", d.Receipt)))
	if err != nil { return mergeReceipt{}, nil, fmt.Errorf("cannot read original merge receipt: %w", err) }
	var receipt mergeReceipt
	if err := json.Unmarshal(body, &receipt); err != nil { return mergeReceipt{}, nil, fmt.Errorf("cannot decode original merge receipt: %w", err) }
	repo, err := filepath.EvalSymlinks(d.Repo)
	if err != nil { return mergeReceipt{}, nil, fmt.Errorf("cannot resolve migration repo: %w", err) }
	if receipt.Parents.Repo != repo || receipt.IncomingQA == nil { return mergeReceipt{}, nil, errors.New("migration receipt belongs to another repo or lacks incoming ownership") }
	key, err := mergeWorkKey(receipt.Parents.GitDir, false)
	if err != nil { return mergeReceipt{}, nil, fmt.Errorf("cannot authenticate migration receipt: %w", err) }
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	if !hmac.Equal(mac.Sum(nil), token) { return mergeReceipt{}, nil, errors.New("original migration receipt authentication failed") }
	return receipt, body, nil
}

func ProofMigrationCandidate(ctx context.Context, d ProofMigrationSourceData, proposal domain.ProofMigrationProposal) error {
	receipt, _, err := proofMigrationReceipt(ctx, d)
	if err != nil { return fmt.Errorf("cannot bind migration candidate to original merge: %w", err) }
	for _, parent := range []string{receipt.Parents.Head, receipt.Parents.Incoming} {
		if _, err := mergeGit(ctx, d.Repo, "merge-base", "--is-ancestor", "--end-of-options", parent, proposal.SHA); err != nil {
			return fmt.Errorf("migration candidate lost an original merge parent: %w", err)
		}
	}
	if d.Accepted != "" {
		if _, err := mergeGit(ctx, d.Repo, "merge-base", "--is-ancestor", "--end-of-options", d.Accepted, proposal.SHA); err != nil {
			return fmt.Errorf("ordinary migration reproof lost its accepted predecessor: %w", err)
		}
	}
	var ownership QATests
	if err := json.Unmarshal(proposal.Ownership, &ownership); err != nil { return fmt.Errorf("cannot read successor ownership: %w", err) }
	allowed := ownership.AllOwnedFiles()
	for _, disposition := range proposal.Files { allowed = append(allowed, disposition.Successors...) }
	var changeable []string
	for _, path := range allowed {
		if !cleanFilePath(path) || strings.ContainsAny(path, "\\:\x00") { return errors.New("unsafe successor migration path") }
		name := strings.ToLower(path)
		test := strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".test.ts") || strings.HasSuffix(name, ".spec.ts") ||
			strings.HasSuffix(name, ".test.tsx") || strings.HasSuffix(name, ".spec.tsx") || strings.HasSuffix(name, "_test.dart") ||
			strings.HasSuffix(name, ".test.js") || strings.HasSuffix(name, ".spec.js") ||
			strings.HasSuffix(name, ".py") && strings.HasPrefix(filepath.Base(name), "test_") ||
			strings.HasSuffix(name, ".swift") && strings.Contains(name, "tests/")
		if test { changeable = append(changeable, path) }
		if _, err := mergeGit(ctx, d.Repo, "cat-file", "-e", fmt.Sprintf("%s:%s", receipt.Parents.Incoming, path)); err != nil {
			return fmt.Errorf("migration must consolidate into an existing feature owner: %w", err)
		}
	}
	tree, err := mergeGit(ctx, d.Repo, "ls-tree", "-r", "-z", "--full-tree", proposal.SHA)
	if err != nil { return fmt.Errorf("cannot inspect migration candidate: %w", err) }
	current := map[string]workFile{}
	for _, entry := range strings.Split(tree, "\x00") {
		if entry == "" { continue }
		meta, path, found := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !found || len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") { return errors.New("migration candidate contains unsupported Git input") }
		if _, previouslyOwned := proposal.Files[path]; previouslyOwned && receipt.State.Files[path].Mode == "" {
			return fmt.Errorf("migration must not republish the pruned legacy input %s", path)
		}
		if slices.ContainsFunc(changeable, func(name string) bool { return SameFile(path, name) }) { continue }
		body, err := mergeGit(ctx, d.Repo, "show", "--no-textconv", fmt.Sprintf("%s:%s", proposal.SHA, path))
		if err != nil { return fmt.Errorf("cannot bind candidate product input: %w", err) }
		current[path] = workFile{Mode: fields[0], Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
		baseName := strings.ToLower(filepath.Base(path))
		config := baseName == "package.json" || baseName == "package-lock.json" || baseName == "go.mod" || baseName == "go.sum" ||
			baseName == "makefile" || baseName == ".gitignore" || baseName == "pyproject.toml" || strings.HasPrefix(baseName, "tsconfig") ||
			strings.HasPrefix(baseName, "jsconfig") || strings.Contains(baseName, ".config.")
		if d.Accepted != "" && !config { continue }
		if current[path] != receipt.State.Files[path] { return fmt.Errorf("migration changed an input outside audited test owners: %s", path) }
	}
	for path, state := range receipt.State.Files {
		if state.Mode == "" || slices.ContainsFunc(changeable, func(name string) bool { return SameFile(path, name) }) { continue }
		if _, accounted := proposal.Files[path]; accounted {
			if _, exists := current[path]; !exists { continue }
		}
		if d.Accepted != "" {
			if _, exists := current[path]; exists { continue }
		}
		if current[path] != state { return fmt.Errorf("migration dropped an input outside audited test owners: %s", path) }
	}
	return nil
}
