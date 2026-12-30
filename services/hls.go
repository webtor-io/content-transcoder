package services

import (
	"fmt"
	u "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cp "github.com/webtor-io/content-prober/content-prober"
)

const (
	HLSAACCodecFlag             = "hls-aac-codec"
	DisableVideoTranscodingFlag = "disable-video-transcoding"
	FFmpegThreadsFlag           = "ffmpeg-threads"
	PaceLeadFlag                = "pace-lead"
)

func RegisterHLSFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   HLSAACCodecFlag,
		Usage:  "specify the hls aac codec",
		EnvVar: "HLS_AAC_CODEC",
		Value:  "libfdk_aac",
	}, cli.BoolFlag{
		Name:   DisableVideoTranscodingFlag,
		Usage:  "disable video transcoding",
		EnvVar: "DISABLE_VIDEO_TRANSCODING",
	}, cli.IntFlag{
		Name:   FFmpegThreadsFlag,
		Usage:  "threads per FFmpeg decoder, encoder and filter graph; -1 sizes them from the container's CPU quota, 0 leaves them to FFmpeg",
		EnvVar: "FFMPEG_THREADS",
		Value:  -1,
	}, cli.DurationFlag{
		Name:   PaceLeadFlag,
		Usage:  "how far (media time) FFmpeg may get ahead of the furthest requested segment before it is frozen; 0 disables pacing",
		EnvVar: "PACE_LEAD",
		Value:  5 * time.Minute,
	})
}

type Rendition struct {
	Height   uint
	DefRate  uint
	Required bool
}

func (s *Rendition) adaptRate(h uint, hl uint, hh uint, bl uint, bh uint) uint {
	if h == hl {
		return bl
	}
	if h == hh {
		return bh
	}
	return uint(float64(h-hl)/float64(hh-hl)*float64(bh-bl)) + bl

}

// https://support.google.com/youtube/answer/1722171?hl=en#zippy=%2Cbitrate
var DefaultRenditions = []Rendition{
	{
		Height:   240,
		DefRate:  500,
		Required: true,
	},
	{
		Height:   360,
		DefRate:  1000,
		Required: true,
	},
	{
		Height:  480,
		DefRate: 2500,
	},
	{
		Height:  720,
		DefRate: 5000,
	},
	{
		Height:  1080,
		DefRate: 8000,
	},
}

func (s *Rendition) Rate() uint {
	h := s.Height
	for ri := range DefaultRenditions {
		if h <= DefaultRenditions[ri].Height {
			var hl, bl uint
			if ri != 0 {
				hl, bl = DefaultRenditions[ri-1].Height, DefaultRenditions[ri-1].DefRate
			}
			return s.adaptRate(h, hl, DefaultRenditions[ri].Height, bl, DefaultRenditions[ri].DefRate)
		}
	}
	return DefaultRenditions[len(DefaultRenditions)-1].DefRate
}

type StreamMode int

const (
	Online       StreamMode = 0
	MultiBitrate StreamMode = 1
)

type StreamType string

const (
	Audio    StreamType = "a"
	Video    StreamType = "v"
	Subtitle StreamType = "s"
)

// Content-level rejections: the source can never be transcoded by this
// deployment, as opposed to a transient internal failure. Surfaced to the
// client verbatim (HTTP 415) so upstream UIs can show a specific message.
var (
	ErrTranscodingDisabled    = errors.New("video transcoding is disabled")
	ErrResolutionNotSupported = errors.New("resolution over 1080p is not supported")
	ErrNoPlayableStreams      = errors.New("no video or audio stream")
	ErrBT2020CNotSupported    = errors.New("BT.2020 constant luminance video is not supported")
)

// textSubtitleCodecs are the subtitle codecs the webvtt encoder can take:
// text formats the production build (ffmpeg 8.1.2) has a decoder for. It is
// an allowlist on purpose. A bitmap subtitle (hdmv_pgs, dvd, dvb, xsub) in
// front of -c:s webvtt makes FFmpeg refuse the whole output ("Subtitle
// encoding currently only possible from text to text or bitmap to
// bitmap"), and a stream without a decoder (no codec name, or
// hdmv_text_subtitle, which is text but has no decoder) fails the same way
// ("Decoding requested, but no decoder found"). Either one took the video
// and audio of the run down with it: 129 of 132 sessions with a dvd/dvb
// track never played. eia_608 (cc_dec) is in: checked end to end, it writes
// cues. arib_caption decodes to text too (libaribb24) but was not tried on a
// real stream; it stays out until it is (1 stream in 5244 prod probes).
var textSubtitleCodecs = map[string]bool{
	"subrip":     true,
	"srt":        true,
	"ass":        true,
	"ssa":        true,
	"webvtt":     true,
	"mov_text":   true,
	"text":       true,
	"microdvd":   true,
	"subviewer":  true,
	"subviewer1": true,
	"sami":       true,
	"realtext":   true,
	"mpl2":       true,
	"pjs":        true,
	"jacosub":    true,
	"vplayer":    true,
	"stl":        true,
	"eia_608":    true,
}

type HLS struct {
	in      string
	primary []*HLSStream
	video   []*HLSStream
	audio   []*HLSStream
	subs    []*HLSStream
	cfg     *HLSConfig
	// passthrough: the session hands the source's HEVC video to the player
	// as it is, in fMP4, instead of the old route (see videoRouteFor). Set
	// once, by usePassthrough, before the session exists; the route lives
	// here and not in ParamOptions because IsCopy, isVideoCopy and runMode
	// read the streams, never the options.
	passthrough bool
	// passFacts is what the transcoder's own look found about the source
	// video when the route was decided (passthrough sessions only): the
	// hvcC the output's is compared with, and the transfer (VIDEO-RANGE).
	passFacts *sourceHEVCFacts
	// sourceBitRate is content-prober's average bit rate of the whole
	// source, 0 when it has none (the passthrough master's BANDWIDTH).
	sourceBitRate int64
}

// ParamOptions adjust a run's FFmpeg arguments beyond what the probe says.
type ParamOptions struct {
	// EncodeAudio encodes AAC audio the probe says can be copied. Set after
	// a copy failed on it (see adtsConfigPattern): some AAC streams carry a
	// configuration the mpegts muxer's ADTS headers cannot express.
	EncodeAudio bool
	// Lenient drops -xerror. It makes FFmpeg's routine timestamp repairs
	// fatal ("Non-monotonic DTS", "Invalid DTS"), which killed some sources
	// on every start while the seek runs of the same files (which never had
	// -xerror) played. Not the default: without -xerror a failed read of
	// the source ends the run like the end of the file (exit 0, a
	// completed run, no restart), so it is set only for a source that
	// failed on timestamps (see timestampsFailure).
	Lenient bool
	// NormalizeH264 puts a copied H.264 video through h264_metadata, which
	// writes every packet back from the NAL units it parses: what comes
	// before the first start code is dropped, the NAL units stay as they
	// were. Set after the mpegts muxer refused the first copied packet of
	// a source's seek (h264StartcodeMissing), and used on its seek runs
	// only (startLocked): a packet the filter cannot parse is an error,
	// fatal under the -xerror of a run from 0, where the copy passed it on.
	NormalizeH264 bool
	// RefuseBT2020C refuses the source (ErrBT2020CNotSupported) instead of
	// starting FFmpeg. Set after a run from 0 died on its colour matrix before
	// the first segment (bt2020cRefused).
	RefuseBT2020C bool
}

func (h *HLS) GetFFmpegParams(out string) ([]string, error) {
	return h.GetFFmpegParamsWith(out, ParamOptions{})
}

func (h *HLS) GetFFmpegParamsWith(out string, opts ParamOptions) ([]string, error) {
	return h.ffmpegParamsFor(out, opts, "")
}

// contentError is the content-level refusal of the session's source (one of
// the errors above), nil when a run may start. It depends on the source and
// the configuration only, so the legacy route asks it before answering a
// master it starts no run for (openSessionWith), and every run's command
// asks it again (ffmpegParamsFor).
func (h *HLS) contentError() error {
	if len(h.primary) == 0 {
		return ErrNoPlayableStreams
	}
	// Passthrough copies the video: the gate below, which stands for "this
	// video would have to be encoded", has nothing to say about it.
	if h.passthrough {
		return nil
	}
	if h.primary[0].s.GetCodecType() == "video" {
		if h.primary[0].s.GetCodecName() != "h264" {
			if h.cfg.disableVideoTranscoding {
				return ErrTranscodingDisabled
			}
			if h.primary[0].s.GetHeight() > 1080 {
				return ErrResolutionNotSupported
			}
		}
	}
	return nil
}

// ffmpegParamsFor is the command of the run process of generation gen: a
// passthrough command names its files after it (buildPassthroughParams);
// the old route's does not use it.
func (h *HLS) ffmpegParamsFor(out string, opts ParamOptions, gen string) ([]string, error) {

	parsedURL, err := u.Parse(h.in)
	if err != nil {
		return nil, errors.Wrap(err, "Unable to parse url")
	}
	if err := h.contentError(); err != nil {
		return nil, err
	}
	if opts.RefuseBT2020C {
		return nil, ErrBT2020CNotSupported
	}
	if h.passthrough {
		return buildPassthroughParams(h, parsedURL, out, opts, gen)
	}
	params := []string{}
	// Thread pools sized to the CPU the container may use (see
	// cpuQuotaThreads). FFmpeg sizes them from the cores it can see: 32 on
	// a worker node under a 1-CPU quota, 92-117 threads per run, and the
	// quota throttled 43% of periods. Measured on the prod EPYC at 1 CPU:
	// 1.6-1.9x faster 1080p x264, 860 -> 220 MB RSS. -threads before -i
	// sizes the decoders; the encoder gets its own below.
	if t := h.cfg.threads; t > 0 {
		params = append(params, "-filter_threads", strconv.Itoa(t), "-threads", strconv.Itoa(t))
	}
	// if h.sm == Online {
	// 	params = append(params, "-re")
	// }
	// Reconnect a dropped source connection (resuming with a Range request)
	// instead of failing: a run pacing holds frozen leaves its connection
	// idle, and torrent-http-proxy retries a lost seeder on another pod.
	params = append(params,
		"-format_whitelist", inputFormats,
		"-reconnect", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "5",
		"-fix_sub_duration",
		"-i", parsedURL.String(),
		// "-err_detect", "ignore_err",
		// "-reconnect_at_eof", "1",
	)
	if !opts.Lenient {
		params = append(params, "-xerror")
	}
	params = append(params, "-seekable", "1")
	for _, s := range h.primary {
		params = append(params, s.ffmpegParams(out, opts)...)
	}
	for _, s := range h.audio {
		params = append(params, s.ffmpegParams(out, opts)...)
	}
	for _, s := range h.subs {
		// Subtitles FFmpeg cannot turn into webvtt keep their entry in the
		// master playlist (see MakeMasterPlaylist) but get no output: the
		// player's request for them falls through to the empty subtitle
		// playlist instead of the run failing for everyone.
		if !s.hasTextDecoder() {
			continue
		}
		params = append(params, s.ffmpegParams(out, opts)...)
	}
	return params, nil
}

// subtitleWithoutOutput reports whether name is the playlist of a subtitle
// track that is in the master playlist but gets no FFmpeg output (see
// textSubtitleCodecs): no playlist will ever appear for it.
func (h *HLS) subtitleWithoutOutput(name string) bool {
	for _, s := range h.subs {
		if s.GetPlaylistName() == name {
			return !s.hasTextDecoder()
		}
	}
	return false
}

// primaryVideoStreamSpecifier is the input stream the video output is
// mapped from, as an FFmpeg/ffprobe stream specifier, or "" when the primary
// output is not video. Probes that must look at the same stream as the run
// (the copy-mode keyframe lookup) use it instead of v:0, which also counts
// cover art.
func (h *HLS) primaryVideoStreamSpecifier() string {
	for _, p := range h.primary {
		if p.st == Video {
			return strconv.Itoa(int(p.s.GetIndex()))
		}
	}
	return ""
}

type HLSStream struct {
	index int
	st    StreamType
	s     *cp.Stream
	r     *Rendition
	force bool
	cfg   *HLSConfig
	// passthrough: the primary video of a passthrough session (HLS.passthrough).
	passthrough bool
	// fmp4: the stream goes out as HLS fMP4 (the video and the audio of a
	// passthrough session): .m4s segments after an init segment.
	fmp4 bool
	// decoders: for an audio stream, what the client declared it decodes
	// of the audio (HLS.useAudioDecoders); the zero value, nothing, is the
	// output the transcoder always made (audioOutputFor).
	decoders audioDecoders
}

func (h *HLSStream) GetPlaylistPath(out string) string {
	return fmt.Sprintf("%v/%v", out, h.GetPlaylistName())
}

func (h *HLSStream) GetPlaylistName() string {
	if h.r != nil {
		return fmt.Sprintf("%v%v-%v.m3u8", h.st, h.index, h.r.Height)
	} else {
		return fmt.Sprintf("%v%v.m3u8", h.st, h.index)
	}
}

func (h *HLSStream) GetSegmentFormat() string {
	if h.st == Subtitle {
		return "webvtt"
	}
	return "mpegts"
}

func (h *HLSStream) GetCodecParams() []string {
	return h.codecParams(ParamOptions{})
}

func (h *HLSStream) codecParams(opts ParamOptions) []string {
	params := []string{
		fmt.Sprintf("-c:%v", h.st),
	}
	if h.st == Video && h.passthrough {
		// The parameter sets move out of the samples into the hvcC (with
		// hvc1: movenc strips them), and hvc1 rather than FFmpeg's default
		// hev1, which Apple players refuse.
		return append(params, "copy", "-bsf:v", "hevc_mp4toannexb", "-tag:v", "hvc1")
	}
	if h.st == Video && (h.force || h.s.GetCodecName() != "h264") {
		params = append(
			params,
			"h264",
			"-vf", fmt.Sprintf("scale=-2:%v", h.r.Height),
			"-profile:v", "high",
			"-preset", "veryfast",
			"-g", "48", "-keyint_min", "48",
			"-crf", "20",
			"-sc_threshold", "0",
			"-b:v", fmt.Sprintf("%vK", h.r.Rate()),
			"-maxrate", fmt.Sprintf("%vK", uint(float64(h.r.Rate())*1.3)),
			"-bufsize", fmt.Sprintf("%vK", uint(float64(h.r.Rate())*1.5)),
			"-pix_fmt", "yuv420p",
		)
		if h.cfg != nil && h.cfg.threads > 0 {
			params = append(params, "-threads", strconv.Itoa(h.cfg.threads))
		}
	} else if h.st == Audio {
		// Copied, or encoded to AAC stereo or 5.1: audioOutputFor.
		params = append(params, h.audioCodecParams(opts)...)
	} else if h.st == Subtitle && h.s.GetCodecName() != "webvtt" {
		params = append(params, "webvtt")

	} else {
		params = append(params, "copy")
	}
	return params
}

// hasTextDecoder reports whether a subtitle stream can be converted to
// webvtt; every other stream type is always mapped.
func (h *HLSStream) hasTextDecoder() bool {
	return h.st != Subtitle || textSubtitleCodecs[h.s.GetCodecName()]
}

func (h *HLSStream) IsCopy() bool {
	if h.passthrough {
		return true
	}
	codec := h.GetCodecParams()
	return len(codec) > 0 && codec[len(codec)-1] == "copy"
}

func (h *HLSStream) GetFFmpegParams(out string) []string {
	return h.ffmpegParams(out, ParamOptions{})
}

func (h *HLSStream) ffmpegParams(out string, opts ParamOptions) []string {

	// Mapped by the input stream's own index. h.index is this stream's
	// number among the streams NewHLS keeps (it names the outputs: v0, a1,
	// s2), and FFmpeg's 0:<type>:<n> counts every stream of the type --
	// the two disagree as soon as NewHLS skips one. A PGS track before a
	// text track mapped the PGS into the webvtt encoder and failed the run
	// (140 of 686 failed runs in 50h); cover art before the video mapped
	// the picture as the movie.
	params := []string{
		"-map", fmt.Sprintf("0:%d", h.s.GetIndex()),
		"-f", "segment",
		"-segment_time", "4",
		"-segment_list_type", "hls",
		"-segment_list", h.GetPlaylistPath(out),
		"-muxdelay", "0",
		"-segment_format", h.GetSegmentFormat(),
	}
	if h.GetSegmentFormat() == "mpegts" {
		// FFmpeg names the MPEG-TS service after the source's service_name or
		// title tag, and refuses the header when that is over 255 bytes: such
		// a source never played. The name is FFmpeg's own for an untitled one.
		params = append(params, "-metadata", "service_name=Service01")
	}

	// For transcoded streams (not copy), force exact segment boundaries
	codec := h.codecParams(opts)
	if codec[len(codec)-1] != "copy" {
		params = append(params, "-break_non_keyframes", "1")
	} else if h.st == Video && opts.NormalizeH264 {
		// A copied video here is H.264 (codecParams); passthrough's goes
		// out through fmp4Params.
		params = append(params, "-bsf:v", "h264_metadata")
	}

	params = append(params, codec...)
	if h.r != nil {
		params = append(params, fmt.Sprintf("%v/%v%v-%v-%%d.%v", out, h.st, h.index, h.r.Height, h.GetSegmentExtension()))
	} else {
		params = append(params, fmt.Sprintf("%v/%v%v-%%d.%v", out, h.st, h.index, h.GetSegmentExtension()))
	}

	return params
}
func (h *HLSStream) GetSegmentExtension() string {
	if h.st == Subtitle {
		return "vtt"
	}
	if h.fmp4 {
		return passthroughSegmentExt
	}
	return "ts"
}

func (h *HLSStream) GetName() string {
	n := "Track"
	if h.st == Subtitle {
		n = "Subtitle"
	}
	name := fmt.Sprintf("%v #%v", n, h.index+1)
	if title, ok := h.s.Tags["title"]; ok {
		name = title
	}
	if lang, ok := h.s.Tags["language"]; ok {
		name = name + fmt.Sprintf(" (%v)", lang)
	}
	return name
}

func (h *HLSStream) GetLanguage() string {
	lang := "eng"
	if title, ok := h.s.Tags["language"]; ok {
		lang = title
	}
	return lang
}

func (h *HLSStream) MakeMasterPlaylist() string {
	return h.masterMedia(false, ParamOptions{})
}

// masterMedia is the stream's EXT-X-MEDIA tag; with channels (a session
// whose declaration changes its audio, HLS.audioVariant) an audio stream's
// carries CHANNELS, the channel count of its output under the run's
// options opts (audioOutput.channels: 2 for an AAC copied without a count
// from the probe).
// E-AC-3 JOC (Atmos) would be "16/JOC" for Apple; content-prober's answer
// has no profile to tell it by, so it is the channel count too.
func (h *HLSStream) masterMedia(channels bool, opts ParamOptions) string {
	t := "AUDIO"
	if h.st == Subtitle {
		t = "SUBTITLES"
	}
	extra := ""
	if h.st == Audio && h.index == 0 {
		extra = ",AUTOSELECT=YES,DEFAULT=YES"
	}
	if h.st == Audio && channels {
		if n := h.audioOutput(opts).channels; n > 0 {
			extra += fmt.Sprintf(`,CHANNELS="%d"`, n)
		}
	}
	return fmt.Sprintf(
		`#EXT-X-MEDIA:TYPE=%v,GROUP-ID="%v",LANGUAGE="%v",NAME="%v"%v,URI="%v"`,
		t, strings.ToLower(t), h.GetLanguage(), h.GetName(), extra, h.GetPlaylistName(),
	)
}

func NewHLSStream(index int, st StreamType, s *cp.Stream, r *Rendition, cfg *HLSConfig, force bool) *HLSStream {
	return &HLSStream{
		index: index,
		st:    st,
		s:     s,
		r:     r,
		cfg:   cfg,
		force: force,
	}
}

func (s *HLS) getNextRendition(height uint) *Rendition {
	for ri := range DefaultRenditions {
		if height < DefaultRenditions[ri].Height {
			return &DefaultRenditions[ri]
		}
	}
	return nil
}

func (s *HLS) getRenditions(height uint) []Rendition {
	if height > DefaultRenditions[len(DefaultRenditions)-1].Height {
		height = DefaultRenditions[len(DefaultRenditions)-1].Height
	}
	rs := []Rendition{}
	for ri := range DefaultRenditions {
		if height >= DefaultRenditions[ri].Height {
			rs = append(rs, DefaultRenditions[ri])
		}
	}
	if rs[len(rs)-1].Height < height {
		ex := float64(height-rs[len(rs)-1].Height) / float64(s.getNextRendition(height).Height-rs[len(rs)-1].Height)
		if !rs[len(rs)-1].Required && ex < 0.3 {
			rs = rs[:len(rs)-1]
		}
		rs = append(rs, Rendition{Height: height})
	}
	return rs
}

// unknownAudioCodec reports an audio stream the probe could not name: FFmpeg
// has no decoder for it ("no decoder found for: none").
func unknownAudioCodec(s *cp.Stream) bool {
	return s.GetCodecName() == "" || s.GetCodecName() == "none"
}

func NewHLS(in string, probe *cp.ProbeReply, cfg *HLSConfig) *HLS {
	h := &HLS{
		in:    in,
		video: []*HLSStream{},
		audio: []*HLSStream{},
		subs:  []*HLSStream{},
		cfg:   cfg,
	}
	// An audio track of a codec the probe could not name is left out when
	// another track can be played: FFmpeg fails to open the outputs for it
	// and takes the whole run down with it, every restart the same (phone
	// MOVs with a 4-channel track next to the AAC one: 45 failed processes
	// in 7 days). A source with only such audio keeps it -- it fails as it
	// did, rather than playing as a silent video.
	skipUnknownAudio := false
	for _, s := range probe.GetStreams() {
		if s.GetCodecType() == "audio" && !unknownAudioCodec(s) {
			skipUnknownAudio = true
			break
		}
	}
	vi := 0
	ai := 0
	si := 0
	for _, s := range probe.GetStreams() {
		if s.GetCodecType() == "video" && s.GetCodecName() != "mjpeg" && s.GetCodecName() != "png" && vi < 1 {
			if cfg.sm == Online {
				h.video = append(h.video, NewHLSStream(vi, Video, s, &Rendition{Height: uint(s.GetHeight())}, cfg, false))
			} else if cfg.sm == MultiBitrate {
				rs := h.getRenditions(uint(s.GetHeight()))
				for ri := range rs {
					h.video = append(h.video, NewHLSStream(vi, Video, s, &rs[ri], cfg, true))
				}
				if len(h.video) == 0 {
					h.video = append(h.video, NewHLSStream(vi, Video, s, &Rendition{
						Height: uint(s.GetHeight()),
					}, cfg, true))
				}
			}
			vi++
		} else if s.GetCodecType() == "audio" {
			if skipUnknownAudio && unknownAudioCodec(s) {
				continue
			}
			h.audio = append(h.audio, NewHLSStream(ai, Audio, s, nil, cfg, false))
			ai++
		} else if s.GetCodecType() == "subtitle" && s.GetCodecName() != "hdmv_pgs_subtitle" {
			h.subs = append(h.subs, NewHLSStream(si, Subtitle, s, nil, cfg, false))
			si++
		}
	}
	if f := probe.GetFormat(); f != nil {
		if br, err := strconv.ParseInt(f.GetBitRate(), 10, 64); err == nil && br > 0 {
			h.sourceBitRate = br
		}
	}
	if len(h.video) > 0 {
		h.primary = h.video
	} else if len(h.audio) > 0 {
		h.primary = []*HLSStream{h.audio[0]}
		h.audio = []*HLSStream{}
		h.subs = []*HLSStream{}
	}
	return h
}

// MakeMasterPlaylist writes the master playlist of an old-route session
// whose runs use no fallback options (oldRouteMaster).
func (s *HLS) MakeMasterPlaylist(out string) error {
	return os.WriteFile(out+"/index.m3u8", []byte(s.oldRouteMaster(ParamOptions{})), 0644)
}

// oldRouteMaster is the master playlist of an old-route session whose run
// uses opts. CODECS names the audio its outputs have (audioCodecs: on this
// route always mp4a.40.2, the value it has always had). When the
// declaration changes the audio (audioVariant) the audio renditions say
// their CHANNELS and BANDWIDTH counts the largest audio output on top of
// the video's rate, both of the outputs the run's options give (a copy a
// muxer refused is an encode from the next start); without, BANDWIDTH is
// the video's rate alone, as it always was, and nothing depends on opts.
func (s *HLS) oldRouteMaster(opts ParamOptions) string {
	changed := s.audioVariant() != ""
	var res strings.Builder
	res.WriteString("#EXTM3U\n")
	for _, a := range s.audio {
		res.WriteString(fmt.Sprintln(a.masterMedia(changed, opts)))
	}
	for _, su := range s.subs {
		res.WriteString(fmt.Sprintln(su.MakeMasterPlaylist()))
	}
	for _, p := range s.primary {
		var rate uint = 1
		if p.r != nil {
			rate = p.r.Rate() * 1000
		}
		bandwidth := int64(rate)
		if changed {
			bandwidth = s.audioBandwidth(opts)
			if p.r != nil {
				bandwidth += int64(p.r.Rate()) * 1000
			}
		}
		res.WriteString(fmt.Sprintf("#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=%v,CODECS=\"avc1.42e00a,%s\"", bandwidth, s.audioCodecs(opts)))
		if len(s.audio) > 0 {
			res.WriteString(`,AUDIO="audio"`)
		}
		if len(s.subs) > 0 {
			res.WriteString(`,SUBTITLES="subtitles"`)
		}
		res.WriteRune('\n')
		res.WriteString(p.GetPlaylistName())
		res.WriteRune('\n')
	}
	return res.String()
}

type HLSBuilder struct {
	aacCodec                string
	disableVideoTranscoding bool
	threads                 int
	paceLead                time.Duration
	// passthrough is the capability "which source video codecs are handed
	// over as they are"; nil passes none.
	passthrough *passthroughCapabilitySource
}

type HLSConfig struct {
	sm                      StreamMode
	aacCodec                string
	disableVideoTranscoding bool
	// threads per FFmpeg decoder, encoder and filter graph; 0 leaves the
	// sizing to FFmpeg.
	threads int
	// paceLead is how far ahead of its viewers a run may get (pacing.go);
	// 0 disables pacing.
	paceLead time.Duration
}

func NewHLSBuilder(c *cli.Context) *HLSBuilder {
	threads := c.Int(FFmpegThreadsFlag)
	if threads < 0 {
		threads = cpuQuotaThreads()
	}
	log.WithField("threads", threads).Info("hls: FFmpeg threads per decoder/encoder (0 = FFmpeg decides)")
	paceLead := c.Duration(PaceLeadFlag)
	logPaceConfig(paceLead)
	return &HLSBuilder{
		aacCodec:                c.String(HLSAACCodecFlag),
		disableVideoTranscoding: c.Bool(DisableVideoTranscodingFlag),
		threads:                 threads,
		paceLead:                paceLead,
		passthrough:             newPassthroughCapabilitySource(c.String(PassthroughVideoCodecsFlag), c.String(PassthroughVideoCodecsFileFlag)),
	}
}

// PassthroughCapability is the capability for a session opened now (the
// file, when there is one, is re-read if it changed).
func (s *HLSBuilder) PassthroughCapability() passthroughCapability {
	return s.passthrough.Current()
}

func (s *HLSBuilder) Build(in string, probe *cp.ProbeReply) *HLS {
	return NewHLS(in, probe, &HLSConfig{
		sm:                      Online,
		aacCodec:                s.aacCodec,
		disableVideoTranscoding: s.disableVideoTranscoding,
		threads:                 s.threads,
		paceLead:                s.paceLead,
	})
}

// primaryVideo is the video stream the session plays, nil for an
// audio-only source.
func (h *HLS) primaryVideo() *HLSStream {
	for _, p := range h.primary {
		if p.st == Video {
			return p
		}
	}
	return nil
}

// usePassthrough puts the session on the passthrough route. Only an Online
// HLS (one video stream at the source's size) can take it; it reports
// whether it did. The video and every audio track then go out as fMP4:
// fMP4 video next to TS audio was never tried in a player, so they are not
// mixed.
func (h *HLS) usePassthrough() bool {
	v := h.primaryVideo()
	if v == nil || h.cfg == nil || h.cfg.sm != Online {
		return false
	}
	h.passthrough = true
	v.passthrough = true
	v.fmp4 = true
	for _, a := range h.audio {
		a.fmp4 = true
	}
	return true
}

// runVariant names the run layout of the session, "" for the old route
// with the audio it always had: the key, directory and remembered options
// of any other run are its own, so sessions whose FFmpeg arguments differ
// never share a run (they share a pod: torrent-http-proxy picks it by
// infohash, and a node's pods share the run directories). It is "hevc"
// for passthrough, the audio variant (audioVariant: "a6c" and the like)
// when the declaration changes an audio output, both joined by "-" when
// both apply ("hevc-a6c").
func (h *HLS) runVariant() string {
	if h == nil {
		return ""
	}
	var parts []string
	if h.passthrough {
		parts = append(parts, "hevc")
	}
	if a := h.audioVariant(); a != "" {
		parts = append(parts, a)
	}
	return strings.Join(parts, "-")
}

// videoRoute is the route of the session, named like the run modes.
func (h *HLS) videoRoute() string {
	if h == nil || len(h.primary) == 0 {
		return ""
	}
	if h.passthrough {
		return videoRoutePassthrough
	}
	if v := h.primaryVideo(); v != nil {
		if v.IsCopy() {
			return videoRouteCopy
		}
		return videoRouteReencode
	}
	return videoRouteAudio
}
