package t1k

import (
	"context"
	"io"

	"github.com/chaitin/t1k-go/detection"
)

// The HTTP adapters read and restore the caller's body before leasing a WAF
// connection. HTTP transport read timeouts remain the caller's responsibility.
// Custom Request/Response implementations retain control of their own I/O.
type bufferedRequest struct {
	detection.Request
	header []byte
	size   uint32
	body   io.ReadCloser
}

func (r *bufferedRequest) Header() ([]byte, error) { return r.header, nil }

func (r *bufferedRequest) Body() (uint32, io.ReadCloser, error) {
	return r.size, r.body, nil
}

func (s *Server) checkDetectionContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.poolLock.Lock()
	defer s.poolLock.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

func (s *Server) prepareRequestBody(ctx context.Context, req detection.Request) (detection.Request, error) {
	if err := s.checkDetectionContext(ctx); err != nil {
		return nil, err
	}
	if _, ok := req.(*detection.HttpRequest); !ok {
		return req, nil
	}
	header, err := req.Header()
	if err != nil {
		return nil, err
	}
	size, body, err := req.Body()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	// HttpRequest.Body returns an independent in-memory reader with a no-op
	// Close. The transport retries only before the first header is written,
	// so this reader has not been consumed when a retry starts.
	return &bufferedRequest{Request: req, header: header, size: size, body: body}, nil
}

type bufferedResponse struct {
	detection.Response
	requestHeader []byte
	header        []byte
	size          uint32
	body          io.ReadCloser
}

func (r *bufferedResponse) RequestHeader() ([]byte, error) { return r.requestHeader, nil }
func (r *bufferedResponse) Header() ([]byte, error)        { return r.header, nil }

func (r *bufferedResponse) Body() (uint32, io.ReadCloser, error) {
	return r.size, r.body, nil
}

func (s *Server) prepareResponseBody(ctx context.Context, rsp detection.Response) (detection.Response, error) {
	if err := s.checkDetectionContext(ctx); err != nil {
		return nil, err
	}
	if _, ok := rsp.(*detection.HttpResponse); !ok {
		return rsp, nil
	}
	requestHeader, err := rsp.RequestHeader()
	if err != nil {
		return nil, err
	}
	header, err := rsp.Header()
	if err != nil {
		return nil, err
	}
	size, body, err := rsp.Body()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return &bufferedResponse{Response: rsp, requestHeader: requestHeader, header: header, size: size, body: body}, nil
}
