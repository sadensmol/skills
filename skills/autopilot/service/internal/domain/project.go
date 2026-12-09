package domain

import "fmt"

// ProjectPriority orders the projects when the device is short of memory. The zero value is normal.
type ProjectPriority int

const (
	ProjectNormal ProjectPriority = iota
	ProjectLow
	ProjectHigh
	ProjectHighest
)

var projectPriorityNames = map[ProjectPriority]string{
	ProjectHighest: "highest", ProjectHigh: "high", ProjectNormal: "normal", ProjectLow: "low",
}

// ParseProjectPriority reads a project priority name: highest, high, normal or low; "" is normal.
func ParseProjectPriority(name string) (ProjectPriority, error) {
	if name == "" {
		return ProjectNormal, nil
	}
	for p, n := range projectPriorityNames {
		if n == name {
			return p, nil
		}
	}
	return ProjectNormal, fmt.Errorf("project priority %q is not one of highest, high, normal, low", name)
}

func (p ProjectPriority) String() string {
	return projectPriorityNames[p]
}

// projectPriorityRanks is the place of each priority from the top.
var projectPriorityRanks = map[ProjectPriority]int{ProjectHighest: 0, ProjectHigh: 1, ProjectNormal: 2, ProjectLow: 3}

// Before says whether p goes first when the device is short of memory.
func (p ProjectPriority) Before(o ProjectPriority) bool {
	return projectPriorityRanks[p] < projectPriorityRanks[o]
}
