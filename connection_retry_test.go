package t1k

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type failedWriteConn struct {
	net.Conn
	acceptedFirst bool
	partial       bool
	beforeFailure func()
}

func (c *failedWriteConn) Write(p []byte) (int, error) {
	if c.acceptedFirst {
		c.acceptedFirst = false
		return len(p), nil
	}
	if c.beforeFailure != nil {
		c.beforeFailure()
	}
	if c.partial {
		return 1, io.ErrClosedPipe
	}
	return 0, io.ErrClosedPipe
}

func TestDetectionRetriesOnlyUnsentReusedConnection(t *testing.T) {
	for _, test := range []struct {
		name          string
		reused        bool
		partial       bool
		acceptedFirst bool
		inputError    bool
		cancel        bool
		wantCalls     int64
		wantSuccess   bool
	}{
		{name: "unsent reused connection", reused: true, wantCalls: 2, wantSuccess: true},
		{name: "fresh connection", wantCalls: 1},
		{name: "partial first write", reused: true, partial: true, wantCalls: 1},
		{name: "earlier write succeeded", reused: true, acceptedFirst: true, wantCalls: 1},
		{name: "input error", reused: true, inputError: true, wantCalls: 1},
		{name: "canceled write", reused: true, cancel: true, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var calls, detections int64
			s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
				client, peer := net.Pipe()
				if atomic.AddInt64(&calls, 1) == 1 {
					t.Cleanup(func() { peer.Close() })
					c := &failedWriteConn{Conn: client, partial: test.partial, acceptedFirst: test.acceptedFirst}
					if test.cancel {
						c.beforeFailure = cancel
					}
					return c, nil
				}
				go serveTransport(peer, &detections)
				return client, nil
			}, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if test.reused {
				if err := s.Warmup(ctx); err != nil {
					t.Fatal(err)
				}
			}
			result, err := s.DetectRequestWithContext(ctx, transportRequest{fail: test.inputError})
			if test.wantSuccess {
				if err != nil || result == nil || !result.Passed() || atomic.LoadInt64(&detections) != 1 {
					t.Fatalf("result=%+v err=%v detections=%d", result, err, atomic.LoadInt64(&detections))
				}
			} else if err == nil {
				t.Fatal("expected failure without retry")
			}
			if n := atomic.LoadInt64(&calls); n != test.wantCalls {
				t.Fatalf("factory calls=%d, want %d", n, test.wantCalls)
			}
		})
	}
}

func TestDetectionDoesNotRetryLostReply(t *testing.T) {
	var calls, detections int64
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		atomic.AddInt64(&calls, 1)
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			if readTransportMessage(peer) == nil {
				atomic.AddInt64(&detections, 1)
			}
		}()
		return client, nil
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Warmup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DetectRequest(transportRequest{}); err == nil {
		t.Fatal("lost reply must fail")
	}
	if atomic.LoadInt64(&calls) != 1 || atomic.LoadInt64(&detections) != 1 {
		t.Fatal("request was resubmitted after reaching the detector")
	}
}

func TestDetectionReplacementFailureReleasesCapacity(t *testing.T) {
	for _, dialFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "second write fails", true: "replacement dial fails"}[dialFailure], func(t *testing.T) {
			var calls int
			dialErr := errors.New("replacement unavailable")
			s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
				calls++
				if dialFailure && calls == 2 {
					return nil, dialErr
				}
				client, peer := net.Pipe()
				t.Cleanup(func() { peer.Close() })
				return &failedWriteConn{Conn: client}, nil
			}, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Warmup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DetectRequest(transportRequest{}); err == nil {
				t.Fatal("expected replacement failure")
			}
			if calls != 2 || s.count != 0 {
				t.Fatalf("calls=%d count=%d", calls, s.count)
			}
			s.UpdateSockFactory(func() (net.Conn, error) {
				client, peer := net.Pipe()
				go serveTransport(peer, nil)
				return client, nil
			})
			if result, err := s.DetectRequest(transportRequest{}); err != nil || !result.Passed() {
				t.Fatalf("pool did not recover: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestDetectionReplacementSharesOriginalDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var calls int
	s, err := NewFromSocketFactoryContextWithPoolSize(func(dialCtx context.Context) (net.Conn, error) {
		calls++
		if calls == 2 {
			if got, ok := dialCtx.Deadline(); !ok || !got.Equal(deadline) {
				t.Errorf("replacement deadline=%v, want %v", got, deadline)
			}
			<-dialCtx.Done()
			return nil, dialCtx.Err()
		}
		client, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		return &failedWriteConn{Conn: client}, nil
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Warmup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DetectRequestWithContext(ctx, transportRequest{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	if calls != 2 || s.count != 0 {
		t.Fatalf("calls=%d count=%d", calls, s.count)
	}
}

func TestIdlePoolDoesNotSendHeartbeats(t *testing.T) {
	t.Setenv("T1K_HEARTBEAT_INTERVAL", "1")
	var checks int64
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		client, peer := net.Pipe()
		go serveTransport(peer, &checks)
		return client, nil
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Warmup(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if atomic.LoadInt64(&checks) != 0 {
		t.Fatal("idle pool sent background traffic")
	}
	if result, err := s.DetectRequest(transportRequest{}); err != nil || !result.Passed() {
		t.Fatalf("idle connection unavailable: result=%+v err=%v", result, err)
	}
}
