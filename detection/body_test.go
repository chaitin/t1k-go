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
	for _, limit := range []uint32{0, 20} {
		original := &partialBody{}
		req, _ := http.NewRequest("POST", "http://example.com/", original)
		wrapped := MakeHttpRequest(req)
		wrapped.MaxBodySize = limit
		if _, _, err := wrapped.Body(); !errors.Is(err, partialReadError) {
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
}
func TestResponseRequiresRequestContext(t *testing.T) {
	for _, dc := range []*DetectionContext{nil, New()} {
		rsp := MakeHttpResponseInCtx(&http.Response{}, dc)
		if _, err := rsp.RequestHeader(); err == nil {
			t.Fatal("missing request accepted")
		}
	}
}

func TestBodyLimitPreservesUnreadSuffixAndCloseOwnership(t *testing.T) {
	for _, kind := range []string{"request", "response"} {
		for _, test := range []struct {
			name    string
			payload string
			limit   uint32
		}{
			{name: "unlimited", payload: "prefix-suffix"},
			{name: "truncated", payload: "prefix-suffix", limit: 6},
			{name: "exact", payload: "prefix", limit: 6},
			{name: "short", payload: "pre", limit: 6},
			{name: "empty", limit: 6},
		} {
			t.Run(kind+"/"+test.name, func(t *testing.T) {
				source := strings.NewReader(test.payload)
				original := &trackedBody{Reader: source}
				var get func() (uint32, io.ReadCloser, error)
				var replay func() io.ReadCloser
				if kind == "request" {
					req, _ := http.NewRequest("POST", "http://example.com/", original)
					wrapped := MakeHttpRequest(req)
					wrapped.MaxBodySize = test.limit
					get = wrapped.Body
					replay = func() io.ReadCloser { return req.Body }
				} else {
					rsp := &http.Response{Body: original}
					wrapped := MakeHttpResponseInCtx(rsp, New())
					wrapped.MaxBodySize = test.limit
					get = wrapped.Body
					replay = func() io.ReadCloser { return rsp.Body }
				}
				want := test.payload
				if test.limit > 0 && len(want) > int(test.limit) {
					want = want[:test.limit]
				}
				// Re-reading the adapter must replay the same prefix, without
				// consuming more of the original stream.
				for i := 0; i < 2; i++ {
					size, body, err := get()
					if err != nil {
						t.Fatal(err)
					}
					data, err := io.ReadAll(body)
					body.Close()
					if err != nil || string(data) != want || size != uint32(len(want)) {
						t.Fatalf("body=%q size=%d err=%v", data, size, err)
					}
					if source.Len() != len(test.payload)-len(want) || original.closed != 0 {
						t.Fatalf("unread=%d closes=%d", source.Len(), original.closed)
					}
				}
				forwarded, err := io.ReadAll(replay())
				if err != nil || string(forwarded) != test.payload {
					t.Fatalf("forwarded=%q err=%v", forwarded, err)
				}
				replay().Close()
				if original.closed != 1 {
					t.Fatalf("original closes=%d", original.closed)
				}
			})
		}
	}
}
