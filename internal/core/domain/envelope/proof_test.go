package envelope

import (
	"maps"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestProofOfTakesOnlyMetadataThatNamesTheKeyItsRowAndTheHash(t *testing.T) {
	bound := uuid.New()
	full := map[string]string{MetaWrappedKey: "vault:v3:k", MetaKeyVersion: "3", MetaBoundVersion: bound.String(), MetaContentHash: "h"}

	got, ok := ProofOf(full, "h")
	assert.True(t, ok)
	assert.Equal(t, Proof{WrappedKey: "vault:v3:k", KeyVersion: 3, BoundVersion: bound}, got)

	for name, change := range map[string]func(map[string]string){
		"no wrapped key":            func(m map[string]string) { delete(m, MetaWrappedKey) },
		"no key version":            func(m map[string]string) { delete(m, MetaKeyVersion) },
		"an unreadable key version": func(m map[string]string) { m[MetaKeyVersion] = "three" },
		"no bound version":          func(m map[string]string) { delete(m, MetaBoundVersion) },
		"an unreadable bound id":    func(m map[string]string) { m[MetaBoundVersion] = "x" },
		"another file's hash":       func(m map[string]string) { m[MetaContentHash] = "other" },
		"no hash":                   func(m map[string]string) { delete(m, MetaContentHash) },
	} {
		m := maps.Clone(full)
		change(m)
		_, ok := ProofOf(m, "h")
		assert.False(t, ok, name)
	}
}
