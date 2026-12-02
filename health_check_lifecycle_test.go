package t1k

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHealthCheckCloseBeforeConfiguration(t *testing.T) {
	h, _ := NewHealthCheckService()
	done := make(chan struct{})
	go func() { h.Run(); close(done) }()
	h.Close()
	h.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("unconfigured health checker did not stop")
	}
	if err := h.UpdateConfig(&HealthCheckConfig{}); err == nil {
		t.Fatal("closed checker accepted configuration")
	}
}

func TestHealthCheckCopiesPositiveTimeout(t *testing.T) {
	h, _ := NewHealthCheckService()
	defer h.Close()
	config := &HealthCheckConfig{Timeout: 1234, Addresses: []string{"original"}}
	if err := h.UpdateConfig(config); err != nil {
		t.Fatal(err)
	}
	config.Addresses[0] = "changed"
	next := <-h.configChan
	if next.Timeout != 1234 || next.Addresses[0] != "original" {
		t.Fatalf("configuration not preserved independently: %+v", next)
	}
}

func TestT1KHealthCheckTimeoutClosesSocket(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(io.Discard, conn) // accept the heartbeat, never send an ACK
	}()
	ok, _ := NewT1KProtocol([]string{listener.Addr().String()}, 50).Check()
	if ok {
		t.Fatal("silent detector reported healthy")
	}
	select {
	case <-peerDone:
	case <-time.After(time.Second):
		t.Fatal("timed out probe leaked its socket")
	}
}

func TestHealthCheckNetworkFailureReturnsImmediately(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	l.Close()
	start := time.Now()
	ok, info := NewT1KProtocol([]string{address}, 5000).Check()
	if ok || !strings.Contains(info, address) || time.Since(start) > time.Second {
		t.Fatalf("network error did not return directly: ok=%v info=%q", ok, info)
	}
}

func TestHTTPHealthCheckCancellationStopsRequest(t *testing.T) {
	entered, exited := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(exited)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p := &HTTPProtocol{Addresses: []string{srv.URL}, Timeout: 5000}
		p.CheckContext(ctx)
	}()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("probe did not honor cancellation")
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("canceled HTTP probe left its request active")
	}
}

func TestHealthCheckConcurrentSnapshotsAndUpdates(t *testing.T) {
	h, _ := NewHealthCheckService()
	go h.Run()
	var workers sync.WaitGroup
	for i := 0; i < 4; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := 0; j < 20; j++ {
				h.UpdateConfig(&HealthCheckConfig{Timeout: 100})
				h.HealthCheckStats()
				h.HealthDetailInfo()
				h.GetHealthCheckProtocol()
				h.IsHealth()
			}
		}()
	}
	workers.Wait()
	h.Close()
}
