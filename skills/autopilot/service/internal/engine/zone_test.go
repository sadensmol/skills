package engine_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/engine"
)

func TestOutsideZones_ListsFilesOutsideEveryZone(t *testing.T) {
	zones := []string{"src/a/**", "docs/readme.md"}
	changed := []string{"src/a/x.go", "src/a/deep/y.go", "docs/readme.md", "src/b/z.go", "docs/other.md", "src/ax.go"}

	require.Equal(t, []string{"src/b/z.go", "docs/other.md", "src/ax.go"}, engine.OutsideZones(changed, zones))
}

func TestOutsideZones_StarZoneAllowsAll(t *testing.T) {
	require.Empty(t, engine.OutsideZones([]string{"a/b.go"}, []string{"*"}))
}
