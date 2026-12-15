package bridge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kurerere/ser2net/internal/autobaud"
	"github.com/kurerere/ser2net/internal/serial"
	"github.com/kurerere/ser2net/internal/telnet"
)

type Mode uint8

const (
	ModeTelnet Mode = iota
	ModeRaw
)

const DeviceAuto = "auto"

type Settings struct {
	DevicePath string
	ListenAddr string
	Mode       Mode
	InputGuard bool
	Fixed      *serial.Config
	Candidates []serial.Config
	Dwell      time.Duration
	Open       func(path string, cfg serial.Config) (serial.Device, error)
	Scan       func() []string
	Logger     *slog.Logger
	RetryDelay time.Duration
}

type Status struct {
	Enabled   bool         `json:"enabled"`
	Device    string       `json:"device"`
	Connected bool         `json:"connected"`
	Mode      string       `json:"mode"`
	Config    string       `json:"config"`
	Locked    bool         `json:"locked"`
	Clients   []ClientInfo `json:"clients"`
}

type ClientInfo struct {
	Address     string    `json:"address"`
	Port        int       `json:"port"`
	ConnectedAt time.Time `json:"connected_at"`
}

type controlCmd struct {
	auto    bool
	cfg     serial.Config
	enabled *bool
	reply   chan error
}

const (
	readTimeout    = 50 * time.Millisecond
	writeTimeout   = 5 * time.Second
	clientQueue    = 256
	readBufferSize = 4096
	maxProbe       = 256
)

var (
	errLinkClosed      = errors.New("bridge: link closed")
	errLinkNotReady    = errors.New("bridge: link not ready")
	errServiceDisabled = errors.New("bridge: service disabled")
)

type Server struct {
	devicePath string
	mode       Mode
	inputGuard bool
	candidates []serial.Config
	dwell      time.Duration
	open       func(string, serial.Config) (serial.Device, error)
	scan       func() []string
	log        *slog.Logger
	retryDelay time.Duration
	ln         net.Listener
	hub        *hub
	link       atomic.Pointer[link]
	control    chan controlCmd

	stateMu   sync.RWMutex
	connected bool
	device    string
	manual    *serial.Config
	config    serial.Config
	locked    bool
}

func New(settings Settings) (*Server, error) {
	if settings.DevicePath == "" {
		return nil, errors.New("bridge: device path is required")
	}
	if settings.ListenAddr == "" {
		return nil, errors.New("bridge: listen address is required")
	}
	if settings.Mode != ModeTelnet && settings.Mode != ModeRaw {
		return nil, fmt.Errorf("bridge: invalid mode %d", settings.Mode)
	}
	if settings.Logger == nil {
		settings.Logger = slog.Default()
	}
	if settings.RetryDelay <= 0 {
		settings.RetryDelay = time.Second
	}
	if settings.Open == nil {
		settings.Open = func(path string, cfg serial.Config) (serial.Device, error) {
			return serial.Open(path, cfg)
		}
	}
	if settings.Scan == nil {
		settings.Scan = serial.ScanDevices
	}
	if settings.Fixed != nil {
		cfg := *settings.Fixed
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("bridge: invalid fixed config: %w", err)
		}
		settings.Fixed = &cfg
	} else {
		if len(settings.Candidates) == 0 {
			return nil, errors.New("bridge: candidates are required in auto mode")
		}
		if settings.Dwell <= 0 {
			return nil, errors.New("bridge: dwell must be positive in auto mode")
		}
	}
	for i, cfg := range settings.Candidates {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("bridge: invalid candidate %d: %w", i, err)
		}
	}
	settings.Candidates = slices.Clone(settings.Candidates)
	ln, err := net.Listen("tcp", settings.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("bridge: listen %s: %w", settings.ListenAddr, err)
	}
	s := &Server{
		devicePath: settings.DevicePath,
		mode:       settings.Mode,
		inputGuard: settings.InputGuard,
		candidates: settings.Candidates,
		dwell:      settings.Dwell,
		open:       settings.Open,
		scan:       settings.Scan,
		log:        settings.Logger,
		retryDelay: settings.RetryDelay,
		ln:         ln,
		hub:        &hub{clients: make(map[*client]struct{}), enabled: true},
		control:    make(chan controlCmd),
		device:     settings.DevicePath,
	}
	if settings.Fixed != nil {
		cfg := *settings.Fixed
		s.manual = &cfg
		s.config = cfg
	} else {
		s.config = settings.Candidates[0]
	}
	return s, nil
}

func (s *Server) Addr() net.Addr {
	return s.ln.Addr()
}

func (s *Server) Status() Status {
	s.stateMu.RLock()
	connected := s.connected
	device := s.device
	manual := s.manual != nil
	cfg := s.config
	locked := s.locked
	s.stateMu.RUnlock()
	enabled, clients := s.hub.snapshot()
	if !enabled {
		connected = false
		locked = false
	}
	mode := "auto"
	if manual {
		mode = "manual"
	}
	return Status{
		Enabled:   enabled,
		Device:    device,
		Connected: connected,
		Mode:      mode,
		Config:    cfg.String(),
		Locked:    locked && !manual,
		Clients:   clients,
	}
}

func (s *Server) SetConfig(ctx context.Context, cfg serial.Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	return s.sendControl(ctx, controlCmd{cfg: cfg})
}

func (s *Server) SetAuto(ctx context.Context) error {
	return s.sendControl(ctx, controlCmd{auto: true})
}

func (s *Server) SetEnabled(ctx context.Context, enabled bool) error {
	return s.sendControl(ctx, controlCmd{enabled: &enabled})
}

func (s *Server) sendControl(ctx context.Context, cmd controlCmd) error {
	cmd.reply = make(chan error, 1)
	select {
	case s.control <- cmd:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-cmd.reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) Serve(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	acceptDone := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer close(acceptDone)
		if err := s.acceptLoop(); err != nil {
			errCh <- err
			cancel()
		}
	}()

	s.runSerial(runCtx)

	_ = s.ln.Close()
	<-acceptDone
	s.hub.closeAll()

	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

func (s *Server) acceptLoop() error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			s.log.Warn("accept failed", "err", err)
			return fmt.Errorf("bridge: accept: %w", err)
		}
		s.handleConn(conn)
	}
}

type link struct {
	mu           sync.Mutex
	dev          serial.Device
	dead         atomic.Bool
	closed       bool
	ready        bool
	probe        []byte
	probeReplays int
	probeLimit   int
}

func (l *link) invalidate() {
	l.dead.Store(true)
}

func (l *link) write(p []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.dead.Load() {
		return errLinkClosed
	}
	if !l.ready {
		l.probe = appendProbeTail(l.probe, p)
		// The input was just written once on the current candidate; replay
		// only covers the remaining ones.
		l.probeReplays = 1
		if l.probeReplays >= l.probeLimit {
			l.probe = nil
		}
	}
	_, err := l.dev.Write(p)
	return err
}

func appendProbeTail(dst, p []byte) []byte {
	if len(p) >= maxProbe {
		dst = dst[:0]
		return append(dst, p[len(p)-maxProbe:]...)
	}
	dst = append(dst, p...)
	if over := len(dst) - maxProbe; over > 0 {
		copy(dst, dst[over:])
		dst = dst[:len(dst)-over]
	}
	return dst
}

func (l *link) replayProbe() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.dead.Load() {
		return errLinkClosed
	}
	if l.ready || len(l.probe) == 0 || l.probeReplays >= l.probeLimit {
		return nil
	}
	if _, err := l.dev.Write(l.probe); err != nil {
		return err
	}
	l.probeReplays++
	if l.probeReplays >= l.probeLimit {
		l.probe = nil
	}
	return nil
}

func (l *link) clearProbe() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.probe = nil
	l.probeReplays = 0
}

func (l *link) setProbeLimit(limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.probeLimit = limit
}

func (l *link) setConfig(cfg serial.Config) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errLinkClosed
	}
	l.ready = false
	return l.dev.SetConfig(cfg)
}

func (l *link) setReady(ready bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.ready = ready
	if ready {
		l.probe = nil
		l.probeReplays = 0
	}
}

func (l *link) counters() (serial.Counters, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return serial.Counters{}, false
	}
	return l.dev.Counters()
}

func (l *link) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	l.ready = false
	return l.dev.Close()
}

type hub struct {
	mu      sync.Mutex
	clients map[*client]struct{}
	enabled bool
	wg      sync.WaitGroup
}

func (h *hub) isEnabled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.enabled
}

// setEnabled 开启或关闭接入；关闭时踢掉全部已连接客户端并返回被踢数量及状态是否变化。
func (h *hub) setEnabled(enabled bool) (int, bool) {
	h.mu.Lock()
	changed := h.enabled != enabled
	h.enabled = enabled
	if enabled {
		h.mu.Unlock()
		return 0, changed
	}
	clients := slices.Collect(maps.Keys(h.clients))
	clear(h.clients)
	h.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
	return len(clients), changed
}

func (h *hub) add(c *client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.enabled {
		return false
	}
	h.clients[c] = struct{}{}
	h.wg.Add(2)
	return true
}

func (h *hub) snapshot() (bool, []ClientInfo) {
	h.mu.Lock()
	defer h.mu.Unlock()
	clients := make([]ClientInfo, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c.info)
	}
	slices.SortFunc(clients, func(a, b ClientInfo) int {
		if c := a.ConnectedAt.Compare(b.ConnectedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Address, b.Address); c != 0 {
			return c
		}
		return cmp.Compare(a.Port, b.Port)
	})
	return h.enabled, clients
}

func (h *hub) wait() {
	h.wg.Wait()
}

func (h *hub) remove(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *hub) broadcast(p []byte) {
	if len(p) == 0 {
		return
	}
	h.mu.Lock()
	var slow []*client
	for c := range h.clients {
		select {
		case c.out <- p:
		default:
			delete(h.clients, c)
			slow = append(slow, c)
		}
	}
	h.mu.Unlock()
	for _, c := range slow {
		c.close()
	}
}

func (h *hub) closeAll() {
	h.mu.Lock()
	clients := slices.Collect(maps.Keys(h.clients))
	clear(h.clients)
	h.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
	h.wg.Wait()
}

type client struct {
	conn net.Conn
	out  chan []byte
	done chan struct{}
	once sync.Once
	info ClientInfo
}

func (c *client) close() {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *client) trySend(p []byte) bool {
	select {
	case c.out <- p:
		return true
	default:
		return false
	}
}

func parseRemoteAddr(raw string) (string, int) {
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return raw, 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return host, 0
	}
	return host, port
}

func (s *Server) handleConn(conn net.Conn) {
	remote := ""
	address := ""
	port := 0
	if addr := conn.RemoteAddr(); addr != nil {
		remote = addr.String()
		address, port = parseRemoteAddr(remote)
	}
	c := &client{
		conn: conn,
		out:  make(chan []byte, clientQueue),
		done: make(chan struct{}),
		info: ClientInfo{
			Address:     address,
			Port:        port,
			ConnectedAt: time.Now(),
		},
	}
	if !s.hub.add(c) {
		_ = conn.Close()
		s.log.Debug("client rejected", "remote", remote)
		return
	}
	if s.mode == ModeTelnet {
		c.out <- telnet.Greeting()
	}
	s.log.Info("client connected", "remote", remote)
	go func() {
		defer s.hub.wg.Done()
		s.writeClient(c)
	}()
	go func() {
		defer s.hub.wg.Done()
		s.readClient(c, remote)
	}()
}

func (s *Server) writeClient(c *client) {
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.out:
			select {
			case <-c.done:
				return
			default:
			}
			if err := c.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
				s.dropClient(c)
				return
			}
			if _, err := c.conn.Write(msg); err != nil {
				s.dropClient(c)
				return
			}
		}
	}
}

func (s *Server) readClient(c *client, remote string) {
	defer func() {
		s.dropClient(c)
		s.log.Info("client disconnected", "remote", remote)
	}()

	var guard *Guard
	if s.inputGuard {
		guard = NewGuard()
	}
	buf := make([]byte, readBufferSize)
	if s.mode == ModeTelnet {
		var dec telnet.Decoder
		for {
			n, err := c.conn.Read(buf)
			if n > 0 {
				data, reply := dec.Decode(buf[:n])
				if len(data) > 0 && !s.feedClient(c, guard, data) {
					return
				}
				if len(reply) > 0 {
					c.trySend(reply)
				}
			}
			if err != nil {
				return
			}
		}
	}
	for {
		n, err := c.conn.Read(buf)
		if n > 0 && !s.feedClient(c, guard, buf[:n]) {
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *Server) feedClient(c *client, guard *Guard, data []byte) bool {
	if guard == nil {
		s.writeDevice(data)
		return true
	}
	forward, notices, closed := guard.Feed(data)
	if len(forward) > 0 {
		s.writeDevice(forward)
	}
	if len(notices) > 0 {
		c.trySend(s.encode(notices))
	}
	return !closed
}

func (s *Server) dropClient(c *client) {
	s.hub.remove(c)
	c.close()
}

func (s *Server) writeDevice(p []byte) {
	l := s.link.Load()
	if l == nil {
		return
	}
	if err := l.write(p); err != nil && !errors.Is(err, errLinkNotReady) && !errors.Is(err, errLinkClosed) {
		s.log.Debug("serial write failed", "err", err)
	}
}

func (s *Server) runSerial(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if !s.hub.isEnabled() {
			if !s.waitEnabled(ctx) {
				return
			}
			continue
		}
		_ = s.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if !s.hub.isEnabled() {
			// 排空关闭前遗留的客户端协程，再允许重新开启。
			s.hub.wait()
			continue
		}
		if !s.waitRetry(ctx) {
			return
		}
	}
}

func (s *Server) waitEnabled(ctx context.Context) bool {
	for {
		if s.hub.isEnabled() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case cmd := <-s.control:
			cmd.reply <- s.applyOfflineControl(cmd)
		}
	}
}

func (s *Server) waitRetry(ctx context.Context) bool {
	timer := time.NewTimer(s.retryDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		case cmd := <-s.control:
			cmd.reply <- s.applyOfflineControl(cmd)
			if !s.hub.isEnabled() {
				return true
			}
		}
	}
}

func (s *Server) applyOfflineControl(cmd controlCmd) error {
	if cmd.enabled != nil {
		s.setEnabled(*cmd.enabled)
		return nil
	}
	if cmd.auto {
		if err := s.validateAuto(); err != nil {
			return err
		}
		base := s.candidates[0]
		s.stateMu.Lock()
		s.manual = nil
		s.config = base
		s.locked = false
		s.stateMu.Unlock()
		s.log.Info("auto-detect enabled", "config", base)
		return nil
	}
	cfg := cmd.cfg
	s.stateMu.Lock()
	s.manual = &cfg
	s.config = cfg
	s.locked = false
	s.stateMu.Unlock()
	s.log.Info("serial config changed", "config", cfg)
	return nil
}

func (s *Server) initialConfig() (serial.Config, bool) {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if s.manual != nil {
		return *s.manual, true
	}
	return s.candidates[0], false
}

func (s *Server) openDevice(cfg serial.Config) (serial.Device, string, error) {
	if s.devicePath != DeviceAuto {
		dev, err := s.open(s.devicePath, cfg)
		if err != nil {
			return nil, "", err
		}
		return dev, s.devicePath, nil
	}
	var candidates []string
	scan := s.scan
	if scan == nil {
		scan = serial.ScanDevices
	}
	for _, path := range scan() {
		if path != "" {
			candidates = append(candidates, path)
		}
	}
	if len(candidates) == 0 {
		return nil, "", errors.New("bridge: no serial devices found")
	}
	var lastPath string
	var lastErr error
	for _, path := range candidates {
		dev, err := s.open(path, cfg)
		if err == nil {
			return dev, path, nil
		}
		lastPath = path
		lastErr = err
	}
	return nil, "", fmt.Errorf("bridge: failed to open serial device %s: %w", lastPath, lastErr)
}

func (s *Server) runSession(ctx context.Context) error {
	cfg, manual := s.initialConfig()
	dev, path, err := s.openDevice(cfg)
	if err != nil {
		s.log.Warn("open serial device failed", "path", s.devicePath, "err", err)
		return err
	}
	l := &link{dev: dev}
	if !manual {
		l.probeLimit = len(s.candidates)
	}
	s.link.Store(l)
	s.stateMu.Lock()
	s.connected = true
	s.device = path
	s.config = cfg
	s.locked = false
	s.stateMu.Unlock()
	defer s.closeLink(l)

	var det *autobaud.Detector
	if manual {
		l.setReady(true)
		s.log.Info("serial device opened", "path", path, "config", cfg)
	} else {
		det, err = autobaud.New(s.candidates, s.dwell)
		if err != nil {
			s.log.Error("invalid auto-detect configuration", "err", err)
			return err
		}
		counters, have := l.counters()
		det.Applied(time.Now(), counters, have)
		l.setReady(false)
		if err := l.write([]byte("\r\n")); err != nil {
			s.log.Warn("send auto-detect probe failed", "config", det.Config(), "err", err)
		}
		s.log.Info("serial device opened, scanning", "path", path, "config", det.Config())
	}
	return s.sessionLoop(ctx, l, det)
}

func (s *Server) sessionLoop(ctx context.Context, l *link, det *autobaud.Detector) error {
	buf := make([]byte, readBufferSize)
	for {
		if ctx.Err() != nil {
			return nil
		}
		var err error
		det, err = s.drainControl(l, det)
		if err != nil {
			return err
		}
		if err := l.dev.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			s.log.Warn("set read deadline failed", "err", err)
			return err
		}
		n, err := l.dev.Read(buf)
		if n > 0 {
			if det != nil {
				counters, have := l.counters()
				dec := det.OnData(time.Now(), buf[:n], counters, have)
				if lost, err := s.applyDecision(l, det, dec); lost {
					return err
				}
			} else {
				s.hub.broadcast(s.encode(buf[:n]))
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if n == 0 && det != nil {
					counters, have := l.counters()
					dec := det.OnTick(time.Now(), counters, have)
					if lost, err := s.applyDecision(l, det, dec); lost {
						return err
					}
				}
				if ctx.Err() != nil {
					return nil
				}
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			s.log.Warn("serial device disconnected", "err", err)
			return err
		}
	}
}

func (s *Server) drainControl(l *link, det *autobaud.Detector) (*autobaud.Detector, error) {
	for {
		select {
		case cmd := <-s.control:
			var err error
			det, err = s.applySessionControl(l, det, cmd)
			if err != nil {
				return det, err
			}
		default:
			return det, nil
		}
	}
}

func (s *Server) applySessionControl(l *link, det *autobaud.Detector, cmd controlCmd) (*autobaud.Detector, error) {
	if cmd.enabled != nil {
		if *cmd.enabled {
			s.setEnabled(true)
			cmd.reply <- nil
			return det, nil
		}
		s.disableSession(l)
		cmd.reply <- nil
		return nil, errServiceDisabled
	}
	if cmd.auto {
		if err := s.validateAuto(); err != nil {
			cmd.reply <- err
			return det, nil
		}
		next, err := s.switchToAuto(l)
		cmd.reply <- err
		return next, err
	}
	err := s.switchToManual(l, cmd.cfg)
	cmd.reply <- err
	if err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *Server) setEnabled(enabled bool) {
	if enabled {
		_, changed := s.hub.setEnabled(true)
		if changed {
			s.log.Info("service enabled")
		}
		return
	}
	s.disableService()
	s.hub.wait()
}

func (s *Server) disableService() {
	kicked, changed := s.hub.setEnabled(false)
	if changed {
		s.log.Info("service disabled", "kicked", kicked)
	}
}

// disableSession 关闭接入并立即让当前会话失效；设备关闭与旧客户端回收由
// runSession 收尾和 runSerial 在回复后完成，避免阻塞控制响应。
func (s *Server) disableSession(l *link) {
	l.invalidate()
	s.disableService()
	s.link.CompareAndSwap(l, nil)
	s.stateMu.Lock()
	s.connected = false
	s.locked = false
	s.stateMu.Unlock()
}

func (s *Server) closeLink(l *link) {
	s.link.CompareAndSwap(l, nil)
	if err := l.close(); err != nil {
		s.log.Debug("close serial device failed", "err", err)
	}
	s.stateMu.Lock()
	s.connected = false
	s.locked = false
	s.stateMu.Unlock()
}

func (s *Server) switchToManual(l *link, cfg serial.Config) error {
	l.clearProbe()
	err := l.setConfig(cfg)
	saved := cfg
	s.stateMu.Lock()
	s.manual = &saved
	s.config = saved
	s.locked = false
	s.stateMu.Unlock()
	if err != nil {
		s.log.Warn("apply serial config failed", "config", cfg, "err", err)
		return err
	}
	l.setReady(true)
	s.log.Info("serial config changed", "config", cfg)
	return nil
}

func (s *Server) switchToAuto(l *link) (*autobaud.Detector, error) {
	base := s.candidates[0]
	s.stateMu.Lock()
	s.manual = nil
	s.config = base
	s.locked = false
	s.stateMu.Unlock()
	l.clearProbe()
	l.setProbeLimit(len(s.candidates))
	if err := l.setConfig(base); err != nil {
		s.log.Warn("apply serial config failed", "config", base, "err", err)
		return nil, err
	}
	det, err := autobaud.New(s.candidates, s.dwell)
	if err != nil {
		s.log.Error("invalid auto-detect configuration", "err", err)
		return nil, err
	}
	counters, have := l.counters()
	det.Applied(time.Now(), counters, have)
	l.setReady(false)
	if err := l.write([]byte("\r\n")); err != nil {
		s.log.Warn("send auto-detect probe failed", "config", det.Config(), "err", err)
	}
	s.log.Info("auto-detect enabled", "config", det.Config())
	return det, nil
}

func (s *Server) validateAuto() error {
	if len(s.candidates) == 0 {
		return errors.New("bridge: no auto-detect candidates")
	}
	if s.dwell <= 0 {
		return errors.New("bridge: dwell must be positive in auto mode")
	}
	return nil
}

func (s *Server) applyDecision(l *link, det *autobaud.Detector, dec autobaud.Decision) (bool, error) {
	if len(dec.Emit) > 0 {
		s.hub.broadcast(s.encode(dec.Emit))
	}
	if dec.Switch != nil {
		if err := l.setConfig(*dec.Switch); err != nil {
			s.log.Warn("apply serial config failed", "config", *dec.Switch, "err", err)
			return true, err
		}
		if err := l.replayProbe(); err != nil {
			s.log.Warn("replay probe input failed", "config", *dec.Switch, "err", err)
			return true, err
		}
		counters, have := l.counters()
		det.Applied(time.Now(), counters, have)
		s.log.Debug("auto-detect switched candidate", "config", det.Config())
	}
	if dec.Switch != nil || dec.NewlyLocked || dec.LostLock {
		s.stateMu.Lock()
		s.config = det.Config()
		s.locked = det.Locked()
		s.stateMu.Unlock()
	}
	if dec.NewlyLocked {
		l.clearProbe()
		s.log.Info("auto-detect locked", "config", det.Config())
	}
	if dec.LostLock {
		s.log.Info("auto-detect lost lock, rescanning", "config", det.Config())
	}
	l.setReady(det.Locked())
	return false, nil
}

func (s *Server) encode(p []byte) []byte {
	if s.mode == ModeTelnet {
		return telnet.EncodeData(p)
	}
	return bytes.Clone(p)
}
