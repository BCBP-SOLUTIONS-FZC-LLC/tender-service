package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// No run time is stored, so the window alone decides how long the hourly job may fail before a changed chain waits for
// the weekly pass.
func TestProjectionWindowCoversADayOfFailedRuns(t *testing.T) {
	assert.GreaterOrEqual(t, projectionWindow, 25*time.Hour)
}
