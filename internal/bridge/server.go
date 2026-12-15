package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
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

type Settings struct {
	DevicePath string
	ListenAddr string
	Mode       Mode
	Fixed      *serial.Config
	Candidates []serial.Config
	Dwell      time.Duration
	Open       func(path string, cfg serial.Config) (serial.Device, error)
	Logger     *slog.Logger
	RetryDelay time.Duration
}

const (
	readTimeout    = 50 * time.Millisecond
	writeTimeout   = 5 * time.Second
	clientQueue    = 256
	readBufferSize = 4096
	maxProbe       = 256
)

var (
	errLinkClosed   = errors.New("bridge: link closed")
	errLinkNotReady = errors.New("bridge: link not ready")
)

type Server struct {
	devicePath string
	mode       Mode
	fixed      *serial.Config
	candidates []serial.Config
	dwell      time.Duration
	open       func(string, serial.Config) (serial.Device, error)
	log        *slog.Logger
	retryDelay time.Duration
	ln         net.Listener
	hub        *hub
	link       atomic.Pointer[link]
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
		settings.Candidates = slices.Clone(settings.Candidates)
	}
	ln, err := net.Listen("tcp", settings.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("bridge: listen %s: %w", settings.ListenAddr, err)
	}
	return &Server{
		devicePath: settings.DevicePath,
		mode:       settings.Mode,
		fixed:      settings.Fixed,
		candidates: settings.Candidates,
		dwell:      settings.Dwell,
		open:       settings.Open,
		log:        settings.Logger,
		retryDelay: settings.RetryDelay,
		ln:         ln,
		hub:        &hub{clients: make(map[*client]struct{})},
	}, nil
}

func (s *Server) Addr() net.Addr {
	return s.ln.Addr()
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
	closed       bool
	ready        bool
	probe        []byte
	probeReplays int
	probeLimit   int
}

func (l *link) write(p []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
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
	if l.closed {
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
	wg      sync.WaitGroup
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

func (s *Server) handleConn(conn net.Conn) {
	remote := conn.RemoteAddr().String()
	c := &client{
		conn: conn,
		out:  make(chan []byte, clientQueue),
		done: make(chan struct{}),
	}
	if s.mode == ModeTelnet {
		c.out <- telnet.Greeting()
	}
	s.hub.mu.Lock()
	s.hub.clients[c] = struct{}{}
	s.hub.wg.Add(2)
	s.hub.mu.Unlock()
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

	buf := make([]byte, readBufferSize)
	if s.mode == ModeTelnet {
		var dec telnet.Decoder
		for {
			n, err := c.conn.Read(buf)
			if n > 0 {
				data, reply := dec.Decode(buf[:n])
				if len(data) > 0 {
					s.writeDevice(data)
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
		if n > 0 {
			s.writeDevice(buf[:n])
		}
		if err != nil {
			return
		}
	}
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
		_ = s.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(s.retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Server) startConfig() serial.Config {
	if s.fixed != nil {
		return *s.fixed
	}
	return s.candidates[0]
}

func (s *Server) runSession(ctx context.Context) error {
	cfg := s.startConfig()
	dev, err := s.open(s.devicePath, cfg)
	if err != nil {
		s.log.Warn("open serial device failed", "path", s.devicePath, "err", err)
		return err
	}
	l := &link{dev: dev}
	if s.fixed == nil {
		l.probeLimit = len(s.candidates)
	}
	s.link.Store(l)
	defer func() {
		s.link.CompareAndSwap(l, nil)
		if err := l.close(); err != nil {
			s.log.Debug("close serial device failed", "err", err)
		}
	}()

	if s.fixed != nil {
		l.setReady(true)
		s.log.Info("serial device opened", "path", s.devicePath, "config", *s.fixed)
		return s.fixedLoop(ctx, dev)
	}
	return s.autoLoop(ctx, l, dev)
}

func (s *Server) fixedLoop(ctx context.Context, dev serial.Device) error {
	buf := make([]byte, readBufferSize)
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := dev.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			s.log.Warn("set read deadline failed", "err", err)
			return err
		}
		n, err := dev.Read(buf)
		if n > 0 {
			s.hub.broadcast(s.encode(buf[:n]))
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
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

func (s *Server) autoLoop(ctx context.Context, l *link, dev serial.Device) error {
	det, err := autobaud.New(s.candidates, s.dwell)
	if err != nil {
		s.log.Error("invalid auto-detect configuration", "err", err)
		return err
	}
	counters, have := l.counters()
	det.Applied(time.Now(), counters, have)
	l.setReady(false)
	s.log.Info("serial device opened, scanning", "path", s.devicePath, "config", det.Config())

	buf := make([]byte, readBufferSize)
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := dev.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			s.log.Warn("set read deadline failed", "err", err)
			return err
		}
		n, err := dev.Read(buf)
		if n > 0 {
			counters, have := l.counters()
			dec := det.OnData(time.Now(), buf[:n], counters, have)
			if lost, err := s.applyDecision(l, det, dec); lost {
				return err
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if n == 0 {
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
