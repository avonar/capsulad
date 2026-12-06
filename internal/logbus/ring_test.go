package logbus

import (
	"fmt"
	"testing"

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

