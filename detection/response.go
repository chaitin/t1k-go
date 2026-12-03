package detection

import (
	"bytes"
	"fmt"
	"io"
	"net/http"

	"github.com/chaitin/t1k-go/misc"
)

type Response interface {
	RequestHeader() ([]byte, error)
	Header() ([]byte, error)
	Body() (uint32, io.ReadCloser, error)
	Extra() ([]byte, error)
	T1KContext() ([]byte, error)
}

type HttpResponse struct {
	rsp *http.Response
	dc  *DetectionContext // this is a must-have
	// MaxBodySize limits bytes read for detection; zero reads the full body.
	// Set before detection. The original response retains its complete body.
	MaxBodySize uint32
}

func MakeHttpResponseInCtx(rsp *http.Response, dc *DetectionContext) *HttpResponse {
	ret := &HttpResponse{
		rsp: rsp,
		dc:  dc,
	}
	if dc == nil {
		return ret
	}
	dc.Response = ret
	dc.RspBeginTime = misc.Now()
	return ret
}

func (r *HttpResponse) RequestHeader() ([]byte, error) {
	if r == nil || r.dc == nil || r.dc.Request == nil {
		return nil, fmt.Errorf("missing request context for response detection")
	}
	return r.dc.Request.Header()
}

func (r *HttpResponse) Header() ([]byte, error) {
	if r == nil || r.rsp == nil {
		return nil, fmt.Errorf("missing HTTP response")
	}
	var buf bytes.Buffer
	statusLine := fmt.Sprintf("HTTP/1.1 %s\n", r.rsp.Status)
	_, err := buf.Write([]byte(statusLine))
	if err != nil {
		return nil, err
	}
	err = r.rsp.Header.Write(&buf)
	if err != nil {
		return nil, err
	}
	_, err = buf.Write([]byte("\r\n"))
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (r *HttpResponse) Body() (uint32, io.ReadCloser, error) {
	if r == nil || r.rsp == nil {
		return 0, nil, fmt.Errorf("missing HTTP response")
	}
	bodyBytes, replay, err := readBody(r.rsp.Body, r.MaxBodySize)
	r.rsp.Body = replay
	if err != nil {
		return 0, nil, err
	}
	return uint32(len(bodyBytes)), io.NopCloser(bytes.NewReader(bodyBytes)), nil
}

func (r *HttpResponse) Extra() ([]byte, error) {
	if r == nil || r.dc == nil {
		return nil, fmt.Errorf("missing response detection context")
	}
	return GenResponseExtra(r.dc), nil
}

func (r *HttpResponse) T1KContext() ([]byte, error) {
	if r == nil || r.dc == nil {
		return nil, fmt.Errorf("missing response detection context")
	}
	return r.dc.T1KContext, nil
}
