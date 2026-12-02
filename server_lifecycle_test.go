package t1k

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chaitin/t1k-go/detection"
	protocol "github.com/chaitin/t1k-go/t1k"
)

type transportRequest struct{ fail bool }

func (r transportRequest) Header() ([]byte, error) {
	if r.fail {
		return nil, io.ErrUnexpectedEOF
	}
	return []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"), nil
}
func (transportRequest) Body() (uint32, io.ReadCloser, error) {
	return 0, io.NopCloser(&emptyReader{}), nil
}
func (transportRequest) Extra() ([]byte, error) { return nil, nil }

type emptyReader struct{}

func (*emptyReader) Read([]byte) (int, error) { return 0, io.EOF }

func readTransportMessage(socket net.Conn) error {
	for {
		sec, err := protocol.ReadSection(socket)
		if err != nil {
			return err
		}
		if err = sec.WriteBody(io.Discard); err != nil {
			return err
		}
		if sec.Header().Tag.IsLast() {
			return nil
		}
	}
}
func writeTransportPass(socket net.Conn) error {
	return protocol.WriteSection(protocol.MakeSimpleSection(protocol.TAG_HEADER|protocol.MASK_FIRST|protocol.MASK_LAST, []byte{'.'}), socket)
}
func serveTransport(socket net.Conn, count *int64) {
	defer socket.Close()
	for {
		if readTransportMessage(socket) != nil {
			return
		}
		if count != nil {
			atomic.AddInt64(count, 1)
		}
		if writeTransportPass(socket) != nil {
			return
		}
	}
}
func newTransportServer(t *testing.T, size int) (*Server, *int64) {
	t.Helper()
	calls := new(int64)
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		atomic.AddInt64(calls, 1)
		client, peer := net.Pipe()
		go serveTransport(peer, nil)
		return client, nil
	}, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, calls
}
func waitTransport(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not finish")
	}
}

func TestTransportDetectFailureReleasesCapacity(t *testing.T) {
	s, calls := newTransportServer(t, 1)
	dc := detection.New()
	dc.Request = transportRequest{fail: true}
	if _, _, err := s.Detect(dc); err == nil {
		t.Fatal("expected request error")
	}
	if atomic.LoadInt64(calls) != 1 {
		t.Fatal("error path dialed a replacement synchronously")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := s.DetectRequestWithContext(ctx, transportRequest{})
	if err != nil || !result.Passed() {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if atomic.LoadInt64(calls) != 2 {
		t.Fatal("next borrower did not replace failed socket")
	}
}

func TestTransportConcurrentRequestsRespectCapacity(t *testing.T) {
	s, calls := newTransportServer(t, 4)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				r, err := s.DetectRequestWithContext(ctx, transportRequest{})
				cancel()
				if err != nil || !r.Passed() {
					t.Errorf("request err=%v result=%+v", err, r)
					return
				}
			}
		}()
	}
	wg.Wait()
	if n := atomic.LoadInt64(calls); n > 4 {
		t.Fatalf("created %d connections for capacity 4", n)
	}
	s.poolLock.Lock()
	defer s.poolLock.Unlock()
	if s.count != int64(len(s.poolCh)) {
		t.Fatalf("count=%d idle=%d", s.count, len(s.poolCh))
	}
}

func TestTransportHealthyIdlePrecedesRefill(t *testing.T) {
	s, _ := newTransportServer(t, 4)
	c, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	s.PutConn(c)
	s.UpdateSockFactory(func() (net.Conn, error) { return nil, errors.New("dial unavailable") })
	if _, err := s.DetectRequest(transportRequest{}); err != nil {
		t.Fatalf("healthy idle connection was ignored: %v", err)
	}
}

func TestTransportCancellationDiscardsSocketBeforeReuse(t *testing.T) {
	requestRead := make(chan struct{})
	var calls int64
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		client, peer := net.Pipe()
		if atomic.AddInt64(&calls, 1) == 1 {
			go func() {
				defer peer.Close()
				if readTransportMessage(peer) == nil {
					close(requestRead)
					io.Copy(io.Discard, peer)
				}
			}()
		} else {
			go serveTransport(peer, nil)
		}
		return client, nil
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var detectionErr error
	go func() { _, detectionErr = s.DetectRequestWithContext(ctx, transportRequest{}); close(done) }()
	waitTransport(t, requestRead)
	cancel()
	waitTransport(t, done)
	if !errors.Is(detectionErr, context.Canceled) {
		t.Fatalf("err=%v", detectionErr)
	}
	if r, err := s.DetectRequest(transportRequest{}); err != nil || !r.Passed() {
		t.Fatalf("subsequent request result=%+v err=%v", r, err)
	}
	if atomic.LoadInt64(&calls) != 2 {
		t.Fatal("canceled socket reused")
	}
}

func TestTransportPoolWaitHonorsContext(t *testing.T) {
	s, _ := newTransportServer(t, 1)
	c, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	defer s.PutConn(c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.GetConnWithContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestTransportContextFactoryHonorsCancellation(t *testing.T) {
	s, err := NewFromSocketFactoryContextWithPoolSize(func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.GetConnWithContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	s.poolLock.Lock()
	defer s.poolLock.Unlock()
	if s.count != 0 {
		t.Fatalf("failed dial retained capacity: %d", s.count)
	}
}

func TestTransportShutdownCancelsPendingContextFactory(t *testing.T) {
	started := make(chan struct{})
	s, err := NewFromSocketFactoryContextWithPoolSize(func(ctx context.Context) (net.Conn, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := make(chan struct{})
	var getErr error
	go func() { _, getErr = s.GetConn(); close(done) }()
	waitTransport(t, started)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitTransport(t, done)
	if !errors.Is(getErr, ErrClosed) {
		t.Fatalf("get error=%v", getErr)
	}
}

func TestTransportExplicitDeadlineIsPreserved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	expected, _ := ctx.Deadline()
	factoryErr := errors.New("probe deadline")
	s, err := NewFromSocketFactoryContextWithPoolSize(func(ctx context.Context) (net.Conn, error) {
		actual, ok := ctx.Deadline()
		if !ok || !actual.Equal(expected) {
			t.Errorf("deadline=%v want=%v", actual, expected)
		}
		return nil, factoryErr
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.GetConnWithContext(ctx); !errors.Is(err, factoryErr) {
		t.Fatal(err)
	}
}

func TestTransportHeartbeatFiniteAndReleasesEachConnection(t *testing.T) {
	secondRead := make(chan struct{})
	release := make(chan struct{})
	var calls, checks int64
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		client, peer := net.Pipe()
		index := atomic.AddInt64(&calls, 1)
		if index == 2 {
			go func() {
				defer peer.Close()
				if readTransportMessage(peer) == nil {
					close(secondRead)
					<-release
					writeTransportPass(peer)
				}
			}()
		} else {
			go serveTransport(peer, &checks)
		}
		return client, nil
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	s.PutConn(first)
	s.PutConn(second)
	done := make(chan struct{})
	go func() { s.broadcastHeartbeat(); close(done) }()
	waitTransport(t, secondRead)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	borrowed, err := s.GetConnWithContext(ctx)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	if borrowed != first {
		t.Error("first checked connection was not returned immediately")
	}
	s.PutConn(borrowed)
	close(release)
	waitTransport(t, done)
	if atomic.LoadInt64(&checks) != 1 {
		t.Fatalf("first connection checked %d times in one traversal", checks)
	}
}

func TestTransportHeartbeatCanBeDisabled(t *testing.T) {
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
	c, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	s.PutConn(c)
	s.SetHeartbeatEnabled(false)
	s.broadcastHeartbeat()
	if atomic.LoadInt64(&checks) != 0 {
		t.Fatal("disabled heartbeat sent traffic")
	}
	s.SetHeartbeatEnabled(true)
	s.broadcastHeartbeat()
	if atomic.LoadInt64(&checks) != 1 {
		t.Fatal("re-enabled heartbeat did not check once")
	}
}

func TestTransportCloseWaitsAndRejectsNewWork(t *testing.T) {
	s, _ := newTransportServer(t, 1)
	c, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	waitTransport(t, s.closeCh)
	select {
	case <-done:
		t.Fatal("Close returned while a connection was leased")
	default:
	}
	if _, err := s.GetConn(); !errors.Is(err, ErrClosed) {
		t.Fatalf("err=%v", err)
	}
	s.PutConn(c)
	waitTransport(t, done)
	s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("already closed: %v", err)
	}
}

func TestTransportShutdownInterruptsInFlightRead(t *testing.T) {
	read := make(chan struct{})
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			if readTransportMessage(peer) == nil {
				close(read)
				io.Copy(io.Discard, peer)
			}
		}()
		return client, nil
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := make(chan struct{})
	go func() { s.DetectRequest(transportRequest{}); close(done) }()
	waitTransport(t, read)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	waitTransport(t, done)
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := s.Shutdown(ctx2); err != nil {
		t.Fatal(err)
	}
}

func TestTransportLateLegacyFactorySocketIsClosed(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	client, peer := net.Pipe()
	defer peer.Close()
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) { close(started); <-release; return client, nil }, 1)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var getErr error
	go func() { _, getErr = s.GetConn(); close(done) }()
	waitTransport(t, started)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	close(release)
	waitTransport(t, done)
	if !errors.Is(getErr, ErrClosed) {
		t.Fatalf("get err=%v", getErr)
	}
	peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("late connection not closed: %v", err)
	}
	s.Close()
}

func TestTransportFactoryHookCanUpdateFactory(t *testing.T) {
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) { return nil, io.ErrUnexpectedEOF }, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.UpdateSockErrorHandler(func(error) {
		s.UpdateSockFactory(func() (net.Conn, error) { client, peer := net.Pipe(); go serveTransport(peer, nil); return client, nil })
	})
	if _, err := s.GetConn(); err == nil {
		t.Fatal("expected first dial failure")
	}
	if r, err := s.DetectRequest(transportRequest{}); err != nil || !r.Passed() {
		t.Fatalf("result=%+v err=%v", r, err)
	}
}

func TestTransportInvalidConstructorAndSocket(t *testing.T) {
	for _, size := range []int{-1, 0} {
		if _, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) { return nil, nil }, size); err == nil {
			t.Fatalf("accepted size=%d", size)
		}
	}
	if _, err := NewFromSocketFactoryWithPoolSize(nil, 1); err == nil {
		t.Fatal("accepted nil factory")
	}
	if _, err := NewWithTimeout("localhost:1", 0); err == nil {
		t.Fatal("accepted nonpositive dial timeout")
	}
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) { return nil, nil }, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.GetConn(); err == nil {
		t.Fatal("accepted nil socket")
	}
}
