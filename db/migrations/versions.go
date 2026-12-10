package migrations

import (
	"io/fs"
	"strconv"
	"strings"
)

// Window is how many schema versions beyond the image's latest the image still runs against. A release after it adds
// at most one expand-only migration, so a rollback runs the previous image against the newer schema (§17.2 rule 6).
const Window = 1

// Range is the schema versions an image supports.
type Range struct{ Min, Max uint }

// Contains reports whether the schema version v is one the image supports.
func (r Range) Contains(v uint) bool { return v >= r.Min && v <= r.Max }

// Latest is the highest migration version the image embeds.
func Latest() uint { return latest(FS) }

// Supported is the schema versions the image runs against: from its own latest migration to Window versions beyond.
func Supported() Range {
	l := Latest()
	return Range{Min: l, Max: l + Window}
}

func latest(files fs.FS) uint {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return 0
	}
	var top uint
	for _, e := range entries {
		prefix, _, ok := strings.Cut(e.Name(), "_")
		if !ok || !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		if v, err := strconv.ParseUint(prefix, 10, 32); err == nil && uint(v) > top {
			top = uint(v)
		}
	}
	return top
}
