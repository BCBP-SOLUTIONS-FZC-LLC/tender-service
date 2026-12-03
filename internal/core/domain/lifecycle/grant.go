package lifecycle

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
)

var (
	ErrGrantExists  = errors.New("the user already holds a grant on the Tender")
	ErrGrantChanged = errors.New("the grant changed since it was read")
)

type AccessGrant struct {
	UserID        uuid.UUID
	Level         access.Level
	ExpiresAt     *time.Time
	Reason        *string
	GrantedBy     uuid.UUID
	CreatedAt     time.Time
	RecordVersion int64
}
