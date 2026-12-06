package supervisor

import (
	"bufio"
	"errors"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"capsulad/internal/logbus"
)

// App output budget. stdout and stderr of one run share a single token
// bucket: the app is the source, and two budgets would only double what a
// broken app can push into the 6000-record ring.
//
// First-party apps print a startup banner of 10-25 lines (the hardware test is
// the longest), a handful of lines per assistant turn or touch transition, and
// a Go panic trace of 20-60 lines; none sustains more than a few lines per
// second. The burst admits a whole startup or crash trace untouched, and the
// sustained rate leaves room for a developer's per-event debugging prints. A
// flood beyond that contributes at most outputBurst + outputRatePerSec*T
// lines plus one summary per outputSummaryInterval over any period T, so a
// stuck print loop takes minutes rather than seconds to cycle the ring.
const (
	outputRatePerSec      = 20
	outputBurst           = 200
	outputSummaryInterval = 10 * time.Second

	// maxOutputLine bounds one forwarded line. Longer lines keep their first
	// maxOutputLine bytes (at a UTF-8 boundary) and a truncation mark; the
	// remainder is read and discarded so the app never blocks on its pipe.
	maxOutputLine  = 8000
	outputReadSize = 8192
	truncatedMark  = "… [line truncated]"
)

// outputLimiter is the per-run token bucket shared by the stdout and stderr
// pumps. Dropped lines are counted, never buffered; the count is reported as
// one summary record per outputSummaryInterval while lines are being dropped,
// and immediately when the run's output ends.
type outputLimiter struct {
	logs  *logbus.Bus
	clock Clock
	appID string
	// afterFunc arms the periodic summary; tests replace it.
	afterFunc func(time.Duration, func()) *time.Timer

	mu        sync.Mutex
	tokens    float64
	lastNS    uint64
	dropped   uint64
	dropStart uint64
	armed     bool
	timer     *time.Timer
	streams   int
}

func newOutputLimiter(logs *logbus.Bus, clock Clock, appID string, streams int) *outputLimiter {
	return &outputLimiter{
		logs: logs, clock: clock, appID: appID, afterFunc: time.AfterFunc,
		tokens: outputBurst, lastNS: clock.NowNS(), streams: streams,
	}
}

// allow reports whether one more line may be forwarded. It never blocks and
// never allocates.
func (l *outputLimiter) allow() bool {
	now := l.clock.NowNS()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now > l.lastNS {
		l.tokens += float64(now-l.lastNS) * outputRatePerSec / float64(time.Second)
		if l.tokens > outputBurst {
			l.tokens = outputBurst
		}
	}
	l.lastNS = now
	if l.tokens >= 1 {
		l.tokens--
		return true
	}
	if l.dropped == 0 {
		l.dropStart = now
	}
	l.dropped++
	if !l.armed {
		l.armed = true
		l.timer = l.afterFunc(outputSummaryInterval, l.summaryDue)
	}
	return false
}

// summaryDue is the periodic summary timer.
func (l *outputLimiter) summaryDue() {
	l.mu.Lock()
	l.armed = false
	l.mu.Unlock()
	l.flush()
}

// flush reports lines dropped since the last summary, if any.
func (l *outputLimiter) flush() {
	now := l.clock.NowNS()
	l.mu.Lock()
	n, start := l.dropped, l.dropStart
	l.dropped = 0
	l.mu.Unlock()
	if n == 0 {
		return
	}
	span := time.Duration(0)
	if now > start {
		span = time.Duration(now - start).Round(time.Millisecond)
	}
	l.logs.Warnf("supervisor", l.appID,
		"%d output lines suppressed from %s in the last %s (limit %d lines/s, burst %d)",
		n, l.appID, span, outputRatePerSec, outputBurst)
}

// streamDone records that one pump reached end of file; the last one reports
// any pending drops at once and stops the timer.
func (l *outputLimiter) streamDone() {
	l.mu.Lock()
	l.streams--
	last := l.streams <= 0
	if last && l.timer != nil {
		l.timer.Stop()
		l.armed = false
	}
	l.mu.Unlock()
	if last {
		l.flush()
	}
}

// pumpOutput forwards one stream line by line. It reads the pipe at full
// speed whatever the limiter decides, holds at most one outputReadSize buffer,
// and builds a string only for a line it forwards.
func pumpOutput(r io.Reader, lim *outputLimiter, emit func(line string)) {
	br := bufio.NewReaderSize(r, outputReadSize)
	for {
		chunk, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// An overlong line: keep its head, discard the rest of it.
			forward(chunk, true, lim, emit)
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			if err != nil {
				return
			}
			continue
		}
		if len(chunk) > 0 {
			forward(chunk, false, lim, emit)
		}
		if err != nil {
			return
		}
	}
}

func forward(chunk []byte, truncated bool, lim *outputLimiter, emit func(string)) {
	// Match bufio.ScanLines: drop the newline and a carriage return before it.
	if n := len(chunk); n > 0 && chunk[n-1] == '\n' {
		chunk = chunk[:n-1]
		if n := len(chunk); n > 0 && chunk[n-1] == '\r' {
			chunk = chunk[:n-1]
		}
	}
	if !lim.allow() {
		return
	}
	if len(chunk) > maxOutputLine {
		truncated = true
		cut := maxOutputLine
		for cut > 0 && !utf8.RuneStart(chunk[cut]) {
			cut--
		}
		chunk = chunk[:cut]
	}
	line := string(chunk)
	if truncated {
		line += truncatedMark
	}
	emit(line)
}
