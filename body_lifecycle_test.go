package t1k

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chaitin/t1k-go/detection"
	protocol "github.com/chaitin/t1k-go/t1k"
)

func TestHTTPServerReadTimeoutBeforeWAFLease(t *testing.T) {
	s, calls := newTransportServer(t, 1)
	result := make(chan error, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep the execution context separate so the assertion observes the
		// HTTP input timeout itself, rather than request-context cancellation.
		_, err := s.DetectHttpRequestWithContext(context.Background(), r)
		result <- err
	}))
	server.Config.ReadTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()
	client, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := io.WriteString(client, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 100\r\n\r\nprefix"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("expected the HTTP server read timeout, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP body read did not obey the server read timeout")
	}
	if atomic.LoadInt64(calls) != 0 {
		t.Fatal("incomplete HTTP upload acquired a WAF connection")
	}
}

func TestHTTPBodyReadDoesNotHoldPoolOrShutdown(t *testing.T) {
	for _, test := range []struct {
		name   string
		detect func(*Server, *http.Request) error
	}{
		{"HTTP convenience", func(s *Server, r *http.Request) error {
			_, err := s.DetectHttpRequest(r)
			return err
		}},
		{"request adapter", func(s *Server, r *http.Request) error {
			_, err := s.DetectRequest(detection.MakeHttpRequest(r))
			return err
		}},
		{"request context", func(s *Server, r *http.Request) error {
			dc := detection.New()
			detection.MakeHttpRequestInCtx(r, dc)
			_, err := s.DetectRequestInCtx(dc)
			return err
		}},
		{"combined context", func(s *Server, r *http.Request) error {
			dc := detection.New()
			detection.MakeHttpRequestInCtx(r, dc)
			_, _, err := s.Detect(dc)
			return err
		}},
		{"response context", func(s *Server, r *http.Request) error {
			dc := detection.New()
			request, _ := http.NewRequest("GET", "http://example.com/", nil)
			detection.MakeHttpRequestInCtx(request, dc)
			detection.MakeHttpResponseInCtx(&http.Response{Status: "200 OK", Body: r.Body}, dc)
			_, err := s.DetectResponseInCtx(dc)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, _ := newTransportServer(t, 1)
			reader, writer := io.Pipe()
			req, _ := http.NewRequest("POST", "http://example.com/", reader)
			done := make(chan struct{})
			var detectErr error
			go func() { detectErr = test.detect(s, req); close(done) }()
			t.Cleanup(func() { writer.Close(); reader.Close(); waitTransport(t, done) })
			// Write returns once the adapter is reading, then the upload stalls.
			if _, err := writer.Write([]byte("prefix")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if result, err := s.DetectRequestWithContext(ctx, transportRequest{}); err != nil || !result.Passed() {
				t.Fatalf("slow HTTP input occupied the pool: result=%v err=%v", result, err)
			}
			if err := s.Shutdown(ctx); err != nil {
				t.Fatalf("shutdown waited for caller-owned HTTP input: %v", err)
			}
			writer.Close()
			waitTransport(t, done)
			if !errors.Is(detectErr, ErrClosed) {
				t.Fatalf("buffered detection after shutdown: %v", detectErr)
			}
		})
	}
}

func TestCanceledOrClosedDetectionDoesNotReadHTTPBody(t *testing.T) {
	for _, closed := range []bool{false, true} {
		s, _ := newTransportServer(t, 1)
		reader, writer := io.Pipe()
		req, _ := http.NewRequest("POST", "http://example.com/", reader)
		ctx, cancel := context.WithCancel(context.Background())
		want := context.Canceled
		if closed {
			s.Close()
			want = ErrClosed
		} else {
			cancel()
		}
		done := make(chan struct{})
		var detectErr error
		go func() { _, detectErr = s.DetectHttpRequestWithContext(ctx, req); close(done) }()
		t.Cleanup(func() { writer.Close(); reader.Close(); cancel(); waitTransport(t, done) })
		waitTransport(t, done)
		if !errors.Is(detectErr, want) {
			t.Fatalf("closed=%v: err=%v want=%v", closed, detectErr, want)
		}
	}
}

func TestDetectionCanceledDuringHTTPBufferingDoesNotSend(t *testing.T) {
	s, calls := newTransportServer(t, 1)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	req, _ := http.NewRequest("POST", "http://example.com/", reader)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var detectErr error
	go func() { _, detectErr = s.DetectHttpRequestWithContext(ctx, req); close(done) }()
	if _, err := writer.Write([]byte("prefix")); err != nil {
		t.Fatal(err)
	}
	cancel()
	writer.Close()
	waitTransport(t, done)
	if !errors.Is(detectErr, context.Canceled) || atomic.LoadInt64(calls) != 0 {
		t.Fatalf("canceled input was sent: err=%v dials=%d", detectErr, atomic.LoadInt64(calls))
	}
	data, err := io.ReadAll(req.Body)
	if err != nil || string(data) != "prefix" {
		t.Fatalf("buffered body was not restored: data=%q err=%v", data, err)
	}
}

func TestBufferedDetectionPreservesResponseContextAndBodies(t *testing.T) {
	const responseContext = `{"event_id":"buffered"}`
	contextRead := make(chan string, 1)
	s, err := NewFromSocketFactoryWithPoolSize(func() (net.Conn, error) {
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			if readTransportMessage(peer) != nil {
				return
			}
			if protocol.WriteSection(protocol.MakeSimpleSection(protocol.TAG_HEADER|protocol.MASK_FIRST, []byte(".")), peer) != nil {
				return
			}
			if protocol.WriteSection(protocol.MakeSimpleSection(protocol.TAG_CONTEXT|protocol.MASK_LAST, []byte(responseContext)), peer) != nil {
				return
			}
			for {
				sec, err := protocol.ReadSection(peer)
				if err != nil {
					return
				}
				var data bytes.Buffer
				if sec.WriteBody(&data) != nil {
					return
				}
				if sec.Header().Tag.Strip() == protocol.TAG_CONTEXT {
					contextRead <- data.String()
				}
				if sec.Header().Tag.IsLast() {
					_ = writeTransportPass(peer)
					_, _ = io.Copy(io.Discard, peer)
					return
				}
			}
		}()
		return client, nil
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dc := detection.New()
	req, _ := http.NewRequest("POST", "http://example.com/", strings.NewReader("request body"))
	rsp := &http.Response{Status: "200 OK", Body: io.NopCloser(strings.NewReader("response body"))}
	originalRequest := detection.MakeHttpRequestInCtx(req, dc)
	originalResponse := detection.MakeHttpResponseInCtx(rsp, dc)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	requestResult, responseResult, err := s.DetectWithContext(ctx, dc)
	if err != nil || !requestResult.Passed() || !responseResult.Passed() {
		t.Fatalf("request=%v response=%v err=%v", requestResult, responseResult, err)
	}
	if dc.Request != originalRequest || dc.Response != originalResponse || string(dc.T1KContext) != responseContext {
		t.Fatal("detection context was not restored")
	}
	select {
	case got := <-contextRead:
		if got != responseContext {
			t.Fatalf("response detection context=%q", got)
		}
	default:
		t.Fatal("response context was not sent")
	}
	for _, body := range []struct {
		reader io.ReadCloser
		want   string
	}{{req.Body, "request body"}, {rsp.Body, "response body"}} {
		data, err := io.ReadAll(body.reader)
		body.reader.Close()
		if err != nil || string(data) != body.want {
			t.Fatalf("replayed body=%q err=%v", data, err)
		}
	}
}
