package valkey

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tnServer answers SCAN from pages keyed by cursor and records the pattern it was asked for and the keys it was told to
// unlink, over RESP2. It answers CLUSTER SLOTS with itself as the only primary.
type tnServer struct {
	mu       sync.Mutex
	pages    map[string]tnPage
	patterns []string
	unlinked []string
	failScan bool
	failDel  bool
	addr     string
}

type tnPage struct {
	next string
	keys []string
}

func tnStart(t *testing.T, s *tnServer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s.addr = ln.Addr().String()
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
				s.serve(conn)
			})
		}
	})
}

func (s *tnServer) serve(conn net.Conn) {
	r := bufio.NewReader(conn)
	write := func(v string) { _, _ = conn.Write([]byte(v)) }
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		s.mu.Lock()
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			write("*0\r\n")
		case "CLUSTER":
			host, port, _ := net.SplitHostPort(s.addr)
			write("*1\r\n*3\r\n:0\r\n:16383\r\n*3\r\n$" + strconv.Itoa(len(host)) + "\r\n" + host + "\r\n:" + port + "\r\n$2\r\nid\r\n")
		case "SCAN":
			s.patterns = append(s.patterns, args[3])
			if s.failScan {
				write("-ERR scan refused\r\n")
				break
			}
			page := s.pages[args[1]]
			out := "*2\r\n$" + strconv.Itoa(len(page.next)) + "\r\n" + page.next + "\r\n*" + strconv.Itoa(len(page.keys)) + "\r\n"
			for _, k := range page.keys {
				out += "$" + strconv.Itoa(len(k)) + "\r\n" + k + "\r\n"
			}
			write(out)
		case "UNLINK":
			if s.failDel {
				write("-ERR unlink refused\r\n")
				break
			}
			s.unlinked = append(s.unlinked, args[1:]...)
			write(":" + strconv.Itoa(len(args)-1) + "\r\n")
		default:
			write("+OK\r\n")
		}
		s.mu.Unlock()
	}
}

func TestDeleteTenantUnlinksEveryKeyOfTheTenantAcrossThePages(t *testing.T) {
	tenant := uuid.New()
	s := &tnServer{pages: map[string]tnPage{
		"0": {next: "7", keys: []string{"tnd:a:" + tenant.String(), "tnd:b:" + tenant.String()}},
		"7": {next: "0", keys: []string{"tnd:c:" + tenant.String()}},
	}}
	tnStart(t, s)
	c := New(Dial(s.addr, ""), 5*time.Second)

	require.NoError(t, c.DeleteTenant(context.Background(), tenant))

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, []string{"tnd:*" + tenant.String() + "*", "tnd:*" + tenant.String() + "*"}, s.patterns, "both pages match the namespace and the tenant id")
	assert.Equal(t, []string{"tnd:a:" + tenant.String(), "tnd:b:" + tenant.String(), "tnd:c:" + tenant.String()}, s.unlinked)
}

func TestDeleteTenantWithNoKeyIsDone(t *testing.T) {
	s := &tnServer{pages: map[string]tnPage{"0": {next: "0"}}}
	tnStart(t, s)
	c := New(Dial(s.addr, ""), 5*time.Second)
	require.NoError(t, c.DeleteTenant(context.Background(), uuid.New()))
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.unlinked)
}

func TestDeleteTenantReportsAFailedScanOrDelete(t *testing.T) {
	tenant := uuid.New()
	for name, arm := range map[string]func(s *tnServer){
		"scan":   func(s *tnServer) { s.failScan = true },
		"unlink": func(s *tnServer) { s.failDel = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := &tnServer{pages: map[string]tnPage{"0": {next: "0", keys: []string{"tnd:a:" + tenant.String()}}}}
			arm(s)
			tnStart(t, s)
			c := New(Dial(s.addr, ""), 5*time.Second)
			assert.Error(t, c.DeleteTenant(context.Background(), tenant), "the step repeats on the next run")
		})
	}
}

func TestDeleteTenantSweepsEveryPrimaryOfACluster(t *testing.T) {
	tenant := uuid.New()
	s := &tnServer{pages: map[string]tnPage{"0": {next: "0", keys: []string{"tnd:a:" + tenant.String()}}}}
	tnStart(t, s)
	cluster := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{s.addr}})
	t.Cleanup(func() { _ = cluster.Close() })
	c := New(cluster, 5*time.Second)

	require.NoError(t, c.DeleteTenant(context.Background(), tenant))
	s.mu.Lock()
	assert.Equal(t, []string{"tnd:a:" + tenant.String()}, s.unlinked)
	s.failScan = true
	s.mu.Unlock()

	assert.Error(t, c.DeleteTenant(context.Background(), tenant), "a node that fails its sweep fails the step")
}
