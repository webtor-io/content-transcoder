package services

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// bt2020cStderr is what FFmpeg 8.1.4 wrote for a synthetic HEVC clip tagged
// bt2020c with one encoded audio output.
const bt2020cStderr = `Impossible to convert between the formats supported by the filter 'graph -1 input from stream 0:0' and the filter 'auto_scale_0'
Link 'graph -1 input from stream 0:0.default' -> 'auto_scale_0.default':
  Color spaces:
    src: bt2020c
    dst: unknown gbr bt709 fcc bt470bg smpte170m smpte240m bt2020nc
Link 'auto_scale_0.default' -> 'Parsed_scale_0.default':
  Color spaces:
    src: unknown gbr bt709 fcc bt470bg smpte170m smpte240m bt2020nc
    dst: unknown gbr bt709 fcc bt470bg smpte170m smpte240m bt2020nc
[vf#0:0 @ 0x1] Error reinitializing filters!
[vf#0:0 @ 0x1] Task finished with error code: -38 (Function not implemented)
[vost#0:0/libx264 @ 0x1] [enc:libx264 @ 0x1] Could not open encoder before EOF
[vost#0:0/libx264 @ 0x1] Task finished with error code: -22 (Invalid argument)
[vost#0:0/libx264 @ 0x1] Terminating thread with return code -22 (Invalid argument)
[vf#0:0 @ 0x1] Terminating thread with return code -38 (Function not implemented)
[out#0/segment @ 0x1] Nothing was written into output file, because at least one of its streams received no packets.
[segment @ 0x1] Opening 'a0.m3u8.tmp' for writing
[out#1/segment @ 0x1] video:0KiB audio:9KiB subtitle:0KiB other streams:0KiB global headers:0KiB muxing overhead: unknown
frame=    0 fps=0.0 q=0.0 Lsize=       0KiB time=N/A bitrate=N/A speed=N/A elapsed=0:00:00.01
[aac @ 0x1] Qavg: 341.240
Conversion failed!
`

// failingFFmpeg puts an ffmpeg on PATH that runs the shell line first, writes
// stderr and exits 218, and returns how many times it was started.
func failingFFmpeg(t *testing.T, first, stderr string) func() int {
	t.Helper()
	dir := t.TempDir()
	text, starts := filepath.Join(dir, "stderr"), filepath.Join(dir, "starts")
	if err := os.WriteFile(text, []byte(stderr), 0644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\necho x >> '%s'\n%s\ncat '%s' >&2\nexit 218\n", starts, first, text)
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		b, _ := os.ReadFile(starts)
		return strings.Count(string(b), "x")
	}
}

// FFmpeg cannot scale a bt2020c video: one start finds it out, and the source
// is refused from then on without another. Any other failure, one that only
// looks like it included, is restarted and opened again as ever.
func TestBT2020CIsRefusedAfterOneStart(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		refused      bool
	}{
		{"bt2020c", bt2020cStderr, true},
		{"another matrix", strings.ReplaceAll(bt2020cStderr, "src: bt2020c\n", "src: ictcp\n"), false},
		{"another ENOSYS", "[vf#0:0 @ 0x1] Error reinitializing filters!\n[vf#0:0 @ 0x1] Task finished with error code: -38 (Function not implemented)\n", false},
		{"the source's connection", "Stream #0:0: Video: hevc (Main 10), yuv420p10le(tv, bt2020c/bt2020/arib-std-b67)\n[in#0 @ 0x1] Error during demuxing: Connection reset by peer\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noSourceProbe(t)
			web, _ := passthroughWeb(t, 1920, 1080, nil)
			starts := failingFFmpeg(t, "", tc.stderr)
			do := func(method, path string) (int, string) {
				t.Helper()
				r := httptest.NewRequest(method, path, nil)
				r.Header.Set("X-Source-Url", "http://source/hevc/file.mkv")
				w := httptest.NewRecorder()
				web.handler.ServeHTTP(w, r)
				return w.Code, strings.TrimSpace(w.Body.String())
			}
			want := func(what, method, path string, code int, body string) {
				t.Helper()
				if c, b := do(method, path); c != code || (body != "" && b != body) {
					t.Errorf("%s: %d %q, want %d %q", what, c, b, code, body)
				}
			}
			_, master := do(http.MethodGet, "/index.m3u8")
			var created sessionCreateResponse
			if err := json.Unmarshal(postSession(web, "").Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			base := "/session/" + created.ID
			want("the playlist the run died under", http.MethodGet, base+"/v0-1080.m3u8", http.StatusGatewayTimeout, "")

			if !tc.refused {
				want("the next poll restarts", http.MethodGet, base+"/v0-1080.m3u8", http.StatusGatewayTimeout, "")
				if n := starts(); n != 2 {
					t.Errorf("%d FFmpeg starts, want 2", n)
				}
				want("a new session", http.MethodPost, "/session", http.StatusOK, "")
				return
			}
			const limit = "transcoder restart limit reached"
			reason := ErrBT2020CNotSupported.Error()
			want("the next poll", http.MethodGet, base+"/v0-1080.m3u8", http.StatusServiceUnavailable, limit)
			want("a segment", http.MethodGet, base+"/v0-1080-0.ts", http.StatusServiceUnavailable, limit)
			want("a seek", http.MethodPost, base+"/seek?t=600", http.StatusUnsupportedMediaType, reason)
			if w := postSession(web, ""); w.Code != http.StatusUnsupportedMediaType || strings.TrimSpace(w.Body.String()) != reason || w.Header().Get(routeReasonHeader) != reasonNoDeclaration {
				t.Errorf("a new session: %d %q %v", w.Code, w.Body.String(), w.Header())
			}
			variant := regexp.MustCompile(`session/[0-9a-f]+/v0-1080\.m3u8`).FindString(master)
			want("a variant of a legacy master from before", http.MethodGet, "/"+variant, http.StatusUnsupportedMediaType, reason)
			want("a legacy open", http.MethodGet, "/index.m3u8", http.StatusUnsupportedMediaType, reason)
			if n := starts(); n != 1 {
				t.Errorf("%d FFmpeg starts, want 1", n)
			}
		})
	}
}

// A source that turns bt2020c midway dies on the same line, but plays up to
// there: it is not refused, nor by a seek past the change, which gives nothing.
func TestBT2020CMidwayIsNotRefused(t *testing.T) {
	noSourceProbe(t)
	web, sm := passthroughWeb(t, 1920, 1080, nil)
	// The sleep: Linux stamps files with a clock some milliseconds behind, and a
	// playlist written right at the start would count as an earlier process's.
	starts := failingFFmpeg(t, `case "$*" in *"-ss "[1-9]*) set --;; esac
for a; do case "$a" in *v0-1080.m3u8.ffmpeg) sleep 0.1; echo '#EXTM3U' > "$a";; esac; done`, bt2020cStderr)
	var created sessionCreateResponse
	if err := json.Unmarshal(postSession(web, "").Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	sess := sm.Get(created.ID)
	<-sess.run.done // at once: the poll for the first segment may have missed it
	if err := sess.Seek(600); err != nil {
		t.Fatal(err)
	}
	<-sess.run.done
	if n := starts(); n != 2 {
		t.Fatalf("%d FFmpeg starts, want 2", n)
	}
	if w := postSession(web, ""); w.Code != http.StatusOK {
		t.Errorf("a new session: %d %q, want 200", w.Code, w.Body.String())
	}
	// The new session joined the first run, which keeps its own options. A
	// legacy open reads what was remembered for the source.
	r := httptest.NewRequest(http.MethodGet, "/index.m3u8", nil)
	r.Header.Set("X-Source-Url", "http://source/hevc/file.mkv")
	w := httptest.NewRecorder()
	web.handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("a legacy open: %d %q, want 200", w.Code, w.Body.String())
	}
}

// A seek that comes before the run from 0 dies has a run of its own, started
// before the refusal: it is not restarted either.
func TestBT2020CRefusalReachesARunAlreadyStarted(t *testing.T) {
	noSourceProbe(t)
	web, sm := passthroughWeb(t, 1920, 1080, nil)
	starts := failingFFmpeg(t, `case "$*" in *"-ss "[1-9]*) ;; *) sleep 1;; esac`, bt2020cStderr)
	var created sessionCreateResponse
	if err := json.Unmarshal(postSession(web, "").Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	sess := sm.Get(created.ID)
	first := sess.run
	if err := sess.Seek(600); err != nil {
		t.Fatal(err)
	}
	<-first.done
	<-sess.run.done
	if err := sess.EnsureRunning(); err != ErrRestartLimit {
		t.Errorf("the next poll: %v, want %v", err, ErrRestartLimit)
	}
	if n := starts(); n != 2 {
		t.Errorf("%d FFmpeg starts, want 2", n)
	}
}
