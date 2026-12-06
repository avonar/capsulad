package settings

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTimers is a controlled clock for the write-behind timer: nothing fires
// until the test says so.
type fakeTimers struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeTimers
	delay   time.Duration
	f       func()
	stopped bool
	fired   bool
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

func (c *fakeTimers) after(d time.Duration, f func()) timerStopper {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, delay: d, f: f}
	c.timers = append(c.timers, t)
	return t
}

// live returns the timers that are armed and not yet fired.
func (c *fakeTimers) live() []*fakeTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			out = append(out, t)
		}
	}
	return out
}

// fire runs every live timer callback synchronously and reports how many ran.
func (c *fakeTimers) fire() int {
	live := c.live()
	for _, t := range live {
		c.mu.Lock()
		t.fired = true
		c.mu.Unlock()
		t.f()
	}
	return len(live)
}

type wbHarness struct {
	store  *UserStore
	clock  *fakeTimers
	path   string
	writes atomic.Int32
	// fail, when set, makes the next writes fail.
	fail atomic.Int32
}

func newWriteBehindStore(t *testing.T) *wbHarness {
	t.Helper()
	h := &wbHarness{clock: &fakeTimers{}, path: filepath.Join(t.TempDir(), "settings.json")}
	store, err := OpenUser(h.path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	store.afterFunc = h.clock.after
	store.write = func(path string, data []byte) error {
		h.writes.Add(1)
		if h.fail.Load() > 0 {
			h.fail.Add(-1)
			return errors.New("injected write failure")
		}
		return writeAtomic(path, data)
	}
	h.store = store
	return h
}

func readDoc(t *testing.T, path string) (uint64, UserSettings) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Revision uint64       `json:"revision"`
		Values   UserSettings `json:"values"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Revision, doc.Values
}

// A key ramp is live at every step, reaches the file once per coalescing
// window, and the file ends on the last accepted level and revision.
func TestVolumeRampIsLiveAtOnceAndWrittenBehind(t *testing.T) {
	h := newWriteBehindStore(t)
	start := h.store.View().Revision
	const steps = 40
	for i := 1; i <= steps; i++ {
		v := float64(i) / 100
		snap, err := h.store.SetMasterVolume(v, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.store.View(); got.Values.MasterVolume != v || got.Revision != start+uint64(i) || snap.Revision != got.Revision {
			t.Fatalf("step %d: accepted %v rev %d (returned rev %d), want %v rev %d", i, got.Values.MasterVolume, got.Revision, snap.Revision, v, start+uint64(i))
		}
		// Simulate the coalescing window elapsing in the middle of the ramp.
		if i == steps/2 {
			if n := h.clock.fire(); n != 1 {
				t.Fatalf("mid-ramp: %d timers fired, want 1", n)
			}
		}
	}
	if got := h.writes.Load(); got != 1 {
		t.Fatalf("%d writes during the ramp, want 1 (one per window)", got)
	}
	if live := h.clock.live(); len(live) != 1 || live[0].delay != VolumeFlushDelay {
		t.Fatalf("armed timers after the ramp = %d, want one final write-behind", len(live))
	}
	h.clock.fire()
	if got := h.writes.Load(); got != 2 {
		t.Fatalf("%d writes after the final window, want 2", got)
	}
	rev, values := readDoc(t, h.path)
	if values.MasterVolume != float64(steps)/100 || rev != h.store.View().Revision {
		t.Fatalf("file holds %v rev %d, want %v rev %d", values.MasterVolume, rev, float64(steps)/100, h.store.View().Revision)
	}
	if h.clock.fire() != 0 || h.writes.Load() != 2 {
		t.Fatal("a converged store kept writing")
	}
}

// An unchanged level is still an accepted commit (revision and volume
// revision advance, as the assistant's idempotent mute relies on), but it
// never touches flash; nor does a change that returns to the level on disk
// before its window ends.
func TestUnchangedVolumeWritesNothing(t *testing.T) {
	h := newWriteBehindStore(t)
	cur := h.store.View().Values.MasterVolume
	before := h.store.View().Revision
	var lastVolumeRev uint64
	for i := 0; i < 200; i++ {
		_, vrev, err := h.store.TransformMasterVolume(func(v UserSettings, _ uint64) (float64, error) { return v.MasterVolume, nil })
		if err != nil {
			t.Fatal(err)
		}
		if vrev != lastVolumeRev+1 {
			t.Fatalf("volume revision %d after %d, want +1", vrev, lastVolumeRev)
		}
		lastVolumeRev = vrev
	}
	if got := h.store.View().Revision; got != before+200 {
		t.Fatalf("revision %d, want %d", got, before+200)
	}
	if len(h.clock.live()) != 0 || h.writes.Load() != 0 {
		t.Fatalf("unchanged level armed %d timers and wrote %d times", len(h.clock.live()), h.writes.Load())
	}
	if _, err := h.store.SetMasterVolume(cur+0.1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SetMasterVolume(cur, nil); err != nil {
		t.Fatal(err)
	}
	h.clock.fire()
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	if got := h.writes.Load(); got != 0 {
		t.Fatalf("a level back at the stored value wrote %d times", got)
	}
}

func TestCloseFlushesPendingVolumeAndLaterCommitsAreSynchronous(t *testing.T) {
	h := newWriteBehindStore(t)
	if _, err := h.store.SetMasterVolume(0.33, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, values := readDoc(t, h.path); values.MasterVolume != 0.33 || h.writes.Load() != 1 {
		t.Fatalf("Close wrote %d times, file volume %v; want 1 write of 0.33", h.writes.Load(), values.MasterVolume)
	}
	// The stopped timer's callback, if it still ran, must not write.
	for _, tm := range h.clock.timers {
		tm.f()
	}
	if h.writes.Load() != 1 {
		t.Fatal("a stopped timer wrote after Close")
	}
	if _, err := h.store.SetMasterVolume(0.44, nil); err != nil {
		t.Fatal(err)
	}
	if _, values := readDoc(t, h.path); values.MasterVolume != 0.44 || len(h.clock.live()) != 0 {
		t.Fatalf("post-Close commit not written before returning: file %v, %d timers", values.MasterVolume, len(h.clock.live()))
	}
}

// A failed deferred write keeps the level applied and pending, is logged once
// and retried, and the file converges once writing succeeds.
func TestDeferredWriteFailureIsRetriedAndConverges(t *testing.T) {
	h := newWriteBehindStore(t)
	h.fail.Store(2)
	if _, err := h.store.SetMasterVolume(0.25, nil); err != nil {
		t.Fatal(err)
	}
	h.clock.fire() // first attempt fails
	live := h.clock.live()
	if len(live) != 1 || live[0].delay != volumeRetryDelay {
		t.Fatalf("after a failed write: %d timers, want one retry at %v", len(live), volumeRetryDelay)
	}
	if got := h.store.View().Values.MasterVolume; got != 0.25 {
		t.Fatalf("failed write changed the accepted level to %v", got)
	}
	h.clock.fire() // second attempt fails
	h.clock.fire() // third succeeds
	if got := h.writes.Load(); got != 3 {
		t.Fatalf("%d write attempts, want 3", got)
	}
	if _, values := readDoc(t, h.path); values.MasterVolume != 0.25 {
		t.Fatalf("file volume %v, want 0.25", values.MasterVolume)
	}
	if len(h.clock.live()) != 0 {
		t.Fatal("a converged store kept a retry armed")
	}

	// A failure at Close is returned, not swallowed.
	if _, err := h.store.SetMasterVolume(0.5, nil); err != nil {
		t.Fatal(err)
	}
	h.fail.Store(1)
	if err := h.store.Close(); err == nil {
		t.Fatal("Close hid a failed final write")
	}
}

// A synchronous commit writes the whole accepted state, including a pending
// volume, and the superseded write-behind timer cannot write afterwards.
func TestSynchronousCommitCarriesPendingVolumeAndSupersedesTimer(t *testing.T) {
	h := newWriteBehindStore(t)
	if _, err := h.store.SetMasterVolume(0.71, nil); err != nil {
		t.Fatal(err)
	}
	old := h.clock.live()
	if len(old) != 1 {
		t.Fatalf("%d timers armed, want 1", len(old))
	}
	snap := h.store.Get()
	snap.Values.Hostname = "kitchen"
	next, err := h.store.Update(snap.Revision, snap.Values, []string{"hostname"})
	if err != nil {
		t.Fatal(err)
	}
	rev, values := readDoc(t, h.path)
	if rev != next.Revision || values.Hostname != "kitchen" || values.MasterVolume != 0.71 {
		t.Fatalf("file rev %d %+v, want rev %d kitchen 0.71", rev, values, next.Revision)
	}
	if h.writes.Load() != 1 {
		t.Fatalf("%d writes, want 1", h.writes.Load())
	}
	// Simulate the old callback losing the race with Stop: its generation is
	// stale, so it must not write even though a new change is now pending.
	if _, err := h.store.SetMasterVolume(0.72, nil); err != nil {
		t.Fatal(err)
	}
	old[0].f()
	if h.writes.Load() != 1 {
		t.Fatal("a superseded timer callback wrote")
	}
	h.clock.fire()
	if _, values := readDoc(t, h.path); values.MasterVolume != 0.72 || h.writes.Load() != 2 {
		t.Fatalf("current timer: file %v after %d writes, want 0.72 after 2", values.MasterVolume, h.writes.Load())
	}
}

// What a crash can lose: the master volume accepted since the last write, and
// nothing else.
func TestCrashLosesOnlyPendingVolume(t *testing.T) {
	h := newWriteBehindStore(t)
	snap := h.store.Get()
	snap.Values.Hostname = "office"
	if _, err := h.store.Update(snap.Revision, snap.Values, []string{"hostname"}); err != nil {
		t.Fatal(err)
	}
	before := h.store.View().Values.MasterVolume
	if _, err := h.store.SetMasterVolume(0.12, nil); err != nil {
		t.Fatal(err)
	}
	// No Close: the reopened store is what a power cut leaves.
	reopened, err := OpenUser(h.path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.View().Values
	if got.Hostname != "office" || got.MasterVolume != before {
		t.Fatalf("after a crash: hostname %q volume %v, want office %v", got.Hostname, got.MasterVolume, before)
	}
}

// Update takes the write-behind path only when master_volume is its sole
// effect; CAS and revisions are unchanged.
func TestUpdateWriteBehindScopeAndCAS(t *testing.T) {
	h := newWriteBehindStore(t)
	snap := h.store.Get()
	patch := snap.Values
	patch.MasterVolume = 0.2
	next, err := h.store.Update(snap.Revision, patch, nil) // whole-object replace
	if err != nil {
		t.Fatal(err)
	}
	if next.Revision != snap.Revision+1 || h.writes.Load() != 0 {
		t.Fatalf("volume-only replace: rev %d writes %d, want rev %d and no write yet", next.Revision, h.writes.Load(), snap.Revision+1)
	}
	if _, err := h.store.Update(snap.Revision, patch, []string{"master_volume"}); err == nil {
		t.Fatal("stale CAS accepted on the write-behind path")
	}
	patch.MasterVolume = 0.3
	patch.WakewordEnabled = !patch.WakewordEnabled
	if _, err := h.store.Update(next.Revision, patch, []string{"master_volume", "wakeword_enabled"}); err != nil {
		t.Fatal(err)
	}
	if h.writes.Load() != 1 {
		t.Fatalf("a mixed patch wrote %d times, want 1 synchronous write", h.writes.Load())
	}
	if _, values := readDoc(t, h.path); values.MasterVolume != 0.3 || values.WakewordEnabled != patch.WakewordEnabled {
		t.Fatalf("file %+v", values)
	}
	// A rejected candidate changes nothing on either path.
	before := h.store.View()
	patch.MasterVolume = 2
	if _, err := h.store.Update(0, patch, []string{"master_volume"}); err == nil {
		t.Fatal("out-of-range volume accepted")
	}
	denied := errors.New("denied")
	if _, err := h.store.SetMasterVolume(0.9, func() error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("check error = %v", err)
	}
	if h.store.View() != before || len(h.clock.live()) != 0 {
		t.Fatal("a refused commit changed the accepted snapshot or armed a write")
	}
}

// Readers and volume steps never wait for a file write in progress, whether
// it is a deferred flush or a synchronous commit. The injected write blocks
// on a barrier; if a reader waited for it, the test would deadlock.
func TestReadersDoNotWaitForFileWrites(t *testing.T) {
	h := newWriteBehindStore(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	h.store.write = func(path string, data []byte) error {
		entered <- struct{}{}
		<-release
		return writeAtomic(path, data)
	}

	// A deferred flush is inside its write.
	if _, err := h.store.SetMasterVolume(0.4, nil); err != nil {
		t.Fatal(err)
	}
	flushed := make(chan error, 1)
	go func() { flushed <- h.store.Flush() }()
	<-entered
	_ = h.store.Get()
	if _, err := h.store.SetMasterVolume(0.41, nil); err != nil {
		t.Fatal(err)
	}
	if got := h.store.View().Values.MasterVolume; got != 0.41 {
		t.Fatalf("volume step during a flush: accepted %v, want 0.41", got)
	}
	release <- struct{}{}
	if err := <-flushed; err != nil {
		t.Fatal(err)
	}

	// A synchronous commit is inside its write: readers see the previous
	// accepted state without waiting.
	snap := h.store.Get()
	snap.Values.Hostname = "hall"
	updated := make(chan error, 1)
	go func() {
		_, err := h.store.Update(snap.Revision, snap.Values, []string{"hostname"})
		updated <- err
	}()
	<-entered
	if got := h.store.Get(); got.Revision != snap.Revision || got.Values.Hostname == "hall" {
		t.Fatalf("reader saw an unwritten synchronous commit: %+v", got)
	}
	_ = h.store.View()
	release <- struct{}{}
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	if got := h.store.View().Values.Hostname; got != "hall" {
		t.Fatalf("hostname %q after the synchronous commit", got)
	}
}

func TestViewDoesNotAllocate(t *testing.T) {
	h := newWriteBehindStore(t)
	var sink float64
	allocs := testing.AllocsPerRun(1000, func() {
		v := h.store.View()
		sink += v.Values.DisplayBrightness["light.ring.main"] + v.Values.MasterVolume
	})
	if allocs != 0 {
		t.Fatalf("View allocated %v times per call", allocs)
	}
	_ = sink
}

// A published snapshot is immutable: mutating a Get copy or a watcher's copy
// never reaches View, and a later commit does not change an earlier View.
func TestPublishedSnapshotIsImmutable(t *testing.T) {
	h := newWriteBehindStore(t)
	first := h.store.View()
	got := h.store.Get()
	got.Values.DisplayBrightness["light.ring.main"] = 0.01
	_, ch, cancel := h.store.Watch()
	defer cancel()
	<-ch
	if _, err := h.store.SetMasterVolume(0.9, nil); err != nil {
		t.Fatal(err)
	}
	(<-ch).Values.DisplayBrightness["light.ring.main"] = 0.02
	if first.Values.MasterVolume == 0.9 || first.Values.DisplayBrightness["light.ring.main"] != 0.8 {
		t.Fatalf("published snapshot changed: %+v", first.Values)
	}
	if v := h.store.View().Values.DisplayBrightness["light.ring.main"]; v != 0.8 {
		t.Fatalf("a caller copy reached the accepted state: %v", v)
	}
}

// A watcher that falls behind converges on the newest accepted state.
func TestUserWatchConvergesOnNewest(t *testing.T) {
	h := newWriteBehindStore(t)
	_, ch, cancel := h.store.Watch()
	defer cancel()
	for i := 1; i <= 30; i++ {
		if _, err := h.store.SetMasterVolume(float64(i)/100, nil); err != nil {
			t.Fatal(err)
		}
	}
	var last UserSnapshot
	for drained := false; !drained; {
		select {
		case snap := <-ch:
			last = snap
		default:
			drained = true
		}
	}
	if want := h.store.View(); last.Revision != want.Revision || last.Values.MasterVolume != 0.30 {
		t.Fatalf("watcher ended on rev %d volume %v, want rev %d volume 0.30", last.Revision, last.Values.MasterVolume, want.Revision)
	}
}
