package services

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

const (
	sessionSegDuration = 4
	// seekQuantum defines the granularity of seek positions. Seek times are
	// rounded down to the nearest multiple of this value. This ensures that
	// viewers seeking to nearby positions share the same TranscodeRun (same
	// FFmpeg process, same segments on disk). 30s means max imprecision of
	// ~30s + keyframe gap, which is imperceptible in practice.
	seekQuantum = 30.0 // seconds
	// maxConsecutiveRestarts caps auto-restarts (EnsureRunning /
	// RestartForSegment) between successful segment reads. Without a cap a
	// session whose source keeps killing FFmpeg loops forever: the player
	// re-requests the segment, Touch() keeps the session alive, and each
	// attempt spawns a doomed FFmpeg (observed running for 34h straight).
	maxConsecutiveRestarts = 5
)

// ErrRestartLimit is returned by EnsureRunning/RestartForSegment once
// maxConsecutiveRestarts failed attempts accumulate without a single
// successfully produced segment. An explicit Seek or Start resets the
// counter — user action is allowed to try again.
var ErrRestartLimit = errors.New("too many failed auto-restarts")

// quantizeSeekTime rounds seek time down to the nearest seekQuantum boundary.
// seekTime=0 is never quantized (always starts from the beginning).
func quantizeSeekTime(t float64) float64 {
	if t <= 0 {
		return 0
	}
	return float64(int(t/seekQuantum)) * seekQuantum
}

// segPrefixPattern extracts the prefix and number from a segment filename.
// E.g., "v0-720-5.ts" → prefix="v0-720", num=5; "a0-42.ts" → prefix="a0", num=42.
var segPrefixPattern = regexp.MustCompile(`^([asv]\d+(?:-\d+)?)-(\d+)\.(ts|vtt)$`)

// redirectSegmentListParams redirects -segment_list to a .ffmpeg suffix
// so FFmpeg writes playlists with real durations to a separate file.
func redirectSegmentListParams(params []string) []string {
	result := make([]string, 0, len(params))
	for i := 0; i < len(params); i++ {
		if params[i] == "-segment_list" && i+1 < len(params) {
			result = append(result, params[i])
			i++
			result = append(result, params[i]+".ffmpeg")
			continue
		}
		result = append(result, params[i])
	}
	return result
}

// Session represents a single transcoding session.
// It delegates FFmpeg management to a shared TranscodeRun via RunManager.
// Multiple sessions for the same source+seekTime share one FFmpeg process.
type Session struct {
	id        string
	mu        sync.Mutex
	sourceURL string
	hashDir   string
	outputDir string // session-specific dir for master playlist: {hashDir}/sessions/{id}/
	h         *HLS
	duration  float64
	seekTime  float64
	lastAccess time.Time

	// Shared FFmpeg run
	run    *TranscodeRun
	runMgr *RunManager

	// Consecutive auto-restart attempts since the last successful segment
	// read (or explicit Start/Seek). Guarded by mu.
	restartFails int

	// capWarnOnce dedupes the "restart limit reached" warning: the message
	// is answered on EVERY playlist/segment request to a capped session, and
	// a single capped session was measured at 10-19K identical log lines per
	// day. One line per session carries the same signal.
	capWarnOnce sync.Once

	// primaryServed counts the primary-stream segments served to this
	// session, started whether it ever had a run: a legacy GET /index.m3u8
	// session nobody asked a variant of is not a viewer, and is not
	// counted. Guarded by mu.
	primaryServed int
	started       bool

	// masterAudio is the audio the master was written for
	// (HLS.audioSignature of its run's options), ptMaster what else a
	// passthrough master was made of: refreshMaster rewrites the master
	// when the run's options have since changed its audio. Guarded by mu.
	masterAudio string
	ptMaster    *passthroughMasterInputs

	// Lifecycle
	closed bool
	logger *log.Entry
}

// SessionConfig holds parameters for creating a new session.
type SessionConfig struct {
	ID        string
	SourceURL string
	HashDir   string
	HLS       *HLS
	Duration  float64
	RunMgr    *RunManager
}

func NewSession(cfg SessionConfig) *Session {
	outputDir := filepath.Join(cfg.HashDir, "sessions", cfg.ID)
	return &Session{
		id:         cfg.ID,
		sourceURL:  cfg.SourceURL,
		hashDir:    cfg.HashDir,
		outputDir:  outputDir,
		h:          cfg.HLS,
		duration:   cfg.Duration,
		lastAccess: time.Now(),
		runMgr:     cfg.RunMgr,
		logger: log.WithFields(log.Fields{
			"sessionID": cfg.ID,
		}),
	}
}

// Start acquires a shared run at the given seek time.
func (s *Session) Start(seekTime float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errors.New("session is closed")
	}

	s.seekTime = quantizeSeekTime(seekTime)
	s.restartFails = 0
	return s.acquireRunLocked()
}

// acquireRunLocked acquires a shared TranscodeRun for the current seekTime.
func (s *Session) acquireRunLocked() error {
	run, err := s.runMgr.Acquire(s.hashDir, s.seekTime, s.sourceURL, s.h)
	if err != nil {
		return err
	}
	s.run = run
	s.started = true
	return nil
}

// releaseRunLocked releases the current run if any.
func (s *Session) releaseRunLocked() {
	if s.run != nil {
		s.runMgr.Release(s.run)
		s.run = nil
	}
}

// Seek releases the current run and acquires a new one at the new position.
func (s *Session) Seek(seekTime float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errors.New("session is closed")
	}

	seekTime = quantizeSeekTime(seekTime)
	s.logger.WithField("seekTime", fmt.Sprintf("%.3f", seekTime)).Info("session: seeking")

	oldRun := s.run
	oldSeekTime := s.seekTime
	s.run = nil
	s.seekTime = seekTime
	s.restartFails = 0
	s.lastAccess = time.Now()

	if err := s.acquireRunLocked(); err != nil {
		// Restore old state on failure
		s.seekTime = oldSeekTime
		s.run = oldRun
		return err
	}

	// Release old run only after successful acquire
	if oldRun == nil {
		return nil
	}
	if oldRun.runMode() == runModeAudio && oldRun.IsRunning() {
		// No grace period: FFmpeg holds the sample index of the whole file,
		// ~600 MiB for a 200 h M4B, frozen by pace or not, and a listener
		// looking for a place left one per seek until the pod was out of
		// memory. The grace buys little here: an audio run starts in about
		// half a second (a video encode in 7), and 6% are sought back to.
		// A completed run holds no process and is left to the reaper. In
		// the background, as the stop waits for the process and mu is held.
		go s.runMgr.drop(oldRun, runOutcomeReleasedIdle)
		return nil
	}
	s.runMgr.Release(oldRun)
	return nil
}

// Stop releases the run (FFmpeg may continue for other sessions).
func (s *Session) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseRunLocked()
}

// releaseIfIdle is Stop for a session without a request for longer than after,
// checked together with the release: a request that came since the caller
// looked keeps its run.
func (s *Session) releaseIfIdle(after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil || time.Since(s.lastAccess) <= after {
		return
	}
	s.logger.Info("sessionManager: releasing run due to inactivity")
	s.releaseRunLocked()
}

// Close releases the run and removes the session's master playlist directory.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return
	}
	s.closed = true

	if route := s.h.videoRoute(); route != "" && s.started {
		metricSessionSegmentsServed.WithLabelValues(route).Observe(float64(s.primaryServed))
	}

	s.releaseRunLocked()

	// Remove session directory (master playlist only)
	if err := os.RemoveAll(s.outputDir); err != nil {
		s.logger.WithError(err).Warn("session: failed to remove session dir")
	}

	s.logger.Info("session: closed")
}

// Touch updates the last access timestamp. The waits below call it on every
// poll: a request may wait 5 min for a slow source, and the inactivity release
// after 60 s took the run away from under it, a 504 for a viewer still there.
func (s *Session) Touch() {
	s.mu.Lock()
	s.lastAccess = time.Now()
	s.mu.Unlock()
}

// notePrimaryServed counts a primary-stream segment served to the session
// (session_segments_served, observed when the session is removed).
func (s *Session) notePrimaryServed(filename string) {
	if s.h == nil || len(s.h.primary) == 0 {
		return
	}
	stream, _, ok := segmentStreamPlaylist(filename)
	if !ok || stream != s.h.primary[0].GetPlaylistName() {
		return
	}
	s.mu.Lock()
	s.primaryServed++
	s.mu.Unlock()
}

// noteSegmentServed resets the auto-restart budget: a produced segment is
// proof the current run works, so earlier failed attempts stop counting.
func (s *Session) noteSegmentServed() {
	s.mu.Lock()
	s.restartFails = 0
	s.mu.Unlock()
}

// IsRunning returns true if the shared FFmpeg run is currently running.
func (s *Session) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		return false
	}
	return s.run.IsRunning()
}

// IsClosed returns true if the session has been closed.
func (s *Session) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// RunStart is the movie time this session's media time 0 maps to: the
// run's resolved real start (the keyframe a copy-mode seek landed on), or
// the quantized seek time until a run exists to say better.
func (s *Session) RunStart() float64 {
	s.mu.Lock()
	run := s.run
	seek := s.seekTime
	mgr := s.runMgr
	dir := s.hashDir
	s.mu.Unlock()
	if run != nil {
		return run.RealStart()
	}
	// No run right now (the 60 s inactivity release): the manager still
	// remembers what a run for this key reported. Without this, the seek
	// GET a player does at mount answered the quantized value for an idle
	// session — the very number this offset exists to replace.
	if mgr != nil {
		if v, ok := mgr.ResolvedStart(runKeyFor(dir, s.h, seek)); ok {
			return v
		}
	}
	return seek
}

// SeekTime returns the current quantized seek offset in seconds.
func (s *Session) SeekTime() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seekTime
}

// LastAccess returns the last access timestamp.
func (s *Session) LastAccess() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAccess
}

// restartsSpentLocked reports that the session's run is not to be restarted:
// the budget is used up, or the source is refused, whichever of its runs found
// that out (a seek may come before the run from 0 dies). The second is answered
// as the first, not with the 415 a new session gets: on a playlist web-ui takes
// only the restart limit for final, and would poll a 415 to its deadline.
// Caller holds mu.
func (s *Session) restartsSpentLocked() bool {
	return s.restartFails >= maxConsecutiveRestarts || (s.run != nil && s.runMgr.rememberedFallbacks(s.hashDir, s.h).RefuseBT2020C)
}

// EnsureRunning re-acquires the FFmpeg run if it's not currently running.
// Used by playlist handlers to restart after inactivity-based release.
func (s *Session) EnsureRunning() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errors.New("session is closed")
	}
	if s.run != nil && s.run.IsRunning() {
		return nil
	}
	// "Not running" is not the same as "died". A run that reached the end of
	// the source has every segment on disk already; restarting it rewrites
	// the playlist from zero and the player never gets a stable one to play.
	if s.run != nil && s.run.IsCompleted() {
		return nil
	}
	if s.restartsSpentLocked() {
		return ErrRestartLimit
	}
	// A session that never had a run (legacy GET /index.m3u8 opens one
	// without FFmpeg) is starting, not restarting: no attempt is charged.
	if s.run == nil {
		s.logger.WithField("seekTime", fmt.Sprintf("%.3f", s.seekTime)).
			Info("session: starting run on first playlist request")
		return s.acquireRunLocked()
	}
	s.restartFails++
	metricAutoRestartsTotal.Inc()

	s.logger.WithField("seekTime", fmt.Sprintf("%.3f", s.seekTime)).
		Info("session: auto-restarting run")

	s.releaseRunLocked()
	return s.acquireRunLocked()
}

// RestartForSegment releases the current run and acquires a new one
// at the calculated seek position for the given segment number.
func (s *Session) RestartForSegment(segNum int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errors.New("session is closed")
	}
	if s.run != nil && s.run.IsRunning() {
		return nil
	}
	// A segment missing behind a completed run is genuinely absent (past the
	// end of the source), not evidence that FFmpeg needs restarting.
	if s.run != nil && s.run.IsCompleted() {
		return nil
	}
	if s.restartsSpentLocked() {
		return ErrRestartLimit
	}
	s.restartFails++
	metricAutoRestartsTotal.Inc()

	// Re-acquire at the same seekTime — segments are numbered relative to it.
	// Don't recalculate: the current seekTime is already the correct position
	// that produced these segment numbers.
	s.logger.WithFields(log.Fields{
		"segNum":   segNum,
		"seekTime": fmt.Sprintf("%.3f", s.seekTime),
	}).Info("session: auto-restarting for segment")

	s.releaseRunLocked()

	return s.acquireRunLocked()
}

// runIsCompleted reports whether the current run finished the source cleanly.
func (s *Session) runIsCompleted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run != nil && s.run.IsCompleted()
}

// runOutputDir returns the output directory of the current run, or empty string.
func (s *Session) runOutputDir() string {
	// Under s.mu: Seek and the inactivity release write s.run, and every
	// playlist request reads it here (a pre-existing unsynchronized read,
	// noted in review 2026-09-18).
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return s.run.OutputDir()
	}
	return ""
}

// PlaylistForStream reads and cleans the FFmpeg-generated playlist for a stream.
func (s *Session) PlaylistForStream(name string) ([]byte, error) {
	dir := s.runOutputDir()
	if dir == "" {
		return nil, errors.New("no active run")
	}

	playlistPath := filepath.Join(dir, name)
	ffmpegPath := playlistPath + ".ffmpeg"

	data, err := os.ReadFile(ffmpegPath)
	if err != nil {
		return nil, err
	}

	content := string(data)
	content = strings.Replace(content, "#EXT-X-ALLOW-CACHE:YES\n", "", 1)
	// ENDLIST is stripped while FFmpeg is still producing so the player keeps
	// polling for segments that do not exist yet. Once the run has finished
	// the source, the opposite is true: without ENDLIST the playlist reads as
	// live forever, and a player targeting the live edge of a stream that
	// already ended never starts.
	if !s.runIsCompleted() {
		content = strings.Replace(content, "#EXT-X-ENDLIST\n", "", 1)
	}

	if !strings.Contains(content, "#EXT-X-PLAYLIST-TYPE:") {
		content = strings.Replace(content, "#EXT-X-MEDIA-SEQUENCE:0\n",
			"#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n", 1)
	}

	// Force players to start from the beginning (iOS Safari starts at live edge otherwise)
	if !strings.Contains(content, "#EXT-X-START:") {
		content = strings.Replace(content, "#EXTM3U\n",
			"#EXTM3U\n#EXT-X-START:TIME-OFFSET=0\n", 1)
	}

	// Movie-time offset of segment 0 in this variant. Downstream proxies
	// use this to compute movie_time per segment (offset + Σ EXTINF) without
	// querying session state. The run's real start, not the quantized seek:
	// a copy-mode seek lands on the keyframe before the quantized point,
	// and the difference (up to a GOP) is exactly the drift every consumer
	// of this tag would inherit. Players ignore unknown #EXT-X-* tags per
	// HLS spec (RFC 8216 §3.1).
	if !strings.Contains(content, "#EXT-X-SESSION-OFFSET:") {
		content = strings.Replace(content, "#EXTM3U\n",
			fmt.Sprintf("#EXTM3U\n#EXT-X-SESSION-OFFSET:%.3f\n", s.RunStart()), 1)
	}

	return []byte(content), nil
}

// SegmentPath returns the full path to a segment file in the shared run dir.
func (s *Session) SegmentPath(filename string) string {
	dir := s.runOutputDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, filename)
}

// segmentFile is SegmentPath plus the generation of the run process that
// writes the file, both taken from one run: a seek swaps the run between
// two separate reads, and the validator must name the run whose file is
// served. Empty when the session has no run.
func (s *Session) segmentFile(filename string) (path, generation string) {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run == nil {
		return "", ""
	}
	return filepath.Join(run.OutputDir(), filename), run.Generation()
}

// WaitForPlaylist polls until the playlist file appears (max timeout).
// Returns early if the FFmpeg run is no longer active.
func (s *Session) WaitForPlaylist(ctx context.Context, name string, timeout time.Duration) ([]byte, error) {
	// Counted per outcome and per kind: a variant playlist that never comes
	// is a dead stream, a subtitle one that takes its time is normal (see
	// playlistKindSubtitle) — summed together the signal would drown.
	kind := playlistKindVariant
	if isSubtitlePlaylist(name) {
		kind = playlistKindSubtitle
	}
	started := time.Now()
	data, err := s.waitForPlaylist(ctx, name, timeout)
	outcome := playlistWaitOK
	switch {
	case err == nil:
		metricPlaylistWaitSeconds.WithLabelValues(kind).Observe(time.Since(started).Seconds())
	case errors.Is(err, errPlaylistWaitTimeout):
		outcome = playlistWaitTimeout
	case errors.Is(err, errPlaylistNotRunning):
		outcome = playlistWaitNotRunning
	default:
		outcome = playlistWaitCanceled
	}
	metricPlaylistWaitsTotal.WithLabelValues(outcome, kind).Inc()
	return data, err
}

// Sentinels for the two ways a wait ends without a playlist on our side (the
// third is the caller's context); WaitForPlaylist tells them apart by errors.Is.
var (
	errPlaylistWaitTimeout = errors.New("timeout waiting for playlist")
	errPlaylistNotRunning  = errors.New("ffmpeg is not running and playlist not available")
)

func (s *Session) waitForPlaylist(ctx context.Context, name string, timeout time.Duration) ([]byte, error) {
	deadline := time.After(timeout)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		data, err := s.PlaylistForStream(name)
		if err == nil && len(data) > 0 {
			if isValidSessionPlaylist(data) {
				return data, nil
			}
		}

		// Don't wait forever if FFmpeg is no longer running
		if !s.IsRunning() {
			// One last check — file may have been written right before exit
			data, err := s.PlaylistForStream(name)
			if err == nil && len(data) > 0 && isValidSessionPlaylist(data) {
				return data, nil
			}
			return nil, errPlaylistNotRunning
		}

		select {
		case <-ticker.C:
			s.Touch()
		case <-deadline:
			return nil, errPlaylistWaitTimeout
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// isValidSessionPlaylist checks if the playlist has at least some segment entries.
func isValidSessionPlaylist(data []byte) bool {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	lines := 0
	for scanner.Scan() {
		lines++
		if lines > 5 {
			return true
		}
	}
	return lines >= 4
}

// WaitForSegment polls until a segment file appears on disk with non-zero size.
// Returns early if the FFmpeg run is no longer active, or is retired with its
// files after the session left it.
func (s *Session) WaitForSegment(ctx context.Context, filename string, timeout time.Duration) error {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run == nil {
		return errors.New("no active run")
	}
	filePath := filepath.Join(run.OutputDir(), filename)
	n, numErr := parseSegmentNumber("/" + filename)
	deadline := time.After(timeout)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		// Pacing holds FFmpeg this far ahead of what viewers ask for. Noted on
		// every poll: a process started meanwhile has no demand, and would be
		// frozen before it gets to this segment.
		if numErr == nil {
			run.noteDemand(n)
			run.noteMediaDemand(filename)
		}
		if info, err := os.Stat(filePath); err == nil && info.Size() > 0 {
			s.noteSegmentServed()
			return nil
		}

		// Don't wait forever if FFmpeg exited
		if !s.IsRunning() {
			if info, err := os.Stat(filePath); err == nil && info.Size() > 0 {
				s.noteSegmentServed()
				return nil
			}
			return errors.Errorf("ffmpeg exited, segment %s not available", filename)
		}

		select {
		case <-ticker.C:
			s.Touch()
		case <-run.runCtx.Done():
			// IsRunning above is about the session's run, and a seek made that
			// another one: this wait would poll a deleted directory to its
			// deadline, holding the session from the inactivity release.
			return errors.Errorf("run is gone, segment %s not available", filename)
		case <-deadline:
			return errors.Errorf("timeout waiting for segment %s", filename)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
