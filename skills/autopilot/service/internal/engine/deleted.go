package engine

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
	return DeletedTests{}, nil
}
