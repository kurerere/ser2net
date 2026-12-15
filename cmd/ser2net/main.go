package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kurerere/ser2net/internal/bridge"
	"github.com/kurerere/ser2net/internal/serial"
	"github.com/kurerere/ser2net/internal/web"
)

// version is stamped by release builds via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	fs := flag.NewFlagSet("ser2net", flag.ContinueOnError)
	device := fs.String("device", bridge.DeviceAuto, "串口设备路径，auto 自动扫描可用串口")
	listen := fs.String("listen", ":2000", "TCP 监听地址")
	webAddr := fs.String("web", "127.0.0.1:2001", "Web 控制页面监听地址，留空禁用")
	serialArg := fs.String("serial", "", "固定串口参数，如 115200:8N1；留空则自动探测")
	candidatesArg := fs.String("candidates", "115200:8N1,9600:8N1,57600:8N1,38400:8N1,19200:8N1,4800:8N1,230400:8N1,460800:8N1,921600:8N1,1500000:8N1", "自动探测候选参数列表")
	dwell := fs.Duration("dwell", 200*time.Millisecond, "自动探测每个候选参数的等待时间")
	raw := fs.Bool("raw", false, "禁用 telnet 协商与 IAC 转义")
	guard := fs.Bool("guard", true, "启用输入保护，拦截 exit 与 Ctrl-D")
	verbose := fs.Bool("v", false, "输出调试日志")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "用法: %s [参数]\n", fs.Name())
		fs.PrintDefaults()
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "多余的参数: %v\n", fs.Args())
		return 2
	}

	settings := bridge.Settings{
		DevicePath: *device,
		ListenAddr: *listen,
		Mode:       bridge.ModeTelnet,
		InputGuard: *guard,
	}
	if *raw {
		settings.Mode = bridge.ModeRaw
	}
	cfgs, err := serial.ParseConfigs(*candidatesArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无效的 -candidates: %v\n", err)
		return 2
	}
	if len(cfgs) == 0 {
		fmt.Fprintln(os.Stderr, "-candidates 不能为空")
		return 2
	}
	if *dwell <= 0 {
		fmt.Fprintln(os.Stderr, "-dwell 必须大于 0")
		return 2
	}
	settings.Candidates = cfgs
	settings.Dwell = *dwell
	if *serialArg != "" {
		cfg, err := serial.ParseConfig(*serialArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "无效的 -serial: %v\n", err)
			return 2
		}
		settings.Fixed = &cfg
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)
	settings.Logger = logger

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := bridge.New(settings)
	if err != nil {
		logger.Error("start failed", "err", err)
		return 1
	}
	var webSrv *http.Server
	if *webAddr != "" {
		ln, err := net.Listen("tcp", *webAddr)
		if err != nil {
			logger.Error("web listen failed", "addr", *webAddr, "err", err)
			return 1
		}
		webSrv = &http.Server{
			Handler:           web.Handler(srv),
			ReadHeaderTimeout: 5 * time.Second,
		}
		logger.Info("web listening", "addr", ln.Addr().String())
		go func() {
			if err := webSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("web server stopped with error", "err", err)
			}
		}()
	}
	logger.Info("server started", "version", version, "listen", srv.Addr().String(), "device", *device, "raw", *raw)
	serveErr := srv.Serve(ctx)
	if webSrv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := webSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("web shutdown failed", "err", err)
		}
		cancel()
	}
	if serveErr != nil {
		logger.Error("server stopped with error", "err", serveErr)
		return 1
	}
	return 0
}
