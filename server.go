package t1k

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/chaitin/t1k-go/detection"
)

const (
	DEFAULT_POOL_SIZE       = 8
	HEARTBEAT_INTERVAL      = 20 // Deprecated: the pool no longer sends periodic heartbeats.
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
	closeCh              chan struct{}
	shutdownOnce         sync.Once
	shutdownDone         chan struct{}
	leases               sync.WaitGroup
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
	// Coalesce notifications and wake one waiter. A borrower passes the
	// notification on if idle connections or unreserved capacity remain.
	if !s.closed && (len(s.poolCh) > 0 || s.count < s.poolSize) {
		select {
		case s.available <- struct{}{}:
		default:
		}
	}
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
		s.poolLock.Lock()
		if err := ctx.Err(); err != nil {
			s.notifyAvailable()
			s.poolLock.Unlock()
			return nil, err
		}
		if s.closed {
			s.poolLock.Unlock()
			return nil, ErrClosed
		}
		// Do not let an unrelated refill failure hide healthy idle connections.
		// Dequeue and lease registration must be atomic with shutdown.
		select {
		case c := <-s.poolCh:
			c.mu.Lock()
			c.reused = true
			c.mu.Unlock()
			s.connections[c] = true
			s.leases.Add(1)
			s.notifyAvailable()
			s.poolLock.Unlock()
			// Inspect only native TCP sockets, without unwrapping TLS/custom
			// connections whose protocol data may be buffered above the fd.
			if socket, ok := c.getSocket().(*net.TCPConn); ok && idleTCPConnError(socket) != nil {
				c.Close()
				s.PutConn(c)
				// No new detection has been written. Prefer another healthy idle
				// socket before dialing, still under the acquisition deadline.
				continue
			}
			return c, nil
		default:
		}
		if s.count < s.poolSize {
			c := makeConn(nil, s)
			s.count++
			s.connections[c] = true
			s.leases.Add(1)
			s.notifyAvailable()
			s.poolLock.Unlock()
			if err := c.connect(ctx); err != nil {
				s.PutConn(c)
				return nil, err
			}
			return c, nil
		}
		s.poolLock.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.closeCh:
			return nil, ErrClosed
		case <-s.available:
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
	overflow := false
	idleLen, poolSize := 0, s.poolSize
	if s.closed || c.getSocket() == nil {
		delete(s.connections, c)
		s.count--
		c.Close()
	} else {
		s.connections[c] = false
		// Never block while holding poolLock: if the idle channel were full,
		// a blocking send would keep the lock forever and every later
		// GetConn/PutConn/detection of this Server would wait on it with no
		// deadline. The pool accounting should make this impossible, so drop
		// the extra connection instead, resync count with the registry (the
		// extra one may never have been counted), and close and log it after
		// releasing the lock.
		select {
		case s.poolCh <- c:
		default:
			delete(s.connections, c)
			s.count = int64(len(s.connections))
			overflow = true
			idleLen = len(s.poolCh)
		}
	}
	s.notifyAvailable()
	s.poolLock.Unlock()
	if overflow {
		c.Close()
		log.Printf("t1k pool invariant violated: idle pool full on return (%d of %d), connection closed", idleLen, poolSize)
	}
	s.leases.Done()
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
		available: make(chan struct{}, 1), closeCh: make(chan struct{}), shutdownDone: make(chan struct{}), healthCheck: healthCheck}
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
	if dc != nil {
		request, err := s.prepareRequestBody(ctx, dc.Request)
		if err != nil {
			return nil, err
		}
		original := dc.Request
		dc.Request = request
		defer func() { dc.Request = original }()
	}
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
	if dc != nil {
		response, err := s.prepareResponseBody(ctx, dc.Response)
		if err != nil {
			return nil, err
		}
		original := dc.Response
		dc.Response = response
		defer func() { dc.Response = original }()
	}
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
	if dc != nil {
		request, err := s.prepareRequestBody(ctx, dc.Request)
		if err != nil {
			return nil, nil, err
		}
		response, err := s.prepareResponseBody(ctx, dc.Response)
		if err != nil {
			return nil, nil, err
		}
		originalRequest, originalResponse := dc.Request, dc.Response
		dc.Request, dc.Response = request, response
		defer func() { dc.Request, dc.Response = originalRequest, originalResponse }()
	}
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
	dc, err := detection.MakeContextWithRequest(req)
	if err != nil {
		return nil, err
	}
	return s.DetectRequestInCtxWithContext(ctx, dc)
}
func (s *Server) DetectRequest(req detection.Request) (*detection.Result, error) {
	return s.DetectRequestWithContext(context.Background(), req)
}
func (s *Server) DetectRequestWithContext(ctx context.Context, req detection.Request) (*detection.Result, error) {
	ctx, cancel := boundedContext(ctx, DefaultDetectTimeout)
	defer cancel()
	req, err := s.prepareRequestBody(ctx, req)
	if err != nil {
		return nil, err
	}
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
		go func() { s.healthCheck.Close(); s.leases.Wait(); close(s.shutdownDone) }()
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
