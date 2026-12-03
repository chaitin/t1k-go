//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris
// +build darwin dragonfly freebsd linux netbsd openbsd solaris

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

	protocol "github.com/chaitin/t1k-go/t1k"
)

type idleTCPFixture struct {
	server     *Server
	clients    chan *net.TCPConn
	peers      chan *net.TCPConn
	dials      int64
	detections int64
}

func newIdleTCPFixture(t *testing.T, size int) *idleTCPFixture {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	f := &idleTCPFixture{clients: make(chan *net.TCPConn, size*2), peers: make(chan *net.TCPConn, size*2)}
	var workers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			peer, err := listener.AcceptTCP()
			if err != nil {
				return
			}
			f.peers <- peer
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer peer.Close()
				for readTransportMessage(peer) == nil {
					atomic.AddInt64(&f.detections, 1)
					if protocol.WriteSection(protocol.MakeSimpleSection(protocol.TAG_HEADER|protocol.MASK_FIRST|protocol.MASK_LAST, []byte("?")), peer) != nil {
						return
					}
				}
			}()
		}
	}()
	f.server, err = NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		client, err := net.DialTCP("tcp", nil, listener.Addr().(*net.TCPAddr))
		if err == nil {
			atomic.AddInt64(&f.dials, 1)
			f.clients <- client
		}
		return client, err
	}, size)
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.server.Close()
		listener.Close()
		<-acceptDone
		workers.Wait()
	})
	if err := f.server.Warmup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *idleTCPFixture) closeIdlePeers(t *testing.T, size int) {
	t.Helper()
	for i := 0; i < size; i++ {
		peer, client := <-f.peers, <-f.clients
		if err := peer.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		// Wait for the actual TCP FIN, rather than sleeping or faking a write
		// error. Reading EOF does not remove the socket's half-closed state.
		if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		var buf [1]byte
		if _, err := client.Read(buf[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("expected idle FIN, got %v", err)
		}
		if err := client.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIdleTCPFINReplacedBeforeDetection(t *testing.T) {
	for _, size := range []int{1, 2} {
		f := newIdleTCPFixture(t, size)
		f.closeIdlePeers(t, size)
		for i := 0; i < 4; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			result, err := f.server.DetectRequestWithContext(ctx, transportRequest{})
			cancel()
			if err != nil || result == nil || !result.Blocked() {
				t.Fatalf("pool=%d request=%d result=%v err=%v", size, i, result, err)
			}
		}
		if atomic.LoadInt64(&f.dials) != int64(size+1) || atomic.LoadInt64(&f.detections) != 4 {
			t.Fatalf("pool=%d dials=%d detections=%d", size, atomic.LoadInt64(&f.dials), atomic.LoadInt64(&f.detections))
		}
		f.server.poolLock.Lock()
		count := f.server.count
		f.server.poolLock.Unlock()
		if count != 1 {
			t.Fatalf("discarded sockets retained pool slots: %d", count)
		}
	}
}

func TestIdleTCPFINDoesNotHideHealthyPooledConnection(t *testing.T) {
	f := newIdleTCPFixture(t, 2)
	f.closeIdlePeers(t, 1)
	var refillCalls int64
	f.server.UpdateSockFactory(func() (net.Conn, error) {
		atomic.AddInt64(&refillCalls, 1)
		return nil, errors.New("new dialing is unavailable")
	})
	if result, err := f.server.DetectRequest(transportRequest{}); err != nil || !result.Blocked() {
		t.Fatalf("healthy idle connection was ignored after FIN: result=%v err=%v", result, err)
	}
	if atomic.LoadInt64(&refillCalls) != 0 || atomic.LoadInt64(&f.detections) != 1 {
		t.Fatal("discarding a closed idle socket attempted refill before using a healthy socket")
	}
}

func TestIdleTCPHealthyConnectionStillReused(t *testing.T) {
	f := newIdleTCPFixture(t, 1)
	for i := 0; i < 2; i++ {
		if result, err := f.server.DetectRequest(transportRequest{}); err != nil || !result.Blocked() {
			t.Fatalf("result=%v err=%v", result, err)
		}
	}
	if atomic.LoadInt64(&f.dials) != 1 || atomic.LoadInt64(&f.detections) != 2 {
		t.Fatal("healthy idle connection was replaced")
	}
}

func TestIdleTCPReplacementFailureReleasesLease(t *testing.T) {
	f := newIdleTCPFixture(t, 1)
	f.closeIdlePeers(t, 1)
	dialErr := errors.New("replacement unavailable")
	f.server.UpdateSockFactory(func() (net.Conn, error) { return nil, dialErr })
	if _, err := f.server.DetectRequest(transportRequest{}); !errors.Is(err, dialErr) {
		t.Fatalf("err=%v want=%v", err, dialErr)
	}
	f.server.poolLock.Lock()
	count, registered := f.server.count, len(f.server.connections)
	f.server.poolLock.Unlock()
	if count != 0 || registered != 0 || atomic.LoadInt64(&f.detections) != 0 {
		t.Fatalf("count=%d registered=%d detections=%d", count, registered, atomic.LoadInt64(&f.detections))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := f.server.Shutdown(ctx); err != nil {
		t.Fatalf("failed replacement retained a lease: %v", err)
	}
}
