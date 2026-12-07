package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestNextEngineAction(t *testing.T) {
	inst := uuid.New()
	running, paused := PostureRunning, PosturePaused
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	other := day.Add(24 * time.Hour)
	tests := []struct {
		name   string
		stage  EngineStage
		status InstanceStatus
		want   EngineAction
	}{
		{name: "no instance, cancelled, start never sent (step 4)", stage: EngineStage{Wanted: PostureCancelled}, want: ActionApplyCancelled},
		{name: "no instance, cancelled, start sent (step 4)", stage: EngineStage{Wanted: PostureCancelled, StartSent: true}, want: ActionStart},
		{name: "no instance, paused, start sent (step 5)", stage: EngineStage{Wanted: PosturePaused, StartSent: true}, want: ActionStart},
		{name: "no instance, running (step 6)", stage: EngineStage{Wanted: PostureRunning}, want: ActionStart},
		{name: "instance ended on its own (step 9)", stage: EngineStage{InstanceID: &inst, Wanted: PostureRunning}, status: InstanceCompleted, want: ActionRecordEnded},
		{name: "wanted paused, already paused (step 10)", stage: EngineStage{InstanceID: &inst, Wanted: PosturePaused}, status: InstancePaused, want: ActionApplyPaused},
		{name: "wanted paused, running (step 10)", stage: EngineStage{InstanceID: &inst, Wanted: PosturePaused}, status: InstanceRunning, want: ActionPause},
		{name: "wanted paused, degraded (step 10)", stage: EngineStage{InstanceID: &inst, Wanted: PosturePaused}, status: InstanceDegraded, want: ActionPause},
		{name: "wanted running, paused (step 11)", stage: EngineStage{InstanceID: &inst, Wanted: PostureRunning}, status: InstancePaused, want: ActionResume},
		{name: "wanted running, running, applied differs (step 11)", stage: EngineStage{InstanceID: &inst, Wanted: PostureRunning, Applied: &paused}, status: InstanceRunning, want: ActionApplyRunning},
		{name: "wanted cancelled (step 12)", stage: EngineStage{InstanceID: &inst, Wanted: PostureCancelled}, status: InstanceRunning, want: ActionCancel},
		{name: "postures agree, base date moved (step 19)", stage: EngineStage{InstanceID: &inst, Wanted: PostureRunning, Applied: &running, BaseDate: &other, BaseDateApplied: &day}, status: InstanceRunning, want: ActionMoveBaseDate},
		{name: "first base date (step 19)", stage: EngineStage{InstanceID: &inst, Wanted: PostureRunning, Applied: &running, BaseDate: &day}, status: InstanceRunning, want: ActionMoveBaseDate},
		{name: "wanted paused, already paused, base date moved (step 19)", stage: EngineStage{InstanceID: &inst, Wanted: PosturePaused, Applied: &paused, BaseDate: &other, BaseDateApplied: &day}, status: InstancePaused, want: ActionMoveBaseDate},
		{name: "wanted paused, already paused, base date unchanged (step 10)", stage: EngineStage{InstanceID: &inst, Wanted: PosturePaused, Applied: &paused, BaseDate: &day, BaseDateApplied: &day}, status: InstancePaused, want: ActionApplyPaused},
		{name: "nothing to do", stage: EngineStage{InstanceID: &inst, Wanted: PostureRunning, Applied: &running, BaseDate: &day, BaseDateApplied: &day}, status: InstanceRunning, want: ActionNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NextEngineAction(tt.stage, tt.status))
		})
	}
}

func TestNextAttempt(t *testing.T) {
	p := RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24}
	now := time.Now()
	for attempts, want := range map[int]time.Duration{0: 15 * time.Second, 3: 120 * time.Second, 20: 15 * time.Minute} {
		got := p.NextAttempt(now, attempts).Sub(now)
		assert.InDelta(t, float64(want), float64(got), float64(want)*0.2+1, "attempt %d", attempts)
	}
}

func TestFinishedMove(t *testing.T) {
	cases := []struct {
		stageType, state string
		to               string
		ok               bool
	}{
		{StageGeneric, "in_progress", "completed", true},
		{"post_bid_award", "contracted", "completed", true},
		{"post_bid_award", "in_progress", "", false},
		{"bid_preparation", "in_progress", "", false},
		{StageGeneric, "cancelled", "", false},
	}
	for _, c := range cases {
		to, ok := FinishedMove(c.stageType, c.state)
		assert.Equal(t, c.ok, ok, c.stageType+"/"+c.state)
		assert.Equal(t, c.to, to)
	}
}
