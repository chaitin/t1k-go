package detection

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type trackedBody struct {
	io.Reader
	closed int
}

func (b *trackedBody) Close() error { b.closed++; return nil }
func TestNilHTTPBodiesAreEmpty(t *testing.T) {
	request, _ := http.NewRequest("GET", "http://example.com/", nil)
	req := MakeHttpRequest(request)
	response := &http.Response{Status: "200 OK"}
	rsp := MakeHttpResponseInCtx(response, New())
	for _, get := range []func() (uint32, io.ReadCloser, error){req.Body, rsp.Body} {
		size, body, err := get()
		if err != nil || size != 0 || body == nil {
			t.Fatalf("size=%d body=%v err=%v", size, body, err)
		}
		data, err := io.ReadAll(body)
		body.Close()
		if err != nil || len(data) != 0 {
			t.Fatalf("data=%q err=%v", data, err)
		}
	}
}
func TestBodyReplayRetainsOriginalCloseOwnership(t *testing.T) {
	t.Run("request", func(t *testing.T) {
		original := &trackedBody{Reader: strings.NewReader("request body")}
		req, _ := http.NewRequest("POST", "http://example.com/", original)
		wrapped := MakeHttpRequest(req)
		_, body, err := wrapped.Body()
		if err != nil {
			t.Fatal(err)
		}
		body.Close()
		if original.closed != 0 {
			t.Fatal("detection closed caller body")
		}
		replay, err := io.ReadAll(req.Body)
		if err != nil || string(replay) != "request body" {
			t.Fatalf("body=%q err=%v", replay, err)
		}
		req.Body.Close()
		if original.closed != 1 {
			t.Fatalf("original closes=%d", original.closed)
		}
	})
	t.Run("response", func(t *testing.T) {
		original := &trackedBody{Reader: strings.NewReader("response body")}
		rsp := &http.Response{Body: original}
		wrapped := MakeHttpResponseInCtx(rsp, New())
		_, body, err := wrapped.Body()
		if err != nil {
			t.Fatal(err)
		}
		body.Close()
		if original.closed != 0 {
			t.Fatal("detection closed caller body")
		}
		replay, err := io.ReadAll(rsp.Body)
		if err != nil || string(replay) != "response body" {
			t.Fatalf("body=%q err=%v", replay, err)
		}
		rsp.Body.Close()
		if original.closed != 1 {
			t.Fatalf("original closes=%d", original.closed)
		}
	})
}

var partialReadError = errors.New("interrupted body")

type partialBody struct {
	stage  int
	closed int
}

func (b *partialBody) Read(p []byte) (int, error) {
	b.stage++
	switch b.stage {
	case 1:
		return copy(p, "prefix"), partialReadError
	case 2:
		return copy(p, "suffix"), io.EOF
	default:
		return 0, io.EOF
	}
}
func (b *partialBody) Close() error { b.closed++; return nil }
func TestBodyReadFailurePreservesConsumedPrefix(t *testing.T) {
	original := &partialBody{}
	req, _ := http.NewRequest("POST", "http://example.com/", original)
	if _, _, err := MakeHttpRequest(req).Body(); !errors.Is(err, partialReadError) {
		t.Fatalf("error=%v", err)
	}
	replay, err := io.ReadAll(req.Body)
	if err != nil || !bytes.Equal(replay, []byte("prefixsuffix")) {
		t.Fatalf("body=%q err=%v", replay, err)
	}
	req.Body.Close()
	if original.closed != 1 {
		t.Fatalf("original closes=%d", original.closed)
	}
}
func TestResponseRequiresRequestContext(t *testing.T) {
	for _, dc := range []*DetectionContext{nil, New()} {
		rsp := MakeHttpResponseInCtx(&http.Response{}, dc)
		if _, err := rsp.RequestHeader(); err == nil {
			t.Fatal("missing request accepted")
		}
	}
}
