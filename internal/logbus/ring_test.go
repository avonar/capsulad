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
