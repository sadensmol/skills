package engine

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
)

type MergeWorkData struct {
	Repo        string
	Base        string
	SHA         string
	Incoming    string
	IncomingSHA string
	IncomingQATests string
}

type mergeParents struct {
	Repo     string
	GitDir   string
	Head     string
	Incoming string
	Ref      string
}

type workFile struct {
	Mode   string
	Digest string
}

type mergeWorkState struct {
	Index string
	Files map[string]workFile
}

type incomingMergeOwnership struct {
	Files []string
	Tests []QATest
}

func (in *incomingMergeOwnership) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var files []string
		if err := json.Unmarshal(trimmed, &files); err != nil {
			return fmt.Errorf("cannot parse legacy incoming QA list: %w", err)
		}
		*in = incomingMergeOwnership{Files: files}
		return nil
	}
	type raw incomingMergeOwnership
	var parsed raw
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return fmt.Errorf("cannot parse incoming QA ownership: %w", err)
	}
	*in = incomingMergeOwnership(parsed)
	return nil
}

func (in *incomingMergeOwnership) allFiles() []string {
	if in == nil {
		return nil
	}
	var out []string
	add := func(f string) {
		if !slices.ContainsFunc(out, func(existing string) bool { return SameFile(existing, f) }) {
			out = append(out, f)
		}
	}
	for _, f := range in.Files {
		add(f)
	}
	for _, t := range in.Tests {
		add(t.File)
	}
	slices.Sort(out)
	return out
}

type mergeReceipt struct {
	Parents    mergeParents
	QA         QATests
	IncomingQA *incomingMergeOwnership
	State      mergeWorkState
}

// only the parent captures this receipt, after Git independently reproduces every protected file and index entry.
func MergeWork(ctx context.Context, d MergeWorkData) (string, error) {
	parents, err := readMergeParents(ctx, d)
	if err != nil {
		return "", err
	}
	qa, err := LoadQATestManifest(d.Base)
	if err != nil {
		return "", err
	}
	incomingQA, err := incomingMergeQA(ctx, d, parents)
	if err != nil {
		return "", err
	}
	protected := append(qa.AllOwnedFiles(), incomingQA.allFiles()...)
	state, err := readMergeWork(ctx, parents.Repo, protected)
	if err != nil {
		return "", err
	}
	receipt := mergeReceipt{Parents: parents, QA: qa, IncomingQA: incomingQA, State: state}
	if err := proveMergeWork(ctx, d, receipt); err != nil {
		return "", err
	}
	if again, err := readMergeParents(ctx, d); err != nil || again != parents {
		return "", errors.New("merge provenance: parents changed during verification")
	}
	again, err := readMergeWork(ctx, parents.Repo, protected)
	if err != nil {
		return "", err
	}
	if !reflect.DeepEqual(state, again) {
		return "", errors.New("merge provenance: index or working files changed during verification")
	}
	currentQA, err := LoadQATestManifest(d.Base)
	if err != nil {
		return "", err
	}
	if !reflect.DeepEqual(qa, currentQA) {
		return "", errors.New("merge provenance: QA ownership changed during verification")
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return "", fmt.Errorf("cannot encode merge baseline: %w", err)
	}
	key, err := mergeWorkKey(parents.GitDir, true)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	token := hex.EncodeToString(mac.Sum(nil))
	dir := filepath.Join(RunFolder(d.Base), "work-merge")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create merge baseline folder: %w", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%s.json", token))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		old, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("cannot read existing merge baseline: %w", err)
		}
		if string(old) != string(body) {
			return "", errors.New("merge baseline content does not match its token")
		}
		return token, nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot create merge baseline: %w", err)
	}
	_, writeErr := f.Write(body)
	closeErr := f.Close()
	if writeErr != nil {
		return "", fmt.Errorf("cannot write merge baseline: %w", writeErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("cannot close merge baseline: %w", closeErr)
	}
	return token, nil
}

func readMergeParents(ctx context.Context, d MergeWorkData) (mergeParents, error) {
	repo, err := filepath.EvalSymlinks(d.Repo)
	if err != nil {
		return mergeParents{}, fmt.Errorf("cannot resolve merge repo: %w", err)
	}
	repo, err = filepath.Abs(repo)
	if err != nil {
		return mergeParents{}, fmt.Errorf("cannot resolve absolute merge repo: %w", err)
	}
	head, err := mergeGit(ctx, repo, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return mergeParents{}, err
	}
	gitDir, err := mergeGit(ctx, repo, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return mergeParents{}, err
	}
	data, err := os.ReadFile(filepath.Join(strings.TrimSpace(gitDir), "MERGE_HEAD"))
	if err != nil {
		return mergeParents{}, fmt.Errorf("cannot read active merge parent: %w", err)
	}
	if len(strings.Fields(string(data))) != 1 {
		return mergeParents{}, errors.New("merge provenance: exactly one MERGE_HEAD is required")
	}
	ref, err := mergeGit(ctx, repo, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", d.Incoming)
	if err != nil {
		return mergeParents{}, err
	}
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "refs/remotes/") {
		return mergeParents{}, errors.New("merge provenance: incoming must name a remote-tracking ref")
	}
	tip, err := mergeGit(ctx, repo, "rev-parse", "--verify", "--end-of-options", fmt.Sprintf("%s^{commit}", ref))
	if err != nil {
		return mergeParents{}, err
	}
	pinned, err := mergeGit(ctx, repo, "rev-parse", "--verify", "--end-of-options", fmt.Sprintf("%s^{commit}", d.IncomingSHA))
	if err != nil {
		return mergeParents{}, err
	}
	if strings.TrimSpace(head) != d.SHA || strings.TrimSpace(pinned) != d.IncomingSHA || d.IncomingSHA != strings.TrimSpace(string(data)) {
		return mergeParents{}, errors.New("merge provenance: HEAD or MERGE_HEAD does not match the requested parents")
	}
	if _, err := mergeGit(ctx, repo, "merge-base", "--is-ancestor", "--end-of-options", d.IncomingSHA, strings.TrimSpace(tip)); err != nil {
		return mergeParents{}, fmt.Errorf("merge provenance: remote ref ancestry does not match the requested parents: %w", err)
	}
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(gitDir), "MERGE_AUTOSTASH")); !errors.Is(err, os.ErrNotExist) {
		return mergeParents{}, errors.New("merge provenance: autostash merges are not supported")
	}
	return mergeParents{Repo: repo, GitDir: strings.TrimSpace(gitDir), Head: d.SHA, Incoming: d.IncomingSHA, Ref: ref}, nil
}

func proveMergeWork(ctx context.Context, d MergeWorkData, receipt mergeReceipt) error {
	parents, state := receipt.Parents, receipt.State
	protected := append(receipt.QA.AllOwnedFiles(), receipt.IncomingQA.allFiles()...)
	scratch, err := filepath.Abs(filepath.Join(RunFolder(d.Base), "work-merge"))
	if err != nil {
		return fmt.Errorf("cannot resolve merge scratch folder: %w", err)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return fmt.Errorf("cannot create merge scratch folder: %w", err)
	}
	dir, err := os.MkdirTemp(scratch, "work-merge-")
	if err != nil {
		return fmt.Errorf("cannot create merge reconstruction: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove merge reconstruction %s", dir)
		}
	}()
	if _, err := mergeGit(ctx, parents.Repo, "clone", "--quiet", "--shared", "--no-checkout", "--", parents.Repo, dir); err != nil {
		return err
	}
	if _, err := mergeGit(ctx, dir, "checkout", "--quiet", "--detach", parents.Head); err != nil {
		return err
	}
	if _, err := mergeGit(ctx, dir, "update-ref", parents.Ref, parents.Incoming); err != nil {
		return err
	}
	// the ref spelling determines conflict-marker labels; an unsupported merge style fails closed on byte comparison.
	_, mergeErr := mergeGit(ctx, dir, "merge", "--no-commit", "--no-ff", d.Incoming)
	var exit *exec.ExitError
	if mergeErr != nil && (!errors.As(mergeErr, &exit) || exit.ExitCode() != 1) {
		return fmt.Errorf("cannot reconstruct merge: %w", mergeErr)
	}
	auto, err := readMergeWork(ctx, dir, protected)
	if err != nil {
		return err
	}
	if state.Index != auto.Index {
		return errors.New("merge provenance: index differs from Git's automatic merge; only the parent may stage")
	}
	for _, f := range unionWorkFiles(state.Files, auto.Files) {
		if slices.ContainsFunc(protected, func(q string) bool { return SameFile(q, f) }) && state.Files[f] != auto.Files[f] {
			return fmt.Errorf("merge provenance: protected QA working file differs from Git's automatic merge: %s", f)
		}
	}
	return nil
}

func readMergeWork(ctx context.Context, repo string, protected []string) (mergeWorkState, error) {
	index, err := mergeGit(ctx, repo, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return mergeWorkState{}, err
	}
	others, err := mergeGit(ctx, repo, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return mergeWorkState{}, err
	}
	names := append(slices.Clone(protected), strings.Split(others, "\x00")...)
	for _, entry := range strings.Split(index, "\x00") {
		if _, name, ok := strings.Cut(entry, "\t"); ok {
			names = append(names, name)
		}
	}
	state := mergeWorkState{Index: index, Files: map[string]workFile{}}
	for _, name := range names {
		if name == "" {
			continue
		}
		if !cleanFilePath(name) {
			return mergeWorkState{}, fmt.Errorf("unsafe merge file path %q", name)
		}
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			info, err := os.Lstat(filepath.Join(repo, parent))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return mergeWorkState{}, fmt.Errorf("cannot inspect merge folder %s: %w", parent, err)
			}
			if !info.IsDir() {
				return mergeWorkState{}, fmt.Errorf("merge path has a non-directory parent: %s", name)
			}
		}
		path := filepath.Join(repo, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			state.Files[name] = workFile{}
			continue
		}
		if err != nil {
			return mergeWorkState{}, fmt.Errorf("cannot inspect merge file %s: %w", name, err)
		}
		var body []byte
		mode := "100644"
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, readErr := os.Readlink(path)
			body, err, mode = []byte(target), readErr, "120000"
		case info.Mode().IsRegular():
			body, err = os.ReadFile(path)
			if info.Mode()&0o111 != 0 {
				mode = "100755"
			}
		default:
			return mergeWorkState{}, fmt.Errorf("unsupported merge file type: %s", name)
		}
		if err != nil {
			return mergeWorkState{}, fmt.Errorf("cannot read merge file %s: %w", name, err)
		}
		state.Files[name] = workFile{Mode: mode, Digest: fmt.Sprintf("%x", sha256.Sum256(body))}
	}
	return state, nil
}

func mergeWorkChanges(ctx context.Context, d WorkData) ([]string, error) {
	decoded, err := hex.DecodeString(d.Baseline)
	if err != nil || len(decoded) != sha256.Size || d.Role != RoleQA {
		return nil, errors.New("merge baseline needs a parent-issued authentication token and the qa role")
	}
	body, err := os.ReadFile(filepath.Join(RunFolder(d.Base), "work-merge", fmt.Sprintf("%s.json", d.Baseline)))
	if err != nil {
		return nil, fmt.Errorf("cannot read merge baseline: %w", err)
	}
	var receipt mergeReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		return nil, fmt.Errorf("cannot parse merge baseline: %w", err)
	}
	parents, err := readMergeParents(ctx, MergeWorkData{Repo: d.Repo, Base: d.Base, SHA: d.SHA, Incoming: receipt.Parents.Ref, IncomingSHA: receipt.Parents.Incoming})
	if err != nil {
		return nil, err
	}
	if parents != receipt.Parents {
		return nil, errors.New("merge baseline belongs to different parents or repo")
	}
	key, err := mergeWorkKey(parents.GitDir, false)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	if !hmac.Equal(mac.Sum(nil), decoded) {
		return nil, errors.New("merge baseline content does not match its authentication token")
	}
	if receipt.IncomingQA == nil {
		return nil, errors.New("merge baseline lacks verified incoming QA ownership; the parent must capture before any QA mission")
	}
	qa, err := LoadQATestManifest(d.Base)
	if err != nil {
		return nil, err
	}
	for i, old := range [][]string{receipt.QA.Files, receipt.QA.SupplementaryFiles} {
		current := [][]string{qa.Files, qa.SupplementaryFiles}[i]
		for _, f := range old {
			if !slices.ContainsFunc(current, func(q string) bool { return SameFile(q, f) }) {
				return nil, fmt.Errorf("merge baseline QA ownership was dropped or moved: %s", f)
			}
		}
	}
	for i, old := range [][]QATest{receipt.QA.Tests, receipt.QA.SupplementaryTests} {
		current := [][]QATest{qa.Tests, qa.SupplementaryTests}[i]
		for _, t := range old {
			if !slices.ContainsFunc(current, func(q QATest) bool { return SameQATest(q, t) }) {
				if i == 1 {
					retired, err := mergeUpstreamRemovedTest(ctx, parents, t)
					if err != nil {
						return nil, err
					}
					if retired {
						continue
					}
				}
				return nil, fmt.Errorf("merge baseline QA test ownership was dropped or moved: %s in %s", t.Name, t.File)
			}
		}
	}
	for _, f := range receipt.IncomingQA.Files {
		inProofFile := slices.ContainsFunc(qa.Files, func(q string) bool { return SameFile(q, f) })
		inSuppFile := slices.ContainsFunc(qa.SupplementaryFiles, func(q string) bool { return SameFile(q, f) })
		inProofTest := slices.ContainsFunc(qa.Tests, func(q QATest) bool { return SameFile(q.File, f) })
		if !inProofFile && !inSuppFile {
			if slices.ContainsFunc(receipt.QA.Tests, func(q QATest) bool { return SameFile(q.File, f) }) {
				continue
			}
			gone, err := mergeLeavesDeleted(ctx, parents, f)
			if err != nil {
				return nil, err
			}
			if gone {
				continue
			}
			if slices.ContainsFunc(slices.Concat(receipt.QA.Tests, receipt.QA.SupplementaryTests), func(q QATest) bool { return SameFile(q.File, f) }) {
				base, err := mergeGit(ctx, parents.Repo, "merge-base", parents.Head, parents.Incoming)
				if err != nil {
					return nil, fmt.Errorf("cannot find the merge base of the recorded parents: %w", err)
				}
				upstream, err := mergeGit(ctx, parents.Repo, "diff", "--no-renames", "--name-only", strings.TrimSpace(base), parents.Incoming, "--", f)
				if err != nil {
					return nil, fmt.Errorf("cannot compare incoming QA path %s with the merge base: %w", f, err)
				}
				if strings.TrimSpace(upstream) == "" {
					continue
				}
			}
			return nil, fmt.Errorf("incoming QA ownership is missing: %s", f)
		}
		alreadyWholeProof := slices.ContainsFunc(receipt.QA.Files, func(q string) bool { return SameFile(q, f) })
		if !alreadyWholeProof && (inProofFile || inProofTest || !inSuppFile) {
			return nil, fmt.Errorf("new incoming QA file must be supplementary: %s", f)
		}
	}
	var foldedFiles []string
	for _, t := range receipt.IncomingQA.Tests {
		inProof := slices.ContainsFunc(qa.Files, func(q string) bool { return SameFile(q, t.File) }) ||
			slices.ContainsFunc(qa.Tests, func(q QATest) bool { return SameQATest(q, t) })
		inSupp := slices.ContainsFunc(qa.SupplementaryFiles, func(q string) bool { return SameFile(q, t.File) }) ||
			slices.ContainsFunc(qa.SupplementaryTests, func(q QATest) bool { return SameQATest(q, t) })
		if !inProof && !inSupp {
			gone, err := mergeLeavesDeleted(ctx, parents, t.File)
			if err != nil {
				return nil, err
			}
			if gone {
				continue
			}
			retired, err := mergeUpstreamRemovedTest(ctx, parents, t)
			if err != nil {
				return nil, err
			}
			if retired {
				continue
			}
			successor, ok := foldedSuccessor(parents.Repo, qa, t)
			if !ok {
				gone, err := mergeLeavesTestDeleted(ctx, parents, t)
				if err != nil {
					return nil, err
				}
				if gone {
					continue
				}
				return nil, fmt.Errorf("incoming QA test ownership is missing: %s in %s", t.Name, t.File)
			}
			foldedFiles = append(foldedFiles, t.File)
			inProof = slices.ContainsFunc(qa.Tests, func(q QATest) bool { return SameQATest(q, successor) })
			inSupp = slices.ContainsFunc(qa.SupplementaryTests, func(q QATest) bool { return SameQATest(q, successor) })
		}
		alreadyProof := slices.ContainsFunc(receipt.QA.Files, func(q string) bool { return SameFile(q, t.File) }) ||
			slices.ContainsFunc(receipt.QA.Tests, func(q QATest) bool { return SameQATest(q, t) })
		if !alreadyProof && (inProof || !inSupp) {
			return nil, fmt.Errorf("new incoming QA test must be supplementary: %s in %s", t.Name, t.File)
		}
	}
	state, err := readMergeWork(ctx, parents.Repo, qa.AllOwnedFiles())
	if err != nil {
		return nil, err
	}
	if state.Index != receipt.State.Index {
		return nil, errors.New("merge baseline index changed: only the parent may stage after both role checks")
	}
	tree, err := mergeGit(ctx, parents.Repo, "ls-tree", "-r", "-z", "--full-tree", parents.Head)
	if err != nil {
		return nil, fmt.Errorf("cannot bind preserved QA inputs to the original head: %w", err)
	}
	ownedFiles := receipt.QA.AllOwnedFiles()
	var unpreserved []string
	for _, entry := range strings.Split(tree, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[1] != "blob" {
			continue
		}
		owned := slices.IndexFunc(ownedFiles, func(f string) bool { return SameFile(f, path) })
		if owned < 0 {
			continue
		}
		original, recorded := receipt.State.Files[path]
		if !recorded {
			original = receipt.State.Files[ownedFiles[owned]]
		}
		if original.Mode != "" {
			continue
		}
		body, err := mergeGit(ctx, parents.Repo, "show", fmt.Sprintf("%s:%s", parents.Head, path))
		if err != nil {
			return nil, fmt.Errorf("cannot read original QA input %s: %w", path, err)
		}
		if state.Files[path] != (workFile{Mode: fields[0], Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}) {
			unpreserved = append(unpreserved, path)
		}
	}
	if len(unpreserved) > 0 {
		return nil, fmt.Errorf("merge baseline requires exact original QA inputs at %s; missing or changed: %s; an incoming deletion or folded test is not proof-preservation authority", parents.Head, strings.Join(unpreserved, ", "))
	}
	var changed []string
	for _, f := range unionWorkFiles(receipt.State.Files, state.Files) {
		folded := slices.ContainsFunc(foldedFiles, func(q string) bool { return SameFile(q, f) }) && state.Files[f] == (workFile{})
		if receipt.State.Files[f] != state.Files[f] && !folded {
			changed = append(changed, f)
		}
	}
	return changed, nil
}

// mergeLeavesDeleted reports an incoming path that the merge does not bring back: absent at the recorded head and
// in the working tree, and unchanged upstream since the merge base.
func mergeLeavesDeleted(ctx context.Context, parents mergeParents, path string) (bool, error) {
	atHead, err := mergeGit(ctx, parents.Repo, "ls-tree", "--full-tree", "--name-only", parents.Head, "--", path)
	if err != nil {
		return false, fmt.Errorf("cannot read incoming QA path %s at the recorded head: %w", path, err)
	}
	if strings.TrimSpace(atHead) != "" {
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(parents.Repo, path)); !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	base, err := mergeGit(ctx, parents.Repo, "merge-base", parents.Head, parents.Incoming)
	if err != nil {
		return false, fmt.Errorf("cannot find the merge base of the recorded parents: %w", err)
	}
	changed, err := mergeGit(ctx, parents.Repo, "diff", "--no-renames", "--name-only", strings.TrimSpace(base), parents.Incoming, "--", path)
	if err != nil {
		return false, fmt.Errorf("cannot compare incoming QA path %s with the merge base: %w", path, err)
	}
	return strings.TrimSpace(changed) == "", nil
}

// mergeUpstreamRemovedTest reports a supplementary test that the incoming side removed on purpose: the test exists at
// the merge base, its file still exists at the incoming commit without it, and the merged working tree lacks it too.
// A deliberate removal on the default branch retires the imported ownership; the run's own proof tests never retire.
func mergeUpstreamRemovedTest(ctx context.Context, parents mergeParents, test QATest) (bool, error) {
	base, err := mergeGit(ctx, parents.Repo, "merge-base", parents.Head, parents.Incoming)
	if err != nil {
		return false, fmt.Errorf("cannot find the merge base of the recorded parents: %w", err)
	}
	atBase, err := mergeGit(ctx, parents.Repo, "show", fmt.Sprintf("%s:%s", strings.TrimSpace(base), test.File))
	if err != nil {
		return false, nil
	}
	if _, err := ExtractTest(test.File, atBase, test.Name); err != nil {
		return false, nil
	}
	incoming, err := mergeGit(ctx, parents.Repo, "show", fmt.Sprintf("%s:%s", parents.Incoming, test.File))
	if err != nil {
		return false, nil
	}
	if _, err := ExtractTest(test.File, incoming, test.Name); err == nil {
		return false, nil
	}
	merged, err := os.ReadFile(filepath.Join(parents.Repo, test.File))
	if err != nil {
		return false, nil
	}
	_, err = ExtractTest(test.File, string(merged), test.Name)
	return err != nil, nil
}

// mergeLeavesTestDeleted reports an incoming test that the merge does not bring back: its body is equal at the merge
// base and the incoming commit, and the test is absent at the recorded head and in the working tree.
func mergeLeavesTestDeleted(ctx context.Context, parents mergeParents, test QATest) (bool, error) {
	base, err := mergeGit(ctx, parents.Repo, "merge-base", parents.Head, parents.Incoming)
	if err != nil {
		return false, fmt.Errorf("cannot find the merge base of the recorded parents: %w", err)
	}
	var bodies []string
	for _, commit := range []string{strings.TrimSpace(base), parents.Incoming} {
		content, err := mergeGit(ctx, parents.Repo, "show", fmt.Sprintf("%s:%s", commit, test.File))
		if err != nil {
			return false, nil
		}
		body, err := ExtractTest(test.File, content, test.Name)
		if err != nil {
			return false, nil
		}
		bodies = append(bodies, body)
	}
	if bodies[0] != bodies[1] {
		return false, nil
	}
	atHead, err := mergeGit(ctx, parents.Repo, "ls-tree", "--full-tree", "--name-only", parents.Head, "--", test.File)
	if err != nil {
		return false, fmt.Errorf("cannot read incoming QA test file %s at the recorded head: %w", test.File, err)
	}
	if strings.TrimSpace(atHead) != "" {
		content, err := mergeGit(ctx, parents.Repo, "show", fmt.Sprintf("%s:%s", parents.Head, test.File))
		if err != nil {
			return false, fmt.Errorf("cannot read incoming QA test file %s at the recorded head: %w", test.File, err)
		}
		if _, err := ExtractTest(test.File, content, test.Name); !errors.Is(err, errTestNotFound) {
			return false, nil
		}
	}
	merged, err := os.ReadFile(filepath.Join(parents.Repo, test.File))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read incoming QA test file %s in the merged tree: %w", test.File, err)
	}
	_, err = ExtractTest(test.File, string(merged), test.Name)
	return errors.Is(err, errTestNotFound), nil
}

// foldedSuccessor finds the registration of an incoming QA test that QA folded into another file: its original file is
// gone from the working tree, and the manifest registers the same test name, bare or class-qualified, in a file that exists.
func foldedSuccessor(repo string, qa QATests, incoming QATest) (QATest, bool) {
	if _, err := os.Lstat(filepath.Join(repo, incoming.File)); !errors.Is(err, fs.ErrNotExist) {
		return QATest{}, false
	}
	for _, q := range slices.Concat(qa.Tests, qa.SupplementaryTests) {
		if SameFile(q.File, incoming.File) || (q.Name != incoming.Name && !strings.HasSuffix(q.Name, fmt.Sprintf(".%s", incoming.Name))) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(repo, q.File)); err == nil {
			return q, true
		}
	}
	return QATest{}, false
}

// MergeImport is the QA ownership that one authenticated work-merge receipt froze as imported from its merged commit.
type MergeImport struct {
	Incoming string
	Files    []string
	Tests    []QATest
}

// MergeImports lists the incoming QA ownership of every work-merge receipt of the run that belongs to repo and
// authenticates with the repo's private merge key; any other receipt grants nothing.
func MergeImports(ctx context.Context, base, repo string) ([]MergeImport, error) {
	entries, err := os.ReadDir(filepath.Join(RunFolder(base), "work-merge"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list merge receipts: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve merge repo: %w", err)
	}
	gitDir, err := mergeGit(ctx, resolved, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	key, err := mergeWorkKey(strings.TrimSpace(gitDir), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var imports []MergeImport
	for _, entry := range entries {
		token, ok := strings.CutSuffix(entry.Name(), ".json")
		decoded, decodeErr := hex.DecodeString(token)
		if !ok || decodeErr != nil || len(decoded) != sha256.Size || !entry.Type().IsRegular() {
			continue
		}
		body, err := os.ReadFile(filepath.Join(RunFolder(base), "work-merge", entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("cannot read merge receipt: %w", err)
		}
		mac := hmac.New(sha256.New, key)
		mac.Write(body)
		var receipt mergeReceipt
		if !hmac.Equal(mac.Sum(nil), decoded) || json.Unmarshal(body, &receipt) != nil || receipt.IncomingQA == nil ||
			receipt.Parents.Repo != resolved || receipt.Parents.GitDir != strings.TrimSpace(gitDir) {
			continue
		}
		imports = append(imports, MergeImport{Incoming: receipt.Parents.Incoming, Files: receipt.IncomingQA.Files, Tests: receipt.IncomingQA.Tests})
	}
	return imports, nil
}

func incomingMergeQA(ctx context.Context, d MergeWorkData, parents mergeParents) (*incomingMergeOwnership, error) {
	if d.IncomingQATests == "" {
		return nil, errors.New("incoming QA ownership needs the parent's independently checked incoming manifest")
	}
	qa, err := loadQATestManifest(d.IncomingQATests)
	if err != nil {
		return nil, fmt.Errorf("cannot read incoming QA ownership: %w", err)
	}
	tree, err := mergeGit(ctx, parents.Repo, "ls-tree", "-r", "-z", "--full-tree", parents.Incoming)
	if err != nil {
		return nil, err
	}
	var tracked []string
	for _, entry := range strings.Split(tree, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if ok && len(fields) == 3 && fields[1] == "blob" {
			tracked = append(tracked, path)
		}
	}
	resolve := func(f string) (string, error) {
		i := slices.IndexFunc(tracked, func(path string) bool { return SameFile(path, f) })
		if i == -1 {
			return "", fmt.Errorf("incoming QA file %q is not a tracked file of incoming commit %s", f, parents.Incoming)
		}
		return tracked[i], nil
	}
	incoming := &incomingMergeOwnership{Files: []string{}, Tests: []QATest{}}
	for _, f := range append(slices.Clone(qa.Files), qa.SupplementaryFiles...) {
		resolved, err := resolve(f)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(incoming.Files, func(e string) bool { return SameFile(e, resolved) }) {
			incoming.Files = append(incoming.Files, resolved)
		}
	}
	for _, t := range append(slices.Clone(qa.Tests), qa.SupplementaryTests...) {
		resolved, err := resolve(t.File)
		if err != nil {
			return nil, err
		}
		entry := QATest{File: resolved, Name: t.Name}
		if !slices.ContainsFunc(incoming.Tests, func(e QATest) bool { return SameQATest(e, entry) }) {
			incoming.Tests = append(incoming.Tests, entry)
		}
	}
	slices.Sort(incoming.Files)
	return incoming, nil
}

func mergeWorkKey(gitDir string, create bool) ([]byte, error) {
	path := filepath.Join(gitDir, "autopilot-work-merge.key")
	if create {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			key := make([]byte, sha256.Size)
			if _, err := rand.Read(key); err != nil {
				if closeErr := f.Close(); closeErr != nil {
					return nil, fmt.Errorf("cannot close merge baseline key: %w", closeErr)
				}
				return nil, fmt.Errorf("cannot generate merge baseline key: %w", err)
			}
			_, writeErr := f.Write(key)
			closeErr := f.Close()
			if writeErr != nil {
				return nil, fmt.Errorf("cannot write merge baseline key: %w", writeErr)
			}
			if closeErr != nil {
				return nil, fmt.Errorf("cannot close merge baseline key: %w", closeErr)
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("cannot create merge baseline key: %w", err)
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot inspect merge baseline key: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() != sha256.Size {
		return nil, errors.New("merge baseline key must be a private regular 32-byte file")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read merge baseline key: %w", err)
	}
	return key, nil
}

func unionWorkFiles(a, b map[string]workFile) []string {
	names := make([]string, 0, len(a)+len(b))
	for name := range a {
		names = append(names, name)
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func mergeGit(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "rerere.enabled=false"}, args...)...)
	cmd.Dir = repo
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=autopilot", "GIT_AUTHOR_EMAIL=autopilot@localhost", "GIT_COMMITTER_NAME=autopilot", "GIT_COMMITTER_EMAIL=autopilot@localhost")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("merge git %s: %s: %w", args[0], strings.TrimSpace(stderr.String()), err)
	}
	return string(out), nil
}
