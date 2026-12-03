package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type Instance struct {
	ID            uuid.UUID
	BusinessKey   string
	Status        lifecycle.InstanceStatus
	RecordVersion int64
}

type StartRequest struct {
	WorkflowVersionID uuid.UUID
	TenderID          uuid.UUID
	StageID           uuid.UUID
	OverrideMap       json.RawMessage
	BaseDate          *time.Time
	StartedBy         uuid.UUID
}

type EngineErrorKind int

const (
	EngineUnavailable EngineErrorKind = iota
	EngineRefused
	EngineForbidden
	EngineDuplicate
	EngineAlreadyTerminal
	EngineInvalidState
)

type EngineError struct {
	Kind EngineErrorKind
	Code string
	Err  error
}

func (e *EngineError) Error() string { return "workflow engine: " + e.Code }
func (e *EngineError) Unwrap() error { return e.Err }

func EngineErrorKindOf(err error) (EngineErrorKind, bool) {
	var e *EngineError
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

type WorkflowEngine interface {
	Start(ctx context.Context, tenantID uuid.UUID, req StartRequest) (Instance, error)
	Instance(ctx context.Context, tenantID, instanceID uuid.UUID) (Instance, error)
	FindByBusinessKey(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (Instance, bool, error)
	Pause(ctx context.Context, tenantID uuid.UUID, inst Instance) error
	Resume(ctx context.Context, tenantID uuid.UUID, inst Instance) error
	Cancel(ctx context.Context, tenantID uuid.UUID, inst Instance) error
	MoveBaseDate(ctx context.Context, tenantID uuid.UUID, inst Instance, baseDate time.Time) error
}
