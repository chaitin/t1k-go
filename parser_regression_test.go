package t1k

import (
	"bytes"
	"errors"
	"github.com/chaitin/t1k-go/detection"
	protocol "github.com/chaitin/t1k-go/t1k"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestVerdictLengthRejectedBeforePayloadRead(t *testing.T) {
	for _, first := range []bool{true, false} {
		var data []byte
		if !first {
			data = parserFrame(protocol.TAG_CONTEXT|protocol.MASK_FIRST, "{}")
		}
		tag := protocol.TAG_HEADER | protocol.MASK_LAST
		if first {
			tag |= protocol.MASK_FIRST
		}
		data = append(data, protocol.MakeHeader(tag, ^uint32(0)).Serialize()...)
		const payload = "unread payload"
		data = append(data, payload...)
		reader := bytes.NewReader(data)
		if _, err := readDetectionResult(reader); err == nil || !strings.Contains(err.Error(), "len(T1K_HEADER) != 1") {
			t.Fatalf("first=%v: err=%v", first, err)
		}
		if reader.Len() != len(payload) {
			t.Fatal("invalid verdict payload was read before checking its length")
		}
	}
}

func parserFrame(tag protocol.Tag, body string) []byte {
	var out bytes.Buffer
	protocol.WriteSection(protocol.MakeSimpleSection(tag, []byte(body)), &out)
	return out.Bytes()
}
func TestDetectionResultRequiresVerdict(t *testing.T) {
	missing := parserFrame(protocol.TAG_CONTEXT|protocol.MASK_FIRST|protocol.MASK_LAST, `{"event_id":"test"}`)
	if result, err := readDetectionResult(bytes.NewReader(missing)); err == nil || result != nil {
		t.Fatalf("missing verdict accepted: %+v %v", result, err)
	}
	valid := parserFrame(protocol.TAG_HEADER|protocol.MASK_FIRST|protocol.MASK_LAST, ".")
	result, err := readDetectionResult(bytes.NewReader(valid))
	if err != nil || !result.Passed() {
		t.Fatalf("valid result rejected: %+v %v", result, err)
	}
}
func TestDetectionConflictingVerdicts(t *testing.T) {
	for _, last := range []string{".", "!"} {
		data := append(parserFrame(protocol.TAG_HEADER|protocol.MASK_FIRST, "."), parserFrame(protocol.TAG_HEADER|protocol.MASK_LAST, last)...)
		_, err := readDetectionResult(bytes.NewReader(data))
		if (err != nil) != (last != ".") {
			t.Fatalf("last=%q err=%v", last, err)
		}
	}
}

type parserExchange struct {
	*bytes.Reader
	written bytes.Buffer
}

func (e *parserExchange) Write(p []byte) (int, error) { return e.written.Write(p) }
func TestHeartbeatKeepsAckCompatibility(t *testing.T) {
	for _, data := range [][]byte{
		parserFrame(protocol.MASK_FIRST|protocol.MASK_LAST, ""),
		parserFrame(protocol.TAG_HEADER|protocol.MASK_FIRST|protocol.MASK_LAST, "."),
	} {
		exchange := &parserExchange{Reader: bytes.NewReader(data)}
		if err := DoHeartbeat(exchange); err != nil {
			t.Fatalf("ACK rejected: %x %v", data, err)
		}
		if exchange.written.Len() != 5 {
			t.Fatalf("heartbeat sent %d bytes", exchange.written.Len())
		}
	}
}

var parserBodyError = errors.New("body read failed")

type parserBadRequest struct{ extraCalled bool }

func (r *parserBadRequest) Header() ([]byte, error)              { return []byte("GET / HTTP/1.1\r\n\r\n"), nil }
func (r *parserBadRequest) Body() (uint32, io.ReadCloser, error) { return 0, nil, parserBodyError }
func (r *parserBadRequest) Extra() ([]byte, error)               { r.extraCalled = true; return nil, nil }

type parserBadResponse struct{ parserBadRequest }

func (r *parserBadResponse) RequestHeader() ([]byte, error) { return r.Header() }
func (r *parserBadResponse) T1KContext() ([]byte, error)    { return nil, nil }
func TestSerializationPropagatesBodyErrors(t *testing.T) {
	req := &parserBadRequest{}
	var out bytes.Buffer
	if err := writeDetectionRequest(&out, req); !errors.Is(err, parserBodyError) {
		t.Fatalf("request error=%v", err)
	}
	if req.extraCalled {
		t.Fatal("continued request after Body error")
	}
	rsp := &parserBadResponse{}
	if err := writeDetectionResponse(&out, rsp); !errors.Is(err, parserBodyError) {
		t.Fatalf("response error=%v", err)
	}
	if rsp.extraCalled {
		t.Fatal("continued response after Body error")
	}
}
func TestMissingDetectionContextsReturnErrors(t *testing.T) {
	var stream bytes.Buffer
	if _, err := DetectRequestInCtx(&stream, nil); err == nil {
		t.Fatal("nil request context accepted")
	}
	if _, err := DetectResponseInCtx(&stream, detection.New()); err == nil {
		t.Fatal("missing response accepted")
	}
	if _, _, err := Detect(&stream, nil); err == nil {
		t.Fatal("nil combined context accepted")
	}
	if _, err := DetectHttpRequest(&stream, (*http.Request)(nil)); err == nil {
		t.Fatal("nil HTTP request accepted")
	}
}
