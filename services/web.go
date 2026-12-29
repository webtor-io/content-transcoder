package services

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	httpSwagger "github.com/swaggo/http-swagger/v2"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"

	cp "github.com/webtor-io/content-prober/content-prober"
	_ "github.com/webtor-io/content-transcoder/docs"
)

const (
	webHostFlag   = "host"
	webPortFlag   = "port"
	webPlayerFlag = "player"
)

func RegisterWebFlags(f []cli.Flag) []cli.Flag {
	return append(f, cli.StringFlag{
		Name:   webHostFlag + ", H",
		Usage:  "host",
		Value:  "",
		EnvVar: "WEB_HOST",
	}, cli.IntFlag{
		Name:   webPortFlag + ", P",
		Usage:  "port",
		Value:  8080,
		EnvVar: "WEB_PORT",
	}, cli.BoolFlag{
		Name:   webPlayerFlag,
		Usage:  "player",
		EnvVar: "PLAYER",
	}, cli.DurationFlag{
		Name:   webUnknownSessionDelayFlag,
		Usage:  "hold a GET/HEAD of a playlist, segment or init of a session this pod does not have this long before its 404, to slow players that ask again at once; 0 answers at once. Keep it under 2.5s (a TTFB bucket bound in torrent-http-proxy) and hls.js's 10s time to first byte",
		Value:  defaultUnknownSessionDelay,
		EnvVar: "UNKNOWN_SESSION_DELAY",
	})
}

type Web struct {
	host           string
	port           int
	player         bool
	output         string
	handler        http.Handler
	ln             net.Listener
	contentProbe   *ContentProbe
	hlsBuilder     *HLSBuilder
	sessionManager *SessionManager
	touchMap       *TouchMap
	// sourceProber is the transcoder's own look at an HEVC source before
	// passthrough (source_probe.go); nil reads as a failed look.
	sourceProber *sourceProber
	// gs drains in-flight requests on Close, up to WEB_SHUTDOWN_TIMEOUT,
	// instead of dropping them with the listener.
	gs *cs.GracefulServer
	// unknownSessionDelay holds the 404 of a playlist or segment request
	// for a session this pod does not have (unknown_session.go); 0, the
	// zero value, answers at once.
	unknownSessionDelay time.Duration
	unknownSessions     unknownSessionLog
}

func NewWeb(c *cli.Context, contentProbe *ContentProbe, hlsBuilder *HLSBuilder, sessionManager *SessionManager, touchMap *TouchMap) *Web {
	we := &Web{
		host:           c.String(webHostFlag),
		port:           c.Int(webPortFlag),
		player:         c.Bool(webPlayerFlag),
		output:         c.String(OutputFlag),
		contentProbe:   contentProbe,
		hlsBuilder:     hlsBuilder,
		sessionManager: sessionManager,
		touchMap:       touchMap,
		sourceProber:   newSourceProber(),
		gs:             cs.NewGracefulServer(cs.ShutdownTimeout(c)),

		unknownSessionDelay: c.Duration(webUnknownSessionDelayFlag),
	}
	we.buildHandler()
	return we
}

func getSourceURL(r *http.Request) string {
	if r.Header.Get("X-Source-Url") != "" {
		return r.Header.Get("X-Source-Url")
	}
	raw := r.URL.RawQuery
	const prefix = "source_url="
	idx := strings.Index(raw, prefix)
	if idx >= 0 {
		val := raw[idx+len(prefix):]
		decoded, err := url.QueryUnescape(val)
		if err == nil {
			return decoded
		}
		return val
	}
	return ""
}

type PlayerData struct {
	SourceURL string
}

func (s *Web) playerHandler(w http.ResponseWriter, r *http.Request) {
	tmpl, err := template.ParseFiles("player/index.html")
	if err != nil {
		http.Error(w, "unable to load template", http.StatusInternalServerError)
		return
	}
	err = tmpl.Execute(w, &PlayerData{
		SourceURL: getSourceURL(r),
	})
	if err != nil {
		http.Error(w, "unable to render template", http.StatusInternalServerError)
		return
	}
}

func getDuration(pr *cp.ProbeReply) float64 {
	if pr.GetFormat() != nil {
		d, err := strconv.ParseFloat(pr.GetFormat().GetDuration(), 64)
		if err == nil {
			return d
		}
	}
	return 0
}

func (s *Web) buildHandler() {
	mux := http.NewServeMux()
	if s.player {
		mux.HandleFunc("/player/", s.playerHandler)
	}

	// Session API routes
	mux.HandleFunc("/session", s.sessionCreateHandler)
	mux.HandleFunc("/session/", s.sessionRouter)

	// What a session opened now can pass through (capabilities_web.go).
	mux.HandleFunc("/capabilities", s.capabilitiesHandler)

	// Pre-session routes still handed out by rest-api, see legacyPlaylistHandler.
	mux.HandleFunc("/index.m3u8", s.legacyPlaylistHandler)
	mux.HandleFunc("/index.json", s.legacyProbeHandler)

	// Swagger UI at /swagger/
	mux.Handle("/swagger/", httpSwagger.WrapHandler)

	s.handler = mux
}

func parseSegmentNumber(urlPath string) (int, error) {
	base := filepath.Base(urlPath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	parts := strings.Split(base, "-")
	if len(parts) < 2 {
		return 0, fmt.Errorf("unexpected segment name: %s", urlPath)
	}
	return strconv.Atoi(parts[len(parts)-1])
}

// Listen binds the web port. It runs before any servable starts: the probe
// answers Ready as soon as it listens, and during a rollout the old pod is
// retired on that -- a new pod must not read Ready with its port unbound.
func (s *Web) Listen() error {
	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Wrap(err, "failed to bind address")
	}
	s.ln = ln
	return nil
}

func (s *Web) Serve() error {
	if s.ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
	}
	log.Infof("serving Web at %v", s.ln.Addr())
	if s.player {
		log.Info(fmt.Sprintf("player available at http://%v/player/", s.ln.Addr()))
	}
	return s.gs.Serve(&http.Server{Handler: s.handler}, s.ln)
}

// Close drains in-flight requests first and only then closes the sessions.
// The other way round -- what it did until 2026-09 -- killed every FFmpeg
// under requests still waiting on it: a segment a viewer was about to get
// became an error. During the drain the runs keep producing, so a request
// waiting for a segment can still be answered; long waits (up to 5 min for a
// playlist or segment) are cut at the shutdown timeout.
func (s *Web) Close() {
	log.Info("closing Web")
	defer func() {
		log.Info("Web closed")
	}()
	s.gs.Close()
	s.sessionManager.CloseAll()
}

// --- Session API handlers ---

type sessionCreateResponse struct {
	ID       string  `json:"id"`
	Duration float64 `json:"duration"`
	// VideoRoute is what the session does with the video: passthrough,
	// copy, reencode, or audio for a source without one.
	VideoRoute string `json:"video_route"`
	// RouteReason is why, one of a closed set (services/route.go): ok for
	// passthrough; no_declaration, passthrough_off, not_hevc, needs_2160,
	// needs_pq and the like for the old route.
	RouteReason string `json:"route_reason"`
}

// Answers of POST /session that are about the route. A refusal the route
// causes (the 415 of a video the old route will not encode, and the 503
// below) names its reason in this header: the body of the 415 stays what it
// was, clients match on it. Other refusals (nothing playable) have none.
const (
	routeReasonHeader = "X-Video-Route-Reason"
	// errSourceCheckFailed is the 503 body when the source could not be
	// checked for passthrough and the old route refuses it: a check that
	// did not answer is not a source that cannot play, so it is not a 415.
	errSourceCheckFailed  = "source check failed"
	sourceCheckRetryAfter = "5"
)

// sessionCreateHandler handles POST /session?source_url=...
// @Summary Create transcoding session
// @Description Creates a new session, probes media, starts FFmpeg from position 0
// @Tags session
// @Produce json
// @Param source_url query string false "Source media URL (alternative to X-Source-Url header)"
// @Param X-Source-Url header string false "Source media URL (takes priority over query param)"
// @Param decode query string false "What the client decodes, comma-separated tokens: hevc8, hevc10, hevc8-2160, hevc10-2160, hevc-high, hdr-pq; aac51, ac3, ec3; or unknown"
// @Success 200 {object} sessionCreateResponse
// @Failure 400 {string} string "Missing or invalid source_url"
// @Failure 415 {string} string "Source cannot be transcoded (resolution over 1080p or transcoding disabled); reason in X-Video-Route-Reason"
// @Failure 500 {string} string "Internal error"
// @Failure 503 {string} string "The source could not be checked (source check failed); retry, see Retry-After"
// @Router /session [post]
func (s *Web) sessionCreateHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sourceURL := getSourceURL(r)
	if sourceURL == "" {
		http.Error(w, "missing source_url", http.StatusBadRequest)
		return
	}

	decl := parseDecodeDeclaration(r.URL.Query()["decode"])
	sess, route, code, msg := s.openSessionWith(sourceURL, true, decl)
	if sess == nil {
		if route.reason != "" {
			label := videoRouteError
			// The reason is named only where it is the cause: a client
			// picking its text from the header must not explain a file
			// with nothing playable by the route.
			if route.refused {
				label = videoRouteRefused
				w.Header().Set(routeReasonHeader, route.reason)
				if code == http.StatusServiceUnavailable {
					w.Header().Set("Retry-After", sourceCheckRetryAfter)
				}
			}
			metricVideoRouteTotal.WithLabelValues(label, route.reason).Inc()
		}
		http.Error(w, msg, code)
		return
	}
	videoRoute := sess.h.videoRoute()
	metricVideoRouteTotal.WithLabelValues(videoRoute, route.reason).Inc()

	resp, err := json.Marshal(sessionCreateResponse{
		ID:          sess.id,
		Duration:    sess.duration,
		VideoRoute:  videoRoute,
		RouteReason: route.reason,
	})
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	setCORSHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

// sourceHashDir maps a source URL to its output dir (sharded by the sha1 of
// the URL path, as before the session API) and marks it active for the
// external cleanup. On failure it returns the HTTP status and message to
// answer with.
func (s *Web) sourceHashDir(sourceURL string) (string, int, string) {
	u, err := url.Parse(sourceURL)
	if err != nil {
		return "", http.StatusBadRequest, "invalid source_url"
	}
	h := sha1.New()
	h.Write([]byte(u.Path))
	hash := hex.EncodeToString(h.Sum(nil))
	hashDir, err := GetDir(s.output, hash)
	if err != nil {
		return "", http.StatusInternalServerError, "failed to get output dir"
	}
	if err := os.MkdirAll(hashDir, 0755); err != nil {
		return "", http.StatusInternalServerError, "failed to create output dir"
	}
	// Touch hashDir so external cleanup knows it's active
	_, _ = s.touchMap.Touch(hashDir)
	return hashDir, http.StatusOK, ""
}

// openSession probes the source, creates a session and, when start is set,
// starts FFmpeg from position 0. Shared by POST /session (start) and the
// legacy GET /index.m3u8 route (no start: most of its callers only want the
// master, see legacyPlaylistHandler). On failure the session is nil and the
// HTTP status and message to answer with are returned.
func (s *Web) openSession(sourceURL string, start bool) (*Session, int, string) {
	sess, _, code, msg := s.openSessionWith(sourceURL, start, viewerDeclaration{})
	return sess, code, msg
}

// openSessionWith is openSession for a client that declared what it
// decodes (decl; the zero value is no declaration, the old route). It also
// returns the route decision, set once the source is known -- for a
// refusal too, whose reason the caller passes on.
func (s *Web) openSessionWith(sourceURL string, start bool, decl viewerDeclaration) (*Session, routeDecision, int, string) {
	hashDir, code, msg := s.sourceHashDir(sourceURL)
	if code != http.StatusOK {
		return nil, routeDecision{}, code, msg
	}

	// Probe media
	pr, err := s.contentProbe.Get(sourceURL, hashDir)
	if err != nil {
		log.WithError(err).Error("session: failed to probe media")
		return nil, routeDecision{}, http.StatusInternalServerError, "failed to probe media"
	}

	duration := getDuration(pr)
	hls := s.hlsBuilder.Build(sourceURL, pr)
	route := s.routeFor(sourceURL, hashDir, hls, decl)
	if route.passthrough && !hls.usePassthrough() {
		// Not reachable with HLSBuilder (always Online, and passthrough
		// needs an HEVC video): an HLS that cannot take the route does not
		// pass anything through.
		route = oldRoute(reasonPassthroughOff)
	}
	if hls.passthrough {
		hls.passFacts = route.facts
	}
	// The audio after the route: E-AC-3 and AC-3 are copied only on fMP4
	// audio, which only passthrough has (audioOutputFor).
	hls.useAudioDecoders(decl.audioDecoders())
	if v := hls.audioVariant(); v != "" {
		log.WithFields(log.Fields{
			"source": redactSecrets(sourceURL),
			"decode": decl.String(),
			"audio":  v,
			"codecs": hls.audioCodecs(ParamOptions{}),
		}).Info("session: audio")
	}
	// Content with neither video nor audio is refused before a session
	// exists: GetFFmpegParams would refuse it too, but only when FFmpeg is
	// started, and the legacy route opens a session without starting it
	// (it answered 200 with a master that had no variant).
	if len(hls.primary) == 0 {
		log.WithField("sourceURL", redactSecrets(sourceURL)).Info("session: no video or audio stream")
		return nil, route, http.StatusUnsupportedMediaType, ErrNoPlayableStreams.Error()
	}
	// The same for a video the old route will not encode (over 1080p, or
	// encoding disabled), on the legacy route only: its master advertised
	// variants whose first request got the refusal from EnsureRunning and
	// then waited for a playlist that never comes (504, not_running), and
	// clients retried that dozens of times. It gets POST's 415 instead.
	// POST keeps reaching the refusal through Start, as it always did.
	if !start {
		err := hls.contentError()
		if err == nil && s.sessionManager.runMgr.rememberedFallbacks(hashDir, hls).RefuseBT2020C {
			err = ErrBT2020CNotSupported
		}
		if err != nil {
			log.WithError(err).WithField("sourceURL", redactSecrets(sourceURL)).Info("session: legacy open refused")
			return nil, route, http.StatusUnsupportedMediaType, unsupportedContentReason(err)
		}
	}

	// Create session
	sess := s.sessionManager.Create(SessionConfig{
		SourceURL: sourceURL,
		HashDir:   hashDir,
		HLS:       hls,
		Duration:  duration,
	})

	// Create session directory and write master playlist
	if err := os.MkdirAll(sess.outputDir, 0755); err != nil {
		s.sessionManager.Close(sess.id)
		return nil, route, http.StatusInternalServerError, "failed to create session dir"
	}
	// A passthrough master is written from the init of the run's first
	// process (CODECS of the output's hvcC), when it is first asked for
	// (sessionPlaylistHandler).
	// With a declaration that changes the audio an old-route master says
	// the audio of the options the session's runs start with: a declared
	// copy its variant learned to encode is an encode (refreshMaster
	// follows what its run learns later). Without one the master does not
	// depend on them, and is written as it always was.
	if !hls.passthrough {
		var err error
		if hls.audioVariant() == "" {
			err = hls.MakeMasterPlaylist(sess.outputDir)
		} else {
			err = sess.writeOldRouteMaster(sess.runMgr.rememberedFallbacks(hashDir, hls))
		}
		if err != nil {
			s.sessionManager.Close(sess.id)
			return nil, route, http.StatusInternalServerError, "failed to create master playlist"
		}
	}

	if !start {
		return sess, route, http.StatusOK, ""
	}

	// Start FFmpeg from 0
	if err := sess.Start(0); err != nil {
		s.sessionManager.Close(sess.id)
		log.WithError(err).Error("session: failed to start ffmpeg")
		if reason := unsupportedContentReason(err); reason != "" {
			route.refused = refusesVideo(err)
			// The old route refuses the video, and the look that could have
			// put the session on passthrough did not answer: retryable.
			if route.reason == reasonProbeFailed && route.refused {
				return nil, route, http.StatusServiceUnavailable, errSourceCheckFailed
			}
			return nil, route, http.StatusUnsupportedMediaType, reason
		}
		return nil, route, http.StatusInternalServerError, "failed to start transcoding"
	}

	return sess, route, http.StatusOK, ""
}

// routeFor decides the session's route (videoRouteFor) from the
// declaration, this transcoder's capability, content-prober's answer and,
// when all of those allow passthrough, the transcoder's own look at the
// source. A decision other than no_declaration is logged.
func (s *Web) routeFor(sourceURL, hashDir string, h *HLS, decl viewerDeclaration) routeDecision {
	src := sourceVideo{}
	if v := h.primaryVideo(); v != nil {
		src = sourceVideo{
			codec:  v.s.GetCodecName(),
			width:  int(v.s.GetWidth()),
			height: int(v.s.GetHeight()),
			index:  int(v.s.GetIndex()),
		}
	}
	var capability passthroughCapability
	if s.hlsBuilder != nil {
		capability = s.hlsBuilder.PassthroughCapability()
	}
	d := videoRouteFor(src, decl, capability, func() (sourceHEVCFacts, error) {
		return s.sourceProber.Facts(sourceURL, hashDir, src.index)
	})
	if d.reason != reasonNoDeclaration {
		log.WithFields(log.Fields{
			"source":      redactSecrets(sourceURL),
			"decode":      decl.String(),
			"codec":       src.codec,
			"size":        fmt.Sprintf("%dx%d", src.width, src.height),
			"passthrough": d.passthrough,
			"reason":      d.reason,
		}).Info("session: video route")
	}
	return d
}

// refusesVideo reports whether err is the old route refusing to encode the
// video (over 1080p, a matrix FFmpeg cannot scale, or encoding disabled).
func refusesVideo(err error) bool {
	return errors.Is(err, ErrResolutionNotSupported) || errors.Is(err, ErrTranscodingDisabled) || errors.Is(err, ErrBT2020CNotSupported)
}

// Legacy routes. Before the session API (76cc495, 2026-03) a stream was
// addressed as GET /index.m3u8 (master playlist, transcoding started on the
// first hit) and GET /index.json (the ffprobe output), and rest-api still
// hands exactly those URLs to public-API consumers (`export` types `stream`
// and `media_probe`). After the refactor the default mux answered them with
// "404 page not found" for six months.
//
// legacyPlaylistHandler handles GET /index.m3u8: opens a session and serves
// its master playlist right away, with every playlist reference prefixed
// with session/<id>/. Inline, not a redirect: torrent-http-proxy follows
// 302s from its edges itself (redirectFollowingTransport) and would either
// choke on a relative Location or hand the client a master whose relative
// references resolve outside the session. The prefix is relative on
// purpose — through the proxy the request is .../<file>~hls/index.m3u8, so
// session/<id>/v0-720.m3u8 resolves to .../<file>~hls/session/<id>/…, which
// the proxy forwards here as /session/<id>/v0-720.m3u8; from there the
// variant and segment references are relative to the session as usual. The
// query (api-key, token) is appended like on every session playlist.
func (s *Web) legacyPlaylistHandler(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// rest-api's CacheMap asks index.m3u8?done=true on every stream URL it
	// mints and reads a 200 as "the transcode is cached" (transcode_cache
	// in the export meta). Nothing has been pre-transcoded since the
	// session API; the answer stays the 404 it has been, or every export
	// claims a cache that does not exist and players skip the warmup
	// (2026-09-18 incident). 12k such probes a day — no session for them.
	if r.URL.Query().Get("done") == "true" {
		http.NotFound(w, r)
		return
	}
	sourceURL := getSourceURL(r)
	if sourceURL == "" {
		http.Error(w, "missing source_url", http.StatusBadRequest)
		return
	}
	// No FFmpeg here: the callers of this route are mostly probes and
	// crawlers that never read a variant, and a run nobody reads goes idle
	// and races the cleanup against real sessions on the same source. The
	// run starts on the first variant request (Session.EnsureRunning).
	sess, code, msg := s.openSession(sourceURL, false)
	if sess == nil {
		http.Error(w, msg, code)
		return
	}
	data, err := sessionMasterPlaylist(sess)
	if err != nil {
		http.Error(w, "master playlist not found", http.StatusNotFound)
		return
	}
	data = prefixPlaylistRefsFor(sess.h, data, "session/"+sess.id+"/")
	data = enrichPlaylistDataFor(sess.h, data, r.URL.RawQuery)
	// Every hit opens a session, so the answer is specific to it.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.Write(data)
}

// prefixPlaylistRefs puts prefix in front of every segment and playlist
// reference in an HLS playlist (bare lines and URI="…" attributes alike);
// tags and comments are left as they are.
func prefixPlaylistRefs(data []byte, prefix string) []byte {
	if prefix == "" {
		return data
	}
	var sb strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		line = playlistFilePattern.ReplaceAllString(line, prefix+"$0")
		sb.WriteString(line)
		sb.WriteRune('\n')
	}
	return []byte(sb.String())
}

// legacyProbeHandler handles GET /index.json: answers the probe of the
// source, the same ffprobe JSON the old route served from the output dir
// (ContentProbe still caches it there under that very name). No session is
// opened and no FFmpeg is started.
func (s *Web) legacyProbeHandler(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sourceURL := getSourceURL(r)
	if sourceURL == "" {
		http.Error(w, "missing source_url", http.StatusBadRequest)
		return
	}
	hashDir, code, msg := s.sourceHashDir(sourceURL)
	if code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	pr, err := s.contentProbe.Get(sourceURL, hashDir)
	if err != nil {
		// Warning, not error: this route is hit by probes and crawlers on
		// sources ffprobe cannot read (575 a day the first day), and the
		// caller gets the same answer it always did. A real prober outage
		// shows up on the session path.
		log.WithError(err).Warn("legacy probe: failed to probe media")
		http.Error(w, "failed to probe media", http.StatusInternalServerError)
		return
	}
	body, err := json.Marshal(pr)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

// unsupportedContentReason returns the reason to surface to the client when
// the source can never be transcoded by this deployment, or "" for transient
// internal failures (which must stay generic to avoid leaking internals).
func unsupportedContentReason(err error) string {
	for _, e := range []error{ErrResolutionNotSupported, ErrTranscodingDisabled, ErrNoPlayableStreams, ErrBT2020CNotSupported} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return ""
}

// sessionRouter routes /session/{id}/... requests.
func (s *Web) sessionRouter(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Parse path: /session/{id}/...
	path := strings.TrimPrefix(r.URL.Path, "/session/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "missing session id", http.StatusBadRequest)
		return
	}

	sessionID := parts[0]
	subPath := ""
	if len(parts) > 1 {
		subPath = parts[1]
	}

	sess := s.sessionManager.Get(sessionID)
	if sess == nil {
		s.sessionNotFound(w, r, sessionID, subPath)
		return
	}

	// Update .touch file on hashDir so external cleanup knows content is active
	_, _ = s.touchMap.Touch(sess.hashDir)

	// Sanitize subPath — use only the base filename to prevent path traversal
	safeName := filepath.Base(subPath)

	switch {
	case subPath == "seek" && r.Method == http.MethodGet:
		s.sessionSeekOffsetHandler(w, r, sess)
	case subPath == "seek" && r.Method == http.MethodPost:
		s.sessionSeekHandler(w, r, sess)
	case subPath == "" && r.Method == http.MethodDelete:
		s.sessionCloseHandler(w, r, sess)
	case strings.HasSuffix(safeName, ".m3u8"):
		s.sessionPlaylistHandler(w, r, sess, safeName)
	case strings.HasSuffix(safeName, ".ts") || strings.HasSuffix(safeName, ".vtt"):
		s.sessionSegmentHandler(w, r, sess, safeName)
	// A passthrough session's fMP4 files; the old route has none, and any
	// other .m4s or .mp4 is not found, as before.
	case sess.h.ownsSegment(safeName):
		s.sessionSegmentHandler(w, r, sess, safeName)
	case sess.h.fmp4Stream(initStreamPrefix(safeName)) != nil:
		s.sessionInitHandler(w, r, sess, safeName)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// sessionSeekHandler handles POST /session/{id}/seek?t=...
// @Summary Seek to position
// @Description Stops current FFmpeg run and starts new one from target position. Seek times are quantized to 30s boundaries.
// @Tags session
// @Produce json
// @Param sessionId path string true "Session ID"
// @Param t query number true "Target seek time in seconds"
// @Success 200 {object} map[string]bool
// @Failure 400 {string} string "Missing or invalid t parameter"
// @Failure 404 {string} string "Session not found"
// @Failure 500 {string} string "Seek failed"
// @Router /session/{sessionId}/seek [post]
func (s *Web) sessionSeekHandler(w http.ResponseWriter, r *http.Request, sess *Session) {
	tStr := r.URL.Query().Get("t")
	if tStr == "" {
		http.Error(w, "missing t parameter", http.StatusBadRequest)
		return
	}
	t, err := strconv.ParseFloat(tStr, 64)
	if err != nil {
		http.Error(w, "invalid t parameter", http.StatusBadRequest)
		return
	}

	if err := sess.Seek(t); err != nil {
		if reason := unsupportedContentReason(err); reason != "" {
			http.Error(w, reason, http.StatusUnsupportedMediaType)
			return
		}
		log.WithError(err).WithField("sessionID", sess.id).Error("session: seek failed")
		http.Error(w, "seek failed", http.StatusInternalServerError)
		return
	}

	// The offset the client must shift side-loaded subtitle cues by: the
	// run's real start, which for a copy-mode video is the keyframe before
	// the quantized point, not the quantized point itself. An old client
	// ignores the field and keeps its own quantized guess.
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"ok":true,"offset":%.3f}`, sess.RunStart())
}

// sessionSeekOffsetHandler handles GET /session/{id}/seek
// @Summary Get current seek offset
// @Description Returns the movie time this session's media time 0 maps to
// @Tags session
// @Produce json
// @Param sessionId path string true "Session ID"
// @Success 200 {object} map[string]float64
// @Failure 404 {string} string "Session not found"
// @Router /session/{sessionId}/seek [get]
func (s *Web) sessionSeekOffsetHandler(w http.ResponseWriter, r *http.Request, sess *Session) {
	sess.Touch()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"offset":%.3f}`, sess.RunStart())
}

// sessionCloseHandler handles DELETE /session/{id}
// @Summary Close session
// @Description Stops FFmpeg, releases shared run, removes session directory
// @Tags session
// @Produce json
// @Param sessionId path string true "Session ID"
// @Success 200 {object} map[string]bool
// @Failure 404 {string} string "Session not found"
// @Router /session/{sessionId} [delete]
func (s *Web) sessionCloseHandler(w http.ResponseWriter, r *http.Request, sess *Session) {
	s.sessionManager.Close(sess.id)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

// sessionPlaylistHandler handles GET /session/{id}/{stream}.m3u8
// @Summary Get HLS playlist
// @Description Returns master playlist (index.m3u8) or variant EVENT playlist. Query params are appended to all file references for auth forwarding.
// @Tags session
// @Produce application/vnd.apple.mpegurl
// @Param sessionId path string true "Session ID"
// @Param stream path string true "Playlist name (index.m3u8, v0-720.m3u8, a0.m3u8, etc.)"
// @Success 200 {string} string "HLS playlist"
// @Failure 404 {string} string "Session or playlist not found; for a session this pod does not hold (expired after 10 min without a request, or lost on a rollout) not before UNKNOWN_SESSION_DELAY, 2 s by default"
// @Failure 504 {string} string "Timeout waiting for playlist"
// @Router /session/{sessionId}/{stream}.m3u8 [get]
// sessionMasterPlaylist reads the session's master playlist from disk and
// tags it with the movie-time offset of the session so downstream proxies
// can compute per-segment movie_time without session-state lookups. Variant
// playlists carry the same tag (see PlaylistForStream): a master tagged with
// the quantized seek while the variants say the real start would be a trap
// for the next consumer (today none reads it off the master — it has no
// segments to time).
func sessionMasterPlaylist(sess *Session) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(sess.outputDir, "index.m3u8"))
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(data, []byte("#EXT-X-SESSION-OFFSET:")) {
		tag := fmt.Sprintf("#EXTM3U\n#EXT-X-SESSION-OFFSET:%.3f\n", sess.RunStart())
		data = bytes.Replace(data, []byte("#EXTM3U\n"), []byte(tag), 1)
	}
	return data, nil
}

// emptySubtitlePlaylist is what a subtitle playlist request gets while the
// run has not written one yet: a live playlist with no segments, so subtitle
// trouble never blocks the video, and -- no #EXT-X-ENDLIST -- the player keeps
// asking.
//
// It carries the run's #EXT-X-SESSION-OFFSET like every other playlist of the
// session. It did not until 2026-09-19, and that was not cosmetic: FFmpeg
// writes the subtitle playlist only when the first subtitle segment CLOSES,
// which takes the next cue and, on a source that is still downloading, can
// take minutes (measured: a seek to 30:00 of a file cached to 10:00 -- 25 s of
// audio in 45 s of wall time, and still no s0.m3u8 a minute in). All that time
// the stub stood in, and a consumer reading the offset off it got none, i.e.
// zero: the subtitle translation service took the new run for the one that
// starts at 0:00, answered the player about THAT run ("nothing pending"), and
// the player let the film go with no subtitles and a pill saying "caught up".
func emptySubtitlePlaylist(runStart float64) []byte {
	return []byte(fmt.Sprintf("#EXTM3U\n#EXT-X-SESSION-OFFSET:%.3f\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n", runStart))
}

func (s *Web) sessionPlaylistHandler(w http.ResponseWriter, r *http.Request, sess *Session, name string) {
	sess.Touch()

	var data []byte
	var err error

	if name == "index.m3u8" {
		if sess.h != nil && sess.h.passthrough && !s.passthroughMaster(w, r, sess) {
			return
		}
		sess.refreshMaster()
		data, err = sessionMasterPlaylist(sess)
		if err != nil {
			http.Error(w, "master playlist not found", http.StatusNotFound)
			return
		}
	} else if isSubtitlePlaylist(name) && sess.h != nil && sess.h.subtitleWithoutOutput(name) {
		// A track FFmpeg is never asked to convert (a bitmap, no decoder):
		// the empty playlist at once. Through the wait below it cost 5 s per
		// poll and a playlist_waits_total tick each time, and hls.js
		// re-polls a live playlist with no segments every few seconds.
		data = emptySubtitlePlaylist(sess.RunStart())
	} else {
		// Ensure FFmpeg is running (may have been released due to inactivity)
		if !sess.IsRunning() {
			if err := sess.EnsureRunning(); err != nil {
				if errors.Is(err, ErrRestartLimit) {
					sess.capWarnOnce.Do(func() {
						metricRestartLimitReachedTotal.Inc()
						log.WithError(err).WithFields(log.Fields{
							"sessionID": sess.id,
							"playlist":  name,
						}).Warn("session: restart limit reached")
					})
					http.Error(w, "transcoder restart limit reached", http.StatusServiceUnavailable)
					return
				}
				// A refusal of the content is final: no playlist will come,
				// and waiting for one turned it into a 504 the client
				// retried. Opening refuses such a source already; this
				// answers any session that reaches it anyway.
				if reason := unsupportedContentReason(err); reason != "" {
					http.Error(w, reason, http.StatusUnsupportedMediaType)
					return
				}
				log.WithError(err).WithField("sessionID", sess.id).Error("session: failed to restart for playlist")
			}
		}

		// For subtitle playlists (s*.m3u8): check if the playlist already
		// exists on disk. If not, use a short timeout and fall back to an
		// empty live playlist so subtitle issues don't block video playback.
		// Without #EXT-X-ENDLIST the player keeps polling, so if FFmpeg
		// eventually produces segments they will be picked up.
		if isSubtitlePlaylist(name) {
			data, err = sess.PlaylistForStream(name)
			if err != nil || len(data) == 0 || !isValidSessionPlaylist(data) {
				// Not ready yet — wait briefly on first attempt
				data, err = sess.WaitForPlaylist(r.Context(), name, 5*time.Second)
			}
			if err != nil || len(data) == 0 {
				if r.Context().Err() != nil {
					return
				}
				data = emptySubtitlePlaylist(sess.RunStart())
			}
		} else {
			// Wait for variant playlist
			data, err = sess.WaitForPlaylist(r.Context(), name, 5*time.Minute)
			if err != nil {
				if r.Context().Err() != nil {
					return
				}
				log.WithError(err).WithFields(log.Fields{
					"sessionID": sess.id,
					"playlist":  name,
				}).Error("session: playlist timeout")
				http.Error(w, "playlist timeout", http.StatusGatewayTimeout)
				return
			}
		}
	}

	// Enrich: append query params (api-key, token, etc.) to all file
	// references so subsequent requests carry the same auth context.
	data = enrichPlaylistDataFor(sess.h, data, r.URL.RawQuery)

	// Same reason as segments, and playlists move even faster: a variant grows
	// with every segment produced and is replaced wholesale after a seek.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.Write(data)
}

// sessionSegmentHandler handles GET /session/{id}/{segment}.ts|.vtt
// @Summary Get HLS segment
// @Description Returns a .ts or .vtt segment (a passthrough session: .m4s segments and <stream>-init-<generation>.mp4 init segments, video/mp4). Waits for file to appear if FFmpeg hasn't produced it yet. Auto-restarts FFmpeg if it was stopped.
// @Tags session
// @Produce video/mp2t
// @Param sessionId path string true "Session ID"
// @Param segment path string true "Segment filename (e.g., v0-720-0.ts, a0-5.ts)"
// @Success 200 {file} binary "Segment data"
// @Failure 404 {string} string "Session not found; not before UNKNOWN_SESSION_DELAY, 2 s by default (a session this pod does not hold: expired after 10 min without a request, or lost on a rollout)"
// @Failure 504 {string} string "Timeout waiting for segment"
// @Router /session/{sessionId}/{segment} [get]
func (s *Web) sessionSegmentHandler(w http.ResponseWriter, r *http.Request, sess *Session, filename string) {
	sess.Touch()

	// The run's pacing holds FFmpeg this far ahead of what viewers ask for.
	if n, err := parseSegmentNumber("/" + filename); err == nil {
		sess.noteDemand(n)
		sess.noteMediaDemand(filename)
	}

	// If FFmpeg is not running, auto-restart from the right position
	if !sess.IsRunning() {
		segNum, err := parseSegmentNumber("/" + filename)
		if err == nil {
			if err := sess.RestartForSegment(segNum); err != nil {
				// Restart budget exhausted — answer right away instead of
				// burning the WaitForSegment timeout on a run that will
				// never start. The player's retries stop spawning FFmpeg.
				if errors.Is(err, ErrRestartLimit) {
					sess.capWarnOnce.Do(func() {
						metricRestartLimitReachedTotal.Inc()
						log.WithError(err).WithFields(log.Fields{
							"sessionID": sess.id,
							"segment":   filename,
						}).Warn("session: restart limit reached")
					})
					http.Error(w, "transcoder restart limit reached", http.StatusServiceUnavailable)
					return
				}
				log.WithError(err).WithField("sessionID", sess.id).Error("session: failed to restart for segment")
			}
		}
	}

	// Wait for the segment file to appear
	if err := sess.WaitForSegment(r.Context(), filename, 5*time.Minute); err != nil {
		if r.Context().Err() != nil {
			return
		}
		log.WithError(err).WithFields(log.Fields{
			"sessionID": sess.id,
			"segment":   filename,
		}).Error("session: segment timeout")
		http.Error(w, "segment timeout", http.StatusGatewayTimeout)
		return
	}

	// A session URL outlives the run behind it: /session/{id}/v0-720-0.ts is
	// "segment zero of whatever the session points at now", and a seek swaps
	// the bytes without changing the name. With no Cache-Control, browsers
	// fell back to heuristic freshness and replayed the previous run's
	// segments — seeking anywhere restarted the movie from the beginning.
	// no-cache makes them ask every time; what a revalidation gets is up to
	// the validator (serveSegment).
	w.Header().Set("Cache-Control", "no-cache")

	s.serveSegment(w, r, sess, filename)
}

// serveSegment answers with the file of the session's current run, validated
// by an ETag naming the run process that wrote it and its size
// (segmentETag), and by nothing else.
//
// Not by Last-Modified, which is what http.ServeFile used until 2026-09-26.
// An mtime says when a file was written, not which run wrote it, and a seek
// can land on a run left by a viewer a few minutes earlier, whose files are
// OLDER than the ones the browser holds from the run it left. Chrome's
// If-Modified-Since then came back 304 and the player played the cached
// pre-seek bytes on the new run's clock: 0:00–0:16 shown as 19:30–19:46, the
// 60,912 B segment 0 of the run at 0:00 instead of the 5,065,848 B of the run
// at 19:30 (Chrome 154, 3 of 3 seeks into such a run). Within one second
// the same date also confirmed a copy taken while FFmpeg was still writing
// the file.
//
// The zero modtime keeps ServeContent from sending Last-Modified and from
// reading If-Modified-Since or a dated If-Range at all: a copy that carries
// only a date — cached before this change, or by a client that knows no
// ETags — gets the whole segment.
func (s *Web) serveSegment(w http.ResponseWriter, r *http.Request, sess *Session, filename string) {
	// The generation before the file: if a new process of the run starts in
	// between, these bytes go out under a generation no later request is
	// given, i.e. they can cost a download but never confirm a copy.
	path, generation := sess.segmentFile(filename)
	if path == "" {
		// The run was released after WaitForSegment. ServeFile("") answered
		// this with a 301 to "<name>/", a listing of the working directory.
		http.Error(w, "segment not found", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "segment not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.Error(w, "segment not found", http.StatusNotFound)
		return
	}
	sess.notePrimaryServed(filename)
	// A passthrough video segment goes out with its samples' presentation
	// times made unique (pts_unique.go), under an ETag of its own where any
	// moved.
	var content io.ReaderAt = f
	etag := segmentETag(generation, fi.Size())
	if isPassthroughVideoSegment(filename) {
		content, etag = uniquePTSSegment(f, fi.Size(), path, generation)
	}
	w.Header().Set("ETag", etag)
	if strings.HasSuffix(filename, "."+passthroughSegmentExt) {
		// Go's table has no .m4s, the image has no /etc/mime.types, and
		// sniffing an fMP4 segment (styp) finds nothing.
		w.Header().Set("Content-Type", "video/mp4")
	}
	// Exactly the bytes the ETag names: FFmpeg may still be appending.
	http.ServeContent(w, r, filename, time.Time{}, io.NewSectionReader(content, 0, fi.Size()))
}

// segmentETag is the strong validator of a segment response: the generation
// of the run process that wrote the file (TranscodeRun.generation) and the
// file's size. Another run, or another process of the same run, has another
// generation, so its copy never validates, whatever the sizes and dates — the
// size alone would not do: audio and subtitle segments of two runs can match
// to the byte. Within one process a segment file is written once and only
// appended to (the segment muxer opens each file once; mpegts and webvtt
// never seek back), so the size names its state, and a copy taken mid-write
// does not validate the finished file. The name is not in it: a browser
// compares a validator only with its copy of the same URL, which names the
// file. Strong, because If-Range (resuming a download) compares strongly.
func segmentETag(generation string, size int64) string {
	return fmt.Sprintf(`"%s-%x"`, generation, size)
}

// playlistFilePattern matches segment and playlist references in HLS playlists.
// E.g., "v0-720-5.ts", "a0-3.ts", "v0-720.m3u8", "a0.m3u8"
var playlistFilePattern = regexp.MustCompile(`[asv][0-9]+(-[0-9]+)?(-[0-9]+)?\.[0-9a-z]{2,4}`)

// enrichPlaylistData appends the request's query parameters to all segment
// and playlist references in an HLS playlist. In production, query params
// carry auth tokens (api-key, token) that must be forwarded to subsequent
// requests for segments and sub-playlists.
func enrichPlaylistData(data []byte, rawQuery string) []byte {
	if rawQuery == "" {
		return data
	}
	var sb strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		line = playlistFilePattern.ReplaceAllString(line, "$0?"+rawQuery)
		sb.WriteString(line)
		sb.WriteRune('\n')
	}
	return []byte(sb.String())
}

// isSubtitlePlaylist returns true if the playlist name corresponds to a
// subtitle stream (e.g. "s0.m3u8", "s1.m3u8"). Format: s{digit(s)}.m3u8
func isSubtitlePlaylist(name string) bool {
	if !strings.HasPrefix(name, "s") || !strings.HasSuffix(name, ".m3u8") {
		return false
	}
	mid := name[1 : len(name)-5] // between "s" and ".m3u8"
	if mid == "" {
		return false
	}
	for _, c := range mid {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}
