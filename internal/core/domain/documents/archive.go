package documents

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Quarantine reasons of a refused archive (§7.2.3 steps 2, 4 and 5).
const (
	ArchiveUnreadable    = "archive_unreadable"
	ArchiveUnsafePath    = "archive_unsafe_path"
	ArchiveInvalidName   = "archive_invalid_name"
	ArchiveNameCollision = "archive_name_collision"
	ArchiveEncrypted     = "archive_encrypted_entry"
	ArchiveLink          = "archive_link"
	ArchiveTooManyFiles  = "archive_too_many_entries"
	ArchiveTooLarge      = "archive_too_large"
	ArchiveRatioExceeded = "archive_ratio_exceeded"
	ArchiveFailed        = "archive_expansion_failed"
)

// ArchiveEntry is one central-directory record of an archive.
type ArchiveEntry struct {
	Name           string
	Dir            bool
	Encrypted      bool
	Link           bool
	Size           uint64
	CompressedSize uint64
}

type ArchiveLimits struct {
	MaxEntries       int
	MaxExpandedBytes uint64
	MaxRatio         uint64
}

var fold = cases.Fold()

// CheckArchive checks a whole central directory before anything is extracted. It returns the
// quarantine reason of the first refusal, or "" for an archive that may be expanded.
func CheckArchive(entries []ArchiveEntry, l ArchiveLimits) string {
	if len(entries) > l.MaxEntries {
		return ArchiveTooManyFiles
	}
	var total uint64
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if reason := checkEntry(e); reason != "" {
			return reason
		}
		total += e.Size
		if total > l.MaxExpandedBytes {
			return ArchiveTooLarge
		}
		key := fold.String(norm.NFC.String(strings.TrimSuffix(e.Name, "/")))
		if seen[key] {
			return ArchiveNameCollision
		}
		seen[key] = true
	}
	return ""
}

func checkEntry(e ArchiveEntry) string {
	switch {
	case e.Encrypted:
		return ArchiveEncrypted
	case e.Link:
		return ArchiveLink
	case strings.HasPrefix(e.Name, "/") || strings.Contains(e.Name, `\`) || hasDotDot(e.Name):
		return ArchiveUnsafePath
	case !validName(e.Name):
		return ArchiveInvalidName
	}
	return ""
}

func hasDotDot(name string) bool {
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func validName(name string) bool {
	if !utf8.ValidString(name) || strings.TrimSuffix(name, "/") == "" {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// SplitEntry gives an entry's folder path, absent at the top level, and its file name.
func SplitEntry(name string) (folder *string, file string) {
	dir, file := path.Split(norm.NFC.String(name))
	if dir = strings.TrimSuffix(dir, "/"); dir != "" {
		return &dir, file
	}
	return nil, file
}

// ExpansionLimit stops a streamed entry that inflates past its declared size, past the ratio to its
// compressed size, or past the archive's expanded total (§7.2.3 step 5).
type ExpansionLimit struct {
	Limits ArchiveLimits
	Total  uint64
}

func (x *ExpansionLimit) Check(e ArchiveEntry, inflated uint64) string {
	switch {
	case inflated > e.Size:
		return ArchiveTooLarge
	case e.CompressedSize > 0 && inflated > x.Limits.MaxRatio*e.CompressedSize:
		return ArchiveRatioExceeded
	case x.Total+inflated > x.Limits.MaxExpandedBytes:
		return ArchiveTooLarge
	}
	return ""
}
