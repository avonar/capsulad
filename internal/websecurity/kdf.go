package websecurity

import (
	"runtime/debug"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/argon2"
)

// kdfMu serializes password hashing, whose working memory is device-scale
// significant.
var kdfMu sync.Mutex

// deriveKey runs Argon2id with the given parameters, one call at a time, and
// then returns its working memory to the OS.
//
// argon2.IDKey allocates its whole memory parameter (32 MiB for the stored
// records) per call and drops it on return. Under the daemon's GOGC=50 and
// 80 MiB soft limit that dead block otherwise stays mapped for minutes: the
// next GC frees it to the Go heap, but the background scavenger returns it to
// the OS slowly, and with ~40 MiB live a KDF lifts Go-mapped memory to ~78
// MiB. The reclaim runs after the key is derived, outside kdfMu and off the
// caller's path, so neither the login response nor the constant-time
// comparison waits for it, and its cost does not depend on the password.
func deriveKey(password string, salt []byte, iterations, memory uint32, threads uint8, keyLen uint32) []byte {
	kdfMu.Lock()
	key := argon2.IDKey([]byte(password), salt, iterations, memory, threads, keyLen)
	kdfMu.Unlock()
	scheduleReclaim()
	return key
}

// reclaimState coalesces reclaims: reclaimIdle, reclaimRunning (one goroutine
// is collecting), or reclaimRerun (a KDF finished during that collection, so
// its block may have been live when marking began; run once more). At most one
// reclaim goroutine exists and at most one further pass is queued, however
// many KDFs complete. A reclaim follows a KDF, which kdfMu serializes and
// which costs more than the collection, so callers cannot drive collections
// faster than they can already drive KDFs (the login limiter bounds those
// further per client).
var reclaimState atomic.Int32

const (
	reclaimIdle int32 = iota
	reclaimRunning
	reclaimRerun
)

// freeOSMemory is debug.FreeOSMemory: a forced collection that then returns
// every free heap page to the OS. Tests replace it to count passes.
var freeOSMemory = debug.FreeOSMemory

func scheduleReclaim() {
	for {
		switch reclaimState.Load() {
		case reclaimIdle:
			if reclaimState.CompareAndSwap(reclaimIdle, reclaimRunning) {
				go reclaimLoop()
				return
			}
		case reclaimRunning:
			if reclaimState.CompareAndSwap(reclaimRunning, reclaimRerun) {
				return
			}
		default:
			return
		}
	}
}

func reclaimLoop() {
	for {
		freeOSMemory()
		if reclaimState.CompareAndSwap(reclaimRunning, reclaimIdle) {
			return
		}
		// reclaimRerun: run exactly one more pass for the KDF that finished
		// during this one.
		reclaimState.Store(reclaimRunning)
	}
}
