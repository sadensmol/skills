package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const deletedTestsFile = "deleted-tests.json"

type DeletedTest struct {
	JUnitName string `json:"junit_name"`
	Reason    string `json:"reason"`
	Kind      string `json:"kind,omitempty"`
	File      string `json:"file,omitempty"`
}

type DeletedTests struct {
	Deletions []DeletedTest `json:"deletions"`
}

func LoadDeletedTests(base string) (DeletedTests, error) {
	path := filepath.Join(RunFolder(base), deletedTestsFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return DeletedTests{}, fmt.Errorf("cannot read %s: %w", path, err)
	}
	var d DeletedTests
	if err := json.Unmarshal(data, &d); err != nil {
		return DeletedTests{}, fmt.Errorf("cannot parse %s: %w", path, err)
	}
	seen := map[string]bool{}
	for i, item := range d.Deletions {
		name := strings.TrimSpace(item.JUnitName)
		if name == "" {
			return DeletedTests{}, fmt.Errorf("%s: deletion %d has an empty junit_name", path, i)
		}
		reason := strings.TrimSpace(item.Reason)
		if reason == "" {
			return DeletedTests{}, fmt.Errorf("%s: deletion %q has an empty reason", path, name)
		}
		if seen[name] {
			return DeletedTests{}, fmt.Errorf("%s: duplicate junit_name %q", path, name)
		}
		seen[name] = true
		d.Deletions[i].JUnitName = name
		d.Deletions[i].Reason = reason
	}
	return d, nil
}
