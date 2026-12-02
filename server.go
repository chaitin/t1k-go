package t1k

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/chaitin/t1k-go/detection"
)

const (
	DEFAULT_POOL_SIZE       = 8
	HEARTBEAT_INTERVAL      = 20
	DefaultDetectTimeout    = 60 * time.Second
	DefaultConnectTimeout   = 3 * time.Second
	DefaultHeartbeatTimeout = 3 * time.Second
)

var ErrClosed = errors.New("t1k server is closed")

// SocketFactoryContext allows dialing to observe the acquisition deadline.
type SocketFactoryContext func(context.Context) (net.Conn, error)

type Server struct {
	socketFactory        func() (net.Conn, error)
	socketFactoryContext SocketFactoryContext
	SocketErrorHook      func(error)
	configLock           sync.RWMutex
	poolCh               chan *conn
	poolSize             int64
	count                int64 // reserved and live connections; protected by poolLock
	poolLock             sync.Mutex
	connections          map[*conn]bool // true while borrowed, false while idle
	available            chan struct{}
	closed               bool
	heartbeatDisabled    bool
	closeCh              chan struct{}
	shutdownOnce         sync.Once
	shutdownDone         chan struct{}
	leases               sync.WaitGroup
	heartbeat            sync.WaitGroup
	healthCheck          *HealthCheckService
}

func (s *Server) UpdateSockErrorHandler(handler func(error)) {
	s.configLock.Lock()
	s.SocketErrorHook = handler
	s.configLock.Unlock()
}

// UpdateSockFactory retains the legacy factory API. A legacy factory must bound
// its own dialing: a function without context cannot be forcibly canceled.
func (s *Server) UpdateSockFactory(factory func() (net.Conn, error)) {
	s.configLock.Lock()
	s.socketFactory = factory
	s.socketFactoryContext = nil
	s.configLock.Unlock()
}

func (s *Server) UpdateSockFactoryContext(factory SocketFactoryContext) {
	s.configLock.Lock()
	s.socketFactoryContext = factory
	s.socketFactory = nil
	s.configLock.Unlock()
}

func boundedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

func (s *Server) CallSockFactory() (net.Conn, error) {
	ctx, cancel := boundedContext(context.Background(), DefaultDetectTimeout)
	defer cancel()
	return s.callSockFactory(ctx)
}

func (s *Server) callSockFactory(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.poolLock.Lock()
	closed := s.closed
	s.poolLock.Unlock()
	if closed {
		return nil, ErrClosed
	}
	// Cancel pending DialContext before a socket exists in the registry.
	// Legacy factories must still bound their own blocking calls.
	ctx, cancel := context.WithCancel(ctx)
	finished, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-s.closeCh:
			cancel()
		case <-finished:
		}
	}()
	defer func() { close(finished); <-joined; cancel() }()
	s.configLock.RLock()
	factory, factoryContext, hook := s.socketFactory, s.socketFactoryContext, s.SocketErrorHook
	s.configLock.RUnlock()
	var socket net.Conn
	var err error
	switch {
	case factoryContext != nil:
		socket, err = factoryContext(ctx)
	case factory != nil:
		socket, err = factory()
	default:
		err = errors.New("nil socket factory")
	}
	if err == nil && socket == nil {
		err = errors.New("socket factory returned a nil connection")
	}
	if err == nil {
		err = ctx.Err()
	}
	s.poolLock.Lock()
	closed = s.closed
	s.poolLock.Unlock()
	if closed {
		err = ErrClosed
	}
	if err != nil {
		if socket != nil {
			socket.Close()
		}
		// Hooks may replace the factory; invoke them outside the config lock.
		if hook != nil {
			hook(err)
		}
		return nil, err
	}
	return socket, nil
}

func (s *Server) notifyAvailable() {
	close(s.available)
	s.available = make(chan struct{})
}

func (s *Server) GetConn() (*conn, error) { return s.GetConnWithContext(context.Background()) }

// Warmup establishes the configured pool capacity before serving requests.
// All borrowed connections are returned, including after a partial failure.
// Healthy connections remain available on failure; callers abandoning the
// server after a failed startup must close it to release those connections.
func (s *Server) Warmup(ctx context.Context) error {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	connections := make([]*conn, 0, s.poolSize)
	defer func() {
		for _, c := range connections {
			s.PutConn(c)
		}
	}()
	for i := int64(0); i < s.poolSize; i++ {
		c, err := s.GetConnWithContext(ctx)
		if err != nil {
			return err
		}
		connections = append(connections, c)
	}
	return nil
}

// GetConnWithContext borrows a connection. Callers must pair it with PutConn.
func (s *Server) GetConnWithContext(ctx context.Context) (*conn, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.poolLock.Lock()
		if s.closed {
			s.poolLock.Unlock()
			return nil, ErrClosed
		}
		// Do not let an unrelated refill failure hide healthy idle connections.
		// Dequeue and lease registration must be atomic with shutdown.
		select {
		case c := <-s.poolCh:
			s.connections[c] = true
			s.leases.Add(1)
			s.poolLock.Unlock()
			return c, nil
		default:
		}
		if s.count < s.poolSize {
			c := makeConn(nil, s)
			s.count++
			s.connections[c] = true
			s.leases.Add(1)
			s.poolLock.Unlock()
			if err := c.connect(ctx); err != nil {
				s.PutConn(c)
				return nil, err
			}
			return c, nil
		}
		available := s.available
		s.poolLock.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.closeCh:
			return nil, ErrClosed
		case <-available:
		}
	}
}

func (s *Server) PutConn(c *conn) {
	if c == nil {
		return
	}
	s.poolLock.Lock()
	borrowed, exists := s.connections[c]
	if !exists || !borrowed {
		s.poolLock.Unlock()
		return
	}
	if socket := c.getSocket(); socket != nil {
		if err := socket.SetDeadline(time.Time{}); err != nil {
			c.Close()
		}
	}
	if s.closed || c.getSocket() == nil {
		delete(s.connections, c)
		s.count--
		c.Close()
	} else {
		s.connections[c] = false
		s.poolCh <- c
	}
	s.notifyAvailable()
	s.poolLock.Unlock()
	s.leases.Done()
}

func (s *Server) broadcastHeartbeat() {
	for remaining := len(s.poolCh); remaining > 0; remaining-- {
		s.poolLock.Lock()
		if s.closed || s.heartbeatDisabled {
			s.poolLock.Unlock()
			return
		}
		select {
		case c := <-s.poolCh:
			s.connections[c] = true
			s.leases.Add(1)
			s.poolLock.Unlock()
			c.Heartbeat()
			s.PutConn(c)
		default:
			s.poolLock.Unlock()
			return
		}
	}
}

// SetHeartbeatEnabled controls future pool heartbeats. A heartbeat already in
// progress is still limited by DefaultHeartbeatTimeout.
func (s *Server) SetHeartbeatEnabled(enabled bool) {
	s.poolLock.Lock()
	s.heartbeatDisabled = !enabled
	s.poolLock.Unlock()
}

func (s *Server) runHeartbeatCo() {
	defer s.heartbeat.Done()
	interval := HEARTBEAT_INTERVAL
	if value, err := strconv.Atoi(os.Getenv("T1K_HEARTBEAT_INTERVAL")); err == nil && value > 0 {
		interval = value
	}
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.closeCh:
			return
		case <-ticker.C:
			s.broadcastHeartbeat()
		}
	}
}

func (s *Server) UpdateHealthCheckConfig(config *HealthCheckConfig) error {
	return s.healthCheck.UpdateConfig(config)
}
func (s *Server) IsHealth() bool                     { return s.healthCheck.IsHealth() }
func (s *Server) HealthCheckStats() HealthCheckStats { return s.healthCheck.HealthCheckStats() }

func newServer(factory func() (net.Conn, error), factoryContext SocketFactoryContext, poolSize int) (*Server, error) {
	if poolSize <= 0 {
		return nil, errors.New("pool size must be positive")
	}
	if factory == nil && factoryContext == nil {
		return nil, errors.New("nil socket factory")
	}
	healthCheck, err := NewHealthCheckService()
	if err != nil {
		return nil, err
	}
	s := &Server{socketFactory: factory, socketFactoryContext: factoryContext,
		poolCh: make(chan *conn, poolSize), poolSize: int64(poolSize), connections: make(map[*conn]bool),
		available: make(chan struct{}), closeCh: make(chan struct{}), shutdownDone: make(chan struct{}), healthCheck: healthCheck}
	s.heartbeat.Add(1)
	go s.runHeartbeatCo()
	go s.healthCheck.Run()
	return s, nil
}

func NewFromSocketFactoryWithPoolSize(factory func() (net.Conn, error), poolSize int) (*Server, error) {
	return newServer(factory, nil, poolSize)
}
func NewFromSocketFactory(factory func() (net.Conn, error)) (*Server, error) {
	return NewFromSocketFactoryWithPoolSize(factory, DEFAULT_POOL_SIZE)
}
func NewFromSocketFactoryContextWithPoolSize(factory SocketFactoryContext, poolSize int) (*Server, error) {
	return newServer(nil, factory, poolSize)
}
func NewFromSocketFactoryContext(factory SocketFactoryContext) (*Server, error) {
	return NewFromSocketFactoryContextWithPoolSize(factory, DEFAULT_POOL_SIZE)
}
func NewWithPoolSize(addr string, poolSize int) (*Server, error) {
	return NewWithPoolSizeWithTimeout(addr, poolSize, DefaultConnectTimeout)
}
func New(addr string) (*Server, error) { return NewWithPoolSize(addr, DEFAULT_POOL_SIZE) }
func NewWithPoolSizeWithTimeout(addr string, poolSize int, timeout time.Duration) (*Server, error) {
	if timeout <= 0 {
		return nil, errors.New("connect timeout must be positive")
	}
	dialer := &net.Dialer{Timeout: timeout}
	return NewFromSocketFactoryContextWithPoolSize(func(ctx context.Context) (net.Conn, error) { return dialer.DialContext(ctx, "tcp", addr) }, poolSize)
}
func NewWithTimeout(addr string, timeout time.Duration) (*Server, error) {
	return NewWithPoolSizeWithTimeout(addr, DEFAULT_POOL_SIZE, timeout)
}

func (s *Server) DetectRequestInCtx(dc *detection.DetectionContext) (*detection.Result, error) {
	return s.DetectRequestInCtxWithContext(context.Background(), dc)
}
func (s *Server) DetectRequestInCtxWithContext(ctx context.Context, dc *detection.DetectionContext) (*detection.Result, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	c, err := s.GetConnWithContext(ctx)
	if err != nil {
		return nil, err
	}
	defer s.PutConn(c)
	return c.detectRequestInCtx(ctx, dc)
}
func (s *Server) DetectResponseInCtx(dc *detection.DetectionContext) (*detection.Result, error) {
	return s.DetectResponseInCtxWithContext(context.Background(), dc)
}
func (s *Server) DetectResponseInCtxWithContext(ctx context.Context, dc *detection.DetectionContext) (*detection.Result, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	c, err := s.GetConnWithContext(ctx)
	if err != nil {
		return nil, err
	}
	defer s.PutConn(c)
	return c.detectResponseInCtx(ctx, dc)
}
func (s *Server) Detect(dc *detection.DetectionContext) (*detection.Result, *detection.Result, error) {
	return s.DetectWithContext(context.Background(), dc)
}
func (s *Server) DetectWithContext(ctx context.Context, dc *detection.DetectionContext) (*detection.Result, *detection.Result, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	c, err := s.GetConnWithContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.PutConn(c)
	return c.detect(ctx, dc)
}
func (s *Server) DetectHttpRequest(req *http.Request) (*detection.Result, error) {
	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	return s.DetectHttpRequestWithContext(ctx, req)
}
func (s *Server) DetectHttpRequestWithContext(ctx context.Context, req *http.Request) (*detection.Result, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	c, err := s.GetConnWithContext(ctx)
	if err != nil {
		return nil, err
	}
	defer s.PutConn(c)
	return c.detectHttpRequest(ctx, req)
}
func (s *Server) DetectRequest(req detection.Request) (*detection.Result, error) {
	return s.DetectRequestWithContext(context.Background(), req)
}
func (s *Server) DetectRequestWithContext(ctx context.Context, req detection.Request) (*detection.Result, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	c, err := s.GetConnWithContext(ctx)
	if err != nil {
		return nil, err
	}
	defer s.PutConn(c)
	return c.detectRequest(ctx, req)
}

// Close rejects new work and waits for all borrowed connections to be returned.
// Manual GetConn users must call PutConn. Use Shutdown to bound this wait.
func (s *Server) Close() { _ = s.Shutdown(context.Background()) }

// Shutdown starts graceful shutdown. If ctx expires, it interrupts registered
// sockets; a legacy socket factory can only finish when its own dialing returns.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.poolLock.Lock()
		s.closed = true
		close(s.closeCh)
		var idle []*conn
		for {
			select {
			case c := <-s.poolCh:
				idle = append(idle, c)
				delete(s.connections, c)
				s.count--
			default:
				goto drained
			}
		}
	drained:
		s.poolLock.Unlock()
		for _, c := range idle {
			c.Close()
		}
		go func() { s.healthCheck.Close(); s.heartbeat.Wait(); s.leases.Wait(); close(s.shutdownDone) }()
	})
	select {
	case <-s.shutdownDone:
		return nil
	default:
	}
	select {
	case <-s.shutdownDone:
		return nil
	case <-ctx.Done():
		s.poolLock.Lock()
		connections := make([]*conn, 0, len(s.connections))
		for c := range s.connections {
			connections = append(connections, c)
		}
		s.poolLock.Unlock()
		for _, c := range connections {
			c.Close()
		}
		return ctx.Err()
	}
}
