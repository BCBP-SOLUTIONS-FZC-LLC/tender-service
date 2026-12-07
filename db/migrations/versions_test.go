package migrations

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
)

func TestLatestIsTheHighestUpMigration(t *testing.T) {
	files := fstest.MapFS{
		"000001_initial.up.sql":   {},
		"000001_initial.down.sql": {},
		"000003_later.up.sql":     {},
		"000003_later.down.sql":   {},
		"000002_middle.up.sql":    {},
		"embed.go":                {},
	}
	assert.Equal(t, uint(3), latest(files))
	assert.Zero(t, latest(fstest.MapFS{}))
}

func TestSupportedRunsFromTheImagesLatestThroughTheWindow(t *testing.T) {
	r := Supported()
	assert.Equal(t, Latest(), r.Min)
	assert.Equal(t, Latest()+Window, r.Max)
	assert.NotZero(t, r.Min, "the image embeds its migrations")

	assert.False(t, r.Contains(r.Min-1), "a schema older than the image's own migrations")
	assert.True(t, r.Contains(r.Min))
	assert.True(t, r.Contains(r.Max))
	assert.False(t, r.Contains(r.Max+1), "a schema newer than the window")
}
