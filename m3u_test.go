package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseM3U(t *testing.T) {
	pl := `#EXTM3U url-tvg="http://epg.lan/guide.xml,http://other/x.xml"
#EXTINF:-1 tvg-id="a" tvg-chno="5" tvg-name="Alpha TVG",Alpha, The Channel
http://iptv.lan/a.ts
#EXTINF:-1 tvg-name="Bravo",
#EXTVLCOPT:http-user-agent=x
/relative/b.m3u8
#EXTINF:-1 tvg-chno="5",Dup Five
http://iptv.lan/c.ts
#EXTINF:-1 tvg-chno="abc" group-title="x,y",Charlie
http://iptv.lan/d.ts
#EXTINF:-1,Local
file:///etc/passwd.m3u8
`
	got, tvg := parseM3U([]byte(pl), "http://iptv.lan/list/play.m3u8", "x", 1)
	// A local playlist's relative entries have no http base, so they're dropped too.
	if local, _ := parseM3U([]byte("#EXTM3U url-tvg=\"/etc/shadow\"\n#EXTINF:-1,X\n/etc/passwd\n"), "/data/list.m3u", "x", 1); len(local) != 0 {
		t.Errorf("local paths from playlist content accepted: %+v", local)
	}
	if _, tvgLocal := parseM3U([]byte("#EXTM3U url-tvg=\"/etc/shadow\"\n"), "http://iptv.lan/p.m3u", "x", 1); tvgLocal != "" {
		t.Errorf("local url-tvg accepted: %q", tvgLocal)
	}
	if tvg != "http://epg.lan/guide.xml" {
		t.Errorf("tvg = %q", tvg)
	}
	want := []tunarrChannel{
		{GuideNumber: "5", GuideName: "Alpha, The Channel", StreamURL: "http://iptv.lan/a.ts"},
		{GuideNumber: "1", GuideName: "Bravo", StreamURL: "http://iptv.lan/relative/b.m3u8"},
		{GuideNumber: "2", GuideName: "Dup Five", StreamURL: "http://iptv.lan/c.ts"},
		{GuideNumber: "3", GuideName: "Charlie", StreamURL: "http://iptv.lan/d.ts"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d channels: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("channel %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// A playlist that is itself an HLS stream is one channel.
	hls, _ := parseM3U([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\nseg1.ts\n"), "http://cam.lan/live.m3u8", "Cam", 7)
	if len(hls) != 1 || hls[0] != (tunarrChannel{GuideNumber: "7", GuideName: "Cam", StreamURL: "http://cam.lan/live.m3u8"}) {
		t.Errorf("HLS playlist = %+v", hls)
	}
}

// Two playlists become two devices: each answers discovery with its own ID
// and port, and serves its own lineup and streams.
func TestM3UDevices(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/one.m3u":
			io.WriteString(w, "#EXTM3U\n#EXTINF:-1 tvg-chno=\"10\",News\n/news.ts\n") //nolint:errcheck
		case "/two.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Movies\n/movies.ts\n#EXTINF:-1,Sports\n/sports.ts\n") //nolint:errcheck
		case "/news.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			io.WriteString(w, "TS-NEWS") //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	ports := []int{freePort(t), freePort(t)}
	cfg := DefaultConfig()
	cfg.Device.DeviceID = "10AB2A5F"
	cfg.M3U = []M3UConfig{
		{Name: "One", URL: upstream.URL + "/one.m3u", DeviceID: NewDeviceID(), Port: ports[0], StreamMode: "proxy"},
		{Name: "Two", URL: upstream.URL + "/two.m3u8", DeviceID: NewDeviceID(), Port: ports[1], TunerCount: 2},
	}
	br := &backendRouter{store: newConfigStore(cfg, "")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	br.startM3U(ctx, "127.0.0.1", br)

	replies := br.emulatedDiscoverReplies(buildDiscoverRequest(), net.IPv4(127, 0, 0, 1))
	if len(replies) != 2 {
		t.Fatalf("got %d discovery replies, want 2", len(replies))
	}

	base := func(i int) string { return "http://127.0.0.1:" + strconv.Itoa(ports[i]) }
	getJSON := func(url string, v any) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			resp, err := http.Get(url)
			if err == nil {
				err = json.NewDecoder(resp.Body).Decode(v)
				resp.Body.Close()
				if err == nil {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET %s: %v", url, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	var d DiscoverJSONResponse
	getJSON(base(1)+"/discover.json", &d)
	if d.FriendlyName != "Two" || d.DeviceID != cfg.M3U[1].DeviceID || d.TunerCount != 2 || d.BaseURL != base(1) {
		t.Errorf("discover.json = %+v", d)
	}

	var lineup []LineupItemJSON
	for deadline := time.Now().Add(3 * time.Second); len(lineup) < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		getJSON(base(1)+"/lineup.json", &lineup)
	}
	if len(lineup) == 2 && (lineup[0].VideoCodec != "H264" || lineup[0].AudioCodec != "AC3") {
		t.Errorf("lineup codecs = %q/%q, want H264/AC3 (the HDHomeRun app picks its decoder from them)", lineup[0].VideoCodec, lineup[0].AudioCodec)
	}
	if len(lineup) != 2 || lineup[0].GuideNumber != "2001" || lineup[1].GuideNumber != "2002" || lineup[1].GuideName != "Sports" {
		t.Errorf("lineup two = %+v", lineup)
	}

	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		getJSON(base(0)+"/lineup.json", &lineup)
		if len(lineup) == 1 || time.Now().After(deadline) {
			break
		}
	}
	if len(lineup) != 1 || lineup[0].URL != base(0)+"/auto/v10" {
		t.Fatalf("lineup one = %+v", lineup)
	}
	resp, err := http.Get(lineup[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.TransferEncoding != nil {
		t.Errorf("stream TransferEncoding = %v, want none (raw body, like a real HDHomeRun)", resp.TransferEncoding)
	}
	if string(body) != "TS-NEWS" {
		t.Errorf("stream body = %q", body)
	}

	resp, _ = http.Get(base(0) + "/epg.xml")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("epg.xml without guide = %d, want 404", resp.StatusCode)
	}
}

// The default M3U stream mode re-encodes audio to AC-3 and paces output in
// real time, both of which the HDHomeRun app needs; video is copied.
func TestRemuxToMPEGTSAC3(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	src := filepath.Join(t.TempDir(), "in.ts")
	gen := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25", "-f", "lavfi", "-i", "sine",
		"-t", "2", "-c:v", "libx264", "-c:a", "aac", "-f", "mpegts", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg can't make a test stream: %v %s", err, out)
	}
	rec := httptest.NewRecorder()
	start := time.Now()
	if err := remuxToMPEGTS(context.Background(), rec, "ffmpeg", src, true); err != nil {
		t.Fatal(err)
	}
	// Paced like a real tuner: 2s of video takes about 2s, not milliseconds.
	if took := time.Since(start); took < 1500*time.Millisecond {
		t.Errorf("2s clip remuxed in %v; output must be paced in real time (-re)", took)
	}
	out := filepath.Join(t.TempDir(), "out.ts")
	if err := os.WriteFile(out, rec.Body.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Fatal(err)
	}
	// ffprobe lists each stream under its program too, so compare the first pair.
	if got := strings.Fields(string(probe)); len(got) < 2 || got[0] != "h264" || got[1] != "ac3" {
		t.Errorf("remuxed codecs = %v, want [h264 ac3]", got)
	}
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
