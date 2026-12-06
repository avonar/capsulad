package logbus

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"capsulad/internal/ids"
)

func TestSnapshotOrderSurvivesWrapAround(t *testing.T) {
	b, err := Open(Options{Clock: ids.NewClock(), MaxEntries: 7})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// 7 entries wrap the ring about five times; check after every record so
	// each head position is covered, including the exact-full boundary.
	for i := range 37 {
		app := ""
		if i%3 == 1 {
			app = "org.a"
		} else if i%3 == 2 {
			app = "org.b"
		}
		b.Infof("test", app, "MARK %04d", i)

		first := max(0, i-6)
		var want, wantA []int
		for n := first; n <= i; n++ {
			want = append(want, n)
			if n%3 != 2 {
				wantA = append(wantA, n)
			}
		}
		if got := snapshotMarkers(b.Snapshot("")); got != fmt.Sprint(want) {
			t.Fatalf("after %d: snapshot = %s, want %s", i, got, fmt.Sprint(want))
		}
		// The app filter keeps that app's and the framework's records only.
		if got := snapshotMarkers(b.Snapshot("org.a")); got != fmt.Sprint(wantA) {
			t.Fatalf("after %d: org.a snapshot = %s, want %s", i, got, fmt.Sprint(wantA))
		}
	}
	if len(b.ring) != 7 || cap(b.ring) > 16 {
		t.Fatalf("ring len=%d cap=%d, want a bounded ring of 7", len(b.ring), cap(b.ring))
	}
	// Evicted records are overwritten in place, so their strings are not
	// retained by the backing array.
	for _, e := range b.ring {
		if n := markers(e.Message); len(n) != 1 || n[0] < 30 {
			t.Fatalf("ring still holds evicted record %q", e.Message)
		}
	}
}

func snapshotMarkers(entries []Entry) string {
	var out []int
	for _, e := range entries {
		out = append(out, markers(e.Message)...)
	}
	return fmt.Sprint(out)
}

func TestSubscriberOrderAcrossWrap(t *testing.T) {
	b, err := Open(Options{Clock: ids.NewClock(), MaxEntries: 4})
	if err != nil {
		t.Fatal(err)
	}
	sub := b.Subscribe("", 64)
	for i := range 20 {
		b.Infof("test", "", "MARK %04d", i)
	}
	b.Close()
	var got []int
	for e := range sub.C {
		got = append(got, markers(e.Message)...)
	}
	for i, n := range got {
		if n != i {
			t.Fatalf("subscriber order = %v", got)
		}
	}
	if len(got) != 20 {
		t.Fatalf("subscriber received %d records, want 20", len(got))
	}
}

// TestSlowFileWriteDoesNotBlockLoggers holds the file writer inside a write
// and checks that loggers and Snapshot still make progress, that overflow is
// bounded and reported with an exact count, and that Close drains the rest in
// order.
func TestSlowFileWriteDoesNotBlockLoggers(t *testing.T) {
	base := t.TempDir()
	active := filepath.Join(base, testLogName)
	b := openTestBus(t, Options{Path: active, ArchiveDir: filepath.Join(base, "a"), FileMinLevel: Error, fileQueue: 4})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	b.file.beforeWrite = func() {
		once.Do(func() {
			entered <- struct{}{}
			<-release
		})
	}
	b.Errorf("test", "", "MARK %04d", 0)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("file writer never started")
	}
	// The writer is now blocked inside its first write. Four records fit the
	// queue; the next three overflow.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 7; i++ {
			b.Errorf("test", "", "MARK %04d", i)
		}
		for i := 8; i < 50; i++ {
			b.Infof("test", "", "MARK %04d info", i)
		}
		_ = b.Snapshot("")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loggers blocked behind a file write in progress")
	}
	if got := len(b.Snapshot("")); got != 50 {
		t.Fatalf("ring holds %d records while the writer is blocked, want 50", got)
	}
	close(release)
	closeBus(t, b)

	data, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(markers(string(data))); got != fmt.Sprint([]int{0, 1, 2, 3, 4}) {
		t.Fatalf("file markers = %s, want the blocked record and the four queued ones in order:\n%s", got, data)
	}
	if !strings.Contains(string(data), "3 log records were not written to this file") {
		t.Fatalf("overflow count missing from the file:\n%s", data)
	}
}

func TestFileOrderMatchesRingOrderUnderConcurrency(t *testing.T) {
	base := t.TempDir()
	active := filepath.Join(base, testLogName)
	b := openTestBus(t, Options{Path: active, ArchiveDir: filepath.Join(base, "a")})
	b.max = 1 << 12
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				b.Errorf("test", "", "MARK %04d", g*1000+i)
			}
		}()
	}
	wg.Wait()
	ring := snapshotMarkers(b.Snapshot(""))
	closeBus(t, b)
	data, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(markers(string(data))); got != ring {
		t.Fatalf("file order differs from ring order")
	}
}

// manualRepeatBus returns a bus on a manual clock whose repeat-window timer
// is captured instead of armed, so a test fires it after moving the clock.
func manualRepeatBus(t *testing.T, opts Options) (*Bus, *ids.Clock, func()) {
	t.Helper()
	clock := ids.NewManualClock()
	opts.Clock = clock
	if opts.MaxEntries == 0 {
		opts.MaxEntries = 64
	}
	b, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var pending func()
	b.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		mu.Lock()
		pending = f
		mu.Unlock()
		return time.NewTimer(time.Hour)
	}
	fire := func() {
		mu.Lock()
		f := pending
		pending = nil
		mu.Unlock()
		if f != nil {
			f()
		}
	}
	return b, clock, fire
}

func messages(entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Severity+" "+e.Component+"/"+e.AppID+" "+e.Message)
	}
	return out
}

func TestRepeatSuppressionCountsExactlyAndFlushesOnDifferentRecord(t *testing.T) {
	b, clock, _ := manualRepeatBus(t, Options{})
	defer b.Close()
	sub := b.Subscribe("", 64)
	for i := range 100 {
		clock.Set(uint64(i) * uint64(10*time.Millisecond))
		b.Warnf("audio", "", "hardware playback write failed: device gone")
	}
	b.Infof("audio", "", "hardware playback recovered")
	got := messages(b.Snapshot(""))
	want := []string{
		"WARN audio/ hardware playback write failed: device gone",
		"WARN audio/ last message repeated 99 times: hardware playback write failed: device gone",
		"INFO audio/ hardware playback recovered",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ring = %q\nwant %q", got, want)
	}
	for i := range want {
		e := <-sub.C
		if m := e.Severity + " " + e.Component + "/" + e.AppID + " " + e.Message; m != want[i] {
			t.Fatalf("subscriber record %d = %q, want %q", i, m, want[i])
		}
	}
}

func TestRepeatSuppressionNeverHidesADifferentField(t *testing.T) {
	b, _, _ := manualRepeatBus(t, Options{})
	defer b.Close()
	b.Warnf("audio", "", "same")
	b.Warnf("audio", "org.x", "same")
	b.Warnf("output", "org.x", "same")
	b.Errorf("output", "org.x", "same")
	b.Errorf("output", "org.x", "same!")
	b.Errorf("output", "org.x", "same")
	if got := len(b.Snapshot("")); got != 6 {
		t.Fatalf("ring holds %d records, want all 6 distinct records: %q", got, messages(b.Snapshot("")))
	}
}

func TestRepeatSuppressionWindowElapsesWithControlledClock(t *testing.T) {
	b, clock, fire := manualRepeatBus(t, Options{})
	defer b.Close()
	step := uint64(10 * time.Millisecond)
	window := uint64(RepeatWindow)
	// A continuous flood: one summary per window, the original shown once.
	n := uint64(0)
	for ; n*step < 2*window+window/2; n++ {
		clock.Set(n * step)
		b.Warnf("audio", "", "flood")
		if n*step == window || n*step == 2*window {
			// The window timer fires on its own while the flood continues.
			fire()
		}
	}
	got := messages(b.Snapshot(""))
	want := []string{
		"WARN audio/ flood",
		"WARN audio/ last message repeated 999 times: flood",
		"WARN audio/ last message repeated 1000 times: flood",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ring = %q\nwant %q", got, want)
	}
	// The flood stops (2500 records: 1 shown + 999 + 1000 + 500 collapsed);
	// the timer fires once the window has passed.
	clock.Set(2*window + window/2)
	fire() // early: not due on the bus clock, re-arms
	if got := len(b.Snapshot("")); got != 3 {
		t.Fatalf("summary emitted before its window elapsed: %q", messages(b.Snapshot("")))
	}
	clock.Set(3*window + 1)
	fire()
	got = messages(b.Snapshot(""))
	if last := got[len(got)-1]; last != "WARN audio/ last message repeated 500 times: flood" {
		t.Fatalf("final summary = %q (ring %q)", last, got)
	}
	// After a quiet window the same record is shown again, not swallowed.
	clock.Set(5 * window)
	b.Warnf("audio", "", "flood")
	got = messages(b.Snapshot(""))
	if last := got[len(got)-1]; last != "WARN audio/ flood" {
		t.Fatalf("record after a quiet window = %q", last)
	}
}

func TestRepeatSuppressionFlushesOnCloseAndKeepsErrorsInFile(t *testing.T) {
	base := t.TempDir()
	active := filepath.Join(base, testLogName)
	b, clock, _ := manualRepeatBus(t, Options{Path: active, ArchiveDir: filepath.Join(base, "a"), FileMinLevel: Error})
	for i := range 5 {
		clock.Set(uint64(i))
		b.Errorf("daemon", "", "MARK 0001 broken")
		b.Infof("noise", "", "between") // breaks the run: each error is shown
	}
	for i := range 50 {
		clock.Set(uint64(100 + i))
		b.Errorf("daemon", "", "MARK 0002 storm")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if c := strings.Count(text, "MARK 0001 broken"); c != 5 {
		t.Fatalf("interleaved errors written %d times, want 5:\n%s", c, text)
	}
	if !strings.Contains(text, "ERROR daemon") || !strings.Contains(text, "last message repeated 49 times: MARK 0002 storm") {
		t.Fatalf("storm summary missing from the file:\n%s", text)
	}
	if c := strings.Count(text, "MARK 0002 storm"); c != 2 {
		t.Fatalf("storm left %d lines, want the first record and one summary:\n%s", c, text)
	}
	if strings.Contains(text, "between") {
		t.Fatalf("INFO record reached an error-only file:\n%s", text)
	}
}

func TestSlowSubscriberSeesDropCount(t *testing.T) {
	b, err := Open(Options{Clock: ids.NewClock(), MaxEntries: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	sub := b.Subscribe("org.a", 2)
	for i := range 5 {
		b.Infof("app.stdout", "org.a", "MARK %04d", i)
	}
	// Two fit; three were dropped.
	<-sub.C
	<-sub.C
	b.Infof("app.stdout", "org.a", "MARK %04d", 5)
	notice := <-sub.C
	if notice.Component != "logbus" || notice.AppID != "org.a" || notice.Severity != "WARN" ||
		!strings.HasPrefix(notice.Message, "3 log records were dropped") {
		t.Fatalf("drop notice = %+v", notice)
	}
	if e := <-sub.C; markers(e.Message)[0] != 5 {
		t.Fatalf("record after notice = %q", e.Message)
	}
	// The ring itself lost nothing.
	if got := len(b.Snapshot("org.a")); got != 6 {
		t.Fatalf("ring holds %d records, want 6", got)
	}
}
