//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/migrate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

import (
	"errors"
	"reflect"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"go.uber.org/mock/gomock"
)

const migrationCount = 1

// dbNow reads the database's own clock. A time the database set (now(), a default, a lease) is compared with this
// clock and never with the test host's, which can differ from the container's.
func dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now))
	return now
}

// assertDBTimeBetween checks that a time the database set from now() during a call lies between the database's clock
// read before the call and read after it, each moved by the offset the code adds.
func assertDBTimeBetween(t *testing.T, before, after time.Time, offset time.Duration, got time.Time, msg string) {
	t.Helper()
	assert.False(t, got.Before(before.Add(offset)), "%s: %v is before %v", msg, got, before.Add(offset))
	assert.False(t, got.After(after.Add(offset)), "%s: %v is after %v", msg, got, after.Add(offset))
}

func downRunner(dsn string) (func(context.Context) error, error) {
	r := &migrate.Runner{FS: migrations.FS, DSN: dsn}
	return func(ctx context.Context) error { return r.Down(ctx, migrationCount) }, nil
}

// lockHook runs a function once just before a transaction takes the Tender row lock, which is the point where a
// concurrent writer can slip in between a service's reads and its locked checks (LLD §10.2). locks counts the lock calls.
type lockHook struct {
	portlc.TenderAccess
	before func()
	locks  int
}

func (h *lockHook) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	h.locks++
	if f := h.before; f != nil {
		h.before = nil
		f()
	}
	return h.TenderAccess.Lock(ctx, tenantID, tenderID)
}

// faults makes one dependency call of a service fail. A dependency is wrapped by faulty: every call reaches the real
// implementation until the armed call, which fails with err without reaching it. calls counts the calls that can
// fail (those with an error result) in the order the service makes them.
type faults struct {
	ctrl   *gomock.Controller
	err    error
	mu     sync.Mutex
	armed  int
	calls  int
	fired  string
	except map[string]bool
}

func newFaults(t *testing.T) *faults {
	t.Helper()
	return &faults{ctrl: gomock.NewController(t), err: errors.New("injected dependency failure"), except: map[string]bool{}}
}

// spare keeps the named calls (Label.Method) out of the sweep, for a call that is meant to be swallowed or that runs
// after the commit.
func (f *faults) spare(names ...string) {
	for _, n := range names {
		f.except[n] = true
	}
}

func (f *faults) arm(call int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed, f.calls, f.fired = call, 0, ""
}

func (f *faults) hit(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.except[name] {
		return false
	}
	f.calls++
	if f.calls == f.armed {
		f.fired = name
		return true
	}
	return false
}

func (f *faults) result() (name string, fired bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired, f.fired != ""
}

var errorType = reflect.TypeFor[error]()

// faulty returns a dependency of type T that forwards every call to real and fails the armed one. It is built on the
// generated mock of the interface, whose recorder takes a delegating function for every method.
func faulty[T any](f *faults, label string, mock T, real T) T {
	mv, rv := reflect.ValueOf(mock), reflect.ValueOf(real)
	rec := mv.MethodByName("EXPECT").Call(nil)[0]
	for i := 0; i < mv.Type().NumMethod(); i++ {
		name := mv.Type().Method(i).Name
		expect := rec.MethodByName(name)
		if !expect.IsValid() {
			continue
		}
		ft := mv.Method(i).Type()
		canFail := ft.NumOut() > 0 && ft.Out(ft.NumOut()-1) == errorType
		target := rv.MethodByName(name)
		forward := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
			if canFail && f.hit(label+"."+name) {
				out := make([]reflect.Value, ft.NumOut())
				for j := range out {
					out[j] = reflect.Zero(ft.Out(j))
				}
				fail := reflect.New(errorType).Elem()
				fail.Set(reflect.ValueOf(f.err))
				out[len(out)-1] = fail
				return out
			}
			if ft.IsVariadic() {
				return target.CallSlice(in)
			}
			return target.Call(in)
		})
		matchers := make([]reflect.Value, expect.Type().NumIn())
		for j := range matchers {
			matchers[j] = reflect.ValueOf(gomock.Any())
		}
		call := expect.Call(matchers)[0].Interface().(*gomock.Call)
		call.DoAndReturn(forward.Interface()).AnyTimes()
	}
	return mock
}

var digestConns sync.Map

// digestConn is the one administrator connection a test reads its digests with, so a sweep of many runs holds one
// connection and not one per reading.
func digestConn(t *testing.T) *pgx.Conn {
	t.Helper()
	if c, ok := digestConns.Load(t); ok {
		return c.(*pgx.Conn)
	}
	c := admin(t)
	digestConns.Store(t, c)
	t.Cleanup(func() { digestConns.Delete(t) })
	return c
}

var tenantTables struct {
	once sync.Once
	list []string
}

// tenantRows digests every row of the tenant in every table that has a tenant column, so that two readings are equal
// exactly when nothing of the tenant was written, changed or removed between them. The idempotency keys are left out:
// a key claimed before a peer call stays claimed, and a key that answered before a later step failed stays answered,
// both on purpose (§8.6, §7.3.7 step 4).
func tenantRows(t *testing.T, tenant uuid.UUID) map[string]string {
	t.Helper()
	conn := digestConn(t)
	tenantTables.once.Do(func() {
		rows, err := conn.Query(context.Background(), `SELECT c.relname FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
			WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.relname <> 'idempotency_key' ORDER BY c.relname`)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			tenantTables.list = append(tenantTables.list, name)
		}
		require.NoError(t, rows.Err())
	})
	parts := make([]string, len(tenantTables.list))
	for i, table := range tenantTables.list {
		parts[i] = `SELECT '` + table + `', coalesce(md5(string_agg(x::text, '|' ORDER BY x::text)), '') FROM ` +
			pgx.Identifier{table}.Sanitize() + ` x WHERE tenant_id::text = $1`
	}
	rows, err := conn.Query(context.Background(), strings.Join(parts, " UNION ALL "), tenant.String())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var table, digest string
		require.NoError(t, rows.Scan(&table, &digest))
		out[table] = digest
	}
	require.NoError(t, rows.Err())
	return out
}

// failEveryDependency runs op once for every dependency call it makes, failing that call each time. A run that meets
// the failure ends in the injected error and leaves the tenant's rows as they were; the first run that no failure
// reaches completes, and op must then succeed. Each run gets its own attempt number for the idempotency key it uses. It returns the calls that were failed in turn.
func failEveryDependency(t *testing.T, f *faults, tenant uuid.UUID, op func(attempt int) error) []string {
	t.Helper()
	var failed []string
	before := tenantRows(t, tenant)
	for call := 1; call <= 400; call++ {
		f.arm(call)
		err := op(call)
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err, "no call was failed, so the operation completes")
			return failed
		}
		failed = append(failed, name)
		require.Error(t, err, "a failed %s must refuse the operation", name)
		assert.ErrorIs(t, err, f.err, "a failed %s is the refusal's cause", name)
		after := tenantRows(t, tenant)
		for table, digest := range before {
			assert.Equal(t, digest, after[table], "a failed %s leaves nothing written to %s", name, table)
		}
	}
	require.Fail(t, "the operation made more than 400 dependency calls")
	return failed
}
