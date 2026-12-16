package t1k

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func putConnPipeFactory() (net.Conn, error) {
	a, b := net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, b) }()
	return a, nil
}

// PutConn must never block while holding poolLock, even if the pool ends up
// with more borrowed connections than its capacity: a blocked send would
// deadlock every later caller of the Server.
func TestPutConnDoesNotBlockBeyondCapacity(t *testing.T) {
	s, err := NewFromSocketFactoryWithPoolSize(putConnPipeFactory, 1)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := s.GetConn()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a broken invariant: a second live, borrowed connection
	// beyond the pool capacity.
	socket, _ := putConnPipeFactory()
	c2 := makeConn(socket, s)
	s.poolLock.Lock()
	s.connections[c2] = true
	s.count++
	s.poolLock.Unlock()
	s.leases.Add(1)

	done := make(chan struct{})
	go func() {
		s.PutConn(c1)
		s.PutConn(c2)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PutConn blocked returning a connection beyond capacity: pool deadlock")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := s.GetConnWithContext(ctx)
	if err != nil {
		t.Fatalf("pool unusable after an over-capacity return: %v", err)
	}
	s.PutConn(c)
	s.Close()
}
