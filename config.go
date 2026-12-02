package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"
)

// Config holds the configuration for the proxy
type Config struct {
	// Network settings. Discovery always uses UDP 65001 (HDHomeRunDiscoveryUDPPort):
	// apps and tuners only broadcast there, so it isn't configurable.
	TCPPort           int `json:"tcp_port"`            // App Proxy <-> Tuner Proxy link; must match on both sides
	UDPReadTimeout    int `json:"udp_read_timeout_ms"` // milliseconds
	UDPReadBuffSize   int `json:"udp_read_buffer_size"`
	ReconnectInterval int `json:"reconnect_interval_seconds"`

	// Logging
	Debug                        bool `json:"debug"`
	LogActiveConnectionsInterval int  `json:"log_active_connections_interval_seconds"` // Log active connections at this interval (0 to disable)

	// Device emulation settings
	Device struct {
		// Model type (e.g., "HDFX-4K", "HDHR3-US")
		ModelType string `json:"model_type"`
		// Device ID (8 hex digits with HDHomeRun checksum, e.g., "10AB2A5F"). Generated and saved on first start if empty.
		DeviceID string `json:"device_id"`
		// Friendly name (e.g., "HDHomeRun FLEX 4K"). Uses default if empty.
		FriendlyName string `json:"friendly_name"`
		// Firmware version (e.g., "20261107"). Uses defaultFirmwareVersion if empty.
		FirmwareVersion string `json:"firmware_version"`
		// Device auth token (usually a hex string, can be empty for unauth)
		DeviceAuth string `json:"device_auth"`
	} `json:"device"`

	// App proxy settings
	App struct {
		BindAddress  string `json:"bind_address"`
		DirectHDHRIP string `json:"direct_hdhomerun_ip"`
	} `json:"app"`

	// Tuner proxy settings
	Tuner struct {
		ProxyHost    string `json:"app_proxy_host"`
		DirectMode   bool   `json:"direct_mode"`
		DirectHDHRIP string `json:"direct_hdhomerun_ip"`
	} `json:"tuner"`

	// Tunarr backend settings
	Tunarr struct {
		Enabled       bool   `json:"enabled"`
		Host          string `json:"host"`
		Port          int    `json:"port"`
		UseTunarrOnly bool   `json:"use_tunarr_only"` // If true, only use Tunarr, ignore HDHR
		HttpTimeout   int    `json:"http_timeout_seconds"`

		// Emulated HDHR lineup, built from Tunarr's channel API (ported from tunarr-hdhr).
		ChannelsEndpoint string `json:"channels_endpoint,omitempty"`  // default /api/channels
		XMLTVEndpoint    string `json:"xmltv_endpoint,omitempty"`     // default /api/xmltv.xml
		RefreshSeconds   int    `json:"refresh_seconds,omitempty"`    // channel list refresh, default 30
		ChannelStart     int    `json:"channel_start,omitempty"`      // first guide number when numbering ourselves, default 100
		UseTunarrNumbers bool   `json:"use_tunarr_numbers,omitempty"` // use Tunarr's channel numbers instead of channel_start
		BaseURL          string `json:"base_url,omitempty"`           // URL clients use to reach this proxy's :5004; default derived per request
		StreamMode       string `json:"stream_mode,omitempty"`        // "proxy" (default): pass Tunarr's MPEG-TS through; "mpegts": ffmpeg -c copy from HLS; "ac3": ffmpeg, video copied, audio to AC-3 (HDHomeRun app)
		FFmpegPath       string `json:"ffmpeg_path,omitempty"`        // default "ffmpeg"; used by stream_mode "mpegts"/"ac3" and M3U playlists
	} `json:"tunarr"`

	// M3U playlists, each advertised as its own emulated HDHomeRun.
	M3U []M3UConfig `json:"m3u,omitempty"`

	// Web UI settings (stored in config so credentials persist across restarts)
	WebUI struct {
		Addr string `json:"addr"`
		User string `json:"user"`
		Pass string `json:"pass"`
	} `json:"webui"`
}

// M3UConfig is one .m3u/.m3u8 playlist served as an emulated HDHomeRun.
// Changes take effect on restart.
type M3UConfig struct {
	Name           string `json:"name"`                      // FriendlyName apps show
	URL            string `json:"url"`                       // http(s) URL or file path of the playlist (or of a single HLS stream)
	DeviceID       string `json:"device_id"`                 // generated and saved on first start if empty
	Port           int    `json:"port,omitempty"`            // HDHR HTTP API port; default 5005 + list index
	TunerCount     int    `json:"tuner_count,omitempty"`     // concurrent streams; default the model's tuner count
	ChannelStart   int    `json:"channel_start,omitempty"`   // first number for channels without tvg-chno; default 1001, 2001, ... by list position
	RefreshSeconds int    `json:"refresh_seconds,omitempty"` // playlist reload interval; default 600
	XMLTVURL       string `json:"xmltv_url,omitempty"`       // guide for /epg.xml; default the playlist's url-tvg header
	StreamMode     string `json:"stream_mode,omitempty"`     // "" or "mpegts" (default): ffmpeg remux, all tracks copied; "ac3": audio to AC-3; "proxy": pass through
	BaseURL        string `json:"base_url,omitempty"`        // URL clients use to reach this device; default derived per request
}

func (m M3UConfig) port(i int) int {
	if m.Port > 0 {
		return m.Port
	}
	return 5005 + i
}

// DefaultConfig returns a config with default values
func DefaultConfig() *Config {
	return &Config{
		TCPPort:                      TCPPort,
		UDPReadTimeout:               UDPReadTimeout,
		UDPReadBuffSize:              UDPReadBufferSize,
		ReconnectInterval:            ReconnectInterval,
		Debug:                        false,
		LogActiveConnectionsInterval: 0,
	}
}

// LoadConfig loads configuration from a JSON file
// Falls back to defaults if file doesn't exist or there are errors
func LoadConfig(filepath string) (*Config, error) {
	cfg := DefaultConfig()

	// If no filepath provided, just return defaults
	if filepath == "" {
		return cfg, nil
	}

	data, err := os.ReadFile(filepath)
	if err != nil {
		if os.IsNotExist(err) {
			slog.Info("Config file not found, using defaults", "path", filepath)
			return cfg, nil
		}
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	slog.Info("Config loaded", "path", filepath)
	return cfg, nil
}

// SaveConfigTemplate saves a template config file for reference
func SaveConfigTemplate(filepath string) error {
	template := &Config{
		TCPPort:                      65001,
		UDPReadTimeout:               500,
		UDPReadBuffSize:              4096,
		ReconnectInterval:            3,
		Debug:                        false,
		LogActiveConnectionsInterval: 60, // Log every 60 seconds
	}

	template.Device.ModelType = "HDFX-4K"
	template.Device.DeviceID = "" // Will auto-generate if empty
	template.Device.FriendlyName = "HDHomeRun FLEX 4K"
	template.Device.FirmwareVersion = "" // Empty tracks defaultFirmwareVersion; a pinned value goes stale
	template.Device.DeviceAuth = ""

	template.App.BindAddress = "0.0.0.0"
	template.App.DirectHDHRIP = "192.168.1.50"
	template.Tuner.ProxyHost = "10.10.10.9"
	template.Tuner.DirectMode = false
	template.Tuner.DirectHDHRIP = "10.10.10.50"
	template.Tunarr.Enabled = false
	template.Tunarr.Host = "tunarr.local"
	template.Tunarr.Port = 8000
	template.Tunarr.UseTunarrOnly = false
	template.Tunarr.HttpTimeout = 5
	template.Tunarr.ChannelsEndpoint = "/api/channels"
	template.Tunarr.XMLTVEndpoint = "/api/xmltv.xml"
	template.Tunarr.RefreshSeconds = 30
	template.Tunarr.ChannelStart = 100
	template.Tunarr.StreamMode = "proxy"

	data, err := json.MarshalIndent(template, "", "  ")
	if err != nil {
		return err
	}

	if err := os.WriteFile(filepath, data, 0644); err != nil {
		return fmt.Errorf("failed to write template config: %w", err)
	}

	fmt.Printf("Template config saved to %s\n", filepath)
	return nil
}

// ApplyConfig applies config values to the global constants
// This is done by returning the config and using it in the functions
func (c *Config) GetUDPReadTimeout() int {
	if c.UDPReadTimeout > 0 {
		return c.UDPReadTimeout
	}
	return UDPReadTimeout
}

func (c *Config) GetUDPReadBuffSize() int {
	if c.UDPReadBuffSize > 0 {
		return c.UDPReadBuffSize
	}
	return UDPReadBufferSize
}

func (c *Config) GetReconnectInterval() int {
	if c.ReconnectInterval > 0 {
		return c.ReconnectInterval
	}
	return ReconnectInterval
}

func (c *Config) TunarrChannelsEndpoint() string {
	return orDefault(c.Tunarr.ChannelsEndpoint, "/api/channels")
}

func (c *Config) TunarrXMLTVEndpoint() string {
	return orDefault(c.Tunarr.XMLTVEndpoint, "/api/xmltv.xml")
}

func (c *Config) TunarrRefreshSeconds() int {
	if c.Tunarr.RefreshSeconds > 0 {
		return c.Tunarr.RefreshSeconds
	}
	return 30
}

func (c *Config) TunarrChannelStart() int {
	if c.Tunarr.ChannelStart > 0 {
		return c.Tunarr.ChannelStart
	}
	return 100
}

func (c *Config) TunarrFFmpegPath() string {
	return orDefault(c.Tunarr.FFmpegPath, "ffmpeg")
}

func orDefault(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func (c *Config) GetTCPPort() int {
	if c.TCPPort > 0 {
		return c.TCPPort
	}
	return TCPPort
}

// configStore holds a live *Config protected by a mutex.
// filePath is the file the config was loaded from; empty means no backing file.
type configStore struct {
	mu       sync.RWMutex
	cfg      *Config
	filePath string
}

func newConfigStore(cfg *Config, filePath string) *configStore {
	return &configStore{cfg: cfg, filePath: filePath}
}

// Get returns the current config. Callers must not mutate the returned pointer.
func (cs *configStore) Get() *Config {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cfg
}

// Set saves newCfg to disk (if filePath is set) and updates the in-memory config.
func (cs *configStore) Set(newCfg *Config) error {
	cs.mu.Lock()
	if cs.filePath != "" {
		data, err := json.MarshalIndent(newCfg, "", "  ")
		if err != nil {
			cs.mu.Unlock()
			return fmt.Errorf("failed to marshal config: %w", err)
		}
		if err := os.WriteFile(cs.filePath, data, 0644); err != nil {
			cs.mu.Unlock()
			return fmt.Errorf("failed to write config: %w", err)
		}
	}
	cs.cfg = newCfg
	cs.mu.Unlock()
	cs.ApplyLive(newCfg)
	return nil
}

// ApplyLive applies the debug/log level immediately without requiring a restart.
// Skipped when the TUI handler is active (it ignores level filtering already).
func (cs *configStore) ApplyLive(newCfg *Config) {
	if _, isTUI := slog.Default().Handler().(*tuiHandler); isTUI {
		return
	}
	level := slog.LevelInfo
	if newCfg.Debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
	})))
}
