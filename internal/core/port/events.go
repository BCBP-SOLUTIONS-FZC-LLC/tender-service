package port

import (
	"context"

	"github.com/google/uuid"
)

type Event struct {
	Type        string
	TenantID    uuid.UUID
	OrderingKey uuid.UUID
	Subject     string
	Payload     any
	Job         string
}

type Outbox interface {
	Enqueue(ctx context.Context, events ...Event) error
}
