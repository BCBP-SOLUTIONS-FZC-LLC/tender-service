package port

import (
	"context"
	"io"
	"time"
)

// PackageObjectInfo is what a head of a package object reads.
type PackageObjectInfo struct {
	Size      int64
	VersionID string
	Metadata  map[string]string
}

// PackageObjects holds the encrypted archive and converted copies of a submission package in the artifact bucket (LLD §3.6), under
// keys derived from the package id (LLD §7.4.26 steps 5 and 7). A key never named is port.ErrObjectMissing.
type PackageObjects interface {
	// PutIfAbsent writes size bytes only when the key is free, and answers port.ErrObjectExists when it is not.
	PutIfAbsent(ctx context.Context, key string, body io.Reader, size int64, metadata map[string]string) error
	// Open reads the object from its first byte, with its metadata.
	Open(ctx context.Context, key string) (io.ReadCloser, map[string]string, error)
	// ReadRange reads length bytes of the stored object from offset.
	ReadRange(ctx context.Context, key string, offset, length int64) ([]byte, error)
	Head(ctx context.Context, key string) (PackageObjectInfo, error)
	// DeleteVersion removes one version of the key.
	DeleteVersion(ctx context.Context, key, versionID string) error
	// LockUntil holds the object's current version in compliance mode until the time (§7.4.15 step 20).
	LockUntil(ctx context.Context, key string, until time.Time) error
}
