package valkey

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestUnreachableServerIsAMiss(t *testing.T) {
	c := New(Dial("127.0.0.1:1", ""), 50*time.Millisecond)
	ctx := context.Background()

	_, ok := c.Get(ctx, "tnd:x")
	assert.False(t, ok)
	c.Set(ctx, "tnd:x", []byte("v"), time.Minute)
	c.Delete(ctx, "tnd:x")
	c.Delete(ctx)
	assert.Empty(t, c.GetMany(ctx, []string{"tnd:a", "tnd:b"}))
	assert.Empty(t, c.HashGet(ctx, "tnd:h", []string{"f"}))
	c.HashSet(ctx, "tnd:h", map[string][]byte{"f": []byte("v")}, time.Minute)
	assert.Empty(t, c.GetMany(ctx, nil))
	assert.False(t, c.Lock(ctx, "tnd:lock", time.Second), "a failed call holds nothing")
	_, err := c.Incr(ctx, "tnd:rl:x", time.Minute)
	assert.Error(t, err, "a failed count reports its error so the limiter admits the call")
	assert.Error(t, c.Ping(ctx))
}

// respServer answers GET and HMGET over RESP2 from a map, which is all the checked reads send.
func respServer(t *testing.T, values map[string]string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			wg.Go(func() {
				defer func() { _ = conn.Close() }()
				serve(conn, values)
			})
		}
	})
	return ln.Addr().String()
}

func serve(conn net.Conn, values map[string]string) {
	r := bufio.NewReader(conn)
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			_, _ = io.WriteString(conn, "*0\r\n")
		case "GET":
			writeBulk(conn, values, args[1])
		case "MGET":
			_, _ = io.WriteString(conn, "*"+strconv.Itoa(len(args)-1)+"\r\n")
			for _, k := range args[1:] {
				writeBulk(conn, values, k)
			}
		case "PING":
			_, _ = io.WriteString(conn, "$-1\r\n")
		case "HMGET":
			_, _ = io.WriteString(conn, "*"+strconv.Itoa(len(args)-2)+"\r\n")
			for _, f := range args[2:] {
				writeBulk(conn, values, f)
			}
		default:
			_, _ = io.WriteString(conn, "+OK\r\n")
		}
	}
}

func writeBulk(w io.Writer, values map[string]string, key string) {
	v, ok := values[key]
	if !ok {
		_, _ = io.WriteString(w, "$-1\r\n")
		return
	}
	_, _ = io.WriteString(w, "$"+strconv.Itoa(len(v))+"\r\n"+v+"\r\n")
}

func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(line[1 : len(line)-2])
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		head, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(head[1 : len(head)-2])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:size])
	}
	return args, nil
}

func cacheAt(addr string) *Cache {
	return New(redis.NewClient(&redis.Options{Addr: addr, Protocol: 2, DisableIdentity: true}), time.Second)
}

func TestCheckedReadsTellAMissFromAFailure(t *testing.T) {
	ctx := context.Background()
	c := cacheAt(respServer(t, map[string]string{"tnd:k": "v", "f1": "a"}))

	got, err := c.GetChecked(ctx, "tnd:k")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
	_, err = c.GetChecked(ctx, "tnd:absent")
	assert.ErrorIs(t, err, port.ErrCacheMiss, "a key the cache does not hold is a miss, not a failure")

	fields, err := c.HashGetChecked(ctx, "tnd:h", []string{"f1", "f2"})
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"f1": []byte("a")}, fields, "a field the hash lacks is left out")
	none, err := c.HashGetChecked(ctx, "tnd:h", nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	many, err := c.GetManyChecked(ctx, []string{"tnd:k", "tnd:absent"})
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"tnd:k": []byte("v")}, many, "a key the cache lacks is left out")
	none, err = c.GetManyChecked(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	down := New(Dial("127.0.0.1:1", ""), 50*time.Millisecond)
	_, err = down.GetManyChecked(ctx, []string{"tnd:k"})
	assert.Error(t, err, "an unreachable cache is a failure, not an empty answer")
	_, err = down.GetChecked(ctx, "tnd:k")
	require.Error(t, err)
	assert.NotErrorIs(t, err, port.ErrCacheMiss, "an unreachable cache is a failure")
	_, err = down.HashGetChecked(ctx, "tnd:h", []string{"f1"})
	assert.Error(t, err)
}

func TestPingTakesANilReplyAsHealthy(t *testing.T) {
	assert.NoError(t, cacheAt(respServer(t, nil)).Ping(context.Background()))
}
