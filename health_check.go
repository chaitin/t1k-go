package t1k

import (
	"context"
	"errors"
	"sync"
	"time"
)

type HealthCheckConfig struct {
	Interval            int64 // seconds, default 1
	HealthThreshold     int64 // default 5
	UnhealthThreshold   int64 // default 3
	Addresses           []string
	Timeout             int64 // milliseconds, default 3000
	HealthCheckProtocol string
	EnableTLS           bool
}
type HealthCheckStats struct {
	Count           uint64
	ErrorCount      int64
	Panic           bool
	LatestErrorInfo string
	Status          string
}
type HealthCheckService struct {
	healthCheckConfig *HealthCheckConfig
	// Stats is retained for compatibility. Use HealthCheckStats for concurrent reads.
	Stats      *HealthCheckStats
	configChan chan *HealthCheckConfig
	exitChan   chan struct{}
	doneChan   chan struct{}
	mu         sync.RWMutex
	running    bool
	closeOnce  sync.Once
	ctx        context.Context
	cancel     context.CancelFunc
}

const (
	HealthCheckRunningStatus = "running"
	HealthCheckStoppedStatus = "stopped"
)

func (hcs *HealthCheckService) IsHealth() bool {
	hcs.mu.RLock()
	defer hcs.mu.RUnlock()
	return hcs.healthCheckConfig != nil && !hcs.Stats.Panic &&
		hcs.Stats.ErrorCount >= 0 && hcs.Stats.ErrorCount <= hcs.healthCheckConfig.UnhealthThreshold
}
func (hcs *HealthCheckService) HealthDetailInfo() string {
	hcs.mu.RLock()
	defer hcs.mu.RUnlock()
	return hcs.Stats.LatestErrorInfo
}
func (hcs *HealthCheckService) HealthCheckStats() HealthCheckStats {
	hcs.mu.RLock()
	defer hcs.mu.RUnlock()
	return *hcs.Stats
}
func (hcs *HealthCheckService) UpdateConfig(config *HealthCheckConfig) error {
	if config == nil {
		return errors.New("nil health check config")
	}
	next := *config
	next.Addresses = append([]string(nil), config.Addresses...)
	if next.Interval <= 0 {
		next.Interval = 1
	}
	if next.UnhealthThreshold <= 0 {
		next.UnhealthThreshold = 3
	}
	if next.HealthThreshold <= 0 {
		next.HealthThreshold = 5
	}
	if next.Timeout <= 0 {
		next.Timeout = 3000
	}
	select {
	case <-hcs.exitChan:
		return errors.New("health check closed")
	default:
	}
	select {
	case <-hcs.exitChan:
		return errors.New("health check closed")
	case hcs.configChan <- &next:
		return nil
	}
}
func (hcs *HealthCheckService) GetHealthCheckProtocol() string {
	hcs.mu.RLock()
	defer hcs.mu.RUnlock()
	if hcs.healthCheckConfig == nil {
		return ""
	}
	return hcs.healthCheckConfig.HealthCheckProtocol
}
func (hcs *HealthCheckService) CaclErrorCount(ok bool, info string) {
	hcs.mu.Lock()
	defer hcs.mu.Unlock()
	if hcs.healthCheckConfig == nil {
		return
	}
	if !ok {
		if hcs.Stats.ErrorCount < 0 {
			hcs.Stats.ErrorCount = -hcs.healthCheckConfig.HealthThreshold
		} else {
			hcs.Stats.ErrorCount++
			hcs.Stats.LatestErrorInfo = info
			if hcs.Stats.ErrorCount > hcs.healthCheckConfig.UnhealthThreshold {
				hcs.Stats.ErrorCount = -hcs.healthCheckConfig.HealthThreshold
			}
		}
	} else {
		if hcs.Stats.ErrorCount < 0 {
			hcs.Stats.ErrorCount++
		} else {
			hcs.Stats.ErrorCount = 0
		}
		hcs.Stats.LatestErrorInfo = ""
	}
}
func (hcs *HealthCheckService) ClearStats() {
	hcs.mu.Lock()
	defer hcs.mu.Unlock()
	*hcs.Stats = HealthCheckStats{Status: HealthCheckStoppedStatus}
}

// Run waits for configuration and exits even if Close precedes configuration.
// Only one invocation owns the worker; later invocations return immediately.
func (hcs *HealthCheckService) Run() error {
	hcs.mu.Lock()
	select {
	case <-hcs.exitChan:
		hcs.mu.Unlock()
		return nil
	default:
	}
	if hcs.running {
		hcs.mu.Unlock()
		return nil
	}
	hcs.running = true
	hcs.mu.Unlock()
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
		hcs.mu.Lock()
		if recover() != nil {
			hcs.Stats.Panic = true
		}
		hcs.Stats.Status = HealthCheckStoppedStatus
		hcs.mu.Unlock()
		close(hcs.doneChan)
	}()
	var ticks <-chan time.Time
	var config *HealthCheckConfig
	for {
		select {
		case <-hcs.exitChan:
			hcs.ClearStats()
			return nil
		case config = <-hcs.configChan:
			if ticker != nil {
				ticker.Stop()
			}
			ticker = time.NewTicker(time.Duration(config.Interval) * time.Second)
			ticks = ticker.C
			hcs.mu.Lock()
			hcs.healthCheckConfig = config
			*hcs.Stats = HealthCheckStats{Status: HealthCheckRunningStatus}
			hcs.mu.Unlock()
		case <-ticks:
			hcs.mu.Lock()
			hcs.Stats.Count++
			hcs.mu.Unlock()
			var ok bool
			var info string
			if config.HealthCheckProtocol == HEALTH_CHECK_HTTP_PROTOCOL {
				ok, info = NewHTTPProtocol(config.Addresses, config.Timeout, config.EnableTLS).CheckContext(hcs.ctx)
			} else {
				ok, info = NewT1KProtocol(config.Addresses, config.Timeout).CheckContext(hcs.ctx)
			}
			hcs.CaclErrorCount(ok, info)
		}
	}
}
func (hcs *HealthCheckService) Close() {
	hcs.closeOnce.Do(func() { hcs.cancel(); close(hcs.exitChan) })
	hcs.mu.RLock()
	running := hcs.running
	hcs.mu.RUnlock()
	if running {
		<-hcs.doneChan
	}
}
func NewHealthCheckService() (*HealthCheckService, error) {
	ctx, cancel := context.WithCancel(context.Background())
	return &HealthCheckService{
		Stats:      &HealthCheckStats{Status: HealthCheckStoppedStatus},
		configChan: make(chan *HealthCheckConfig, 1),
		exitChan:   make(chan struct{}), doneChan: make(chan struct{}),
		ctx: ctx, cancel: cancel,
	}, nil
}
