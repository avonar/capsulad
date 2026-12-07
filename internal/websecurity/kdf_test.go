package websecurity

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

func waitReclaimIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for reclaimState.Load() != reclaimIdle {
		if time.Now().After(deadline) {
			t.Fatal("memory reclaim did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

// However many KDFs finish while a reclaim is collecting, at most one
// goroutine collects and exactly one further pass follows it.
func TestReclaimCoalesces(t *testing.T) {
	waitReclaimIdle(t)
	orig := freeOSMemory
	t.Cleanup(func() { freeOSMemory = orig })
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	passes := 0
	freeOSMemory = func() {
		passes++ // only the single reclaim goroutine runs this
		started <- struct{}{}
		<-release
	}

	scheduleReclaim()
	<-started
	for i := 0; i < 10; i++ {
		scheduleReclaim()
	}
	close(release)
	waitReclaimIdle(t)
	if passes != 2 {
		t.Fatalf("reclaim passes = %d, want 2 (one, then one rerun)", passes)
	}

	// Idle again: the next KDF gets its own pass.
	scheduleReclaim()
	waitReclaimIdle(t)
	if passes != 3 {
		t.Fatalf("reclaim passes = %d, want 3", passes)
	}
}

// mappedHeap is the heap memory Go still holds from the OS.
func mappedHeap() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapSys - ms.HeapReleased
}

// Host probe for the device problem: after a 32 MiB Argon2id derivation the
// working memory goes back to the OS promptly instead of staying mapped until
// the background scavenger gets to it.
func TestDeriveKeyReturnsWorkingMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates 32 MiB per derivation")
	}
	waitReclaimIdle(t)
	salt := make([]byte, 16)
	const memory = 32 * 1024 // KiB, as stored by SetPassword

	// Counterfactual for the log: the same derivation without the reclaim.
	orig := freeOSMemory
	freeOSMemory = func() {}
	runtime.GC()
	debug.FreeOSMemory()
	base := mappedHeap()
	deriveKey("correct horse battery staple", salt, 3, memory, 2, 32)
	waitReclaimIdle(t)
	runtime.GC()
	without := mappedHeap()
	freeOSMemory = orig

	debug.FreeOSMemory()
	base = mappedHeap()
	deriveKey("correct horse battery staple", salt, 3, memory, 2, 32)
	waitReclaimIdle(t)
	with := mappedHeap()

	const mib = 1 << 20
	t.Logf("Go-mapped heap above baseline after one KDF: %.1f MiB without reclaim (after a GC), %.1f MiB with reclaim",
		float64(int64(without)-int64(base))/mib, float64(int64(with)-int64(base))/mib)
	if with > base+8*mib {
		t.Fatalf("Go still maps %.1f MiB above the pre-KDF baseline after the reclaim", float64(with-base)/mib)
	}
}
