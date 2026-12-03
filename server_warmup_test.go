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

func TestWarmupEstablishesFullCapacityWithoutChangingLazyConstructor(t *testing.T) {
	s, calls := newTransportServer(t, 3)
	if atomic.LoadInt64(calls) != 0 {
		t.Fatal("constructor no longer initializes lazily")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Warmup(ctx); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(calls) != 3 {
		t.Fatalf("created %d connections, want 3", atomic.LoadInt64(calls))
	}
	s.poolLock.Lock()
	count, idle := s.count, len(s.poolCh)
	s.poolLock.Unlock()
	if count != 3 || idle != 3 {
		t.Fatalf("count=%d idle=%d, want 3/3", count, idle)
	}
	// Warming an already established pool must reuse its connections.
	if err := s.Warmup(ctx); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(calls) != 3 {
		t.Fatal("second warmup created unnecessary connections")
	}
}

func TestWarmupFailureReturnsLeasesAndAllowsCleanup(t *testing.T) {
	dialErr := errors.New("second connection failed")
	client, peer := net.Pipe()
	defer peer.Close()
	var calls int64
	s, err := NewFromSocketFactoryContextWithPoolSize(func(context.Context) (net.Conn, error) {
		if atomic.AddInt64(&calls, 1) == 1 {
			return client, nil
		}
		return nil, dialErr
	}, 3)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Warmup(ctx); !errors.Is(err, dialErr) {
		t.Fatalf("warmup error=%v", err)
	}
	s.poolLock.Lock()
	count, idle := s.count, len(s.poolCh)
	s.poolLock.Unlock()
	if count != 1 || idle != 1 {
		t.Fatalf("partial failure retained leases: count=%d idle=%d", count, idle)
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("failed warmup prevented shutdown: %v", err)
	}
	peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("startup cleanup left socket open: %v", err)
	}
}

func TestWarmupCancellationReturnsEarlierConnections(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	var calls int64
	s, err := NewFromSocketFactoryContextWithPoolSize(func(ctx context.Context) (net.Conn, error) {
		if atomic.AddInt64(&calls, 1) == 1 {
			return client, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Warmup(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("warmup error=%v", err)
	}
	s.poolLock.Lock()
	count, idle := s.count, len(s.poolCh)
	s.poolLock.Unlock()
	if count != 1 || idle != 1 {
		t.Fatalf("canceled warmup retained leases: count=%d idle=%d", count, idle)
	}
	shutdown, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := s.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
}

func TestWarmupStopsWhenServerShutsDown(t *testing.T) {
	started := make(chan struct{})
	s, err := NewFromSocketFactoryContextWithPoolSize(func(ctx context.Context) (net.Conn, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var warmupErr error
	go func() {
		warmupErr = s.Warmup(context.Background())
		close(done)
	}()
	waitTransport(t, started)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitTransport(t, done)
	if !errors.Is(warmupErr, ErrClosed) {
		t.Fatalf("warmup error=%v", warmupErr)
	}
	if err := s.Warmup(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("warmup after shutdown error=%v", err)
	}
}
