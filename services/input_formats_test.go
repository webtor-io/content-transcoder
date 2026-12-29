package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"

	cp "github.com/webtor-io/content-prober/content-prober"
)

// TestInputsRefusePlaylists runs every command that opens a source on a file
// that lists another address: it is refused before that address is
// requested. Needs the real FFmpeg.
func TestInputsRefusePlaylists(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
		// Every case below expects a failure: a tool that cannot start would pass them all.
		if out, err := exec.Command(tool, "-version").CombinedOutput(); err != nil {
			t.Fatalf("%s does not run: %v: %s", tool, err, out)
		}
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/a.m3u8" {
			hits.Add(1)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nhttp://" + r.Host + "/listed.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer srv.Close()
	src := srv.URL + "/a.m3u8"
	ctx := context.Background()

	run := func(codec string, passthrough bool) func(t *testing.T) error {
		return func(t *testing.T) error {
			out := t.TempDir()
			h := NewHLS(src, &cp.ProbeReply{Streams: []*cp.Stream{testStream(0, "video", codec)}}, &HLSConfig{sm: Online, aacCodec: "aac"})
			gen := ""
			if passthrough {
				if !h.usePassthrough() {
					t.Fatal("not a passthrough source")
				}
				gen = newRunGeneration()
			}
			params, err := h.ffmpegParamsFor(out, ParamOptions{}, gen)
			if err != nil {
				t.Fatal(err)
			}
			return exec.Command("ffmpeg", append([]string{"-nostdin"}, params...)...).Run()
		}
	}
	for _, c := range []struct {
		name string
		open func(t *testing.T) error
	}{
		{"run", run("h264", false)},
		{"passthrough run", run("hevc", true)},
		{"local probe", func(t *testing.T) error { _, err := (&ContentProbe{}).localProbe(ctx, src); return err }},
		{"run start", func(t *testing.T) error { _, err := ffmpegSeekFirstPacket(ctx, src, "0", 30); return err }},
		{"source probe", func(t *testing.T) error { _, err := ffprobeSource(ctx, src, 0); return err }},
	} {
		t.Run(c.name, func(t *testing.T) {
			hits.Store(0)
			if err := c.open(t); err == nil {
				t.Error("the playlist was opened")
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("the address in the playlist was requested %d times", n)
			}
		})
	}
}
