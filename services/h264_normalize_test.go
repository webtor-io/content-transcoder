package services

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// h264StartcodeStderr is the end of FFmpeg 8.1.3's stderr for a copy seek
// whose first H.264 packet the mpegts muxer refused (exit 183).
const h264StartcodeStderr = `[mpegts @ 0xe832e55a8070] h264 bitstream malformed, no startcode found, use the video bitstream filter 'h264_mp4toannexb' to fix it ('-bsf:v h264_mp4toannexb' option with ffmpeg)
[vost#0:0/copy @ 0xe832e4aa4090] Error submitting a packet to the muxer: Invalid data found when processing input
    Last message repeated 1 times
[out#0/segment @ 0xe832e4aa4e80] Error muxing a packet
[out#0/segment @ 0xe832e4aa4e80] Task finished with error code: -1094995529 (Invalid data found when processing input)
[out#0/segment @ 0xe832e4aa4e80] Terminating thread with return code -1094995529 (Invalid data found when processing input)
[segment @ 0xe832e788a310] Opening '/out/v0-720.m3u8.ffmpeg.tmp' for writing
[out#0/segment @ 0xe832e4aa4e80] video:26KiB audio:0KiB subtitle:0KiB other streams:0KiB global headers:0KiB muxing overhead: unknown
[segment @ 0xe832e4aa4330] Opening '/out/a0.m3u8.ffmpeg.tmp' for writing
[out#1/segment @ 0xe832e472fec0] video:0KiB audio:0KiB subtitle:0KiB other streams:0KiB global headers:0KiB muxing overhead: unknown
[out#1/segment @ 0xe832e472fec0] Output file is empty, nothing was encoded
Conversion failed!
`

func TestH264StartcodeMissing(t *testing.T) {
	for _, tc := range []struct {
		tail string
		want bool
	}{
		{h264StartcodeStderr, true},
		// A later packet without a start code: written, with a warning.
		{"[mpegts @ 0x1] h264 bitstream error, startcode missing, size 1500 data 12345678", false},
		// HEVC is never copied into MPEG-TS (passthrough is fMP4).
		{"[mpegts @ 0x1] hevc bitstream malformed, no startcode found, use the video bitstream filter 'hevc_mp4toannexb' to fix it", false},
		{"[vost#0:0/copy @ 0x1] Error submitting a packet to the muxer: Invalid data found when processing input", false},
	} {
		if got := h264StartcodeMissing(tc.tail); got != tc.want {
			t.Errorf("h264StartcodeMissing(%q) = %v, want %v", tc.tail, got, tc.want)
		}
	}
}

// NormalizeH264 puts h264_metadata on the copied H.264 video output and
// nowhere else: not by default, not on an encoded video (H.264 forced to
// a rendition included), not on the audio, not on passthrough's HEVC.
func TestNormalizeH264_OnlyTheCopiedH264Video(t *testing.T) {
	on := ParamOptions{NormalizeH264: true}
	args := func(h *HLS, opts ParamOptions) string {
		t.Helper()
		p, err := h.ffmpegParamsFor("/out", opts, "g1")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(p, " ")
	}
	copied := testHLS(testStream(0, "video", "h264"), testStream(1, "audio", "aac"))
	j := args(copied, on)
	if !strings.Contains(j, "-segment_format mpegts -metadata service_name=Service01 -bsf:v h264_metadata -c:v copy /out/v0-1080-%d.ts") || strings.Count(j, "h264_metadata") != 1 {
		t.Errorf("the copied H.264 output, and only it, must get h264_metadata: %s", j)
	}
	if j := args(copied, ParamOptions{}); strings.Contains(j, "-bsf") {
		t.Errorf("no filter without the fallback: %s", j)
	}
	for name, h := range map[string]*HLS{
		"encoded video": testHLS(testStream(0, "video", "hevc"), testStream(1, "audio", "aac")),
		"audio only":    testHLS(testStream(0, "audio", "aac")),
		"passthrough":   ec3Source(t, true),
	} {
		if j := args(h, on); strings.Contains(j, "h264_metadata") {
			t.Errorf("%s: no h264_metadata: %s", name, j)
		}
	}
	forced := NewHLSStream(0, Video, testStream(0, "video", "h264"), &DefaultRenditions[1], &HLSConfig{sm: MultiBitrate}, true)
	if j := strings.Join(forced.ffmpegParams("/out", on), " "); strings.Contains(j, "h264_metadata") {
		t.Errorf("an H.264 encoded to a rendition: no h264_metadata: %s", j)
	}
}

// A copy seek the mpegts muxer stopped at its first H.264 packet failed
// all 6 starts of the session the same way. After the first, the source's
// seek runs put the video through h264_metadata. Its runs from 0 do not:
// they keep -xerror, under which a packet the filter cannot parse fails a
// run the plain copy plays (FFmpeg 8.1.3, one damaged slice header: exit
// 183 with the filter, 0 without). Any other failure, and the same one on
// a run from 0, changes nothing.
func TestH264StartcodeFailureNormalizesTheSource(t *testing.T) {
	h := testHLS(testStream(0, "video", "h264"), testStream(1, "audio", "aac"))
	m := NewRunManager()
	defer m.CloseAll()
	fail := func(dir string, seek float64, stderr string) ParamOptions {
		t.Helper()
		m.mu.Lock()
		r := m.newRunLocked(runKey(dir, seek), dir, seek, "http://src/f.ts", h)
		m.mu.Unlock()
		if err := os.MkdirAll(r.outputDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.outputDir, "ffmpeg.err"), []byte(stderr), 0644); err != nil {
			t.Fatal(err)
		}
		startFakeProcess(t, r, "false")
		<-r.done
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.fallbacks
	}
	dir := t.TempDir()
	if got := fail(dir, 270, h264StartcodeStderr); got != (ParamOptions{NormalizeH264: true}) {
		t.Fatalf("fallbacks = %+v, want NormalizeH264 only", got)
	}
	fakeFFmpeg(t)
	orig := probeRunStart
	probeRunStart = func(context.Context, string, string, float64) (float64, error) { return 0, os.ErrInvalid }
	t.Cleanup(func() { probeRunStart = orig })
	for _, seek := range []float64{30, 0} {
		r, err := m.Acquire(dir, seek, "http://src/f.ts", h)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(r.cmd.Args[1:], " ")
		if filter, xerror := strings.Contains(args, "-bsf:v h264_metadata -c:v copy"), strings.Contains(args, "-xerror"); filter != (seek > 0) || xerror != (seek == 0) {
			t.Errorf("seek %v: h264_metadata %v, -xerror %v: %s", seek, filter, xerror, args)
		}
	}
	if got := fail(t.TempDir(), 0, h264StartcodeStderr); got != (ParamOptions{}) {
		t.Errorf("a run from 0 never gets the filter: its failure must change nothing: %+v", got)
	}
	if got := fail(t.TempDir(), 270, "[vost#0:0/copy @ 0x1] Error submitting a packet to the muxer: Invalid data found when processing input\nConversion failed!\n"); got != (ParamOptions{}) {
		t.Errorf("another muxer failure must change nothing: %+v", got)
	}
}

// TestCopyRoute_RealFFmpegH264Lead seeks a copy session, with the real
// handlers and FFmpeg, into e2e/seek/gen.sh's kf10_bf0.ts (COPY_SEEK_MEDIA;
// run it in the production image as TestCopyRoute_RealFFmpegStart says)
// rewritten so that the PES of every keyframe after the first begins with
// the last 119 bytes of the access unit before it -- what the MPEG-TS the
// startcode failure was seen on had at the keyframe its seek landed on.
// The seek to 30 lands on that PES: the first start dies on the muxer's
// refusal, the restart puts the video through h264_metadata, and the run
// then serves every frame from the keyframe at 30 to the end as the
// original file decodes them. Negative control: without the fallback
// (reapProcess) every restart dies the same way and the run never
// finishes; kf5.ts rewritten the same way plays without it -- its seek
// lands before the keyframe's PES and the parser reads the tail with the
// frame it belongs to.
func TestCopyRoute_RealFFmpegH264Lead(t *testing.T) {
	media := os.Getenv("COPY_SEEK_MEDIA")
	if media == "" {
		t.Skip("COPY_SEEK_MEDIA not set")
	}
	orig := filepath.Join(media, "kf10_bf0.ts")
	dir := t.TempDir()
	leadKeyframesWithTail(t, orig, filepath.Join(dir, "lead.ts"), 119)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	off, run := realCopySeek(t, srv.URL+"/lead.ts", 35)
	if !run.opts.NormalizeH264 {
		t.Fatalf("the run finished without h264_metadata (%+v): the rewritten file did not trip the muxer", run.opts)
	}
	if math.Abs(off-30) > 0.001 {
		t.Errorf("offset %.3f, want 30.000", off)
	}
	pl, err := os.ReadFile(filepath.Join(run.dir, run.video+".m3u8.ffmpeg"))
	if err != nil {
		t.Fatal(err)
	}
	var segs []string
	for _, l := range strings.Split(string(pl), "\n") {
		if l != "" && l[0] != '#' {
			segs = append(segs, filepath.Join(run.dir, strings.TrimSpace(l)))
		}
	}
	got := frameMD5s(t, "-i", "concat:"+strings.Join(segs, "|"), "-map", "0:v:0")
	want := frameMD5s(t, "-i", orig, "-map", "0:v:0")
	n := len(want) - len(got)
	if len(got) == 0 || n < 0 || fmt.Sprint(got) != fmt.Sprint(want[n:]) {
		t.Fatalf("the run's %d frames are not the original's last %d", len(got), len(got))
	}
	if n != 30*24 {
		t.Errorf("the run starts at frame %d, want %d (30 s)", n, 30*24)
	}
}

// leadKeyframesWithTail writes src, an MPEG-TS made by FFmpeg (its video,
// H.264, on PID 0x100), to dst with the last n bytes of the access unit
// before every keyframe after the first moved to the start of the
// keyframe's PES. Read from the start, FFmpeg's parser gives them back to
// their frame. Every video PES is written again whole (adaptation field of
// its first packet kept, stuffing in its last), in place of its first
// packet; every other packet as it was.
func leadKeyframesWithTail(t *testing.T, src, dst string, n int) {
	t.Helper()
	const pid = 0x100
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	type pes struct {
		af, head, es []byte // af: the first packet's adaptation field, its length byte included
	}
	byPacket := map[int]*pes{}
	var all []*pes
	for i := 0; i+188 <= len(b); i += 188 {
		p := b[i : i+188]
		if p[0] != 0x47 {
			t.Fatalf("no sync byte at %d", i)
		}
		if int(p[1]&0x1f)<<8|int(p[2]) != pid || p[3]&0x10 == 0 {
			continue
		}
		start, af := 4, []byte(nil)
		if p[3]&0x20 != 0 {
			start = 5 + int(p[4])
			af = p[4:start]
		}
		if p[1]&0x40 != 0 {
			h := 9 + int(p[start+8])
			e := &pes{af: af, head: p[start : start+h], es: append([]byte(nil), p[start+h:]...)}
			byPacket[i] = e
			all = append(all, e)
		} else if len(all) > 0 {
			all[len(all)-1].es = append(all[len(all)-1].es, p[start:]...)
		}
	}
	idr := func(es []byte) bool {
		for i := 0; i+3 < len(es); i++ {
			if es[i] == 0 && es[i+1] == 0 && es[i+2] == 1 && es[i+3]&0x1f == 5 {
				return true
			}
		}
		return false
	}
	moved := 0
	for i := 1; i < len(all); i++ {
		prev, cur := all[i-1], all[i]
		if !idr(cur.es) {
			continue
		}
		tail := append([]byte(nil), prev.es[len(prev.es)-n:]...)
		if bytes.Contains(tail, []byte{0, 0, 1}) {
			t.Fatalf("the %d bytes before keyframe PES %d hold a start code", n, i)
		}
		prev.es = prev.es[:len(prev.es)-n]
		cur.es = append(tail, cur.es...)
		moved++
	}
	if moved == 0 {
		t.Fatal("no keyframe after the first")
	}
	var out bytes.Buffer
	cc := byte(0)
	for i := 0; i+188 <= len(b); i += 188 {
		p := b[i : i+188]
		if int(p[1]&0x1f)<<8|int(p[2]) != pid {
			out.Write(p)
			continue
		}
		e := byPacket[i]
		if e == nil {
			continue
		}
		payload := append(append([]byte(nil), e.head...), e.es...)
		for first := true; len(payload) > 0; first = false {
			pkt := make([]byte, 188)
			pkt[0], pkt[1], pkt[2] = 0x47, byte(pid>>8), byte(pid&0xff)
			if first {
				pkt[1] |= 0x40
			}
			var body []byte // the adaptation field after its length byte
			if first && len(e.af) > 1 {
				body = append(body, e.af[1:]...)
			}
			room := 184
			if body != nil {
				room -= 1 + len(body)
			}
			k := min(len(payload), room)
			if k < 184 {
				afLen := 183 - k
				if afLen > 0 && len(body) == 0 {
					body = []byte{0} // no flags
				}
				for len(body) < afLen {
					body = append(body, 0xff)
				}
				pkt[3], pkt[4] = 0x30|cc, byte(afLen)
				copy(pkt[5:], body)
			} else {
				pkt[3] = 0x10 | cc
			}
			copy(pkt[188-k:], payload[:k])
			payload = payload[k:]
			cc = (cc + 1) & 0xf
			out.Write(pkt)
		}
	}
	if err := os.WriteFile(dst, out.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
}
