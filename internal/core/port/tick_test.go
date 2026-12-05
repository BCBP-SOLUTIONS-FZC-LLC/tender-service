package port

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTickCallsTheLoopsTick(t *testing.T) {
	calls := 0
	ctx := WithTick(context.Background(), func() { calls++ })
	Tick(ctx)
	Tick(ctx)
	assert.Equal(t, 2, calls)
}

func TestTickOutsideALoopDoesNothing(t *testing.T) {
	assert.NotPanics(t, func() { Tick(context.Background()) })
}
