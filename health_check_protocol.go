package t1k

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	HEALTH_CHECK_T1K_PROTOCOL  = "t1k"
	HEALTH_CHECK_HTTP_PROTOCOL = "http"
)

type HCProtocol interface{ Check() (bool, string) }
type T1KProtocol struct {
	Addresses []string
	Timeout   int64
}
type T1kHealthCheckResult struct {
	OK     bool
	Server string
	Info   string
}
type HTTPProtocol struct {
	Addresses []string
	Timeout   int64
}
type HTTPHealthCheckResult = T1kHealthCheckResult

// checkHealthAddresses cancels and joins every probe, including after early failure.
func checkHealthAddresses(parent context.Context, addresses []string, timeout int64, check func(context.Context, string) error) (bool, string) {
	if len(addresses) == 0 {
		return false, "not available address"
	}
	if timeout <= 0 {
		timeout = 3000
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeout)*time.Millisecond)
	results := make(chan T1kHealthCheckResult, len(addresses))
	var workers sync.WaitGroup
	for _, address := range addresses {
		workers.Add(1)
		go func(address string) {
			defer workers.Done()
			err := check(ctx, address)
			result := T1kHealthCheckResult{OK: err == nil, Server: address}
			if err != nil {
				result.Info = err.Error()
			}
			results <- result
		}(address)
	}
	defer workers.Wait()
	defer cancel()
	for range addresses {
		select {
		case <-ctx.Done():
			return false, ctx.Err().Error()
		case result := <-results:
			if !result.OK {
				return false, fmt.Sprintf("server %s health check error: %s", result.Server, result.Info)
			}
		}
	}
	return true, ""
}
func (p *T1KProtocol) Check() (bool, string) { return p.CheckContext(context.Background()) }
func (p *T1KProtocol) CheckContext(ctx context.Context) (bool, string) {
	return checkHealthAddresses(ctx, p.Addresses, p.Timeout, func(ctx context.Context, address string) error {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err != nil {
			return err
		}
		defer conn.Close()
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				return err
			}
		}
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-ctx.Done():
				conn.Close()
			case <-stop:
			}
		}()
		defer func() { close(stop); <-done }()
		return DoHeartbeat(conn)
	})
}
func NewT1KProtocol(addresses []string, timeout int64) *T1KProtocol {
	return &T1KProtocol{Addresses: append([]string(nil), addresses...), Timeout: timeout}
}
func (p *HTTPProtocol) Check() (bool, string) { return p.CheckContext(context.Background()) }
func (p *HTTPProtocol) CheckContext(ctx context.Context) (bool, string) {
	return checkHealthAddresses(ctx, p.Addresses, p.Timeout, func(ctx context.Context, address string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, body)
		}
		return nil
	})
}
func NewHTTPProtocol(addresses []string, timeout int64, enableTLS bool) *HTTPProtocol {
	scheme := "http"
	if enableTLS {
		scheme = "https"
	}
	urls := make([]string, 0, len(addresses))
	for _, address := range addresses {
		urls = append(urls, fmt.Sprintf("%s://%s/stat", scheme, address))
	}
	return &HTTPProtocol{Addresses: urls, Timeout: timeout}
}
