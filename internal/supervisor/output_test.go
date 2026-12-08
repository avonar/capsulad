package supervisor

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// captureAfterFunc replaces a limiter's summary timer with a function the
// test fires itself.
type captureAfterFunc struct {
	mu      sync.Mutex
	pending func()
}

func (c *captureAfterFunc) afterFunc(_ time.Duration, f func()) *time.Timer {
	c.mu.Lock()
	c.pending = f
	c.mu.Unlock()
	return time.NewTimer(time.Hour)
}

func (c *captureAfterFunc) fire() {
	c.mu.Lock()
	f := c.pending
	c.pending = nil
	c.mu.Unlock()
	if f != nil {
		f()
	}
}

func TestOutputLimiterBurstThenRate(t *testing.T) {
	logs, _ := logbus.New(ids.NewClock(), 100, "")
	defer logs.Close()
	clock := &fakeClock{}
	lim := newOutputLimiter(logs, clock, "org.example", 1)
	timer := &captureAfterFunc{}
	lim.afterFunc = timer.afterFunc
	allowed := 0
	for range outputBurst + 50 {
		if lim.allow() {
			allowed++
		}
	}
	if allowed != outputBurst {
		t.Fatalf("burst admitted %d lines, want %d", allowed, outputBurst)
	}
	clock.Advance(time.Second)
	allowed = 0
	for range 100 {
		if lim.allow() {
			allowed++
		}
	}
	if allowed != outputRatePerSec {
		t.Fatalf("one second admitted %d lines, want %d", allowed, outputRatePerSec)
	}
	// 50 + 80 lines were dropped; the periodic summary reports them once.
	timer.fire()
	timer.fire()
	var summaries []string
	for _, e := range logs.Snapshot("org.example") {
		summaries = append(summaries, e.Severity+" "+e.Component+" "+e.Message)
	}
	want := "WARN supervisor 130 output lines suppressed from org.example in the last 1s (limit 20 lines/s, burst 200)"
	if len(summaries) != 1 || summaries[0] != want {
		t.Fatalf("summaries = %q, want [%q]", summaries, want)
	}
}

// floodReader produces distinct lines at a simulated rate, advancing the
// controlled clock as the pump consumes them, and fires the limiter's
// periodic summary timer each simulated outputSummaryInterval.
type floodReader struct {
	clock   *fakeClock
	timer   *captureAfterFunc
	total   int
	perLine time.Duration
	n       int
	buf     []byte
	elapsed time.Duration
}

func (f *floodReader) Read(p []byte) (int, error) {
	if len(f.buf) == 0 {
		if f.n == f.total {
			return 0, io.EOF
		}
		f.buf = fmt.Appendf(f.buf[:0], "flood line %d\n", f.n)
		f.n++
		f.clock.Advance(f.perLine)
		f.elapsed += f.perLine
		if f.elapsed >= outputSummaryInterval {
			f.elapsed = 0
			f.timer.fire()
		}
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

func TestFloodingAppKeepsFrameworkRecordsWithinBudget(t *testing.T) {
	logs, err := logbus.Open(logbus.Options{Clock: ids.NewClock(), MaxEntries: 6000})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	for i := range 1000 {
		logs.Infof("daemon", "", "framework record %d", i)
	}
	clock := &fakeClock{}
	timer := &captureAfterFunc{}
	lim := newOutputLimiter(logs, clock, "org.flood", 1)
	lim.afterFunc = timer.afterFunc
	// 10,000 lines per second for 30 simulated seconds.
	const total = 300_000
	r := &floodReader{clock: clock, timer: timer, total: total, perLine: 100 * time.Microsecond}
	forwarded := 0
	pumpOutput(r, lim, func(line string) {
		forwarded++
		logs.Infof("app.stdout", "org.flood", "%s", line)
	})
	lim.streamDone()

	budget := outputBurst + outputRatePerSec*30
	if forwarded > budget || forwarded < budget-1 {
		t.Fatalf("forwarded %d lines in 30 s, want the documented budget %d", forwarded, budget)
	}
	entries := logs.Snapshot("")
	framework, summaries := 0, 0
	suppressed := 0
	re := regexp.MustCompile(`^(\d+) output lines suppressed from org.flood in the last `)
	for _, e := range entries {
		switch {
		case e.Component == "daemon":
			framework++
		case e.Component == "supervisor":
			m := re.FindStringSubmatch(e.Message)
			if m == nil {
				t.Fatalf("unexpected supervisor record %q", e.Message)
			}
			n, _ := strconv.Atoi(m[1])
			suppressed += n
			summaries++
		}
	}
	if framework != 1000 {
		t.Fatalf("flood evicted framework records: %d of 1000 remain", framework)
	}
	if suppressed+forwarded != total {
		t.Fatalf("summaries account for %d suppressed + %d forwarded, want %d lines", suppressed, forwarded, total)
	}
	// One summary per elapsed interval plus the final one at end of output.
	if summaries < 3 || summaries > 4 {
		t.Fatalf("%d summaries for 30 s of flooding, want one per %s", summaries, outputSummaryInterval)
	}
}

func TestPumpNeverBlocksWriterAndBoundsLongLines(t *testing.T) {
	logs, err := logbus.Open(logbus.Options{Clock: ids.NewClock(), MaxEntries: 6000})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	lim := newOutputLimiter(logs, &fakeClock{}, "org.big", 1)
	var lines []string
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		pumpOutput(pr, lim, func(line string) { lines = append(lines, line) })
		lim.streamDone()
	}()
	// The old scanner stopped reading at a 64 KiB line, leaving the app
	// blocked on a full pipe. A 1 MiB line and a long flood must both drain
	// while the clock (and so the bucket) never refills.
	wrote := make(chan error, 1)
	go func() {
		defer pw.Close()
		if _, err := pw.WriteString("first\r\n" + strings.Repeat("é", 512<<10) + "\nafter\n"); err != nil {
			wrote <- err
			return
		}
		for i := range 20_000 {
			if _, err := fmt.Fprintf(pw, "spam %d\n", i); err != nil {
				wrote <- err
				return
			}
		}
		wrote <- nil
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("writer blocked on the app's output pipe")
	}
	<-pumped
	if len(lines) != outputBurst {
		t.Fatalf("forwarded %d lines, want the %d-line burst", len(lines), outputBurst)
	}
	if lines[0] != "first" {
		t.Fatalf("first line = %q", lines[0])
	}
	long := lines[1]
	if !strings.HasSuffix(long, truncatedMark) || len(long) > maxOutputLine+len(truncatedMark) {
		t.Fatalf("long line not bounded: %d bytes", len(long))
	}
	if !utf8Valid(long) {
		t.Fatal("truncation split a UTF-8 sequence")
	}
	if lines[2] != "after" {
		t.Fatalf("line after the long line = %q", lines[2])
	}
	var summary string
	for _, e := range logs.Snapshot("org.big") {
		if e.Component == "supervisor" {
			summary = e.Message
		}
	}
	if want := fmt.Sprintf("%d output lines suppressed", 20_000+3-outputBurst); !strings.HasPrefix(summary, want) {
		t.Fatalf("summary = %q, want prefix %q", summary, want)
	}
}

func utf8Valid(s string) bool {
	return strings.ToValidUTF8(s, "�") == s
}
