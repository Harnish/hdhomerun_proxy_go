package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// M3U playlists, each advertised as its own emulated HDHomeRun with its own
// device ID and HDHR HTTP API port.

// maxEmulatedDevices caps the emulated devices (Tunarr + M3U). libhdhomerun
// (hdhomerun_config discover, and apps built on it) keeps at most 64 devices
// from one discovery, so more would be dropped by clients anyway.
const maxEmulatedDevices = 64

// maxM3UDevices leaves one slot of the cap for the Tunarr tuner.
const maxM3UDevices = maxEmulatedDevices - 1

// m3uDevice is a running playlist device, as discovery advertises it.
type m3uDevice struct {
	view deviceView
	port int
}

// startM3U starts an HDHR HTTP API and playlist refresher for each configured
// playlist and registers it for discovery replies. Call before discovery
// starts: br.m3u is read without a lock afterwards.
func (br *backendRouter) startM3U(ctx context.Context, bindAddr string, stats statsProvider) {
	cfg := br.store.Get()
	model, _, _ := deviceIdentity(cfg)
	for i, mc := range cfg.M3U {
		if i >= maxM3UDevices {
			slog.Warn("Too many M3U playlists; HDHomeRun clients list at most 64 devices", "max", maxM3UDevices, "ignored", len(cfg.M3U)-i)
			break
		}
		if mc.URL == "" {
			slog.Warn("M3U playlist has no url, skipping", "index", i, "name", mc.Name)
			continue
		}
		tuners := mc.TunerCount
		if tuners <= 0 {
			tuners = model.TunerCount
		}
		view := deviceView{
			FriendlyName:    orDefault(mc.Name, fmt.Sprintf("M3U %d", i+1)),
			ModelNumber:     model.ModelNumber,
			FirmwareName:    model.FirmwareName,
			FirmwareVersion: orDefault(cfg.Device.FirmwareVersion, defaultFirmwareVersion),
			DeviceID:        orDefault(mc.DeviceID, NewDeviceID()),
			DeviceAuth:      "00000000",
			BaseURL:         mc.BaseURL,
			TunerCount:      tuners,
		}
		b := &M3UBackend{cfg: mc, index: i}
		he := &HDHREndpointServer{
			store:       br.store,
			router:      stats,
			tunerStates: NewTunerStateManager(tuners),
			source:      b,
			ident:       func(*Config) deviceView { return view },
			port:        mc.port(i),
		}
		br.m3u = append(br.m3u, m3uDevice{view: view, port: he.port})
		go b.watch(ctx)
		go serveHDHREndpoints(ctx, bindAddr, he)
		slog.Info("M3U device started", "name", view.FriendlyName, "device_id", view.DeviceID, "port", he.port, "tuners", tuners)
	}
}

// M3UBackend serves one playlist's channels.
type M3UBackend struct {
	cfg     M3UConfig
	index   int // position in the m3u list; picks the default channel range
	catalog tunarrCatalog
	mu      sync.Mutex
	tvgURL  string // guide URL from the playlist header
}

func (m *M3UBackend) channels() *tunarrCatalog { return &m.catalog }

// watch loads the playlist now and then every refresh_seconds.
func (m *M3UBackend) watch(ctx context.Context) {
	every := m.cfg.RefreshSeconds
	if every <= 0 {
		every = 600
	}
	ticker := time.NewTicker(time.Duration(every) * time.Second)
	defer ticker.Stop()
	for {
		if err := m.Refresh(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("M3U playlist refresh failed", "name", m.cfg.Name, "url", redactURL(m.cfg.URL), "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Refresh reloads the playlist. On error the previous channels are kept.
func (m *M3UBackend) Refresh(ctx context.Context) error {
	rc, _, err := openLocation(ctx, m.cfg.URL, 30*time.Second)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(rc, 64<<20))
	rc.Close()
	if err != nil {
		return err
	}
	// Apps merge every tuner's lineup by channel number and show only one
	// channel per number, so each playlist defaults to its own range
	// (1001+, 2001+, ...), clear of Tunarr (100+) and real tuners (2.1, ...).
	start := m.cfg.ChannelStart
	if start <= 0 {
		start = (m.index+1)*1000 + 1
	}
	entries, tvg := parseM3U(b, m.cfg.URL, m.cfg.Name, start)
	if len(entries) == 0 {
		return fmt.Errorf("playlist has no channels")
	}
	byNumber := make(map[string]tunarrChannel, len(entries))
	for _, e := range entries {
		byNumber[e.GuideNumber] = e
	}
	m.catalog.mu.Lock()
	changed := len(entries) != len(m.catalog.entries)
	m.catalog.entries, m.catalog.byNumber = entries, byNumber
	m.catalog.mu.Unlock()
	m.mu.Lock()
	m.tvgURL = tvg
	m.mu.Unlock()
	if changed {
		slog.Info("M3U playlist loaded", "name", m.cfg.Name, "channels", len(entries))
	}
	return nil
}

// stream serves a channel as MPEG-TS, which HDHomeRun clients expect from
// /auto/v<ch>. The default ("ac3") remuxes with ffmpeg, copying video and
// re-encoding audio to AC-3 so the HDHomeRun app can play it; "mpegts"
// copies everything; "proxy" passes the source through untouched.
func (m *M3UBackend) stream(ctx context.Context, w http.ResponseWriter, cfg *Config, ch tunarrChannel) (string, error) {
	src := ch.StreamURL
	switch m.cfg.StreamMode {
	case "proxy":
		return redactURL(src), proxyStream(ctx, w, src)
	case "mpegts":
		return redactURL(src), remuxToMPEGTS(ctx, w, cfg.TunarrFFmpegPath(), src, false)
	}
	return redactURL(src), remuxToMPEGTS(ctx, w, cfg.TunarrFFmpegPath(), src, true)
}

func (m *M3UBackend) audioCodec(*Config) string {
	if m.cfg.StreamMode == "proxy" || m.cfg.StreamMode == "mpegts" {
		return ""
	}
	return "AC3"
}

// guide passes the XMLTV guide (xmltv_url, else the playlist's url-tvg) through.
func (m *M3UBackend) guide(ctx context.Context, w http.ResponseWriter, _ *Config) error {
	m.mu.Lock()
	loc := orDefault(m.cfg.XMLTVURL, m.tvgURL)
	m.mu.Unlock()
	if loc == "" {
		return errNoGuide
	}
	rc, ctype, err := openLocation(ctx, loc, 2*time.Minute)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", orDefault(ctype, "application/xml; charset=utf-8"))
	_, err = io.Copy(w, rc)
	return err
}

var guideClient = &http.Client{}

// openLocation opens an http(s) URL or a local file path.
func openLocation(ctx context.Context, loc string, timeout time.Duration) (io.ReadCloser, string, error) {
	if !strings.HasPrefix(loc, "http://") && !strings.HasPrefix(loc, "https://") {
		f, err := os.Open(strings.TrimPrefix(loc, "file://"))
		return f, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		cancel()
		return nil, "", err
	}
	resp, err := guideClient.Do(req)
	if err != nil {
		cancel()
		return nil, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		cancel()
		return nil, "", fmt.Errorf("%s returned HTTP %d", redactURL(loc), resp.StatusCode)
	}
	return cancelOnClose{resp.Body, cancel}, resp.Header.Get("Content-Type"), nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

// redactURL drops credentials and the query string (IPTV URLs often carry
// tokens there) for logging.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return s
	}
	u.User, u.RawQuery = nil, ""
	return u.String()
}

var (
	m3uAttrRe = regexp.MustCompile(`([A-Za-z0-9_-]+)="([^"]*)"`)
	chnoRe    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

// parseM3U returns the channels of an extended M3U playlist and the guide URL
// from its header. selfURL resolves relative entries. A playlist that is
// itself an HLS stream (#EXT-X- tags) becomes one channel named name.
// Channels keep their tvg-chno when it's numeric and unique; the rest are
// numbered from start, skipping numbers already taken.
func parseM3U(b []byte, selfURL, name string, start int) ([]tunarrChannel, string) {
	if bytes.Contains(b, []byte("#EXT-X-")) {
		return []tunarrChannel{{GuideNumber: strconv.Itoa(start), GuideName: orDefault(name, "Stream"), StreamURL: selfURL}}, ""
	}
	base, _ := url.Parse(selfURL)
	type item struct{ chno, name, url string }
	var items []item
	var tvg string
	var cur item
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXTM3U"):
			attrs := m3uAttrs(line)
			tvg = strings.TrimSpace(strings.Split(firstNonEmpty(attrs["url-tvg"], attrs["x-tvg-url"]), ",")[0])
			if !isHTTPURL(tvg) {
				tvg = "" // a playlist must not point /epg.xml at local files
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			attrs := m3uAttrs(line)
			cur = item{
				chno: firstNonEmpty(attrs["tvg-chno"], attrs["channel-number"]),
				name: firstNonEmpty(extinfTitle(line), attrs["tvg-name"]),
			}
		case strings.HasPrefix(line, "#"):
		default:
			u := line
			if base != nil && base.Host != "" {
				if ref, err := url.Parse(line); err == nil {
					u = base.ResolveReference(ref).String()
				}
			}
			// Only http(s) streams: a file: or other scheme would let a remote
			// playlist make ffmpeg read local files.
			if isHTTPURL(u) {
				cur.url = u
				cur.name = orDefault(cur.name, u)
				items = append(items, cur)
			}
			cur = item{}
		}
	}

	taken := map[string]bool{}
	for i := range items {
		if !chnoRe.MatchString(items[i].chno) || taken[items[i].chno] {
			items[i].chno = ""
			continue
		}
		taken[items[i].chno] = true
	}
	next := start
	out := make([]tunarrChannel, 0, len(items))
	for _, it := range items {
		if it.chno == "" {
			for taken[strconv.Itoa(next)] {
				next++
			}
			it.chno = strconv.Itoa(next)
			taken[it.chno] = true
		}
		out = append(out, tunarrChannel{GuideNumber: it.chno, GuideName: it.name, StreamURL: it.url})
	}
	return out, tvg
}

// isHTTPURL reports whether s is an absolute http(s) URL. Local paths are
// accepted only from the config (url, xmltv_url), never from playlist content.
func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func m3uAttrs(line string) map[string]string {
	attrs := map[string]string{}
	for _, m := range m3uAttrRe.FindAllStringSubmatch(line, -1) {
		attrs[strings.ToLower(m[1])] = m[2]
	}
	return attrs
}

// extinfTitle returns the display name after the first comma that isn't
// inside a quoted attribute value.
func extinfTitle(line string) string {
	inQuote := false
	for i, r := range line {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == ',' && !inQuote:
			return strings.TrimSpace(line[i+1:])
		}
	}
	return ""
}
