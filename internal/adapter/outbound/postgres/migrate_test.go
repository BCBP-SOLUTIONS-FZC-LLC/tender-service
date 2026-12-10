package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrateNamesTheStepThatCouldNotConnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := Migrate(ctx, "postgres://tender@127.0.0.1:1/tender?sslmode=disable", fstest.MapFS{}, &recLog{})

	assert.ErrorContains(t, err, "outbox migrations", "the first step is the outbox schema, and it names itself")
}

type schemaGateLog struct {
	recLog
	mu     sync.Mutex
	fields []map[string]any
}

func (l *schemaGateLog) Error(m string, f map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recLog.Error(m, f)
	l.fields = append(l.fields, f)
}

func schemaGateReading(version uint, dirty bool, err error, log *schemaGateLog) *SchemaGate {
	return &SchemaGate{
		read:      func(context.Context) (uint, bool, error) { return version, dirty, err },
		supported: SchemaRange{Min: 3, Max: 4},
		log:       log,
	}
}

func TestSchemaGateAdmitsTheSupportedVersions(t *testing.T) {
	log := &schemaGateLog{}
	for _, v := range []uint{3, 4} {
		require.NoError(t, schemaGateReading(v, false, nil, log).Ping(context.Background()), "version %d", v)
	}
	assert.Empty(t, log.fields)
}

func TestSchemaGateRefusesAVersionOutsideTheRangeAndLogsTheVersions(t *testing.T) {
	for name, v := range map[string]uint{"older than the image": 2, "newer than the window": 5} {
		log := &schemaGateLog{}
		g := schemaGateReading(v, false, nil, log)

		err := g.Ping(context.Background())
		require.ErrorIs(t, err, ErrSchemaOutsideRange, name)
		require.Len(t, log.fields, 1, name)
		assert.Equal(t, map[string]any{"schema_version": v, "dirty": false, "supported_min": uint(3), "supported_max": uint(4)}, log.fields[0], name)

		require.ErrorIs(t, g.Ping(context.Background()), ErrSchemaOutsideRange, name)
		assert.Len(t, log.fields, 1, "%s: the versions are logged once while the state holds", name)
	}
}

func TestSchemaGateRefusesADirtySchemaInRange(t *testing.T) {
	log := &schemaGateLog{}
	assert.ErrorIs(t, schemaGateReading(3, true, nil, log).Ping(context.Background()), ErrSchemaOutsideRange)
	assert.Len(t, log.fields, 1)
}

func TestSchemaGateReturnsAFailedRead(t *testing.T) {
	down := errors.New("database down")
	err := schemaGateReading(0, false, down, &schemaGateLog{}).Ping(context.Background())
	assert.ErrorIs(t, err, down)
	assert.NotErrorIs(t, err, ErrSchemaOutsideRange)
}
