package platformsealing

import (
	"context"
	"errors"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestMapErrorGivesEachLibraryKindItsCode(t *testing.T) {
	cause := errors.New("cause")
	cases := []struct {
		name string
		err  error
		code errcode.Code
	}{
		{"key service unavailable", sealerr.New(sealerr.ErrSealingUnavailable, sealerr.ReasonKeyService, cause), errcode.SealingUnavailable},
		{"revocation evidence unavailable", sealerr.New(sealerr.ErrRevocationUnavailable, sealerr.ReasonRevocationUnavailable, cause), errcode.SealingUnavailable},
		{"timestamp unavailable", sealerr.New(sealerr.ErrTimestampUnavailable, sealerr.ReasonTimestampUnreachable, cause), errcode.TimestampUnavailable},
		{"input the service built wrong", sealerr.New(sealerr.ErrInvalidInput, sealerr.ReasonInvalidInput, cause), errcode.InternalError},
		{"a verification kind on a seal path", &sealerr.VerifyError{Reason: sealerr.ReasonHashMismatch, Err: cause}, errcode.InternalError},
		{"a configuration kind at run time", sealerr.New(sealerr.ErrConfig, "", cause), errcode.InternalError},
		{"a deadline that ended a seal", sealerr.New(sealerr.ErrSealingUnavailable, sealerr.ReasonTimeout, context.DeadlineExceeded), errcode.SealingUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapError(tc.err)
			e, ok := errcode.As(got)
			require.True(t, ok)
			assert.Equal(t, tc.code, e.Code)
			assert.ErrorIs(t, got, tc.err, "the library's error stays in the chain for the log")
		})
	}
}

func TestMapErrorPassesAnythingElseThrough(t *testing.T) {
	assert.NoError(t, mapError(nil))
	other := errors.New("not the library's")
	assert.Same(t, other, mapError(other))
	already := errcode.New(errcode.ObjectStoreUnavailable, "")
	assert.Same(t, already, mapError(already))
}
