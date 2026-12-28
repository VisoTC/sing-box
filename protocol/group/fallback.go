package group

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

type FallbackCandidate struct {
	Tag         string    `json:"tag"`
	Healthy     bool      `json:"healthy"`
	Failures    int       `json:"failures"`
	Successes   int       `json:"successes"`
	LastSuccess time.Time `json:"last_success,omitzero"`
	Latency     int64     `json:"latency_ms"`
}

type FallbackStatus struct {
	Selected   string              `json:"selected"`
	Candidates []FallbackCandidate `json:"candidates"`
	Reason     string              `json:"reason"`
}

type Fallback struct {
	outbound.Adapter
	logger               log.ContextLogger
	manager              adapter.OutboundManager
	tags                 []string
	members              []adapter.Outbound
	url                  string
	interval, timeout    time.Duration
	failures, recoveries int
	mu                   sync.RWMutex
	status               FallbackStatus
	initialProbe         sync.Once
	history              *urltest.HistoryStorage
	lifecycle            context.Context
}

var _ adapter.OutboundGroup = (*Fallback)(nil)
var errFallbackDown = errors.New("no healthy fallback candidate")

func RegisterFallback(r *outbound.Registry) {
	outbound.Register(r, C.TypeFallback, NewFallback)
}

func fallbackDefault[T any](o *T, d T) T {
	if o == nil {
		return d
	}
	return *o
}

func NewFallback(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options option.FallbackOutboundOptions) (adapter.Outbound, error) {
	g := &Fallback{
		history:    service.PtrFromContext[urltest.HistoryStorage](ctx),
		lifecycle:  ctx,
		Adapter:    outbound.NewAdapter(C.TypeFallback, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		logger:     logger,
		manager:    service.FromContext[adapter.OutboundManager](ctx),
		tags:       options.Outbounds,
		url:        options.URL,
		interval:   time.Duration(fallbackDefault(options.Interval, badoption.Duration(time.Minute))),
		timeout:    time.Duration(fallbackDefault(options.Timeout, badoption.Duration(5*time.Second))),
		failures:   fallbackDefault(options.Failures, 3),
		recoveries: fallbackDefault(options.Recoveries, 2),
	}
	u, err := url.Parse(options.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("invalid probe URL")
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && ip.IsLoopback()) {
		return nil, errors.New("probe URL requires HTTPS or loopback HTTP")
	}
	if tag == "" || len(g.tags) == 0 || len(g.tags) > 32 || g.failures < 1 || g.recoveries < 1 || g.interval < time.Second || g.timeout <= 0 || g.timeout > 30*time.Second {
		return nil, errors.New("invalid fallback thresholds, timing or group size")
	}
	for i, name := range g.tags {
		if name == tag || name == "" || slices.Contains(g.tags[:i], name) {
			return nil, errors.New("duplicate or invalid candidate")
		}
		g.status.Candidates = append(g.status.Candidates, FallbackCandidate{Tag: name})
	}
	return g, nil
}

func (g *Fallback) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		for _, tag := range g.tags {
			member, ok := g.manager.Outbound(tag)
			if !ok || !slices.Contains(member.Network(), N.NetworkTCP) {
				return errors.New("missing or non-TCP fallback member: " + tag)
			}
			g.members = append(g.members, member)
		}
	case adapter.StartStateStarted:
		ctx := scope.Context()
		g.ensureProbed()
		done := make(chan struct{})
		go func() {
			defer close(done)
			timer := time.NewTicker(g.interval)
			defer timer.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
					g.probe(ctx)
				}
			}
		}()
		scope.Add(func() error { <-done; return nil })
	}
	return nil
}

// A round is published atomically. The first reply never wins by being fastest.
// Remote rule sets may dial through this group before StartStateStarted.
func (g *Fallback) ensureProbed() {
	if g.lifecycle != nil {
		g.initialProbe.Do(func() { g.probe(g.lifecycle) })
	}
}

func (g *Fallback) probe(ctx context.Context) {
	results := make([]time.Duration, len(g.members))
	var wg sync.WaitGroup
	for i, member := range g.members {
		wg.Go(func() {
			start := time.Now()
			if probeFallback(ctx, member, g.url, g.timeout) {
				results[i] = max(time.Nanosecond, time.Since(start))
			}
		})
	}
	wg.Wait()
	if ctx.Err() == nil {
		g.record(results, time.Now().UTC())
	}
}

func probeFallback(ctx context.Context, member adapter.Outbound, target string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	// No system proxy, redirect or shared socket may bypass the candidate.
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
			return member.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr(addr))
		},
		MaxResponseHeaderBytes: 16 << 10,
	}
	defer transport.CloseIdleConnections()
	res, err := transport.RoundTrip(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode >= 200 && res.StatusCode < 300
}

func (g *Fallback) record(results []time.Duration, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	initial := g.status.Reason == ""
	old := g.status.Selected
	g.status.Selected = ""
	for i, elapsed := range results {
		c := &g.status.Candidates[i]
		c.Latency = elapsed.Milliseconds()
		if elapsed > 0 {
			c.Successes++
			c.Failures = 0
			c.LastSuccess = now
			if initial || c.Successes >= g.recoveries {
				c.Healthy = true
			}
		} else {
			c.Successes = 0
			c.Failures++
			if c.Failures >= g.failures {
				c.Healthy = false
			}
		}
		if c.Healthy && g.status.Selected == "" {
			g.status.Selected = c.Tag
		}
	}
	switch {
	case !initial && old == g.status.Selected:
		return
	case g.status.Selected == "":
		g.status.Reason = "unavailable"
	case initial:
		g.status.Reason = "initial"
	case old == "" || slices.Index(g.tags, g.status.Selected) < slices.Index(g.tags, old):
		g.status.Reason = "recovered"
	default:
		g.status.Reason = "failover"
	}
	if g.history != nil {
		g.history.NotifyUpdated()
	}
	if g.logger != nil {
		if g.status.Selected == "" {
			g.logger.Warn("no healthy fallback candidate")
		} else {
			g.logger.Info("selected ", g.status.Selected, " (", g.status.Reason, ")")
		}
	}
}

func (g *Fallback) Status() FallbackStatus {
	g.mu.RLock()
	defer g.mu.RUnlock()
	s := g.status
	s.Candidates = slices.Clone(s.Candidates)
	return s
}

func (g *Fallback) All() []string                     { return slices.Clone(g.tags) }
func (g *Fallback) References() ([]string, []string)  { return g.All(), nil }
func (g *Fallback) AttachConnection(io.Closer) func() { return func() {} }

func (g *Fallback) Selected(network string) adapter.Outbound {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for i, c := range g.status.Candidates {
		if c.Healthy && slices.Contains(g.members[i].Network(), network) {
			return g.members[i]
		}
	}
	return nil
}

func (g *Fallback) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	g.ensureProbed()
	out := g.Selected(N.NetworkName(network))
	if out == nil {
		return nil, errFallbackDown
	}
	return out.DialContext(ctx, network, destination)
}

func (g *Fallback) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	g.ensureProbed()
	out := g.Selected(N.NetworkUDP)
	if out == nil {
		return nil, errFallbackDown
	}
	return out.ListenPacket(ctx, destination)
}
