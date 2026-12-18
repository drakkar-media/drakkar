// Package nntpserver is an in-process NNTP server for tests and benchmarks:
// it answers AUTHINFO, STAT and BODY for a configurable article set, with a
// per-reply latency and a set of missing articles, and counts commands so
// tests can assert round-trip budgets.
package nntpserver

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Server is a running fake NNTP server. Close it when done.
type Server struct {
	ln net.Listener

	// latency is a simulated network round trip (see SetLatency). Atomic
	// because serve goroutines read it while a test may still be setting it.
	latency atomic.Int64

	mu       sync.Mutex
	articles map[string][]byte // message-id (with brackets) -> raw yEnc body
	missing  map[string]bool

	Stats, Bodies atomic.Int64
	conns         sync.WaitGroup
}

// Start listens on a random local port.
func Start() (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, articles: map[string][]byte{}, missing: map[string]bool{}}
	go s.accept()
	return s, nil
}

// Addr is host:port of the server.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Host and Port split Addr.
func (s *Server) Host() string { h, _, _ := net.SplitHostPort(s.Addr()); return h }
func (s *Server) Port() int {
	_, p, _ := net.SplitHostPort(s.Addr())
	var n int
	_, _ = fmt.Sscanf(p, "%d", &n)
	return n
}

// AddArticle registers a raw (already yEnc-encoded) article body.
func (s *Server) AddArticle(messageID string, body []byte) {
	s.mu.Lock()
	s.articles[bracket(messageID)] = body
	s.mu.Unlock()
}

// SetMissing makes messageID answer 430.
func (s *Server) SetMissing(messageID string) {
	s.mu.Lock()
	s.missing[bracket(messageID)] = true
	s.mu.Unlock()
}

// SetLatency sets a simulated network round trip: it is paid once per burst
// of commands the client sent together (once per command without
// pipelining, once per batch with it).
func (s *Server) SetLatency(d time.Duration) { s.latency.Store(int64(d)) }

// Close stops the server and waits for its connections to finish.
func (s *Server) Close() error {
	err := s.ln.Close()
	s.conns.Wait()
	return err
}

func bracket(id string) string {
	id = strings.TrimSpace(id)
	if !strings.HasPrefix(id, "<") {
		id = "<" + id + ">"
	}
	return id
}

func (s *Server) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.conns.Add(1)
		go s.serve(c)
	}
}

func (s *Server) serve(c net.Conn) {
	defer s.conns.Done()
	defer c.Close()
	r := bufio.NewReader(c)
	w := bufio.NewWriter(c)
	fresh := true // first reply after a flush starts a new round trip
	reply := func(lines ...string) {
		if d := time.Duration(s.latency.Load()); fresh && d > 0 {
			time.Sleep(d)
		}
		fresh = false
		for _, l := range lines {
			_, _ = w.WriteString(l)
		}
	}
	reply("200 fake nntp ready\r\n")
	_ = w.Flush()
	fresh = true
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "AUTHINFO USER"):
			reply("381 password required\r\n")
		case strings.HasPrefix(upper, "AUTHINFO PASS"):
			reply("281 ok\r\n")
		case strings.HasPrefix(upper, "STAT "):
			s.Stats.Add(1)
			id := strings.TrimSpace(cmd[5:])
			if _, ok := s.lookup(id); ok {
				reply("223 0 " + id + "\r\n")
			} else {
				reply("430 no such article\r\n")
			}
		case strings.HasPrefix(upper, "BODY "):
			s.Bodies.Add(1)
			id := strings.TrimSpace(cmd[5:])
			body, ok := s.lookup(id)
			if !ok {
				reply("430 no such article\r\n")
				break
			}
			reply("222 0 "+id+"\r\n", dotStuff(body), ".\r\n")
		case upper == "QUIT":
			reply("205 bye\r\n")
			_ = w.Flush()
			return
		default:
			reply("500 unknown command\r\n")
		}
		// Flush only when the client has nothing more buffered, so
		// pipelined commands get their replies in one write, like a real
		// server under pipelining.
		if r.Buffered() == 0 {
			if err := w.Flush(); err != nil {
				return
			}
			fresh = true
		}
	}
}

func (s *Server) lookup(id string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.missing[id] {
		return nil, false
	}
	b, ok := s.articles[id]
	return b, ok
}

func dotStuff(body []byte) string {
	text := strings.ReplaceAll(string(body), "\r\n.", "\r\n..")
	if strings.HasPrefix(text, ".") {
		text = "." + text
	}
	if !strings.HasSuffix(text, "\r\n") {
		text += "\r\n"
	}
	return text
}
