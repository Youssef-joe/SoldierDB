// Package server gives access to a SoldierDB database over the network. It
// speaks a subset of the PostgreSQL protocol, so psql and the PostgreSQL drivers
// of most languages can connect. See docs/SERVER.md for what is supported.
package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"log"
	"net"
	"sync"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

// Options configures a Server. Zero values select the defaults.
type Options struct {
	// Users are the accounts that may log in. Without any, everybody can.
	Users Users
	// TLS makes encryption mandatory for all connections.
	TLS *tls.Config
	// MaxConnections limits the connections, 100 by default. Those that have not
	// logged in yet count as well.
	MaxConnections int
	// LoginTimeout limits the time until a client has logged in, 10 seconds by
	// default.
	LoginTimeout time.Duration
	// IdleTimeout closes connections that have been silent for too long, 30
	// minutes by default. Negative means never.
	IdleTimeout time.Duration
	// TxIdleTimeout does the same inside a transaction, which holds on to old
	// pages and possibly the write lock. 5 minutes by default.
	TxIdleTimeout time.Duration
	// Log receives connection errors. Nil discards them.
	Log *log.Logger
}

// Server accepts connections for one engine. Each gets a session of its own.
type Server struct {
	engine *sql.Engine
	opts   Options
	mock   []byte // makes the salt of users that do not exist

	mu       sync.Mutex
	conns    map[uint32]*conn
	nextID   uint32
	listener net.Listener
	draining bool
	wg       sync.WaitGroup
}

// ErrServerClosed is returned by Serve after Shutdown.
var ErrServerClosed = errors.New("server: closed")

// New returns a server for engine, which the caller closes after Shutdown.
func New(engine *sql.Engine, opts Options) *Server {
	setDefault := func(d *time.Duration, value time.Duration) {
		if *d == 0 {
			*d = value
		}
	}
	setDefault(&opts.LoginTimeout, 10*time.Second)
	setDefault(&opts.IdleTimeout, 30*time.Minute)
	setDefault(&opts.TxIdleTimeout, 5*time.Minute)
	if opts.MaxConnections == 0 {
		opts.MaxConnections = 100
	}
	mock := make([]byte, 32)
	if _, err := rand.Read(mock); err != nil {
		panic(err) // the documentation of rand.Read rules this out
	}
	return &Server{engine: engine, opts: opts, mock: mock, conns: make(map[uint32]*conn)}
}

func (s *Server) logf(format string, args ...any) {
	if s.opts.Log != nil {
		s.opts.Log.Printf(format, args...)
	}
}

// Serve accepts connections on l until Shutdown, and then returns
// ErrServerClosed. It closes l.
func (s *Server) Serve(l net.Listener) error {
	defer l.Close()
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		return ErrServerClosed
	}
	s.listener = l
	s.mu.Unlock()
	for {
		nc, err := l.Accept()
		s.mu.Lock()
		if s.draining {
			s.mu.Unlock()
			if err == nil {
				nc.Close()
			}
			return ErrServerClosed
		}
		if err != nil {
			s.mu.Unlock()
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			// For example too many open files. It may pass.
			s.logf("accept: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var secret [4]byte
		_, _ = rand.Read(secret[:])
		s.nextID++
		c := &conn{server: s, net: nc, id: s.nextID, secret: binary.BigEndian.Uint32(secret[:])}
		// A cancel request arrives on a connection of its own, which must get
		// through on a full server. So the limit is enforced after the first
		// message, and a hard one here.
		c.refuse = len(s.conns) >= s.opts.MaxConnections
		if len(s.conns) >= 2*s.opts.MaxConnections+10 {
			s.mu.Unlock()
			nc.Close()
			continue
		}
		s.conns[c.id] = c
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			c.serve()
			s.mu.Lock()
			delete(s.conns, c.id)
			s.mu.Unlock()
		}()
	}
}

// Shutdown stops accepting connections and closes the idle ones. Statements and
// transactions in progress can finish until ctx is done; then they are rolled
// back and Shutdown returns the error of ctx.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	if s.listener != nil {
		s.listener.Close()
	}
	conns := make([]*conn, 0, len(s.conns))
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.drain()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	for _, c := range conns {
		c.kill()
	}
	<-done
	return ctx.Err()
}

func (s *Server) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// cancel interrupts the statement that a connection is running.
func (s *Server) cancel(id, secret uint32) {
	s.mu.Lock()
	c := s.conns[id]
	s.mu.Unlock()
	if c != nil && c.secret == secret {
		c.cancel()
	}
}
