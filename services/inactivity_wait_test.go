package services

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// idleFor moves the session's last request into the past.
func idleFor(s *Session, d time.Duration) {
	s.mu.Lock()
	s.lastAccess = time.Now().Add(-d)
	s.mu.Unlock()
}

// A request may wait for its file longer than the inactivity release allows a
// session without requests. Released under it, the run went on elsewhere and
// the viewer got a 504.
func TestInactivityReleaseSparesARequestThatWaits(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-TARGETDURATION:5\n#EXTINF:4.0,\nv0-0.ts\n"
	for _, tc := range []struct {
		name string
		wait func(context.Context, *Session) error
		file string
	}{
		{"playlist", func(ctx context.Context, s *Session) error {
			_, err := s.WaitForPlaylist(ctx, "v0.m3u8", 20*time.Second)
			return err
		}, "v0.m3u8.ffmpeg"},
		{"segment", func(ctx context.Context, s *Session) error {
			return s.WaitForSegment(ctx, "v0-0.ts", 20*time.Second)
		}, "v0-0.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rm := NewRunManager()
			defer rm.CloseAll()
			m := NewSessionManager(rm)
			defer m.CloseAll()
			s := m.Create(SessionConfig{ID: "wait-" + tc.name, HashDir: dir, RunMgr: rm})
			s.run = newLiveRun(dir)
			runDir := s.run.OutputDir()
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() { done <- tc.wait(context.Background(), s) }()
			time.Sleep(50 * time.Millisecond)
			idleFor(s, 2*sessionInactivityRelease)
			// Two polls of the slower wait.
			time.Sleep(1100 * time.Millisecond)
			m.checkInactivity()
			if !s.IsRunning() {
				t.Fatal("the run was released under a request that waits for it")
			}
			if err := os.WriteFile(filepath.Join(runDir, tc.file), []byte(playlist), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("the wait ended with %v", err)
			}

			// Nobody waits any more: idle as before.
			idleFor(s, 2*sessionInactivityRelease)
			m.checkInactivity()
			if s.IsRunning() {
				t.Fatal("an idle session kept its run")
			}
		})
	}
}

// A viewer who left does not hold the run: the wait ends with their request.
func TestInactivityReleaseAfterTheViewerLeft(t *testing.T) {
	dir := t.TempDir()
	rm := NewRunManager()
	defer rm.CloseAll()
	s := NewSession(SessionConfig{ID: "gone", HashDir: dir, RunMgr: rm})
	s.run = newLiveRun(dir)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := s.WaitForPlaylist(ctx, "v0.m3u8", time.Minute); done <- err }()
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected a context error")
	}
	idleFor(s, 2*sessionInactivityRelease)
	time.Sleep(600 * time.Millisecond)
	s.releaseIfIdle(sessionInactivityRelease)
	if s.IsRunning() {
		t.Fatal("the run is held for a viewer who left")
	}
}

// The reaper looks at the session first and releases it later. A request in
// between keeps the run.
func TestReleaseIfIdleRechecks(t *testing.T) {
	dir := t.TempDir()
	rm := NewRunManager()
	defer rm.CloseAll()
	s := NewSession(SessionConfig{ID: "recheck", HashDir: dir, RunMgr: rm})
	s.run = newLiveRun(dir)
	idleFor(s, 2*sessionInactivityRelease)
	s.Touch()
	s.releaseIfIdle(sessionInactivityRelease)
	if !s.IsRunning() {
		t.Fatal("the run was released after a new request")
	}
}

// The passthrough master waits for the output's init the same way.
func TestInactivityReleaseSparesThePassthroughMaster(t *testing.T) {
	h := passthroughSource(t, 0)
	dir := t.TempDir()
	rm := NewRunManager()
	defer rm.CloseAll()
	s := NewSession(SessionConfig{ID: "master", HashDir: dir, HLS: h, RunMgr: rm})
	s.run = newLiveRun(dir)
	s.run.h = h
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.writePassthroughMaster(ctx, 20*time.Second) }()
	time.Sleep(50 * time.Millisecond)
	idleFor(s, 2*sessionInactivityRelease)
	time.Sleep(3 * passthroughMasterPoll)
	s.releaseIfIdle(sessionInactivityRelease)
	if !s.IsRunning() {
		t.Fatal("the run was released under a request that waits for its init")
	}
	cancel()
	<-done
}
