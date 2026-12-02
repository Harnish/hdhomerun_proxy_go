# HDHomeRun Proxy - Configuration

The binary now supports optional JSON configuration files for fine-tuning behavior without recompilation.

## Quick Start

### Generate a template config file:
```bash
./hdhomerun_proxy -template
```

This creates `hdhomerun_proxy.json` with all available options.

## Using a Config File

```bash
# Use config file
./hdhomerun_proxy -config hdhomerun_proxy.json app
./hdhomerun_proxy -config hdhomerun_proxy.json tuner 10.10.10.9

# Combine with command-line flags
./hdhomerun_proxy -config hdhomerun_proxy.json -debug app
```

## Configuration Options

### Global Settings
```json
{
  "tcp_port": 65001,                    // App Proxy <-> Tuner Proxy TCP link (same on both sides)
  "udp_read_timeout_ms": 500,           // UDP response timeout
  "udp_read_buffer_size": 4096,         // UDP buffer size (bytes)
  "reconnect_interval_seconds": 3,      // Reconnection delay
  "debug": false                        // Debug logging
}
```

### App Proxy Settings
```json
{
  "app": {
    "bind_address": "0.0.0.0",          // Listen address
    "direct_hdhomerun_ip": ""           // Direct HDHomeRun IP (if not empty)
  }
}
```

### Tuner Proxy Settings
```json
{
  "tuner": {
    "app_proxy_host": "10.10.10.9",     // App proxy hostname
    "direct_mode": false,                // Connect directly to HDHomeRun
    "direct_hdhomerun_ip": "10.10.10.50" // Direct HDHomeRun IP
  }
}
```

### Tunarr Settings
```json
{
  "tunarr": {
    "enabled": true,
    "host": "tunarr.local",               // Tunarr server
    "port": 8000,
    "use_tunarr_only": false,             // true: advertise only the Tunarr tuner, never query a real HDHomeRun
    "http_timeout_seconds": 5,            // API request timeout (streams have no timeout)

    "channels_endpoint": "/api/channels", // Tunarr channel list
    "xmltv_endpoint": "/api/xmltv.xml",   // Guide served at /epg.xml
    "refresh_seconds": 30,                // Channel list refresh interval
    "channel_start": 100,                 // First guide number when numbering channels ourselves
    "use_tunarr_numbers": false,          // Use Tunarr's channel numbers instead of channel_start
    "base_url": "",                       // URL apps use to reach this proxy's :5004; empty = derived automatically
    "stream_mode": "proxy",               // "proxy": pass Tunarr's MPEG-TS through; "mpegts": ffmpeg remux from HLS; "ac3": audio to AC-3
    "ffmpeg_path": "ffmpeg"               // Used by stream_mode "mpegts"/"ac3" and by M3U playlists
  }
}
```

With Tunarr enabled, the proxy itself acts as an HDHomeRun tuner for Tunarr's channels. It uses the identity in the `device` section: model, `device_id`, friendly name and auth.

If `device_id` is empty, the proxy generates a random one with a valid HDHomeRun checksum on first start, logs it, and saves it to the config file, so each install is a distinct tuner and keeps its ID across restarts. Don't copy a config between two proxies on the same network without clearing `device_id`. Changing it makes apps see a new tuner.

- **Discovery:** apps get a standard binary discovery reply on UDP 65001. A real HDHomeRun is still queried too, unless `use_tunarr_only` is set, so apps see both devices.
- **HTTP on port 5004:** `/discover.json`, `/lineup.json`, `/lineup.xml`, `/lineup_status.json`, `/device.xml`, `/epg.xml` (Tunarr's XMLTV guide), `/auto/v<channel>` (streams) and `/healthz`.
- **Streams:** each stream takes one of the model's tuners. When all tuners are busy, a new stream gets `503`, as on a real device.
- **`base_url`:** if left empty, discovery replies advertise this host's address on the route to the requesting app, and HTTP responses use the request's `Host` header. Set `base_url` when apps reach the proxy through NAT or a load balancer.
- **`stream_mode`:**
  - `"proxy"` (the default) needs nothing extra. It streams from Tunarr's `/stream/channels/<id>.ts`, the same MPEG-TS route Tunarr's own HDHR lineup uses.
  - `"mpegts"` runs one `ffmpeg -c copy` per stream to remux Tunarr's HLS output. Nothing is re-encoded. Use it only for Tunarr builds that serve HLS alone. It needs `ffmpeg` on the host, and the Docker image doesn't include it.
  - `"ac3"` runs `ffmpeg` on Tunarr's MPEG-TS, copying the video and re-encoding the audio to AC-3 (384 kbit/s). The HDHomeRun app won't play AAC audio, which Tunarr sends by default: it reads the stream's track list and hangs up, showing "Unable to play this channel". Plex and Channels play AAC, so they don't need it. Setting Tunarr's own audio encoder to AC-3 works too.

### M3U Playlists
```json
{
  "m3u": [
    {
      "name": "IPTV News",                      // FriendlyName apps show
      "url": "http://iptv.lan/news.m3u8",       // http(s) URL or file path of an .m3u/.m3u8 playlist, or of one HLS stream
      "device_id": "",                          // generated and saved on first start if empty
      "port": 5005,                             // HDHR HTTP API port; default 5005 + position in the list
      "tuner_count": 2,                         // concurrent streams; default the device model's (4 for HDFX-4K)
      "channel_start": 1001,                    // first number for channels without tvg-chno; default 1001, 2001, ... by position
      "refresh_seconds": 600,                   // playlist reload interval
      "xmltv_url": "",                          // guide for /epg.xml; default the playlist's url-tvg header
      "stream_mode": "",                        // "" or "ac3" (default), "mpegts", or "proxy"
      "base_url": ""                            // like tunarr.base_url, for NAT/load balancers
    }
  ]
}
```

Each playlist is advertised as its own HDHomeRun, with its own device ID and its own HTTP port serving the same endpoints as the Tunarr tuner. They answer discovery alongside the Tunarr tuner and any real HDHomeRun. Changes to this section take effect on restart.

- **Limit:** libhdhomerun-based clients keep at most 64 devices from one discovery. The proxy serves up to 63 playlists, leaving a slot for the Tunarr tuner, and logs a warning about any beyond that.
- **Channels:** `#EXTINF` entries become channels. A numeric, unique `tvg-chno` (or `channel-number`) is kept. Other channels are numbered from `channel_start`, skipping numbers already taken. Apps such as the HDHomeRun app merge all tuners into one lineup and show only one channel per number, so each playlist defaults to its own range: the first starts at 1001, the second at 2001, and so on. Keep ranges apart if you set `channel_start` or the playlist has `tvg-chno`. The name is the text after the comma, or `tvg-name`. Relative URLs resolve against the playlist URL. A `url` that is itself an HLS stream (it has `#EXT-X-` tags) becomes one channel named `name`.
- **`stream_mode`:**
  - `""` or `"ac3"` (the default) remuxes every stream to MPEG-TS with `ffmpeg`. Video is copied, and audio is re-encoded to AC-3, because the HDHomeRun app won't play the AAC audio most IPTV streams carry.
  - `"mpegts"` remuxes without re-encoding anything. Use it when only Plex, Channels or other AAC-capable clients watch.
  - `"proxy"` passes the source through untouched, so it suits MPEG-TS sources only. Clients can't play HLS this way.

  Every mode except `"proxy"` needs `ffmpeg` on the host (`tunarr.ffmpeg_path`), and the Docker image doesn't include it.
- **Logs:** URLs are logged without credentials or query strings, since IPTV URLs often carry tokens there.

### Web UI Settings
```json
{
  "webui": {
    "addr": ":8080",      // Bind address; empty disables the web UI
    "user": "admin",      // HTTP Basic Auth username; defaults to "admin" if empty
    "pass": "secret"      // HTTP Basic Auth password; generated at startup if empty
  }
}
```

When the config file contains `webui` settings, the proxy starts the web UI automatically without any `-webui` flags. If `user` or `pass` is empty, the proxy fills it in at startup and saves it to the config file, logging the generated password once so you can sign in. Credentials are read on each request, so changing them via the Config tab takes effect immediately without a restart.

## Priority Order

Settings are applied in this priority:
1. Command-line arguments (highest priority) — **exception: webui (see below)**
2. Config file values
3. Built-in defaults (lowest priority)

**Web UI exception:** if the config file already has `webui.addr` set, the `-webui`/`-webui-user`/`-webui-pass` CLI flags are ignored. Pass `-webui-reset` to force the CLI values to take effect and overwrite the config.

Example: If config specifies `direct_hdhomerun_ip` but you pass a different IP on the command line, the command-line value wins.

## Example Configs

### Scenario 1: Direct app proxy pointing to local HDHomeRun
```json
{
  "app": {
    "bind_address": "0.0.0.0",
    "direct_hdhomerun_ip": "192.168.1.50"
  }
}
```

Run: `./hdhomerun_proxy -config config.json app`

### Scenario 2: Tuner in direct mode pointing to HDHomeRun
```json
{
  "tuner": {
    "direct_mode": true,
    "direct_hdhomerun_ip": "10.10.10.50"
  }
}
```

Run: `./hdhomerun_proxy -config config.json tuner 10.10.10.50 -direct`

Or with config handling it:
`./hdhomerun_proxy -config config.json tuner ignored-arg`

### Scenario 3: Two-part proxy setup with custom timeouts
```json
{
  "udp_read_timeout_ms": 1000,
  "reconnect_interval_seconds": 5,
  "app": {
    "bind_address": "0.0.0.0"
  },
  "tuner": {
    "app_proxy_host": "10.10.10.9"
  }
}
```

## Tuning Tips

- **Slow Network**: Increase `udp_read_timeout_ms` (e.g., 1000-2000ms)
- **Low Memory**: Decrease `udp_read_buffer_size` (e.g., 2048)
- **Unreliable Connection**: Increase `reconnect_interval_seconds` (e.g., 10) to reduce reconnection spam
- **Performance**: Decrease timeouts and increase buffer size if network is reliable
