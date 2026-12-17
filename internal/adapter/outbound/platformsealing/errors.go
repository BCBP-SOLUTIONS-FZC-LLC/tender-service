// Package platformsealing adapts the platform-sealing library to the service's ports: the sealing key, the timestamp
// service, the record seal and the PDF seal (LLD §7.4.1, §16.16, §16.17). It is the one place that turns the library's
// error kinds into the service's error codes.
package platformsealing

import (
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealerr"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// mapError gives a library error the code the API answers with. A key service, certificate or augmentation failure and
// missing revocation evidence are 503 SEALING_UNAVAILABLE; a timestamp failure is 503 TIMESTAMP_UNAVAILABLE. An input the
// library refuses was built wrong by the service, and a verification or configuration kind has no place on a seal path,
// so each is INTERNAL_ERROR. An error that is not the library's passes through.
func mapError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sealerr.ErrSealingUnavailable), errors.Is(err, sealerr.ErrRevocationUnavailable):
		return errcode.Wrap(errcode.SealingUnavailable, "", err)
	case errors.Is(err, sealerr.ErrTimestampUnavailable):
		return errcode.Wrap(errcode.TimestampUnavailable, "", err)
	case errors.Is(err, sealerr.ErrInvalidInput), errors.Is(err, sealerr.ErrVerification), errors.Is(err, sealerr.ErrConfig):
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return err
}
