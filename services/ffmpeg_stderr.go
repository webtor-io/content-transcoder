package services

import (
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// adtsConfigPattern matches FFmpeg refusing to wrap a copied AAC stream in
// the ADTS headers mpegts needs: every refusal of the stream's
// AudioSpecificConfig in FFmpeg 8.1.3's libavformat/adtsenc.c
// (adts_decode_extradata) -- "MPEG-4 AOT %d is not allowed in ADTS" (any
// object type above 4: ADTS has 2 bits for it), "Escape sample rate index
// illegal in ADTS", and "960/120 MDCT window", "Scalable configurations",
// "Extension flag" "is not allowed in ADTS". The header is refused before a
// packet is written, so every restart of the copy dies the same way, and
// only an encode cures it. Seen: scalable on m4b audiobooks, AOT 42
// (USAC / xHE-AAC) in an MP4-family file, 6 failed starts of one session on
// 2026-11-13. Not decided before the first start: content-prober has no
// profile or object type (ffprobe's profile "xHE-AAC", "41" with -bitexact).
var adtsConfigPattern = regexp.MustCompile(`(?:not allowed|illegal) in ADTS`)

// adtsConfigRefused reports a run that died on the ADTS muxer refusing a
// copied AAC stream's configuration (adtsConfigPattern).
func adtsConfigRefused(tail string) bool {
	return adtsConfigPattern.MatchString(tail)
}

// timestampsFailure reports a run -xerror killed over timestamps FFmpeg
// would otherwise repair: "Non-monotonic DTS ... Error submitting a packet"
// and "Invalid DTS ... replacing by guess" in its stderr (2026-09-25: about
// 8 of 34 failing sources a day, all on seek-0 runs, the only ones with
// -xerror).
func timestampsFailure(tail string) bool {
	return strings.Contains(tail, "Non-monotonic DTS") || strings.Contains(tail, "Invalid DTS")
}

// copiedAudioMuxPattern matches a muxer refusing a packet of a copied audio
// output: FFmpeg 8.1.2 logs "Error submitting a packet to the muxer" under
// the output stream's name (fftools/ffmpeg_mux.c write_packet), and a
// stream copy's name is "aost#<file>:<stream>/copy" (ffmpeg_mux_init.c).
// movenc refuses an E-AC-3 packet it cannot put in an ISOBMFF track
// (handle_eac3: several independent substreams, a frame that does not
// parse once the track has samples), and the run dies with it: "[aost#1:0/
// copy @ 0x...] Error submitting a packet to the muxer: Invalid data found
// when processing input" (measured on 8.1.2, exit 183).
var copiedAudioMuxPattern = regexp.MustCompile(`\[aost#\d+:\d+/copy[ \]@][^\n]*Error submitting a packet to the muxer`)

// copiedAudioMuxFailure reports a run that died on a muxer refusing a
// copied audio packet (copiedAudioMuxPattern).
func copiedAudioMuxFailure(tail string) bool {
	return copiedAudioMuxPattern.MatchString(tail)
}

// h264StartcodeMissing reports a run the mpegts muxer stopped at its first
// copied H.264 packet: "h264 bitstream malformed, no startcode found"
// (FFmpeg 8.1.3, libavformat/mpegtsenc.c check_h26x_startcode, which
// refuses only a stream's first packet). Seen after a seek into an MPEG-TS
// whose PES began with the last 119 bytes of the access unit before the
// keyframe: FFmpeg's parser, reset by the seek, puts them in front of the
// keyframe's start code, and every restart lands on the same packet.
// h264_mp4toannexb, which the message suggests, leaves an Annex B stream
// as it is; h264_metadata drops the bytes (NormalizeH264).
func h264StartcodeMissing(tail string) bool {
	return strings.Contains(tail, "h264 bitstream malformed, no startcode found")
}

// bt2020cPattern matches FFmpeg giving up on a video whose colour matrix is
// BT.2020 constant luminance: the scaler it puts after the decoder does not
// take that matrix (FFmpeg 8.1.4, libswscale/format.c sws_test_colorspace),
// and libavfilter/avfiltergraph.c prints the link it could not settle.
var bt2020cPattern = regexp.MustCompile(`-> 'auto_scale_\d+\.default':\s+Color spaces:\s+src: bt2020c\s`)

// bt2020cRefused reports a run that died on bt2020cPattern. It reads the whole
// stderr: with one encoded audio output the line is already out of stderrTail's
// 15.
func bt2020cRefused(path string) bool {
	data, err := os.ReadFile(path)
	return err == nil && bt2020cPattern.Match(data)
}

const (
	// stderrTailBytes bounds what is read back from ffmpeg.err: the cause
	// of a failure sits near the end, and a long run's stderr grew to 1.7 MB
	// of progress output.
	stderrTailBytes = 16384
	// stderrTailLines is how many lines of that are logged.
	stderrTailLines = 15
)

// secretParamPattern matches the credentials the source URL carries in its
// query (the internal api-key, the viewer's token).
var secretParamPattern = regexp.MustCompile(`((?:api-key|token)=)[^&\s'"}]+`)

// redactSecrets replaces credential values in a source URL, or in any text
// that quotes one (FFmpeg params, ffprobe output), with REDACTED.
func redactSecrets(s string) string {
	return secretParamPattern.ReplaceAllString(s, "${1}REDACTED")
}

// stderrTail returns the last stderrTailLines non-empty lines of an FFmpeg
// stderr file, secrets redacted, or "" when it cannot be read. FFmpeg
// redraws its progress line with \r, so lines are split on \r as well as
// \n -- otherwise the whole stats history reads as one line -- and only the
// last progress line is kept: it shows how far and how fast the run got,
// the ones before it only push the error out of the tail.
func stderrTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	seeked := false
	if fi, err := f.Stat(); err == nil && fi.Size() > stderrTailBytes {
		if _, err := f.Seek(fi.Size()-stderrTailBytes, io.SeekStart); err != nil {
			return ""
		}
		seeked = true
	}
	data, err := io.ReadAll(io.LimitReader(f, stderrTailBytes))
	if err != nil {
		return ""
	}
	all := strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' || r == '\r' })
	// Reading from the middle of the file starts mid-line.
	if seeked && len(all) > 1 {
		all = all[1:]
	}
	lastProgress := -1
	for i, l := range all {
		if isProgressLine(strings.TrimSpace(l)) {
			lastProgress = i
		}
	}
	var lines []string
	for i, l := range all {
		l = strings.TrimSpace(l)
		if l == "" || (isProgressLine(l) && i != lastProgress) || isMuxerNoise(l) {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) > stderrTailLines {
		lines = lines[len(lines)-stderrTailLines:]
	}
	return redactSecrets(strings.Join(lines, "\n"))
}

// ffmpegAddrPattern matches the context addresses FFmpeg prints in its log
// prefixes ("[sost#3:0/webvtt @ 0xffff7abe5d50]"), different in every process.
var ffmpegAddrPattern = regexp.MustCompile(`@ 0x[0-9a-f]+`)

// failureKey is a stderr tail with what differs between two runs of the same
// failure removed: addresses and the progress line (how far it got).
func failureKey(tail string) string {
	var lines []string
	for _, l := range strings.Split(tail, "\n") {
		if !isProgressLine(l) {
			lines = append(lines, ffmpegAddrPattern.ReplaceAllString(l, "@"))
		}
	}
	return strings.Join(lines, "\n")
}

// muxerNoisePattern matches what the segment muxer prints on its way out for
// every output -- one playlist rewrite and one size summary each, and an
// "empty" notice for each output a failed first packet left without data. A
// run with a dozen outputs pushed the actual error out of the tail with them.
var muxerNoisePattern = regexp.MustCompile(`Opening '.*' for writing|muxing overhead|Output file is empty`)

func isMuxerNoise(l string) bool {
	return muxerNoisePattern.MatchString(l)
}

// isProgressLine reports FFmpeg's periodic stats line ("frame= ..." with
// video, "size= ..." for audio-only outputs).
func isProgressLine(l string) bool {
	return strings.HasPrefix(l, "frame=") || strings.HasPrefix(l, "size=")
}

// failureCause names why a failed run died, from its stderr tail and how it
// ended (see the failure* constants). Order matters: the specific causes
// before the generic ones they can co-occur with ("Invalid argument" follows
// most of them).
func failureCause(tail string, exitReason string) string {
	if exitReason == ffmpegExitSignal {
		return failureSignal
	}
	switch {
	case strings.Contains(tail, "only possible from text to text or bitmap to bitmap"):
		return failureSubtitleBitmap
	case strings.Contains(tail, "no decoder found"), strings.Contains(tail, "Decoder not found"):
		return failureNoDecoder
	case strings.Contains(tail, "Non-monotonic DTS"):
		return failureTimestamps
	case strings.Contains(tail, "Invalid data found when processing input"):
		return failureInvalidData
	case strings.Contains(tail, "I/O error"), strings.Contains(tail, "HTTP error"),
		strings.Contains(tail, "Server returned"), strings.Contains(tail, "Connection reset"),
		strings.Contains(tail, "Connection refused"), strings.Contains(tail, "Error in the pull function"):
		return failureSource
	}
	return failureOther
}

var (
	progressTimePattern  = regexp.MustCompile(`time=(\d+):(\d{2}):(\d{2}(?:\.\d+)?)`)
	progressSpeedPattern = regexp.MustCompile(`speed=\s*([0-9.]+)x`)
)

// lastProgress reads media time (seconds) and speed off the last progress
// line in a stderr tail; ok is false when there is none or it has no speed
// yet ("speed=N/A" in the first moments).
func lastProgress(tail string) (mediaSec float64, speed float64, ok bool) {
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !isProgressLine(lines[i]) {
			continue
		}
		t := progressTimePattern.FindStringSubmatch(lines[i])
		s := progressSpeedPattern.FindStringSubmatch(lines[i])
		if t == nil || s == nil {
			return 0, 0, false
		}
		h, _ := strconv.ParseFloat(t[1], 64)
		m, _ := strconv.ParseFloat(t[2], 64)
		sec, _ := strconv.ParseFloat(t[3], 64)
		speed, err := strconv.ParseFloat(s[1], 64)
		if err != nil {
			return 0, 0, false
		}
		return h*3600 + m*60 + sec, speed, true
	}
	return 0, 0, false
}
