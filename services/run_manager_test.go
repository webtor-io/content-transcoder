package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRunKey(t *testing.T) {
	got := runKey("/data/abc123", 100.5)
	want := "/data/abc123:seek:100.500"
	if got != want {
		t.Errorf("runKey: got %q, want %q", got, want)
	}
}

// Two runs of one key -- the old and the new pod of a rollout on one node,
// or a reaped run still being cleaned up and its successor -- write to one
// hashDir. Cleaning one up must leave the other's files where they are.
func TestRunCleanupLeavesSameKeyRunFiles(t *testing.T) {
	hashDir := t.TempDir()
	key := runKey(hashDir, 0)
	old := newTranscodeRun(key, hashDir, 0, "", nil)
	cur := newTranscodeRun(key, hashDir, 0, "", nil)
	if err := os.MkdirAll(cur.OutputDir(), 0755); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(cur.OutputDir(), "v0-720-0.ts")
	if err := os.WriteFile(seg, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	old.Cleanup()
	if _, err := os.Stat(seg); err != nil {
		t.Fatalf("the other run's segment is gone after a cleanup (dirs %s, %s): %v", old.OutputDir(), cur.OutputDir(), err)
	}
}

// A start the route refuses (415, the 503 of a failed source check) made
// the run's directory before it refused, and every run has a directory of
// its own: each refused request left one behind.
func TestRunManagerRefusedStartLeavesNoRunDir(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	hashDir := t.TempDir()
	h := hevcHLS(t, 3840, 2160, false, nil)
	for i := 0; i < 3; i++ {
		if _, err := m.Acquire(hashDir, 0, "http://src/movie.mkv", h); !errors.Is(err, ErrResolutionNotSupported) {
			t.Fatalf("acquire %d: %v, want %v", i, err, ErrResolutionNotSupported)
		}
	}
	entries, err := os.ReadDir(filepath.Join(hashDir, "runs"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%d run directories left by refused starts, want 0", len(entries))
	}
	if len(m.runs) != 0 {
		t.Errorf("%d runs left in the manager, want 0", len(m.runs))
	}
}

// A session of the key that took the new run while its start was failing
// owns it from then on: the failed start must not clean up a run that
// session may have started.
func TestRunManagerFailedStartLeavesTakenRun(t *testing.T) {
	m := NewRunManager()
	defer m.CloseAll()
	hashDir := t.TempDir()
	key := runKey(hashDir, 0)
	m.mu.Lock()
	run := m.newRunLocked(key, hashDir, 0, "", nil)
	run.AddRef() // the session whose start failed
	run.AddRef() // the session that took the run meanwhile
	m.runs[key] = &managedRun{run: run}
	m.mu.Unlock()
	if err := os.MkdirAll(run.OutputDir(), 0755); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(run.OutputDir(), "v0-720-0.ts")
	if err := os.WriteFile(seg, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	m.drop(run, runOutcomeKilled)
	if _, err := os.Stat(seg); err != nil {
		t.Errorf("the taken run's segment is gone: %v", err)
	}
	if mr := m.runs[key]; mr == nil || mr.run != run {
		t.Error("the taken run left the manager")
	}
	if n := run.RefCount(); n != 1 {
		t.Errorf("refCount %d, want 1", n)
	}
}

// startedSession is a session playing h from 0 under the fake FFmpeg.
func startedSession(t *testing.T, m *RunManager, hashDir string, h *HLS) *Session {
	t.Helper()
	s := NewSession(SessionConfig{ID: newRunGeneration(), HashDir: hashDir, SourceURL: "http://src/file", HLS: h, RunMgr: m})
	if err := s.Start(0); err != nil {
		t.Fatal(err)
	}
	return s
}

// inManager reports whether the manager still has run, and if so whether its
// grace period has started.
func inManager(m *RunManager, run *TranscodeRun) (idle, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mr, ok := m.runs[run.key]
	if !ok || mr.run != run {
		return false, false
	}
	return !mr.idleSince.IsZero(), true
}

// alive is a run nobody retired: in the manager, with its process and files.
func alive(m *RunManager, run *TranscodeRun) bool {
	_, ok := inManager(m, run)
	return ok && run.IsRunning() && fileExists(run.OutputDir())
}

// Every abandoned FFmpeg of a very long audiobook holds hundreds of MiB, and
// a listener looking for a place left one per seek for the grace period.
func TestSeekRetiresAbandonedAudioRun(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	s := startedSession(t, m, t.TempDir(), testHLS(testStream(0, "audio", "aac")))
	old := s.run
	pid := old.cmd.Process.Pid
	released := counter(t, metricRunsTotal.WithLabelValues(runOutcomeReleasedIdle))
	if err := s.Seek(60); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the old directory is removed", func() bool { return !fileExists(old.OutputDir()) })
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Errorf("the old process %d: %v, want it gone", pid, err)
	}
	if _, ok := inManager(m, old); ok {
		t.Error("the old run is still in the manager")
	}
	if got := counter(t, metricRunsTotal.WithLabelValues(runOutcomeReleasedIdle)) - released; got != 1 {
		t.Errorf("runs_total{released_idle} delta = %v, want 1", got)
	}

	// A seek inside the quantum lands on the run it leaves.
	cur := s.run
	if err := s.Seek(75); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the seek's reference is dropped", func() bool { return cur.RefCount() == 1 })
	never(t, "a seek inside the quantum retires the session's own run", func() bool { return s.run != cur || !alive(m, cur) })
}

func TestSeekKeepsAudioRunOfAnotherSession(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	dir := t.TempDir()
	h := testHLS(testStream(0, "audio", "aac"))
	a, b := startedSession(t, m, dir, h), startedSession(t, m, dir, h)
	run := a.run
	if b.run != run {
		t.Fatal("the sessions do not share a run")
	}
	if err := a.Seek(60); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the leaving session's reference is dropped", func() bool { return run.RefCount() == 1 })
	never(t, "a seek away retires the run another session is on", func() bool { return !alive(m, run) })
}

// What the grace period still covers: a video run, slow to start again, and
// a completed one, whose process and memory are gone and whose segments are
// all on disk.
func TestSeekKeepsGracePeriod(t *testing.T) {
	for _, c := range []struct {
		name      string
		h         *HLS
		completed bool
	}{
		{"video", testHLS(testStream(0, "video", "mpeg4"), testStream(1, "audio", "aac")), false},
		{"completed audio", testHLS(testStream(0, "audio", "aac")), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeFFmpeg(t)
			if c.completed {
				bin := t.TempDir()
				if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", bin)
			}
			m := NewRunManager()
			defer m.CloseAll()
			s := startedSession(t, m, t.TempDir(), c.h)
			old := s.run
			if c.completed {
				eventually(t, "the run is completed", func() bool { return !old.IsRunning() && old.IsCompleted() })
			}
			if err := s.Seek(60); err != nil {
				t.Fatal(err)
			}
			if idle, ok := inManager(m, old); !ok || !idle {
				t.Errorf("the old run in the manager %v, idle %v; want both", ok, idle)
			}
			never(t, "the old run is retired", func() bool {
				return old.IsRunning() == c.completed || !fileExists(old.OutputDir())
			})
		})
	}
}

// Two sessions leaving a run at once both find it without references: the
// first retires it, and by the time of the second the key may have a new run.
func TestDropLeavesNewerRunOfKey(t *testing.T) {
	m := NewRunManager()
	defer m.CloseAll()
	dir := t.TempDir()
	key := runKey(dir, 0)
	old, cur := newTranscodeRun(key, dir, 0, "", nil), newTranscodeRun(key, dir, 0, "", nil)
	old.AddRef()
	cur.AddRef()
	m.runs[key] = &managedRun{run: cur}
	m.drop(old, runOutcomeKilled)
	if _, ok := inManager(m, cur); !ok {
		t.Error("the second drop of an old run took the new run of its key out of the manager")
	}
}

// A session coming back to the key takes the run (Acquire) after the leaving
// one gave its reference back and before drop counts them: the run stays.
func TestDropLeavesRunTakenBack(t *testing.T) {
	m := NewRunManager()
	dir := t.TempDir()
	run := newTranscodeRun(runKey(dir, 0), dir, 0, "", nil)
	run.AddRef()
	m.runs[run.key] = &managedRun{run: run}
	m.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.drop(run, runOutcomeKilled)
	}()
	eventually(t, "the leaving session's reference is dropped", func() bool { return run.RefCount() == 0 })
	run.AddRef() // as Acquire does, under m.mu
	m.mu.Unlock()
	defer m.CloseAll()
	<-done
	if _, ok := inManager(m, run); !ok || run.runCtx.Err() != nil {
		t.Error("a run taken back is retired under the session that took it")
	}
}

// Seek holds the session's lock, and with it every request of the session: it
// must not wait for the old process to end, which can take 2 s.
func TestSeekDoesNotWaitForTheStop(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	dir := t.TempDir()
	h := testHLS(testStream(0, "audio", "aac"))
	old := newLiveRun(dir) // its process ends when the test says so
	old.h, old.cancel = h, func() {}
	m.runs[old.key] = &managedRun{run: old}
	s := NewSession(SessionConfig{ID: "slow-stop", HashDir: dir, SourceURL: "http://src/file", HLS: h, RunMgr: m})
	s.run = old
	done := make(chan error, 1)
	go func() { done <- s.Seek(60) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("the seek waits for the old process to end")
	}
	close(old.done)
	eventually(t, "the old run is retired", func() bool { return old.runCtx.Err() != nil })
}

func TestRefusedSeekKeepsAudioRun(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	s := startedSession(t, m, t.TempDir(), testHLS(testStream(0, "audio", "aac")))
	old := s.run
	t.Setenv("PATH", t.TempDir()) // no ffmpeg: the new run cannot start
	if err := s.Seek(60); err == nil {
		t.Fatal("the seek went through without ffmpeg")
	}
	never(t, "a refused seek costs the session its old run", func() bool {
		return s.run != old || s.SeekTime() != 0 || old.RefCount() != 1 || !alive(m, old)
	})
}

// Sessions seeking there and back between the same two places take runs that
// others are dropping at that moment. Each must end on a live run of its own
// place, and nothing else may be left.
func TestConcurrentAudioSeeksLeaveHeldRunsOnly(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	dir := t.TempDir()
	h := testHLS(testStream(0, "audio", "aac"))
	sessions := make([]*Session, 4)
	for i := range sessions {
		sessions[i] = startedSession(t, m, dir, h)
	}
	var wg sync.WaitGroup
	for i, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 10; n++ {
				if err := s.Seek(float64((i + n) % 2 * 60)); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	eventually(t, "two runs, each alive and held by its two sessions", func() bool {
		for _, s := range sessions {
			if !alive(m, s.run) || s.run.RefCount() != 2 {
				return false
			}
		}
		entries, err := os.ReadDir(filepath.Join(dir, "runs"))
		return err == nil && len(entries) == 2
	})
}

// A segment request waiting on the run a seek retires: its file will never
// come, and the session's new run is alive, so nothing else ended the wait
// before its 5 min -- each poll of which counts as activity of the session.
func TestSeekEndsSegmentWaitOnRetiredRun(t *testing.T) {
	fakeFFmpeg(t)
	m := NewRunManager()
	defer m.CloseAll()
	s := startedSession(t, m, t.TempDir(), testHLS(testStream(0, "audio", "aac")))
	old := s.run
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.WaitForSegment(ctx, "a0-5.ts", time.Minute) }()
	eventually(t, "the request waits on the old run", func() bool {
		old.mu.Lock()
		defer old.mu.Unlock()
		return old.demand == 5
	})
	if err := s.Seek(60); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("the wait ended without an error and without a segment")
		}
	case <-time.After(3 * time.Second):
		t.Error("still waiting for a segment of the retired run")
	}
}

func TestRunManagerAcquireRelease(t *testing.T) {
	rm := NewRunManager()
	defer rm.CloseAll()

	dir := t.TempDir()
	// Acquire creates a new run (will fail to start FFmpeg but that's ok for ref counting)
	run := newTranscodeRun(runKey(dir, 0), dir, 0, "http://example.com/v.mkv", nil)
	run.AddRef()

	if run.RefCount() != 1 {
		t.Errorf("refCount: got %d, want 1", run.RefCount())
	}

	run.AddRef()
	if run.RefCount() != 2 {
		t.Errorf("refCount: got %d, want 2", run.RefCount())
	}

	n := run.Release()
	if n != 1 {
		t.Errorf("Release: got %d, want 1", n)
	}

	n = run.Release()
	if n != 0 {
		t.Errorf("Release: got %d, want 0", n)
	}
}

func TestRunManagerCloseAll(t *testing.T) {
	rm := NewRunManager()

	// Just verify CloseAll doesn't panic
	rm.CloseAll()

	// Double close is safe
	rm.CloseAll()
}

func TestRunManagerConcurrentOperations(t *testing.T) {
	rm := NewRunManager()
	defer rm.CloseAll()

	dir := t.TempDir()
	const n = 20
	var wg sync.WaitGroup
	runs := make([]*TranscodeRun, n)

	// Create runs concurrently
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runs[idx] = newTranscodeRun(runKey(dir, float64(idx)), dir, float64(idx), "", nil)
			runs[idx].AddRef()
		}(i)
	}
	wg.Wait()

	// Release all concurrently
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runs[idx].Release()
		}(i)
	}
	wg.Wait()
}

func TestInjectSeekParamsInRun(t *testing.T) {
	params := []string{"-fix_sub_duration", "-i", "http://example.com/v.mkv", "-c:v", "copy"}
	got := injectSeekParams(params, 50.0, true)

	want := []string{"-fix_sub_duration", "-ss", "50.000", "-noaccurate_seek", "-i", "http://example.com/v.mkv", "-c:v", "copy"}
	if len(got) != len(want) {
		t.Fatalf("len mismatch: got %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("param[%d]: got %q, want %q", i, got[i], want[i])
		}
	}
}
