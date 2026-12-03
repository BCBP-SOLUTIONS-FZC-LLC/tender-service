package lifecycle

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recLog struct {
	mu   sync.Mutex
	msgs []string
}

func (l *recLog) add(m string)                     { l.mu.Lock(); l.msgs = append(l.msgs, m); l.mu.Unlock() }
func (l *recLog) Debug(m string, _ map[string]any) { l.add(m) }
func (l *recLog) Info(m string, _ map[string]any)  { l.add(m) }
func (l *recLog) Warn(m string, _ map[string]any)  { l.add(m) }
func (l *recLog) Error(m string, _ map[string]any) { l.add(m) }
func (l *recLog) has(m string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range l.msgs {
		if x == m {
			return true
		}
	}
	return false
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func zero() *time.Duration { d := time.Duration(0); return &d }

func TestStopDrainsInOrder(t *testing.T) {
	var order []string
	var mu sync.Mutex
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }

	p := &Process{
		Log:     &recLog{},
		Servers: []Server{{Name: "http", HTTP: &http.Server{Addr: freeAddr(t), ReadHeaderTimeout: time.Second}}},
		Background: []func(context.Context) error{func(ctx context.Context) error {
			<-ctx.Done()
			note("background")
			return ctx.Err()
		}},
		Closers:    []func(context.Context) error{func(context.Context) error { note("closer"); return errors.New("x") }},
		Grace:      time.Second,
		DrainDelay: zero(),
	}
	stop := make(chan struct{})
	done := make(chan error)
	go func() { done <- p.Run(stop) }()
	assert.False(t, p.Draining())
	close(stop)
	require.NoError(t, <-done)
	assert.True(t, p.Draining())
	assert.Equal(t, []string{"background", "closer"}, order)
}

func TestFailureStopsTheProcess(t *testing.T) {
	log := &recLog{}
	p := &Process{
		Log: log,
		Background: []func(context.Context) error{
			func(context.Context) error { return errors.New("relay failed") },
			func(ctx context.Context) error { <-ctx.Done(); return nil },
		},
		Grace: time.Second,
	}
	err := p.Run(make(chan struct{}))
	require.EqualError(t, err, "relay failed")
	assert.True(t, log.has("a workload component failed; stopping"))
}

func TestListenFailureStopsTheProcess(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	p := &Process{
		Log:     &recLog{},
		Servers: []Server{{Name: "http", HTTP: &http.Server{Addr: l.Addr().String(), ReadHeaderTimeout: time.Second}}},
		Grace:   time.Second,
	}
	err = p.Run(make(chan struct{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http server")
}

func TestBackgroundPastTheDeadline(t *testing.T) {
	log := &recLog{}
	release := make(chan struct{})
	defer close(release)
	p := &Process{
		Log:        log,
		Background: []func(context.Context) error{func(context.Context) error { <-release; return nil }},
		Grace:      10 * time.Millisecond,
		DrainDelay: zero(),
	}
	stop := make(chan struct{})
	close(stop)
	require.NoError(t, p.Run(stop))
	assert.True(t, log.has("background work still running at the shutdown deadline"))
}

func TestDefaultDrainDelayApplies(t *testing.T) {
	assert.Equal(t, 5*time.Second, DrainDelay)
}
