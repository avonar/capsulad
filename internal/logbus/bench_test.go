package logbus

import (
	"testing"

	"capsulad/internal/ids"
)

// BenchmarkLogRingFull measures one record appended to a full daemon-sized
// ring with no file and no subscriber: the steady state of a running speaker.
func BenchmarkLogRingFull(b *testing.B) {
	bus, err := Open(Options{Clock: ids.NewClock(), MaxEntries: 6000})
	if err != nil {
		b.Fatal(err)
	}
	defer bus.Close()
	for i := range 6000 {
		bus.Infof("bench", "", "fill %d", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		bus.Infof("bench", "", "record %d", i)
	}
}

// BenchmarkLogRepeatSuppressed measures an identical record collapsed into
// the repeat counter: the cost a broken hot loop pays per iteration.
func BenchmarkLogRepeatSuppressed(b *testing.B) {
	bus, err := Open(Options{Clock: ids.NewClock(), MaxEntries: 6000})
	if err != nil {
		b.Fatal(err)
	}
	defer bus.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		bus.Warnf("audio", "", "hardware playback write failed: %s", "device gone")
	}
}
