package group

import (
	"context"
	"io"
	"maps"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/batch"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

func RegisterURLTest(registry *outbound.Registry) {
	outbound.Register[option.URLTestOutboundOptions](registry, C.TypeURLTest, NewURLTest)
}

var (
	_ adapter.OutboundGroup           = (*URLTest)(nil)
	_ adapter.InterfaceUpdateListener = (*URLTest)(nil)
	_ adapter.Referrer                = (*URLTest)(nil)
)

type URLTest struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	logger                       log.ContextLogger
	tags                         []string
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	group                        *URLTestGroup
	checkAccess                  sync.Mutex
	interruptExternalConnections bool
}

func NewURLTest(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.URLTestOutboundOptions) (adapter.Outbound, error) {
	outbound := &URLTest{
		Adapter:                      outbound.NewAdapter(C.TypeURLTest, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		link:                         options.URL,
		interval:                     time.Duration(options.Interval),
		tolerance:                    options.Tolerance,
		idleTimeout:                  time.Duration(options.IdleTimeout),
		interruptExternalConnections: options.InterruptExistConnections,
	}
	if len(outbound.tags) == 0 {
		return nil, E.New("missing tags")
	}
	tagSet := make(map[string]struct{}, len(outbound.tags))
	for _, tag := range outbound.tags {
		_, loaded := tagSet[tag]
		if loaded {
			return nil, E.New("duplicate tag: ", tag)
		}
		tagSet[tag] = struct{}{}
	}
	return outbound, nil
}

func (s *URLTest) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		outbounds := make([]adapter.Outbound, 0, len(s.tags))
		for i, tag := range s.tags {
			detour, loaded := s.outbound.Outbound(tag)
			if !loaded {
				return E.New("outbound ", i, " not found: ", tag)
			}
			outbounds = append(outbounds, detour)
		}
		group, err := NewURLTestGroup(s.ctx, s.outbound, s.logger, outbounds, s.link, s.interval, s.tolerance, s.idleTimeout, s.interruptExternalConnections)
		if err != nil {
			return err
		}
		s.group = group
	case adapter.StartStateStarted:
		s.group.PostStart()
		scope.Add(s.group.Close)
	}
	return nil
}

func (s *URLTest) All() []string {
	return s.tags
}

func (s *URLTest) Selected(network string) adapter.Outbound {
	var outbound adapter.Outbound
	if network == N.NetworkUDP {
		outbound = s.group.selectedOutboundUDP.Load()
	} else {
		outbound = s.group.selectedOutboundTCP.Load()
	}
	if outbound == nil {
		outbound, _ = s.group.Select(network)
	}
	return outbound
}

func (s *URLTest) AttachConnection(closer io.Closer) func() {
	s.group.Touch()
	return s.group.interruptGroup.Add(closer, true)
}

func (s *URLTest) References() ([]string, []string) {
	group := s.group
	if group == nil {
		return nil, nil
	}
	var references []string
	selectedOutboundTCP := group.selectedOutboundTCP.Load()
	selectedOutboundUDP := group.selectedOutboundUDP.Load()
	if selectedOutboundTCP != nil {
		references = append(references, selectedOutboundTCP.Tag())
	}
	if selectedOutboundUDP != nil && selectedOutboundUDP != selectedOutboundTCP {
		references = append(references, selectedOutboundUDP.Tag())
	}
	return references, nil
}

func (s *URLTest) URLTest(ctx context.Context) (map[string]uint16, error) {
	return s.group.URLTest(ctx)
}

func (s *URLTest) CheckOutbounds() {
	s.group.CheckOutbounds(s.ctx, true)
}

func (s *URLTest) PerformUpdateCheck() {
	if s.group.performUpdateCheck() {
		s.group.history.NotifyUpdated()
	}
	s.group.scheduleRecheckIfAllDown()
}

func (s *URLTest) InterfaceUpdated(ctx context.Context) {
	group := s.group
	if group == nil || !group.started.Load() {
		return
	}
	if group.pause.IsDevicePaused() || group.pause.IsNetworkPaused() {
		return
	}
	go func() {
		s.checkAccess.Lock()
		defer s.checkAccess.Unlock()
		if ctx.Err() != nil {
			return
		}
		group.CheckOutbounds(ctx, true)
	}()
}

func (s *URLTest) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	s.group.Touch()
	var outbound adapter.Outbound
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		outbound = s.group.selectedOutboundTCP.Load()
	case N.NetworkUDP:
		outbound = s.group.selectedOutboundUDP.Load()
	default:
		return nil, E.Extend(N.ErrUnknownNetwork, network)
	}
	if outbound == nil {
		outbound, _ = s.group.Select(network)
	}
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}
	conn, err := outbound.DialContext(ctx, network, destination)
	if err == nil {
		return s.group.interruptGroup.NewConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	s.logger.ErrorContext(ctx, err)
	if !E.IsClosedOrCanceled(err) {
		s.group.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkName(network)))
		s.PerformUpdateCheck()
	}
	return nil, err
}

func (s *URLTest) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	s.group.Touch()
	outbound := s.group.selectedOutboundUDP.Load()
	if outbound == nil {
		outbound, _ = s.group.Select(N.NetworkUDP)
	}
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}
	conn, err := outbound.ListenPacket(ctx, destination)
	if err == nil {
		return s.group.interruptGroup.NewPacketConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	s.logger.ErrorContext(ctx, err)
	if !E.IsClosedOrCanceled(err) {
		s.group.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkUDP))
		s.PerformUpdateCheck()
	}
	return nil, err
}

const (
	defaultActiveProbeInterval = 45 * time.Second
	defaultActiveProbeTimeout  = 5 * time.Second
	defaultActiveProbeRetry    = 2 * time.Second
)

type URLTestGroup struct {
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	pause                        pause.Manager
	pauseCallback                *list.Element[pause.Callback]
	logger                       log.Logger
	outbounds                    []adapter.Outbound
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	history                      *urltest.HistoryStorage
	checking                     atomic.Bool
	pendingForceCheck            atomic.Bool
	selectedOutboundTCP          common.TypedValue[adapter.Outbound]
	selectedOutboundUDP          common.TypedValue[adapter.Outbound]
	tcpFallbackWarned            bool
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
	access                       sync.Mutex
	updateAccess                 sync.Mutex
	recheckAccess                sync.Mutex
	recheckTimer                 *time.Timer
	recheckAttempt               int
	recheckDelayFn               func(int) time.Duration
	activeProbeRetry             time.Duration
	lastFullCheck                common.TypedValue[time.Time]
	ticker                       *time.Ticker
	close                        chan struct{}
	started                      atomic.Bool
	closed                       atomic.Bool
	lastActive                   common.TypedValue[time.Time]
}

func NewURLTestGroup(ctx context.Context, outboundManager adapter.OutboundManager, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, tolerance uint16, idleTimeout time.Duration, interruptExternalConnections bool) (*URLTestGroup, error) {
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if tolerance == 0 {
		tolerance = 50
	}
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return nil, E.New("interval must be less or equal than idle_timeout")
	}
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	if history == nil {
		return nil, E.New("missing URL test history storage")
	}
	return &URLTestGroup{
		ctx:                          ctx,
		outbound:                     outboundManager,
		logger:                       logger,
		outbounds:                    outbounds,
		link:                         link,
		interval:                     interval,
		tolerance:                    tolerance,
		idleTimeout:                  idleTimeout,
		history:                      history,
		close:                        make(chan struct{}),
		pause:                        service.FromContext[pause.Manager](ctx),
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: interruptExternalConnections,
	}, nil
}

func (g *URLTestGroup) PostStart() {
	g.access.Lock()
	defer g.access.Unlock()
	g.started.Store(true)
	g.lastActive.Store(time.Now())
	go g.CheckOutbounds(g.ctx, false)
}

func (g *URLTestGroup) Touch() {
	if !g.started.Load() {
		return
	}
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed.Load() {
		return
	}
	if g.ticker != nil {
		g.lastActive.Store(time.Now())
		return
	}
	tickInterval := g.tickInterval()
	ticker := time.NewTicker(tickInterval)
	g.ticker = ticker
	g.pauseCallback = pause.RegisterTicker(g.pause, ticker, tickInterval, nil)
	go g.loopCheck(ticker, g.close)
}

func (g *URLTestGroup) tickInterval() time.Duration {
	if g.interval > defaultActiveProbeInterval {
		return defaultActiveProbeInterval
	}
	return g.interval
}

func (g *URLTestGroup) Close() error {
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed.Swap(true) {
		return nil
	}
	g.resetRecheck()
	if g.ticker != nil {
		g.ticker.Stop()
		g.ticker = nil
		g.pause.UnregisterCallback(g.pauseCallback)
		g.pauseCallback = nil
	}
	close(g.close)
	return nil
}

// Select 从当前组中为指定网络协议选出一个出站节点（容差池随机选择，实现跨客户端负载均衡）。
// 当前节点仍在容差池内时保持不变（连接稳定性），仅在首次选择或当前节点劣化时从容差池中随机选一个新节点。
func (g *URLTestGroup) Select(network string) (adapter.Outbound, bool) {
	// 1. 遍历找出全局最低延迟
	var minDelay uint16
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		history := g.history.LoadURLTestHistory(RealTag(detour, network))
		if history == nil {
			continue
		}
		if minDelay == 0 || history.Delay < minDelay {
			minDelay = history.Delay
		}
	}

	threshold := uint32(minDelay) + uint32(g.tolerance)

	// 2. 若当前选中节点仍在容差池内，保持不变（稳定性优先，避免不必要的连接中断）
	var current adapter.Outbound
	switch network {
	case N.NetworkTCP:
		current = g.selectedOutboundTCP.Load()
	case N.NetworkUDP:
		current = g.selectedOutboundUDP.Load()
	}
	if current != nil {
		if history := g.history.LoadURLTestHistory(RealTag(current, network)); history != nil && uint32(history.Delay) <= threshold {
			return current, true
		}
	}

	// 2b. UDP 选路优先复用已选中的 TCP 节点（若支持 UDP 且仍在容差池内），避免 TCP/UDP 出口 IP 分裂
	if network == N.NetworkUDP {
		selectedOutboundTCP := g.selectedOutboundTCP.Load()
		if selectedOutboundTCP != nil && common.Contains(selectedOutboundTCP.Network(), network) {
			if history := g.history.LoadURLTestHistory(RealTag(selectedOutboundTCP, network)); history != nil && uint32(history.Delay) <= threshold {
				return selectedOutboundTCP, true
			}
		}
	}

	// 3. 当前节点不可用或已劣化，构建容差池并随机选一个新节点
	var pool []adapter.Outbound
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		history := g.history.LoadURLTestHistory(RealTag(detour, network))
		if history != nil && uint32(history.Delay) <= threshold {
			pool = append(pool, detour)
		}
	}
	if len(pool) > 0 {
		return pool[rand.Intn(len(pool))], true
	}

	// 4. 全部超时，保底返回第一个可用节点
	for _, detour := range g.outbounds {
		if common.Contains(detour.Network(), network) {
			return detour, false
		}
	}
	return nil, false
}

func (g *URLTestGroup) loopCheck(ticker *time.Ticker, closeChan <-chan struct{}) {
	if time.Since(g.lastActive.Load()) > g.interval {
		g.lastActive.Store(time.Now())
		g.CheckOutbounds(g.ctx, false)
	}
	for {
		select {
		case <-closeChan:
			return
		case <-ticker.C:
		}
		if time.Since(g.lastActive.Load()) > g.idleTimeout {
			g.access.Lock()
			if g.ticker == ticker {
				g.ticker.Stop()
				g.ticker = nil
				g.pause.UnregisterCallback(g.pauseCallback)
				g.pauseCallback = nil
			}
			g.access.Unlock()
			return
		}
		if g.interval <= defaultActiveProbeInterval || time.Since(g.lastFullCheck.Load()) >= g.interval*9/10 {
			g.CheckOutbounds(g.ctx, false)
		} else {
			g.probeSelectedOutbound(g.ctx)
		}
	}
}

func (g *URLTestGroup) canActiveProbe() bool {
	return !g.closed.Load() && !g.checking.Load() && (g.pause == nil || (!g.pause.IsDevicePaused() && !g.pause.IsNetworkPaused()))
}

func (g *URLTestGroup) probeOutboundOnce(ctx context.Context, detour adapter.Outbound) error {
	testCtx, cancel := context.WithTimeout(ctx, defaultActiveProbeTimeout)
	defer cancel()
	errChan := make(chan error, 1)
	go func() {
		_, err := urltest.URLTest(testCtx, g.link, detour)
		errChan <- err
	}()
	select {
	case err := <-errChan:
		return err
	case <-testCtx.Done():
		return testCtx.Err()
	case <-g.close:
		return net.ErrClosed
	}
}

func (g *URLTestGroup) probeSelectedOutbound(ctx context.Context) {
	if !g.canActiveProbe() {
		return
	}
	selected := g.selectedOutboundTCP.Load()
	if selected == nil {
		return
	}
	tag := RealTag(selected, N.NetworkTCP)
	if tag == "" || g.history.LoadURLTestHistory(tag) == nil {
		return
	}
	if g.probeOutboundOnce(ctx, selected) == nil {
		return
	}
	retryDelay := g.activeProbeRetry
	if retryDelay <= 0 {
		retryDelay = defaultActiveProbeRetry
	}
	retryTimer := time.NewTimer(retryDelay)
	select {
	case <-retryTimer.C:
	case <-ctx.Done():
		retryTimer.Stop()
		return
	case <-g.close:
		retryTimer.Stop()
		return
	}
	if !g.canActiveProbe() {
		return
	}
	if g.selectedOutboundTCP.Load() != selected || RealTag(selected, N.NetworkTCP) != tag {
		return
	}
	if err := g.probeOutboundOnce(ctx, selected); err != nil {
		if !g.canActiveProbe() || ctx.Err() != nil {
			return
		}
		if g.selectedOutboundTCP.Load() != selected || RealTag(selected, N.NetworkTCP) != tag {
			return
		}
		g.logger.Warn("urltest: active outbound ", tag, " probe failed twice: ", err)
		g.history.DeleteURLTestHistory(tag)
		if g.performUpdateCheck() {
			g.history.NotifyUpdated()
		}
		g.scheduleRecheckIfAllDown()
	}
}

func (g *URLTestGroup) CheckOutbounds(ctx context.Context, force bool) {
	_, _ = g.urlTest(ctx, force)
}

func (g *URLTestGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	return g.urlTest(ctx, true)
}

func recheckDelay(attempt int) time.Duration {
	d := 3 * time.Second << min(attempt, 5)
	return min(d, time.Minute)
}

func (g *URLTestGroup) hasAnyHistory() bool {
	for _, detour := range g.outbounds {
		if g.history.LoadURLTestHistory(RealTag(detour, N.NetworkTCP)) != nil {
			return true
		}
	}
	return false
}

func (g *URLTestGroup) resetRecheck() {
	g.recheckAccess.Lock()
	defer g.recheckAccess.Unlock()
	if g.recheckTimer != nil {
		g.recheckTimer.Stop()
		g.recheckTimer = nil
	}
	g.recheckAttempt = 0
}

func (g *URLTestGroup) scheduleRecheckIfAllDown() {
	if g.closed.Load() || (g.pause != nil && (g.pause.IsDevicePaused() || g.pause.IsNetworkPaused())) {
		return
	}
	g.recheckAccess.Lock()
	defer g.recheckAccess.Unlock()
	if g.hasAnyHistory() || time.Since(g.lastActive.Load()) > g.idleTimeout {
		if g.recheckTimer != nil {
			g.recheckTimer.Stop()
			g.recheckTimer = nil
		}
		g.recheckAttempt = 0
		return
	}
	if g.recheckTimer != nil {
		return
	}
	delayFn := g.recheckDelayFn
	if delayFn == nil {
		delayFn = recheckDelay
	}
	delay := delayFn(g.recheckAttempt)
	g.recheckAttempt++
	g.recheckTimer = time.AfterFunc(delay, func() {
		g.recheckAccess.Lock()
		g.recheckTimer = nil
		g.recheckAccess.Unlock()
		if !g.closed.Load() {
			g.CheckOutbounds(g.ctx, false)
		}
	})
}

func (g *URLTestGroup) urlTest(ctx context.Context, force bool) (map[string]uint16, error) {
	if force {
		g.resetRecheck()
	}
	if g.checking.Swap(true) {
		if force {
			g.pendingForceCheck.Store(true)
		}
		return make(map[string]uint16), nil
	}
	defer func() {
		g.checking.Store(false)
		if !g.closed.Load() && (g.pause == nil || (!g.pause.IsDevicePaused() && !g.pause.IsNetworkPaused())) && g.pendingForceCheck.Swap(false) {
			go g.CheckOutbounds(g.ctx, true)
		}
	}()
	startTime := time.Now()
	// 新鲜度阈值略小于 ticker 周期，避免 tick 因 history 时间戳抖动被整轮跳过（实际周期 2×interval）
	freshInterval := g.interval * 9 / 10
	result := urlTestOutbounds(ctx, g.outbound, g.history, g.logger, g.outbounds, g.link, freshInterval, force)
	if ctx.Err() == nil {
		g.lastFullCheck.Store(startTime)
	}
	g.performUpdateCheck()
	g.history.NotifyUpdated()
	g.scheduleRecheckIfAllDown()
	g.access.Lock()
	if g.ticker != nil && (g.pause == nil || !g.pause.IsPaused()) {
		g.ticker.Reset(g.tickInterval())
	}
	g.access.Unlock()
	return result, nil
}

type urlTestResult struct {
	delay uint16
	err   error
}

type urlTestBatch struct {
	ctx      context.Context
	outbound adapter.OutboundManager
	history  *urltest.HistoryStorage
	logger   log.Logger
	batch    *batch.Batch[any]
	checked  map[string]bool
	groups   []adapter.OutboundGroup
	access   sync.Mutex
	result   map[string]uint16
}

func URLTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool) map[string]uint16 {
	result := urlTestOutbounds(ctx, outboundManager, history, logger, outbounds, link, interval, force)
	history.NotifyUpdated()
	return result
}

func urlTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool) map[string]uint16 {
	b, _ := batch.New(ctx, batch.WithConcurrencyNum[any](10))
	testBatch := &urlTestBatch{
		ctx:      ctx,
		outbound: outboundManager,
		history:  history,
		logger:   logger,
		batch:    b,
		checked:  make(map[string]bool),
		result:   make(map[string]uint16),
	}
	testBatch.test(outbounds, link, interval, force)
	b.Wait()
	for _, outboundGroup := range testBatch.groups {
		groupHistory := history.LoadURLTestHistory(RealTag(outboundGroup, N.NetworkTCP))
		if groupHistory != nil {
			testBatch.result[outboundGroup.Tag()] = groupHistory.Delay
		}
	}
	return testBatch.result
}

func (b *urlTestBatch) test(outbounds []adapter.Outbound, link string, interval time.Duration, force bool) {
	for _, detour := range outbounds {
		tag := detour.Tag()
		if b.checked[tag] {
			continue
		}
		switch nested := detour.(type) {
		case *URLTest:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.batch.Go(tag, func() (any, error) {
				nestedResult, _ := nested.group.urlTest(b.ctx, force)
				b.access.Lock()
				maps.Copy(b.result, nestedResult)
				b.access.Unlock()
				return nil, nil
			})
		case adapter.OutboundGroup:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.test(common.FilterNotNil(common.Map(nested.All(), func(it string) adapter.Outbound {
				member, _ := b.outbound.Outbound(it)
				return member
			})), link, interval, force)
		default:
			history := b.history.LoadURLTestHistory(tag)
			if !force && history != nil && time.Since(history.Time) < interval {
				continue
			}
			b.checked[tag] = true
			b.batch.Go(tag, func() (any, error) {
				testCtx, cancel := context.WithTimeout(b.ctx, C.TCPTimeout)
				defer cancel()
				testChan := make(chan urlTestResult, 1)
				go func() {
					delay, testErr := urltest.URLTest(testCtx, link, detour)
					testChan <- urlTestResult{delay, testErr}
				}()
				var testResult urlTestResult
				select {
				case testResult = <-testChan:
				case <-testCtx.Done():
					testResult.err = testCtx.Err()
				}
				if testResult.err != nil {
					if b.ctx.Err() != nil {
						return nil, nil
					}
					b.logger.Debug("outbound ", tag, " unavailable: ", testResult.err)
					b.history.DeleteURLTestHistory(tag)
				} else {
					b.logger.Debug("outbound ", tag, " available: ", testResult.delay, "ms")
					b.history.StoreURLTestHistory(tag, &adapter.URLTestHistory{
						Time:  time.Now(),
						Delay: testResult.delay,
					})
					b.access.Lock()
					b.result[tag] = testResult.delay
					b.access.Unlock()
				}
				return nil, nil
			})
		}
	}
}

func (g *URLTestGroup) performUpdateCheck() bool {
	g.updateAccess.Lock()
	defer g.updateAccess.Unlock()
	var (
		updated  bool
		selected bool
	)
	selectedOutboundTCP := g.selectedOutboundTCP.Load()
	if outbound, healthy := g.Select(N.NetworkTCP); outbound != nil {
		if !healthy {
			if !g.tcpFallbackWarned || outbound != selectedOutboundTCP {
				g.logger.Warn("urltest: no healthy tcp outbound, fallback to ", outbound.Tag())
				g.tcpFallbackWarned = true
			}
		} else {
			g.tcpFallbackWarned = false
		}
		if outbound != selectedOutboundTCP {
			if selectedOutboundTCP != nil {
				g.logger.Info("urltest: tcp ", selectedOutboundTCP.Tag(), " -> ", outbound.Tag())
				updated = true
			}
			g.selectedOutboundTCP.Store(outbound)
			selected = true
		}
	}
	selectedOutboundUDP := g.selectedOutboundUDP.Load()
	if outbound, _ := g.Select(N.NetworkUDP); outbound != nil && outbound != selectedOutboundUDP {
		if selectedOutboundUDP != nil {
			g.logger.Info("urltest: udp ", selectedOutboundUDP.Tag(), " -> ", outbound.Tag())
			updated = true
		}
		g.selectedOutboundUDP.Store(outbound)
		selected = true
	}
	if updated {
		g.interruptGroup.Interrupt(g.interruptExternalConnections)
	}
	return selected
}
