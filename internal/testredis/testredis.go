// Package testredis provides an in-memory RESP2 Redis test server backed by
// net.Pipe() for fast, deterministic Go unit tests without external sockets
// or third-party dependencies.
package testredis

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	goredis "github.com/redis/go-redis/v9"
)

// Server is an in-memory RESP2 fake Redis store supporting basic hashes,
// streams (XADD/XACK), transactions (MULTI/EXEC/DISCARD), injected errors,
// and custom command interceptors.
type Server struct {
	mu       sync.Mutex
	hashes   map[string]map[string]string
	streams  map[string][]map[string]string
	failCmds map[string]string
	onCmd    func(cmd string, args []string) ([]byte, bool)
	seq      int64
}

// New creates a new in-memory RESP2 server and a connected go-redis client
// whose lifecycle is tied to t.Cleanup.
func New(t *testing.T) (*goredis.Client, *Server) {
	t.Helper()
	srv := &Server{
		hashes:   make(map[string]map[string]string),
		streams:  make(map[string][]map[string]string),
		failCmds: make(map[string]string),
	}

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns []net.Conn
	)

	serve := func(conn net.Conn) {
		defer wg.Done()
		defer conn.Close()
		br := bufio.NewReader(conn)
		bw := bufio.NewWriter(conn)
		inTx := false
		var queued [][]string

		for {
			args, err := readRESPArgs(br)
			if err != nil {
				return
			}
			cmd := strings.ToUpper(args[0])
			switch {
			case cmd == "MULTI":
				inTx = true
				queued = nil
				_, _ = bw.WriteString("+OK\r\n")
			case cmd == "EXEC" && inTx:
				inTx = false
				fmt.Fprintf(bw, "*%d\r\n", len(queued))
				for _, q := range queued {
					_, _ = bw.Write(srv.execCmd(q))
				}
				queued = nil
			case cmd == "DISCARD" && inTx:
				inTx = false
				queued = nil
				_, _ = bw.WriteString("+OK\r\n")
			case inTx:
				queued = append(queued, args)
				_, _ = bw.WriteString("+QUEUED\r\n")
			default:
				_, _ = bw.Write(srv.execCmd(args))
			}
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}

	rdb := goredis.NewClient(&goredis.Options{
		Addr:       "fake.redis:6379",
		Protocol:   2,
		MaxRetries: -1,
		PoolSize:   16,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			mu.Lock()
			conns = append(conns, c2)
			mu.Unlock()
			wg.Add(1)
			go serve(c2)
			return c1, nil
		},
	})
	t.Cleanup(func() {
		_ = rdb.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return rdb, srv
}

// FailCommand makes cmd return "-ERR <msg>" whenever invoked.
func (s *Server) FailCommand(cmd, msg string) {
	s.mu.Lock()
	s.failCmds[strings.ToUpper(cmd)] = msg
	s.mu.Unlock()
}

// SetOnCommand installs an optional hook invoked before built-in command handling.
// If fn returns handled=true, its raw RESP2 reply is written directly.
func (s *Server) SetOnCommand(fn func(cmd string, args []string) (reply []byte, handled bool)) {
	s.mu.Lock()
	s.onCmd = fn
	s.mu.Unlock()
}

// StreamEntries returns a copy of all XADD entries written to stream.
func (s *Server) StreamEntries(stream string) []map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.streams[stream]
	out := make([]map[string]string, len(src))
	for i, m := range src {
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		out[i] = cp
	}
	return out
}

func (s *Server) execCmd(args []string) []byte {
	if len(args) == 0 {
		return []byte("-ERR empty command\r\n")
	}
	cmd := strings.ToUpper(args[0])

	s.mu.Lock()
	hook := s.onCmd
	failMsg, shouldFail := s.failCmds[cmd]
	s.mu.Unlock()

	if hook != nil {
		if reply, handled := hook(cmd, args); handled {
			return reply
		}
	}
	if shouldFail {
		return []byte(fmt.Sprintf("-ERR %s\r\n", failMsg))
	}

	switch cmd {
	case "CLIENT", "SELECT", "AUTH":
		return []byte("+OK\r\n")
	case "PING":
		return []byte("+PONG\r\n")
	case "HGETALL":
		if len(args) < 2 {
			return []byte("-ERR wrong number of arguments\r\n")
		}
		s.mu.Lock()
		h := s.hashes[args[1]]
		var buf bytes.Buffer
		fmt.Fprintf(&buf, "*%d\r\n", len(h)*2)
		for k, v := range h {
			fmt.Fprintf(&buf, "$%d\r\n%s\r\n$%d\r\n%s\r\n", len(k), k, len(v), v)
		}
		s.mu.Unlock()
		return buf.Bytes()
	case "HSET":
		if len(args) < 4 || (len(args)-2)%2 != 0 {
			return []byte("-ERR wrong number of arguments\r\n")
		}
		s.mu.Lock()
		h := s.hashes[args[1]]
		if h == nil {
			h = make(map[string]string)
			s.hashes[args[1]] = h
		}
		added := 0
		for i := 2; i < len(args); i += 2 {
			if _, ok := h[args[i]]; !ok {
				added++
			}
			h[args[i]] = args[i+1]
		}
		s.mu.Unlock()
		return []byte(fmt.Sprintf(":%d\r\n", added))
	case "EXPIRE":
		return []byte(":1\r\n")
	case "XADD":
		if len(args) < 5 {
			return []byte("-ERR wrong number of arguments\r\n")
		}
		stream := args[1]
		starIdx := -1
		for i := 2; i < len(args); i++ {
			if args[i] == "*" {
				starIdx = i
				break
			}
		}
		if starIdx < 0 || (len(args)-starIdx-1)%2 != 0 {
			return []byte("-ERR invalid xadd\r\n")
		}
		fields := make(map[string]string, (len(args)-starIdx-1)/2)
		for i := starIdx + 1; i < len(args); i += 2 {
			fields[args[i]] = args[i+1]
		}
		s.mu.Lock()
		s.seq++
		id := fmt.Sprintf("%d-0", s.seq)
		s.streams[stream] = append(s.streams[stream], fields)
		s.mu.Unlock()
		return []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(id), id))
	case "XACK":
		if len(args) < 4 {
			return []byte("-ERR wrong number of arguments\r\n")
		}
		return []byte(fmt.Sprintf(":%d\r\n", len(args)-3))
	default:
		return []byte(fmt.Sprintf("-ERR unsupported command %s\r\n", cmd))
	}
}

func readRESPArgs(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array header, got %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("expected bulk header, got %q", hdr)
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}
