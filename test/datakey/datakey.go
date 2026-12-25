// Package datakey gives unit tests real data keys of platform-encryption. The library keeps a plain data key inside its
// own type, so a test cannot build one from bytes; it asks the library's test transit server instead (LLD §7.2.19).
package datakey

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/enctest"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/transit"
	"github.com/google/uuid"
)

const template = "test-document-{tenant_id}"

// Source issues and unwraps data keys of one tenant's document key on a test transit server.
type Source struct {
	tb     testing.TB
	client *transit.Client
	Tenant uuid.UUID
}

// NewSource starts a test transit server with the tenant's document key.
func NewSource(tb testing.TB) *Source {
	tb.Helper()
	fake := enctest.NewTransit(tb)
	token := filepath.Join(tb.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test-token"), 0o600); err != nil {
		tb.Fatal(err)
	}
	fake.AllowStaticToken("test-token", "test")
	tenant := uuid.New()
	fake.CreateKey(strings.ReplaceAll(template, "{tenant_id}", tenant.String()), true)
	client, err := transit.New(transit.Config{
		Addr: fake.URL(), CAFile: fake.CAFile(), Mount: fake.Mount(), TokenFile: token, Environment: "local",
		KeyTemplates: map[keys.Purpose]string{keys.PurposeDocuments: template},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return &Source{tb: tb, client: client, Tenant: tenant}
}

// Key issues a data key for the row; the test closes it.
func (s *Source) Key(row uuid.UUID) *envelope.DataKey {
	s.tb.Helper()
	key, err := envelope.NewDataKey(context.Background(), s.client, s.binding(row))
	if err != nil {
		s.tb.Fatal(err)
	}
	s.tb.Cleanup(key.Close)
	return key
}

// Unwrap opens a wrapped key of the row again, as a later reader does.
func (s *Source) Unwrap(row uuid.UUID, wrapped keys.WrappedKey) *envelope.DataKey {
	s.tb.Helper()
	key, err := envelope.Unwrap(context.Background(), s.client, s.binding(row), wrapped)
	if err != nil {
		s.tb.Fatal(err)
	}
	s.tb.Cleanup(key.Close)
	return key
}

// UnwrapForResume opens a wrapped key of the row with a key that can seal, as a resumed upload does.
func (s *Source) UnwrapForResume(row uuid.UUID, wrapped keys.WrappedKey) *envelope.DataKey {
	s.tb.Helper()
	key, err := envelope.UnwrapForResume(context.Background(), s.client, s.binding(row), wrapped)
	if err != nil {
		s.tb.Fatal(err)
	}
	s.tb.Cleanup(key.Close)
	return key
}

func (s *Source) binding(row uuid.UUID) keys.Binding {
	b, err := keys.NewBinding(s.Tenant, keys.PurposeDocuments, "document_version", row)
	if err != nil {
		s.tb.Fatal(err)
	}
	return b
}

// Closed reports whether the key was closed: an open key fails these 16 bytes as tampered, a closed one refuses the call.
func Closed(key *envelope.DataKey) bool {
	_, err := envelope.OpenPart(key, 1, make([]byte, envelope.TagSize))
	return encerr.ReasonOf(err) == encerr.ReasonInvalidInput
}

// New is one data key of a fresh source, for a test that needs a single key.
func New(tb testing.TB) *envelope.DataKey {
	tb.Helper()
	return NewSource(tb).Key(uuid.New())
}
