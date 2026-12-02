package t1k

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/chaitin/t1k-go/detection"
	"github.com/chaitin/t1k-go/t1k"
)

type conn struct {
	mu     sync.Mutex // protects socket against concurrent shutdown
	socket net.Conn
	server *Server
}

func makeConn(socket net.Conn, server *Server) *conn { return &conn{socket: socket, server: server} }
func (c *conn) getSocket() net.Conn                  { c.mu.Lock(); defer c.mu.Unlock(); return c.socket }
func (c *conn) connect(ctx context.Context) error {
	socket, err := c.server.callSockFactory(ctx)
	if err != nil {
		return err
	}
	c.server.poolLock.Lock()
	defer c.server.poolLock.Unlock()
	if c.server.closed {
		socket.Close()
		return ErrClosed
	}
	c.mu.Lock()
	c.socket = socket
	c.mu.Unlock()
	return nil
}
func (c *conn) onErr(err error) {
	if err != nil {
		c.Close()
	}
}
func (c *conn) Close() {
	c.mu.Lock()
	socket := c.socket
	c.socket = nil
	c.mu.Unlock()
	if socket != nil {
		socket.Close()
	}
}

// withSocket joins the cancellation watcher before the connection can be reused.
func (c *conn) withSocket(ctx context.Context, timeout time.Duration, operation func(net.Conn) error) error {
	ctx, cancel := boundedContext(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	socket := c.getSocket()
	if socket == nil {
		return errors.New("connection is closed")
	}
	deadline, _ := ctx.Deadline()
	if err := socket.SetDeadline(deadline); err != nil {
		c.onErr(err)
		return err
	}
	finished, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-ctx.Done():
			if err := socket.SetDeadline(time.Now()); err != nil {
				socket.Close()
			}
		case <-finished:
		}
	}()
	err := operation(socket)
	close(finished)
	<-joined
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		err = socket.SetDeadline(time.Time{})
	}
	c.onErr(err)
	return err
}

func (c *conn) DetectRequestInCtx(dc *detection.DetectionContext) (*detection.Result, error) {
	return c.detectRequestInCtx(context.Background(), dc)
}
func (c *conn) detectRequestInCtx(ctx context.Context, dc *detection.DetectionContext) (ret *detection.Result, err error) {
	err = c.withSocket(ctx, DefaultDetectTimeout, func(socket net.Conn) error { var e error; ret, e = DetectRequestInCtx(socket, dc); return e })
	return
}
func (c *conn) DetectResponseInCtx(dc *detection.DetectionContext) (*detection.Result, error) {
	return c.detectResponseInCtx(context.Background(), dc)
}
func (c *conn) detectResponseInCtx(ctx context.Context, dc *detection.DetectionContext) (ret *detection.Result, err error) {
	err = c.withSocket(ctx, DefaultDetectTimeout, func(socket net.Conn) error { var e error; ret, e = DetectResponseInCtx(socket, dc); return e })
	return
}
func (c *conn) Detect(dc *detection.DetectionContext) (*detection.Result, *detection.Result, error) {
	return c.detect(context.Background(), dc)
}
func (c *conn) detect(ctx context.Context, dc *detection.DetectionContext) (req, rsp *detection.Result, err error) {
	err = c.withSocket(ctx, DefaultDetectTimeout, func(socket net.Conn) error { var e error; req, rsp, e = Detect(socket, dc); return e })
	return
}
func (c *conn) DetectHttpRequest(req *http.Request) (*detection.Result, error) {
	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	return c.detectHttpRequest(ctx, req)
}
func (c *conn) detectHttpRequest(ctx context.Context, req *http.Request) (ret *detection.Result, err error) {
	err = c.withSocket(ctx, DefaultDetectTimeout, func(socket net.Conn) error { var e error; ret, e = DetectHttpRequest(socket, req); return e })
	return
}
func (c *conn) DetectRequest(req detection.Request) (*detection.Result, error) {
	return c.detectRequest(context.Background(), req)
}
func (c *conn) detectRequest(ctx context.Context, req detection.Request) (ret *detection.Result, err error) {
	err = c.withSocket(ctx, DefaultDetectTimeout, func(socket net.Conn) error { var e error; ret, e = DetectRequest(socket, req); return e })
	return
}
func (c *conn) Heartbeat() {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultHeartbeatTimeout)
	defer cancel()
	// Background heartbeats can stop immediately when graceful shutdown begins.
	done := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-c.server.closeCh:
			cancel()
		case <-done:
		}
	}()
	err := c.withSocket(ctx, DefaultHeartbeatTimeout, func(socket net.Conn) error { return DoHeartbeat(socket) })
	close(done)
	<-joined
	c.onErr(err)
}
func (c *conn) WriteSection(sec t1k.Section) error {
	return c.withSocket(context.Background(), DefaultDetectTimeout, func(socket net.Conn) error { return t1k.WriteSection(sec, socket) })
}
func (c *conn) ReadSection() (t1k.Section, error) {
	socket := c.getSocket()
	if socket == nil {
		return nil, errors.New("connection is closed")
	}
	// ReaderSection consumes payload later. Keep the deadline until PutConn.
	if err := socket.SetDeadline(time.Now().Add(DefaultDetectTimeout)); err != nil {
		c.onErr(err)
		return nil, err
	}
	sec, err := t1k.ReadSection(socket)
	c.onErr(err)
	return sec, err
}
func (c *conn) ReadFullSection() (sec t1k.Section, err error) {
	err = c.withSocket(context.Background(), DefaultDetectTimeout, func(socket net.Conn) error { var e error; sec, e = t1k.ReadFullSection(socket); return e })
	return
}
