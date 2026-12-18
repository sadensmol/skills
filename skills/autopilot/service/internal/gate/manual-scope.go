package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
)

func (g *Gate) manualScope(ctx context.Context, d ManualPolicyData) (domain.ManualPolicyChange, error) {
	if d.Scope == nil || d.Previous.Repo != d.Repo || d.Previous.TestsSHA == "" || d.Previous.BaseSHA == "" {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope correction requires the existing repo proof", ErrRefused)
	}
	for _, claim := range d.Previous.CriteriaTests {
		if claim.Fixture != nil { return domain.ManualPolicyChange{}, fmt.Errorf("%w: fixture generations use their existing lifecycle", ErrRefused) }
	}
	if !shaPattern.MatchString(d.SHA) { return domain.ManualPolicyChange{}, fmt.Errorf("%w: --sha %q is not a commit SHA in lowercase hex", ErrRefused, d.SHA) }
	sha, err := git(ctx, d.Checkout, "rev-parse", "--verify", "--quiet", "--end-of-options", fmt.Sprintf("%s^{commit}", d.SHA))
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("%w: cannot resolve scope HEAD: %w", ErrRefused, err) }
	head, err := git(ctx, d.Checkout, "rev-parse", "HEAD")
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("%w: cannot read scope HEAD: %w", ErrRefused, err) }
	if head != sha { return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope HEAD is %s, not --sha %s", ErrRefused, head, sha) }
	if _, err := git(ctx, d.Checkout, "merge-base", "--is-ancestor", "--end-of-options", d.Previous.TestsSHA, sha); err != nil {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: original tests commit is not an ancestor of HEAD: %w", ErrRefused, err)
	}
	if _, err := redBase(ctx, d.Checkout, sha, d.Previous.BaseSHA); err != nil { return domain.ManualPolicyChange{}, err }
	current, err := os.ReadFile(filepath.Join(engine.RunFolder(d.RunBase), criteriaFile))
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read scope criteria: %w", err) }
	before := current
	applying := d.Scope.BeforeCriteria != ""
	if applying { before = []byte(d.Scope.BeforeCriteria) }
	for _, document := range [][]byte{before, []byte(d.Scope.Corrections)} {
		if err := uniqueScopeJSON(document); err != nil { return domain.ManualPolicyChange{}, err }
	}
	var criteria engine.Criteria
	if err := json.Unmarshal(before, &criteria); err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot decode scope criteria: %w", err) }
	qaBody, err := os.ReadFile(filepath.Join(engine.RunFolder(d.RunBase), "qa-tests.json"))
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read scope ownership: %w", err) }
	if err := uniqueScopeJSON(qaBody); err != nil { return domain.ManualPolicyChange{}, err }
	var qa engine.QATests
	if err := json.Unmarshal(qaBody, &qa); err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot decode scope ownership: %w", err) }
	r := &gateRun{d: RunData{Checkout: d.Checkout, RunBase: d.RunBase}, sha: sha}
	selected, err := r.qaFiles(ctx)
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot resolve scope QA files: %w", err) }
	dirs, err := testDirs(d.Checkout, "", d.Overrides, selected)
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot resolve scope test folder: %w", err) }
	det, err := g.d.Detect(dirs.Repo, d.Overrides)
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot detect scope test profile: %w", err) }
	problems := append(engine.ValidateCriteria(criteria, det.Language), engine.QAOwnershipProblems(criteria, qa)...)
	problems = append(problems, frozenTestProblems(criteria, d.Previous.CriteriaTests)...)
	if len(problems) != 0 { return domain.ManualPolicyChange{}, fmt.Errorf("%w: prior scope is not preserved: %s", ErrRefused, strings.Join(problems, "; ")) }
	var edits domain.ManualScopeEdits
	decoder := json.NewDecoder(strings.NewReader(d.Scope.Corrections))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&edits); err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot decode exact scope edits: %w", err) }
	if err := decoder.Decode(new(any)); err != io.EOF { return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope edit document contains trailing data", ErrRefused) }
	if len(edits.Changes) == 0 { return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope correction has no edits", ErrRefused) }
	after, err := scopeCriteria(before, edits)
	if err != nil { return domain.ManualPolicyChange{}, err }
	if applying && !bytes.Equal(current, after) { return domain.ManualPolicyChange{}, fmt.Errorf("%w: current criteria are not the exact previewed correction", ErrRefused) }
	var corrected engine.Criteria
	if err := json.Unmarshal(after, &corrected); err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot decode corrected scope: %w", err) }
	if problems := engine.ValidateCriteria(corrected, det.Language); len(problems) != 0 { return domain.ManualPolicyChange{}, fmt.Errorf("%w: corrected scope is invalid: %s", ErrRefused, strings.Join(problems, "; ")) }
	next := d.Previous
	next.CriteriaTests = slices.Clone(d.Previous.CriteriaTests)
	for i, claim := range next.CriteriaTests {
		if claim.Requirement != "manual" { continue }
		for _, criterion := range corrected.Criteria {
			if criterion.ID == claim.CriterionID {
				manual := manualRequirement(criterion)
				next.CriteriaTests[i].Manual, next.CriteriaTests[i].ManualCases = manual.Manual, manual.ManualCases
			}
		}
	}
	evidence := map[string]string{}
	wholeFiles := append(slices.Clone(d.Previous.QAFiles), qa.Files...)
	wholeFiles = append(wholeFiles, qa.SupplementaryFiles...)
	perTestByFile := map[string][]string{}
	for _, claim := range d.Previous.CriteriaTests {
		if claim.File == "" {
			continue
		}
		if claim.OwnedTest == "" {
			wholeFiles = append(wholeFiles, claim.File)
			continue
		}
		perTestByFile[claim.File] = append(perTestByFile[claim.File], claim.OwnedTest)
	}
	isWhole := func(file string) bool {
		return slices.ContainsFunc(wholeFiles, func(w string) bool { return engine.SameFile(w, file) })
	}
	files := slices.Clone(wholeFiles)
	for file := range perTestByFile {
		if !isWhole(file) {
			files = append(files, file)
		}
	}
	slices.Sort(files)
	for _, file := range files {
		if _, exists := evidence[file]; exists { continue }
		if file == "." || !fs.ValidPath(file) { return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope evidence %q is not a repo-relative file", ErrRefused, file) }
		tree, err := gitRaw(ctx, d.Checkout, "ls-tree", "-z", sha, "--", file)
		if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read scope evidence entry %s: %w", file, err) }
		entry, name, ok := strings.Cut(tree, "\t")
		fields := strings.Fields(entry)
		if !ok || name != fmt.Sprintf("%s\x00", file) || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope evidence %s must be a regular committed file", ErrRefused, file)
		}
		originalTree, err := gitRaw(ctx, d.Checkout, "ls-tree", "-z", d.Previous.TestsSHA, "--", file)
		if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read original scope evidence entry %s: %w", file, err) }
		if isWhole(file) && tree != originalTree {
			return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope evidence %s changed since the original proof", ErrRefused, file)
		}
		index, err := gitRaw(ctx, d.Checkout, "ls-files", "--stage", "-z", "--", file)
		if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read scope evidence index %s: %w", file, err) }
		if index != fmt.Sprintf("%s %s 0\t%s\x00", fields[0], fields[2], file) { return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope evidence %s has a changed or missing index entry", ErrRefused, file) }
		path := d.Checkout
		parts := strings.Split(file, "/")
		for i, part := range parts {
			path = filepath.Join(path, part)
			info, err := os.Lstat(path)
			if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot inspect working scope evidence %s: %w", file, err) }
			if info.Mode()&os.ModeSymlink != 0 || i == len(parts)-1 && (!info.Mode().IsRegular() || (info.Mode().Perm()&0o111 != 0) != (fields[0] == "100755")) {
				return domain.ManualPolicyChange{}, fmt.Errorf("%w: working scope evidence %s has a symlink or changed file mode", ErrRefused, file)
			}
		}
		body, err := exec.CommandContext(ctx, "git", "-C", d.Checkout, "show", "--no-textconv", fmt.Sprintf("%s:%s", sha, file)).Output()
		if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot bind scope evidence %s: %w", file, err) }
		original, err := exec.CommandContext(ctx, "git", "-C", d.Checkout, "show", "--no-textconv", fmt.Sprintf("%s:%s", d.Previous.TestsSHA, file)).Output()
		if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read original evidence %s: %w", file, err) }
		if isWhole(file) {
			if !bytes.Equal(body, original) { return domain.ManualPolicyChange{}, fmt.Errorf("%w: frozen evidence %s changed since the original proof", ErrRefused, file) }
		} else {
			for _, ownedTest := range perTestByFile[file] {
				if err := engine.VerifyOwnedTestUnchanged(file, string(original), string(body), ownedTest); err != nil {
					return domain.ManualPolicyChange{}, fmt.Errorf("%w: frozen QA test %s in %s changed since the original proof: %v", ErrRefused, ownedTest, file, err)
				}
			}
		}
		working, err := os.ReadFile(filepath.Join(d.Checkout, filepath.FromSlash(file)))
		if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot recheck working evidence %s: %w", file, err) }
		if !bytes.Equal(working, body) { return domain.ManualPolicyChange{}, fmt.Errorf("%w: working scope evidence %s differs from its committed proof bytes", ErrRefused, file) }
		evidence[file] = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	scope := *d.Scope
	scope.BeforeCriteria, scope.AfterCriteria, scope.Ownership = string(before), string(after), string(qaBody)
	scope.BeforeHash, scope.AfterHash = fmt.Sprintf("%x", sha256.Sum256(before)), fmt.Sprintf("%x", sha256.Sum256(after))
	scope.Evidence = evidence
	return domain.ManualPolicyChange{IssueKey: d.IssueKey, Repo: d.Repo, SHA: sha, Checkout: d.Checkout, RunBase: d.RunBase, Reason: d.Reason,
		Previous: d.Previous, Next: next, Criteria: after, QA: qaBody, Scope: &scope}, nil
}

func (g *Gate) RequirePolicyMetadata(ctx context.Context, d RunData, verdict domain.Verdict) error {
	criteria, ownership, err := loadRunTests(d.RunBase)
	if err != nil { return fmt.Errorf("cannot read the current gate policy: %w", err) }
	r := &gateRun{d: d, sha: d.SHA}
	files, err := r.qaFiles(ctx)
	if err != nil { return fmt.Errorf("cannot resolve the publication QA files: %w", err) }
	dirs, err := testDirs(d.Checkout, "", d.Overrides, files)
	if err != nil { return fmt.Errorf("cannot resolve the publication test folder: %w", err) }
	det, err := g.d.Detect(dirs.Repo, d.Overrides)
	if err != nil { return fmt.Errorf("cannot detect the publication test profile: %w", err) }
	problems := append(engine.ValidateCriteria(criteria, det.Language), engine.QAOwnershipProblems(criteria, ownership)...)
	problems = append(problems, frozenTestProblems(criteria, d.Red.CriteriaTests)...)
	for _, criterion := range criteria.Criteria {
		if criterion.Pending != "" { problems = append(problems, fmt.Sprintf("%s remains a required pending integration", criterion.ID)) }
	}
	if len(problems) > 0 { return fmt.Errorf("%w: current policy requires a fresh gate: %s", ErrRefused, strings.Join(problems, "; ")) }
	if !reflect.DeepEqual(verdict.Manual, manualChecks(criteria)) || !reflect.DeepEqual(verdict.RedReProofs, d.Red.ReProofs) {
		return fmt.Errorf("%w: gate verdict does not bind the current manual policy and proof receipt; run a fresh gate", ErrRefused)
	}
	return nil
}

type scopeSpan struct { start int; end int; text []byte }

func scopeCriteria(before []byte, edits domain.ManualScopeEdits) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(before, &root); err != nil { return nil, fmt.Errorf("cannot read scope document: %w", err) }
	var rows []json.RawMessage
	if err := json.Unmarshal(root["criteria"], &rows); err != nil { return nil, fmt.Errorf("cannot read scope criterion rows: %w", err) }
	arrayAt, err := scopeRawOffset(before, root["criteria"])
	if err != nil { return nil, err }
	var spans []scopeSpan
	seen := map[string]bool{}
	for _, edit := range edits.Changes {
		if strings.TrimSpace(edit.Before) == "" || strings.TrimSpace(edit.After) == "" || edit.Before == edit.After { return nil, fmt.Errorf("%w: scope edit needs distinct nonempty before/after text", ErrRefused) }
		index := -1
		if edit.CaseIndex != nil { index = *edit.CaseIndex }
		if edit.Field != "manual_case" && (edit.CaseIndex != nil || edit.Kind != "") { return nil, fmt.Errorf("%w: case selectors only apply to existing manual cases", ErrRefused) }
		target := fmt.Sprintf("%s/%s/%d", edit.CriterionID, edit.Field, index)
		if seen[target] { return nil, fmt.Errorf("%w: duplicate scope field", ErrRefused) }
		seen[target] = true
		found := false
		for _, row := range rows {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(row, &object); err != nil { return nil, fmt.Errorf("cannot read scope criterion: %w", err) }
			var id string
			if err := json.Unmarshal(object["id"], &id); err != nil { return nil, fmt.Errorf("cannot read scope criterion id: %w", err) }
			if id != edit.CriterionID { continue }
			if found { return nil, fmt.Errorf("%w: duplicate criterion identity", ErrRefused) }
			found = true
			rowAt, err := scopeRawOffset(root["criteria"], row)
			if err != nil { return nil, err }
			field, base, relative := edit.Field, row, arrayAt + rowAt
			if field == "manual_case" {
				if edit.CaseIndex == nil || *edit.CaseIndex < 0 || edit.Kind == "" { return nil, fmt.Errorf("%w: manual case requires its existing index and kind", ErrRefused) }
				var cases []json.RawMessage
				if err := json.Unmarshal(object["manual_cases"], &cases); err != nil { return nil, fmt.Errorf("cannot read scope manual cases: %w", err) }
				if *edit.CaseIndex >= len(cases) { return nil, fmt.Errorf("%w: manual case index is missing", ErrRefused) }
				casesAt, err := scopeFieldOffset(row, "manual_cases", object["manual_cases"])
				if err != nil { return nil, err }
				caseAt, err := scopeRawOffset(object["manual_cases"], cases[*edit.CaseIndex])
				if err != nil { return nil, err }
				base, relative, field = cases[*edit.CaseIndex], relative + casesAt + caseAt, "check"
				var item engine.ManualCase
				if err := json.Unmarshal(base, &item); err != nil { return nil, fmt.Errorf("cannot read selected manual case: %w", err) }
				if string(item.Kind) != edit.Kind { return nil, fmt.Errorf("%w: manual case kind changed", ErrRefused) }
				if err := json.Unmarshal(base, &object); err != nil { return nil, fmt.Errorf("cannot read selected case fields: %w", err) }
			} else if field != "manual" && field != "pending" { return nil, fmt.Errorf("%w: scope correction may change only manual text or a pending reason", ErrRefused) }
			var old string
			if err := json.Unmarshal(object[field], &old); err != nil { return nil, fmt.Errorf("cannot read selected scope text: %w", err) }
			next := edit.After
			if field == "pending" {
				if strings.Count(old, edit.Before) != 1 { return nil, fmt.Errorf("%w: pending substring must match exactly once", ErrRefused) }
				next = strings.Replace(old, edit.Before, edit.After, 1)
			} else if old != edit.Before { return nil, fmt.Errorf("%w: scope before text does not match", ErrRefused) }
			at, err := scopeFieldOffset(base, field, object[field])
			if err != nil { return nil, err }
			encoded, err := json.Marshal(next)
			if err != nil { return nil, fmt.Errorf("cannot encode scope text: %w", err) }
			spans = append(spans, scopeSpan{start: relative + at, end: relative + at + len(object[field]), text: encoded})
		}
		if !found { return nil, fmt.Errorf("%w: scope criterion %s is missing", ErrRefused, edit.CriterionID) }
	}
	slices.SortFunc(spans, func(a, b scopeSpan) int { return b.start - a.start })
	after := slices.Clone(before)
	last := len(before)
	for _, span := range spans {
		if span.end > last { return nil, fmt.Errorf("%w: overlapping scope edits", ErrRefused) }
		after = append(append(append([]byte{}, after[:span.start]...), span.text...), after[span.end:]...)
		last = span.start
	}
	return after, nil
}

func scopeRawOffset(body, raw []byte) (int, error) {
	if len(raw) == 0 || bytes.Count(body, raw) != 1 { return 0, fmt.Errorf("%w: ambiguous scope JSON location", ErrRefused) }
	return bytes.Index(body, raw), nil
}

func scopeFieldOffset(body []byte, field string, raw []byte) (int, error) {
	pattern := regexp.MustCompile(fmt.Sprintf(`%q\s*:\s*%s`, field, regexp.QuoteMeta(string(raw))))
	matches := pattern.FindAllIndex(body, -1)
	if len(matches) != 1 { return 0, fmt.Errorf("%w: ambiguous scope field %s", ErrRefused, field) }
	return matches[0][1] - len(raw), nil
}

func uniqueScopeJSON(body []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value func() error
	value = func() error {
		token, err := decoder.Token()
		if err != nil { return fmt.Errorf("cannot read scope JSON: %w", err) }
		if token == json.Delim('{') {
			keys := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil { return fmt.Errorf("cannot read scope JSON key: %w", err) }
				name, ok := key.(string)
				if !ok || keys[name] { return fmt.Errorf("%w: duplicate or invalid scope JSON field", ErrRefused) }
				keys[name] = true
				if err := value(); err != nil { return err }
			}
			if _, err := decoder.Token(); err != nil { return fmt.Errorf("cannot close scope JSON object: %w", err) }
		} else if token == json.Delim('[') {
			for decoder.More() { if err := value(); err != nil { return err } }
			if _, err := decoder.Token(); err != nil { return fmt.Errorf("cannot close scope JSON array: %w", err) }
		}
		return nil
	}
	if err := value(); err != nil { return err }
	if _, err := decoder.Token(); err != io.EOF { return fmt.Errorf("%w: trailing scope JSON value", ErrRefused) }
	return nil
}
