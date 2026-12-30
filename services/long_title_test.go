package services

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	cp "github.com/webtor-io/content-prober/content-prober"
)

// TestLongTitle_RealFFmpeg plays sources whose title or service_name tag does
// not fit the one-byte length MPEG-TS gives a service name: the muxer used to
// refuse the header ("Too long service or provider name"), so every run of
// such a source failed. The language of the track must survive.
func TestLongTitle_RealFFmpeg(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	media := t.TempDir()
	srv := httptest.NewServer(http.FileServer(http.Dir(media)))
	defer srv.Close()
	for _, tag := range []string{"title", "service_name"} {
		t.Run(tag, func(t *testing.T) {
			name := tag + ".mkv"
			if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=5", "-c:a", "aac",
				"-metadata", tag+"="+strings.Repeat("Ж", 128), "-metadata:s:a:0", "language=rus",
				filepath.Join(media, name)).CombinedOutput(); err != nil {
				t.Fatalf("source: %v: %s", err, out)
			}
			h := NewHLS(srv.URL+"/"+name, &cp.ProbeReply{Streams: []*cp.Stream{testStream(0, "audio", "aac")}}, &HLSConfig{sm: Online, aacCodec: "aac"})
			dir := t.TempDir()
			params, err := h.GetFFmpegParams(dir)
			if err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, params...)...).CombinedOutput(); err != nil {
				t.Fatalf("run: %v: %s", err, out)
			}
			got, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream_tags=language", "-of", "csv=p=0",
				filepath.Join(dir, "a0-0.ts")).Output()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), "rus") {
				t.Errorf("language of the track = %q, want rus", got)
			}
		})
	}
}
