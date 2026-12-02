package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// version is set at build time via -ldflags "-X main.version=<tag>"
var version = "dev"

func main() {
	var debug bool
	var configFile string
	var templateMode bool

	flag.BoolVar(&debug, "debug", false, "Enable debug logging")
	flag.StringVar(&configFile, "config", "", "Path to config file (JSON)")
	flag.BoolVar(&templateMode, "template", false, "Generate a template config file and exit")
	var tuiMode bool
	flag.BoolVar(&tuiMode, "tui", false, "Enable terminal UI (disables plain log output)")
	var webuiAddr, webuiUser, webuiPass string
	var webuiReset bool
	flag.StringVar(&webuiAddr, "webui", "", "Bind address for web UI (e.g. :8080)")
	flag.StringVar(&webuiUser, "webui-user", "", "HTTP Basic Auth username (default admin)")
	flag.StringVar(&webuiPass, "webui-pass", "", "HTTP Basic Auth password (generated and saved to config if unset)")
	flag.BoolVar(&webuiReset, "webui-reset", false, "Force -webui/-webui-user/-webui-pass to overwrite config file webui settings")
	flag.Parse()
	args := flag.Args()

	if templateMode {
		if err := SaveConfigTemplate("hdhomerun_proxy.json"); err != nil {
			fmt.Fprintf(os.Stderr, "Error saving template: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Load configuration
	cfg, err := LoadConfig(configFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
		os.Exit(1)
	}

	// Override debug flag if set in config or command line
	if debug {
		cfg.Debug = true
	}

	// Initialize structured logging
	level := slog.LevelInfo
	if cfg.Debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
	}))
	slog.SetDefault(logger)

	// Resolve webui settings: config takes priority unless -webui-reset or config has no webui.
	// When CLI values are used, they are merged into cfg and persisted to the config file.
	var cfgChanged bool
	if cfg.WebUI.Addr != "" && !webuiReset {
		if webuiAddr != "" {
			slog.Warn("-webui flags ignored; webui settings loaded from config (use -webui-reset to override)")
		}
	} else if webuiAddr != "" {
		cfg.WebUI.Addr = webuiAddr
		if webuiUser != "" {
			cfg.WebUI.User = webuiUser
		}
		if webuiPass != "" {
			cfg.WebUI.Pass = webuiPass
		}
		cfgChanged = true
	}

	// Missing credentials are generated once and persisted, so nothing secret
	// has to live in the systemd unit or on the command line.
	if cfg.WebUI.Addr != "" && (cfg.WebUI.User == "" || cfg.WebUI.Pass == "") {
		if cfg.WebUI.User == "" {
			cfg.WebUI.User = "admin"
		}
		if cfg.WebUI.Pass == "" {
			cfg.WebUI.Pass = rand.Text()
		}
		cfgChanged = true
		// Logged once, on the start that generates it, so the first login
		// doesn't need shell access to the config file. Change it in the
		// Config tab afterwards.
		saved := "saved to " + configFile
		if configFile == "" {
			saved = "not saved (no -config), regenerated each start"
		}
		slog.Warn("Generated temporary web UI password; change it in the Config tab",
			"user", cfg.WebUI.User, "pass", cfg.WebUI.Pass, "config", saved)
	}

	// The emulated tuner needs a stable ID that's unique per install: apps
	// key tuners by it. Generate one once and save it; never replace a set
	// one, since that would make apps see a different tuner.
	if cfg.Device.DeviceID == "" {
		cfg.Device.DeviceID = NewDeviceID()
		cfgChanged = true
		slog.Info("Generated emulated tuner device ID", "device_id", cfg.Device.DeviceID)
	} else if !ValidateDeviceID(cfg.Device.DeviceID) {
		slog.Warn("device.device_id fails the HDHomeRun checksum; some apps will ignore the emulated tuner. Clear it to generate a valid one",
			"device_id", cfg.Device.DeviceID)
	}

	// Each M3U playlist is its own emulated tuner and needs its own stable ID.
	usedIDs := map[string]bool{strings.ToUpper(cfg.Device.DeviceID): true}
	for i := range cfg.M3U {
		m := &cfg.M3U[i]
		id := strings.ToUpper(m.DeviceID)
		switch {
		case id == "":
			for m.DeviceID = NewDeviceID(); usedIDs[m.DeviceID]; m.DeviceID = NewDeviceID() {
			}
			cfgChanged = true
			slog.Info("Generated M3U tuner device ID", "name", m.Name, "device_id", m.DeviceID)
		case usedIDs[id]:
			slog.Warn("M3U device_id is already used by another tuner; apps will merge them. Clear it to generate a new one", "name", m.Name, "device_id", m.DeviceID)
		case !ValidateDeviceID(id):
			slog.Warn("M3U device_id fails the HDHomeRun checksum; some apps will ignore it. Clear it to generate a valid one", "name", m.Name, "device_id", m.DeviceID)
		}
		usedIDs[strings.ToUpper(m.DeviceID)] = true
	}

	store := newConfigStore(cfg, configFile)

	// If webui is active without TUI, install tuiHandler{nil} so log entries
	// reach the ring buffer (served at /api/logs) and still appear on stderr.
	if cfg.WebUI.Addr != "" && !tuiMode {
		slog.SetDefault(slog.New(newTuiHandler(nil, level)))
	}

	// Persist webui CLI values and generated values so they survive restarts.
	if cfgChanged && configFile != "" {
		if err := store.Set(cfg); err != nil {
			slog.Warn("Could not persist generated settings to config", "err", err)
		}
	}

	if len(args) < 1 {
		printUsage()
		os.Exit(1)
	}

	mode := args[0]

	switch mode {
	case "app":
		runAppProxy(args[1:], store, tuiMode)
	case "tuner":
		runTunerProxy(args[1:], store, tuiMode)
	default:
		fmt.Fprintf(os.Stderr, "Unknown mode: %s\n", mode)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, "Usage:\n")
	fmt.Fprintf(os.Stderr, "  %s app [bind_address] [hdhomerun_ip]\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "  %s tuner <app_proxy_host_or_hdhomerun_ip> [-direct]\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "\nFlags:\n")
	fmt.Fprintf(os.Stderr, "  -config string\n\tPath to JSON config file\n")
	fmt.Fprintf(os.Stderr, "  -debug\n\tEnable debug logging\n")
	fmt.Fprintf(os.Stderr, "  -template\n\tGenerate a template config file and exit\n")
	fmt.Fprintf(os.Stderr, "  -tui\n\tEnable terminal UI dashboard\n")
	fmt.Fprintf(os.Stderr, "  -webui string\n\tBind address for web UI (e.g. :8080)\n")
	fmt.Fprintf(os.Stderr, "  -webui-user string\n\tHTTP Basic Auth username (default admin)\n")
	fmt.Fprintf(os.Stderr, "  -webui-pass string\n\tHTTP Basic Auth password (generated and saved to config if unset)\n")
	fmt.Fprintf(os.Stderr, "  -webui-reset\n\tForce CLI -webui flags to override config file webui settings\n")
	fmt.Fprintf(os.Stderr, "\nNote: Missing webui credentials are generated at startup and saved to the config file.\n")
	fmt.Fprintf(os.Stderr, "      If the config has webui settings, -webui flags are ignored unless -webui-reset is passed.\n")
	fmt.Fprintf(os.Stderr, "Generate template with: %s -template\n", os.Args[0])
}

func runAppProxy(args []string, store *configStore, tuiMode bool) {
	cfg := store.Get()
	var bindAddr, directIP string

	if len(args) > 0 {
		bindAddr = args[0]
	}
	if len(args) > 1 {
		directIP = args[1]
	}

	if bindAddr == "" && cfg.App.BindAddress != "" {
		bindAddr = cfg.App.BindAddress
	}
	if directIP == "" && cfg.App.DirectHDHRIP != "" {
		directIP = cfg.App.DirectHDHRIP
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		slog.Info("Shutdown signal received")
		cancel()
	}()

	proxy := NewAppProxy(store)

	if store.Get().WebUI.Addr != "" {
		ws := newWebServer(store, proxy)
		go func() {
			if err := ws.start(ctx); err != nil {
				slog.Error("Web UI error", "err", err)
			}
		}()
	}

	if tuiMode {
		runWithTUI(ctx, cancel, proxy, func() error {
			return proxy.Run(ctx, bindAddr, directIP, store)
		})
		return
	}

	if err := proxy.Run(ctx, bindAddr, directIP, store); err != nil {
		slog.Error("App proxy error", "err", err)
		os.Exit(1)
	}
}

func runTunerProxy(args []string, store *configStore, tuiMode bool) {
	cfg := store.Get()
	if len(args) > 2 {
		fmt.Fprintf(os.Stderr, "Error: too many arguments for tuner mode\n")
		fmt.Fprintf(os.Stderr, "Usage: %s [-flags] tuner [<host>] [-direct]\n", os.Args[0])
		os.Exit(1)
	}

	// Detect flags placed after the mode (e.g. "tuner -config file.json") — flag
	// parsing stops at the first non-flag word, so they land in args instead.
	if len(args) >= 1 && len(args[0]) > 0 && args[0][0] == '-' {
		fmt.Fprintf(os.Stderr, "Error: flags must appear before the mode, e.g.:\n")
		fmt.Fprintf(os.Stderr, "  %s -config file.json tuner <host>\n", os.Args[0])
		os.Exit(1)
	}

	var hostOrIP string
	isDirectMode := false
	if len(args) >= 1 {
		hostOrIP = args[0]
	}
	if len(args) == 2 {
		isDirectMode = args[1] == "-direct"
	}

	if hostOrIP == "" {
		if isDirectMode && cfg.Tuner.DirectHDHRIP != "" {
			hostOrIP = cfg.Tuner.DirectHDHRIP
		} else if !isDirectMode && cfg.Tuner.ProxyHost != "" {
			hostOrIP = cfg.Tuner.ProxyHost
		}
	}

	if !isDirectMode && cfg.Tuner.DirectMode {
		isDirectMode = true
		if hostOrIP == "" && cfg.Tuner.DirectHDHRIP != "" {
			hostOrIP = cfg.Tuner.DirectHDHRIP
		}
	}

	if hostOrIP == "" {
		fmt.Fprintf(os.Stderr, "Error: no host specified and none found in config\n")
		fmt.Fprintf(os.Stderr, "Usage: %s [-config file.json] tuner <host> [-direct]\n", os.Args[0])
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		slog.Info("Shutdown signal received")
		cancel()
	}()

	proxy := NewTunerProxy(store)

	if store.Get().WebUI.Addr != "" {
		ws := newWebServer(store, proxy)
		go func() {
			if err := ws.start(ctx); err != nil {
				slog.Error("Web UI error", "err", err)
			}
		}()
	}

	if tuiMode {
		runWithTUI(ctx, cancel, proxy, func() error {
			return proxy.Run(ctx, hostOrIP, isDirectMode, store)
		})
		return
	}

	if err := proxy.Run(ctx, hostOrIP, isDirectMode, store); err != nil {
		slog.Error("Tuner proxy error", "err", err)
		os.Exit(1)
	}
}
