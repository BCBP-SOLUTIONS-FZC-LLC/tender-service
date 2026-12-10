package documents

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckArchive(t *testing.T) {
	limits := ArchiveLimits{MaxEntries: 3, MaxExpandedBytes: 100, MaxRatio: 10}
	file := func(name string) ArchiveEntry { return ArchiveEntry{Name: name, Size: 10, CompressedSize: 5} }
	tests := []struct {
		name    string
		entries []ArchiveEntry
		want    string
	}{
		{"a clean archive", []ArchiveEntry{{Name: "drawings/", Dir: true}, file("drawings/site.pdf"), file("boq.xlsx")}, ""},
		{"too many entries", []ArchiveEntry{file("a"), file("b"), file("c"), file("d")}, ArchiveTooManyFiles},
		{"an absolute path", []ArchiveEntry{file("/etc/passwd")}, ArchiveUnsafePath},
		{"a parent segment", []ArchiveEntry{file("a/../../b")}, ArchiveUnsafePath},
		{"a backslash", []ArchiveEntry{file(`a\b`)}, ArchiveUnsafePath},
		{"an encrypted entry", []ArchiveEntry{{Name: "x", Encrypted: true}}, ArchiveEncrypted},
		{"a link", []ArchiveEntry{{Name: "x", Link: true}}, ArchiveLink},
		{"a control character", []ArchiveEntry{file("a\x01b")}, ArchiveInvalidName},
		{"invalid UTF-8", []ArchiveEntry{file("a\xffb")}, ArchiveInvalidName},
		{"an expanded total too large", []ArchiveEntry{{Name: "a", Size: 60}, {Name: "b", Size: 60}}, ArchiveTooLarge},
		{"names equal after case folding", []ArchiveEntry{file("Site.pdf"), file("site.PDF")}, ArchiveNameCollision},
		{"names equal after NFC", []ArchiveEntry{file("café.pdf"), file("café.pdf")}, ArchiveNameCollision},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, CheckArchive(tt.entries, limits)) })
	}
}

func TestSplitEntry(t *testing.T) {
	folder, file := SplitEntry("drawings/civil/site.pdf")
	assert.Equal(t, "drawings/civil", *folder)
	assert.Equal(t, "site.pdf", file)
	folder, file = SplitEntry("boq.xlsx")
	assert.Nil(t, folder)
	assert.Equal(t, "boq.xlsx", file)
}

func TestExpansionLimit(t *testing.T) {
	x := ExpansionLimit{Limits: ArchiveLimits{MaxExpandedBytes: 100, MaxRatio: 10}, Total: 90}
	e := ArchiveEntry{Name: "a", Size: 50, CompressedSize: 2}
	assert.Equal(t, "", x.Check(e, 5))
	assert.Equal(t, ArchiveRatioExceeded, x.Check(e, 21), "more than ten times the compressed size")
	assert.Equal(t, ArchiveTooLarge, x.Check(ArchiveEntry{Size: 5, CompressedSize: 5}, 6), "more than the declared size")
	assert.Equal(t, ArchiveTooLarge, x.Check(ArchiveEntry{Size: 50, CompressedSize: 50}, 11), "past the expanded total")
}
