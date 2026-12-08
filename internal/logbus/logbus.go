// Package logbus holds the daemon's bounded structured log ring and fan-out.
//
// Apps never write framework files directly; supervisor stdout/stderr and the
// framework's own records both land here. Every record is kept in the bounded
// in-memory ring and delivered to subscribers (the WatchLogs RPC, the CLI and
// the Web UI). Records at or above Options.FileMinLevel are also mirrored to a
// file owned by the daemon; the daemon mirrors only errors by default so
// routine records do not wear the flash, and it can disable the file. The
// mirror is bounded on disk too: the active file stays under 500 KiB on /data
// and rotated copies move to a 2 MiB archive under /tmp, because the RK3308
// keeps only 78.5 MiB on /data and an unbounded log file has already blocked a
// binary deployment.
package logbus

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"capsulad/internal/ids"
)

type Level int

const (
	Debug Level = iota
	Info
	Warn
	Error
)

func (l Level) String() string {
	switch l {
	case Debug:
		return "DEBUG"
	case Warn:
		return "WARN"
	case Error:
		return "ERROR"
	default:
		return "INFO"
	}
}

// Entry is a single log record. TimeNS is monotonic since daemon start.
type Entry struct {
	TimeNS    uint64
	Component string
	AppID     string
	Severity  string
	Message   string
	wall      time.Time
}

type subscriber struct {
	appID string
	ch    chan Entry
	// dropped counts records this subscriber missed because its channel was
	// full. The next successful send is preceded by a notice carrying the
	// count, so a slow reader can see that its view has a gap.
	dropped uint64
}

const (
	defaultMaxEntries = 4000

	// DefaultMaxBytes bounds the active daemon log on the data filesystem.
	// Once the next record would exceed it, the file is rotated away so /data
	// never holds more than one bounded log file.
	DefaultMaxBytes int64 = 500 << 10

	// DefaultArchiveMaxBytes bounds every rotated log together. Rotated files
	// live outside /data (normally /tmp) so a full archive cannot block a
	// deployment; four 500 KiB files fit exactly.
	DefaultArchiveMaxBytes int64 = 2 << 20

	// defaultArchiveDirName is created under os.TempDir() when no archive
	// directory is configured.
	defaultArchiveDirName = "capsulad-logs"
)

// Options configure a Bus. Zero values select the defaults above.
type Options struct {
	Clock *ids.Clock
	// MaxEntries bounds the in-memory ring; zero means 4000.
	MaxEntries int
	// Path is the active log file. Empty disables file mirroring and archives.
	Path string
	// FileMinLevel is the lowest level mirrored to Path; the zero value
	// (Debug) mirrors every record. The ring and subscribers always receive
	// every record.
	FileMinLevel Level
	// ArchiveDir receives rotated files. Empty means
	// filepath.Join(os.TempDir(), "capsulad-logs").
	ArchiveDir string
	// MaxBytes bounds the active file; zero means DefaultMaxBytes.
	MaxBytes int64
	// ArchiveMaxBytes bounds all archives together; zero means
	// DefaultArchiveMaxBytes.
	ArchiveMaxBytes int64
	// ErrorContext is how many of the ring records immediately preceding a
	// mirrored record are written to the file before it, when FileMinLevel is
	// above Debug. Only records newer than the last record already written are
	// eligible, so nothing is written twice. Zero disables context. The bytes
	// are bounded per record and by a token bucket on the bus clock (see
	// ContextMaxBytesPerError and friends).
	ErrorContext int

	// fileQueue bounds the records waiting for the file writer; zero means
	// defaultFileQueue. Tests that mirror thousands of records in a tight loop
	// raise it so a rotation test does not depend on writer scheduling.
	fileQueue int
}

const (
	// defaultFileQueue bounds the records waiting for the file writer. The
	// daemon mirrors only errors, so this is an error storm's worth of
	// records; beyond it records are counted and reported in the file instead
	// of blocking the loggers on a slow or stuck flash write.
	defaultFileQueue = 256

	// criticalFileQueue bounds the separate path used by Criticalf. One slot
	// is enough: the watchdog latches at most once, and the dedicated channel
	// keeps that record out of the ordinary queue's drops.
	criticalFileQueue = 1

	// closeDrainTimeout bounds how long Close waits for queued records to
	// reach the file. An orderly close normally drains in microseconds; a
	// blocked disk must not hang daemon shutdown forever.
	closeDrainTimeout = 5 * time.Second

	// RepeatWindow is how long identical consecutive records are collapsed
	// into one "last message repeated N times" summary. A broken hot loop that
	// logs the same line every tick leaves its first record and one summary
	// per window instead of evicting the ring.
	RepeatWindow = 10 * time.Second

	// repeatSummaryMessageMax bounds the copy of the repeated message carried
	// by a summary, so it stays readable after the original record has been
	// evicted from the ring or rotated out of the file.
	repeatSummaryMessageMax = 160

	// DefaultErrorContext is the daemon's number of context records per
	// mirrored error. A formatted record is about 140 bytes (timestamp,
	// severity, component and app columns plus a short message), so 20 records
	// are about 3 KiB: enough to show the preceding second or two of activity
	// on a busy speaker, while the 500 KiB file still holds well over a
	// hundred errors with their context.
	DefaultErrorContext = 20

	// ContextMaxBytesPerError caps one error's context; app output lines can
	// be up to 8000 bytes, and the newest records win.
	ContextMaxBytesPerError = 4 << 10
	// ContextBudgetBytes is the context token bucket's capacity and
	// ContextBudgetPerMinute its refill on the bus clock: a burst of about
	// four full dumps, then one per minute. Error lines themselves are never
	// withheld. Worst case: 16 KiB in the first minute and 4 KiB per minute
	// after, about 5.6 MiB per day of context under a day-long error storm.
	ContextBudgetBytes     = 16 << 10
	ContextBudgetPerMinute = 4 << 10

	// contextLineOverhead approximates the formatted columns around a message
	// (RFC 3339 timestamp, padded severity, component and app).
	contextLineOverhead = 80
)

// Bus is the daemon's log ring, subscriber fan-out and optional file mirror.
// mu protects the ring, subscribers, repeat/context state and file-queue
// admission only; file I/O happens on a separate writer goroutine fed by a
// bounded queue in record order, so a slow flash write never stalls a logger.
type Bus struct {
	mu sync.Mutex
	// ring is filled by append up to max entries and then used as a circular
	// buffer: head is the index of the oldest entry and the next slot
	// overwritten. Overwriting releases the evicted record's strings.
	ring   []Entry
	head   int
	max    int
	subs   map[int]*subscriber
	nextID int
	clock  *ids.Clock
	outMin Level
	closed bool
	file   *fileWriter
	rep    repeatState
	// sinceFile counts ring records appended since the last record queued for
	// the file: exactly the records eligible as error context. Maintained in
	// appendLocked with one increment, so the normal path stays as cheap.
	sinceFile int
	ctxN      int
	// ctxTokens is the context byte budget, refilled from ctxLastNS on the
	// bus clock; ctxOmitted latches the one "context omitted" note per
	// exhaustion episode.
	ctxTokens  int
	ctxLastNS  uint64
	ctxOmitted bool
	// afterFunc arms the repeat-window flush; tests replace it to drive the
	// window with a controlled clock instead of real time.
	afterFunc func(time.Duration, func()) *time.Timer
}

// repeatState tracks the last record shown and how many identical records
// have been collapsed since its current window opened. Protected by Bus.mu.
type repeatState struct {
	valid    bool
	last     Entry
	level    Level
	count    int
	windowNS uint64
	timer    *time.Timer
	armed    bool
}

// fileWriter owns the log file. Records reach it through queue in the order
// they entered the ring, plus the separate critical path, and one goroutine
// writes them, so rotation and its one-shot failure notice run outside
// Bus.mu.
type fileWriter struct {
	bus      *Bus
	out      *logFile
	queue    chan fileRecord
	critical chan fileRecord
	dropped  atomic.Uint64
	// nextSeq numbers records accepted under Bus.mu, so the writer can tell
	// which ordinary records were accepted before a critical record even
	// though the two arrive on different channels.
	nextSeq uint64
	// buf holds one group of formatted records so an error and its context
	// reach the file in one write and a rotation cannot split them.
	buf  []byte
	done chan struct{}
	// pending holds one ordinary record accepted after the critical record
	// being written; writer goroutine only.
	pending *fileRecord
	// beforeWrite is a test seam called before each record is written;
	// afterSync is called after each fsync.
	beforeWrite func()
	afterSync   func()
}

// fileRecord is one queued file write. more marks a record whose group
// continues with the next record (context before its error); seq orders it
// against a critical record that may arrive on the other queue.
type fileRecord struct {
	e    Entry
	more bool
	seq  uint64
}

// New creates a bus with the default rotation layout. It is shorthand for
// Open(Options{Clock: clock, MaxEntries: max, Path: path}).
func New(clock *ids.Clock, max int, path string) (*Bus, error) {
	return Open(Options{Clock: clock, MaxEntries: max, Path: path})
}

// Open creates a log bus from opts. A non-empty Path mirrors records there with
// owner-only permissions; the file is rotated into ArchiveDir on a write once
// it would exceed MaxBytes.
func Open(opts Options) (*Bus, error) {
	max := opts.MaxEntries
	if max <= 0 {
		max = defaultMaxEntries
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	archiveMax := opts.ArchiveMaxBytes
	if archiveMax <= 0 {
		archiveMax = DefaultArchiveMaxBytes
	}
	b := &Bus{max: max, subs: map[int]*subscriber{}, clock: opts.Clock, outMin: opts.FileMinLevel, afterFunc: time.AfterFunc}
	if opts.ErrorContext > 0 && opts.FileMinLevel > Debug {
		// Mirroring everything needs no context: every record is in the file.
		b.ctxN = opts.ErrorContext
		b.ctxTokens = ContextBudgetBytes
		if b.clock != nil {
			b.ctxLastNS = b.clock.NowNS()
		}
	}
	if opts.Path == "" {
		return b, nil
	}
	if err := os.MkdirAll(filepath.Dir(opts.Path), 0o750); err != nil {
		return nil, fmt.Errorf("log directory: %w", err)
	}
	archiveDir := opts.ArchiveDir
	if archiveDir == "" {
		archiveDir = filepath.Join(os.TempDir(), defaultArchiveDirName)
	}
	f, err := openLogFile(opts.Path, archiveDir, maxBytes, archiveMax)
	if err != nil {
		return nil, fmt.Errorf("log file: %w", err)
	}
	queue := opts.fileQueue
	if queue <= 0 {
		queue = defaultFileQueue
	}
	b.file = &fileWriter{
		bus:      b,
		out:      f,
		queue:    make(chan fileRecord, queue),
		critical: make(chan fileRecord, criticalFileQueue),
		done:     make(chan struct{}),
	}
	go b.file.run()
	return b, nil
}

// logFile is an append-only active file with a bounded archive of rotated
// copies. When the next write would exceed max bytes the active file moves to
// archiveDir as <base>.1 (newest) and older copies shift up; only enough
// copies to stay under archiveMax bytes are kept. A rotation failure keeps the
// active file usable and appends there: losing diagnostics is worse than an
// oversized log. The failure is reported once through the Bus ring.
type logFile struct {
	path       string
	archiveDir string
	max        int64
	archiveMax int64
	f          *os.File
	size       int64
	canRotate  bool
	rotateErr  error
}

func openLogFile(path, archiveDir string, max, archiveMax int64) (*logFile, error) {
	l := &logFile{
		path:       path,
		archiveDir: archiveDir,
		max:        max,
		archiveMax: archiveMax,
		canRotate:  true,
	}
	if err := os.MkdirAll(archiveDir, 0o750); err != nil {
		// Archive trouble must not stop logging: keep appending to the active
		// file and report the condition on the first record.
		l.canRotate = false
		l.noteRotateError(fmt.Errorf("create archive directory %s: %w", archiveDir, err))
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	l.f = f
	if st, err := f.Stat(); err == nil {
		l.size = st.Size()
	}
	if l.canRotate {
		if err := l.migrateLegacy(); err != nil {
			l.noteRotateError(err)
		}
		if l.canRotate && l.max > 0 && l.size > l.max {
			_ = l.rotate()
		}
	}
	return l, nil
}

func (l *logFile) noteRotateError(err error) {
	if l.rotateErr == nil {
		l.rotateErr = err
	}
}

func (l *logFile) takeRotateError() error {
	err := l.rotateErr
	l.rotateErr = nil
	return err
}

func (l *logFile) Write(p []byte) (int, error) {
	if l.f == nil {
		return 0, errors.New("logbus: log file unavailable")
	}
	if l.canRotate && l.max > 0 && l.size > 0 && l.size+int64(len(p)) > l.max {
		_ = l.rotate()
	}
	if l.f == nil {
		return 0, errors.New("logbus: log file unavailable")
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *logFile) rotate() error {
	if l.f != nil {
		_ = l.f.Close()
	}
	if err := l.archiveActive(); err != nil {
		// Keep the active file (and its records) usable. Rotation stays off so
		// a failing archive is not retried for every record; a restart retries
		// and rotates an oversized active file.
		l.canRotate = false
		l.noteRotateError(err)
		f, reopenErr := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if reopenErr != nil {
			l.f = nil
			return errors.Join(err, reopenErr)
		}
		l.f = f
		if st, statErr := f.Stat(); statErr == nil {
			l.size = st.Size()
		}
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_TRUNC, 0o600)
	if err != nil {
		// The old file is gone, so appending creates a fresh one. If it is not
		// gone (truncation failed), keep its real size for the next rotation.
		if f, err = os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			l.f = nil
			return err
		}
		if st, statErr := f.Stat(); statErr == nil {
			l.size = st.Size()
			l.f = f
			return nil
		}
	}
	l.f = f
	l.size = 0
	return nil
}

// archiveFile is one rotated copy; index 1 is the newest.
type archiveFile struct {
	index int
	size  int64
}

// listArchives returns the recognized rotated copies, oldest first (index
// descending).
func (l *logFile) listArchives() ([]archiveFile, error) {
	entries, err := os.ReadDir(l.archiveDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read archive directory: %w", err)
	}
	prefix := filepath.Base(l.path) + "."
	var out []archiveFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		index, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err != nil || index <= 0 {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, archiveFile{index: index, size: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].index > out[j].index })
	return out, nil
}

// prune removes the oldest archives until newSize plus the survivors fits the
// byte budget. It returns the survivors, oldest first.
func (l *logFile) prune(archives []archiveFile, newSize int64) ([]archiveFile, error) {
	total := newSize
	for _, a := range archives {
		total += a.size
	}
	i := 0
	for i < len(archives) && total > l.archiveMax {
		name := filepath.Join(l.archiveDir, filepath.Base(l.path)+"."+strconv.Itoa(archives[i].index))
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("prune archive %s: %w", name, err)
		}
		total -= archives[i].size
		i++
	}
	return archives[i:], nil
}

func (l *logFile) archiveActive() error {
	size := l.size
	if size <= 0 {
		return nil
	}
	if err := os.MkdirAll(l.archiveDir, 0o750); err != nil {
		return fmt.Errorf("create archive directory: %w", err)
	}
	keep := size
	if l.archiveMax > 0 && keep > l.archiveMax {
		// One file can never fit the archive budget; preserve its newest
		// records instead of dropping the file entirely.
		keep = l.archiveMax
	}
	archives, err := l.listArchives()
	if err != nil {
		return err
	}
	archives, err = l.prune(archives, keep)
	if err != nil {
		return err
	}
	prefix := filepath.Base(l.path) + "."
	// Shift older copies up before the newest takes .1. Descending order keeps
	// renames collision-free.
	for _, a := range archives {
		from := filepath.Join(l.archiveDir, prefix+strconv.Itoa(a.index))
		to := filepath.Join(l.archiveDir, prefix+strconv.Itoa(a.index+1))
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("shift archive %s: %w", from, err)
		}
	}
	if err := l.moveActive(filepath.Join(l.archiveDir, prefix+"1"), keep); err != nil {
		return err
	}
	return nil
}

func (l *logFile) moveActive(target string, keep int64) error {
	if keep >= l.size {
		return moveFile(l.path, target, l.size, l.size)
	}
	// The active file stays in place; rotate truncates it afterwards.
	return copyTail(l.path, target, l.size, keep)
}

// moveFile renames source to target, falling back to a copy across
// filesystems. A failed copy leaves no partial archive behind.
func moveFile(source, target string, size, keep int64) error {
	if keep >= size {
		if err := os.Rename(source, target); err == nil {
			return nil
		}
	}
	if err := copyTail(source, target, size, keep); err != nil {
		return err
	}
	if err := os.Remove(source); err != nil {
		_ = os.Remove(target)
		return fmt.Errorf("remove %s: %w", source, err)
	}
	return nil
}

// copyTail copies the newest keep bytes of source into target.
func copyTail(source, target string, size, keep int64) error {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := src.Seek(size-keep, io.SeekStart); err != nil {
		return err
	}
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	if err := dst.Close(); copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		_ = os.Remove(target)
		return copyErr
	}
	return nil
}

// migrateLegacy moves the single <path>.1 backup left by the previous rotation
// scheme into the archive directory as the oldest copy, so upgrading neither
// duplicates nor strands it. When the archive lives beside the active file the
// name already matches the new scheme and is left alone.
func (l *logFile) migrateLegacy() error {
	legacy := l.path + ".1"
	info, err := os.Stat(legacy)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat legacy log %s: %w", legacy, err)
	}
	if info.IsDir() || filepath.Clean(l.archiveDir) == filepath.Clean(filepath.Dir(l.path)) {
		return nil
	}
	keep := info.Size()
	if l.archiveMax > 0 && keep > l.archiveMax {
		keep = l.archiveMax
	}
	archives, err := l.listArchives()
	if err != nil {
		return err
	}
	archives, err = l.prune(archives, keep)
	if err != nil {
		return err
	}
	next := 1
	if len(archives) > 0 {
		next = archives[0].index + 1
	}
	target := filepath.Join(l.archiveDir, filepath.Base(l.path)+"."+strconv.Itoa(next))
	if err := moveFile(legacy, target, info.Size(), keep); err != nil {
		return fmt.Errorf("migrate legacy log: %w", err)
	}
	return nil
}

func (l *logFile) Close() error {
	if l.f == nil {
		return nil
	}
	return l.f.Close()
}

// Close flushes a pending repeat summary, ends every subscription and drains
// the records queued for the file before closing it. Records logged after
// Close stay in the ring only.
func (b *Bus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.flushRepeatLocked(b.clock.NowNS(), time.Now())
	if b.rep.timer != nil {
		b.rep.timer.Stop()
	}
	b.rep.armed = false
	b.closed = true
	for id, sub := range b.subs {
		close(sub.ch)
		delete(b.subs, id)
	}
	file := b.file
	b.mu.Unlock()
	if file == nil {
		return nil
	}
	// No sender remains: every send happens under mu while !closed.
	close(file.queue)
	close(file.critical)
	select {
	case <-file.done:
	case <-time.After(closeDrainTimeout):
		// The writer is stuck in a write; it still owns the file.
		return errors.New("logbus: log file writer did not drain before close")
	}
	return file.out.Close()
}

func (b *Bus) Log(component, appID string, level Level, format string, args ...any) {
	now := time.Now()
	e := Entry{
		TimeNS:    b.clock.NowNS(),
		Component: component,
		AppID:     appID,
		Severity:  level.String(),
		Message:   fmt.Sprintf(format, args...),
		wall:      now,
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.suppressRepeatLocked(e, level) {
		return
	}
	b.emitLocked(e, level, true)
}

// emitLocked stores one record in the ring, queues it for the file when its
// level is mirrored, and delivers it to subscribers, in that order for every
// record so the ring, the file and each subscriber agree on ordering. A
// mirrored record with withContext first queues the unpersisted ring records
// before it (queueContextLocked); repeat summaries pass false.
func (b *Bus) emitLocked(e Entry, level Level, withContext bool) {
	if b.file != nil && !b.closed && level >= b.outMin {
		if withContext && b.ctxN > 0 && b.sinceFile > 0 {
			b.queueContextLocked(e, 1)
		}
		b.appendLocked(e)
		b.sinceFile = 0
		b.file.enqueue(fileRecord{e: e})
	} else {
		b.appendLocked(e)
	}
	b.publishLocked(e)
}

// queueContextLocked queues, oldest first, the newest ring records that were
// appended since the last file record (never one already written), at most
// ctxN of them, within ContextMaxBytesPerError and the context budget. reserve
// is how many ordinary queue slots must stay free for the records that follow
// the context: one for the error on the ordinary path, zero for a critical
// record whose own bounded path already guarantees its slot. When the budget
// withholds all of it, one note says so per exhaustion episode. This runs only
// on the mirrored (error) path.
func (b *Bus) queueContextLocked(trigger Entry, reserve int) {
	// k bounds the walk to records newer than the last file record.
	k := min(b.sinceFile, len(b.ring))
	room := cap(b.file.queue) - len(b.file.queue) - reserve
	if room <= 0 {
		// The writer is behind: the trigger alone gets the remaining slot.
		return
	}
	now := b.clock.NowNS()
	if now > b.ctxLastNS {
		refill := (now - b.ctxLastNS) * ContextBudgetPerMinute / uint64(time.Minute)
		if refill > 0 {
			b.ctxTokens = min(ContextBudgetBytes, b.ctxTokens+int(refill))
			// Advance only by the time actually converted, so slow trickles
			// of refill are not lost to rounding.
			b.ctxLastNS += refill * uint64(time.Minute) / ContextBudgetPerMinute
		}
	} else if now < b.ctxLastNS {
		b.ctxLastNS = now
	}
	limit := min(ContextMaxBytesPerError, b.ctxTokens)
	// Walk back from the newest eligible record while it fits. An error
	// attributed to an app carries framework records and that app's own
	// records only: another app's output is unrelated to it and is not put on
	// flash on its behalf. A framework error carries everything, app output
	// included, because an app's activity is often what led to it. Skipped
	// records still count toward the walk, which is bounded so a ring full of
	// another app's output costs at most a few hundred comparisons.
	picked := make([]int, 0, min(k, room))
	bytes := 0
	for back := 0; back < k && back < 8*b.ctxN && len(picked) < b.ctxN && len(picked) < room; back++ {
		pos := len(b.ring) - 1 - back
		e := b.ringAt(pos)
		if trigger.AppID != "" && e.AppID != "" && e.AppID != trigger.AppID {
			continue
		}
		size := len(e.Message) + len(e.Component) + len(e.AppID) + contextLineOverhead
		if bytes+size > limit {
			break
		}
		bytes += size
		picked = append(picked, pos)
	}
	n := len(picked)
	if n == 0 {
		msg := "context omitted: budget exhausted"
		if b.ctxTokens >= ContextMaxBytesPerError {
			// Budget is available; the newest record alone exceeds the cap.
			msg = "context omitted: the preceding record exceeds the per-error cap"
		} else if b.ctxOmitted {
			return // already said for this exhaustion episode
		} else {
			b.ctxOmitted = true
		}
		b.file.enqueue(fileRecord{e: Entry{
			TimeNS:    trigger.TimeNS,
			Component: "logbus",
			Severity:  Warn.String(),
			Message:   msg,
			wall:      trigger.wall,
		}, more: true})
		return
	}
	b.ctxTokens -= bytes
	b.ctxOmitted = false
	for i := n - 1; i >= 0; i-- {
		b.file.enqueue(fileRecord{e: b.ringAt(picked[i]), more: true})
	}
}

// ringAt returns the i-th retained record in age order (0 is the oldest).
func (b *Bus) ringAt(i int) Entry {
	if len(b.ring) < b.max {
		return b.ring[i]
	}
	return b.ring[(b.head+i)%len(b.ring)]
}

// suppressRepeatLocked collapses a record identical to the last one shown —
// same component, app, severity and message — that arrives within
// RepeatWindow of the window start. A different record, an identical one
// after the window, or Close first emits the pending "last message repeated N
// times" summary. The common path is one string comparison and no
// allocation.
func (b *Bus) suppressRepeatLocked(e Entry, level Level) bool {
	r := &b.rep
	same := r.valid && r.last.Message == e.Message && r.last.Component == e.Component &&
		r.last.AppID == e.AppID && r.level == level
	if same && !b.closed {
		elapsed := e.TimeNS - r.windowNS
		if e.TimeNS < r.windowNS {
			elapsed = 0
		}
		switch {
		case elapsed < uint64(RepeatWindow):
			r.count++
		case r.count > 0:
			// The flood outlived its window before the timer ran: report the
			// window and keep collapsing into the next one.
			b.flushRepeatLocked(e.TimeNS, e.wall)
			r.count = 1
			elapsed = 0
		default:
			// The same record after a quiet window is shown again.
			same = false
		}
		if same {
			if !r.armed {
				b.armRepeatLocked(uint64(RepeatWindow) - elapsed)
			}
			return true
		}
	}
	b.flushRepeatLocked(e.TimeNS, e.wall)
	r.valid = true
	r.last = Entry{Component: e.Component, AppID: e.AppID, Severity: e.Severity, Message: e.Message}
	r.level = level
	r.count = 0
	r.windowNS = e.TimeNS
	return false
}

// flushRepeatLocked emits the summary for collapsed repeats, if any, and
// starts a new window at nowNS that still matches the same record, so a
// continuing flood leaves one summary per window.
func (b *Bus) flushRepeatLocked(nowNS uint64, wall time.Time) {
	r := &b.rep
	if r.count == 0 {
		return
	}
	msg := r.last.Message
	if len(msg) > repeatSummaryMessageMax {
		msg = truncateUTF8(msg, repeatSummaryMessageMax) + "…"
	}
	times := "times"
	if r.count == 1 {
		times = "time"
	}
	summary := Entry{
		TimeNS:    nowNS,
		Component: r.last.Component,
		AppID:     r.last.AppID,
		Severity:  r.last.Severity,
		Message:   fmt.Sprintf("last message repeated %d %s: %s", r.count, times, msg),
		wall:      wall,
	}
	r.count = 0
	r.windowNS = nowNS
	b.emitLocked(summary, r.level, false)
}

func (b *Bus) armRepeatLocked(after uint64) {
	b.rep.armed = true
	b.rep.timer = b.afterFunc(time.Duration(after), b.repeatWindowElapsed)
}

// repeatWindowElapsed is the window timer: it emits the pending summary once
// the window has passed on the bus clock and re-arms otherwise.
func (b *Bus) repeatWindowElapsed() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rep.armed = false
	if b.closed || b.rep.count == 0 {
		return
	}
	now := b.clock.NowNS()
	if elapsed := now - b.rep.windowNS; now >= b.rep.windowNS && elapsed < uint64(RepeatWindow) {
		b.armRepeatLocked(uint64(RepeatWindow) - elapsed)
		return
	}
	b.flushRepeatLocked(now, time.Now())
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// appendLocked stores e in the ring. Once the ring is full it overwrites the
// oldest slot in O(1); the evicted record's strings become collectable.
func (b *Bus) appendLocked(e Entry) {
	b.sinceFile++
	if len(b.ring) < b.max {
		b.ring = append(b.ring, e)
		return
	}
	b.ring[b.head] = e
	b.head++
	if b.head == len(b.ring) {
		b.head = 0
	}
}

func (b *Bus) publishLocked(e Entry) {
	for _, sub := range b.subs {
		if sub.appID != "" && e.AppID != sub.appID && e.AppID != "" {
			continue
		}
		if sub.dropped > 0 {
			notice := Entry{
				TimeNS:    e.TimeNS,
				Component: "logbus",
				AppID:     sub.appID,
				Severity:  Warn.String(),
				Message:   fmt.Sprintf("%d log records were dropped because this reader fell behind", sub.dropped),
				wall:      e.wall,
			}
			select {
			case sub.ch <- notice:
				sub.dropped = 0
			default:
				sub.dropped++
				continue
			}
		}
		select {
		case sub.ch <- e:
		default:
			// Slow log consumers lose records rather than blocking the daemon;
			// the loss is reported to them on their next successful send.
			sub.dropped++
		}
	}
}

// enqueue queues an ordinary record without blocking. nextSeq is maintained
// under Bus.mu.
func (w *fileWriter) enqueue(r fileRecord) {
	w.nextSeq++
	r.seq = w.nextSeq
	select {
	case w.queue <- r:
	default:
		w.dropped.Add(1)
	}
}

// enqueueCritical queues a record that must reach the file before the next
// fsync. Its own bounded channel keeps a full ordinary queue from displacing
// it; the writer drains the ordinary records accepted before it (lower seq)
// and only then writes and syncs it. nextSeq is maintained under Bus.mu.
func (w *fileWriter) enqueueCritical(r fileRecord) {
	w.nextSeq++
	r.seq = w.nextSeq
	select {
	case w.critical <- r:
	default:
		w.dropped.Add(1)
	}
}

// Criticalf records an error that must reach the file before the machine is
// reset. It is the watchdog's last record: it goes on a separate bounded path
// so a full ordinary queue neither drops nor delays it, and the writer fsyncs
// after it and every record accepted before it. The call never blocks; with no
// file (or after Close) it is an ordinary in-memory record. Its preceding
// context uses the ordinary queue only while that queue has room, so context
// can never displace the critical record or an already accepted record.
func (b *Bus) Criticalf(component, appID, format string, args ...any) {
	now := time.Now()
	e := Entry{
		TimeNS:    b.clock.NowNS(),
		Component: component,
		AppID:     appID,
		Severity:  Error.String(),
		Message:   fmt.Sprintf(format, args...),
		wall:      now,
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.file != nil && !b.closed {
		if b.ctxN > 0 && b.sinceFile > 0 {
			b.queueContextLocked(e, 0)
		}
		b.appendLocked(e)
		b.sinceFile = 0
		b.file.enqueueCritical(fileRecord{e: e})
	} else {
		b.appendLocked(e)
	}
	b.publishLocked(e)
}

// run writes queued records in order. A context group (records with more
// set, then the record that ends it) is formatted into one buffer and written
// at once, so a rotation cannot separate an error from its context. It also
// reports, in the file, records dropped because the queue was full, and
// surfaces a rotation failure once in the file and the ring. A critical record
// is written after the ordinary records accepted before it and then fsynced.
func (w *fileWriter) run() {
	defer close(w.done)
	queue, critical := w.queue, w.critical
	for queue != nil || critical != nil || w.pending != nil {
		if w.pending != nil {
			r := *w.pending
			w.pending = nil
			w.write(r)
			continue
		}
		// Give a critical record priority: the ordinary queue can be full,
		// and the watchdog must not wait for a storm to drain.
		if critical != nil {
			select {
			case r, ok := <-critical:
				if !ok {
					critical = nil
					continue
				}
				if !w.drainAccepted(queue, r.seq) {
					queue = nil
				}
				w.writeCritical(r)
				continue
			default:
			}
		}
		if queue == nil && critical == nil {
			break
		}
		select {
		case r, ok := <-critical:
			if !ok {
				critical = nil
				continue
			}
			if !w.drainAccepted(queue, r.seq) {
				queue = nil
			}
			w.writeCritical(r)
		case r, ok := <-queue:
			if !ok {
				queue = nil
				continue
			}
			w.write(r)
		}
	}
	// A group cut short by Close (cannot happen: groups are queued under the
	// bus lock with their error) would still be written.
	w.flush()
}

// drainAccepted writes, in order, the ordinary records accepted before a
// critical record. It stops at the first record accepted after it, holding it
// pending so the critical record still fences the two streams. It reports
// whether the ordinary queue is still open.
func (w *fileWriter) drainAccepted(queue chan fileRecord, seq uint64) bool {
	if queue == nil {
		return true
	}
	for {
		select {
		case r, ok := <-queue:
			if !ok {
				return false
			}
			if r.seq > seq {
				w.pending = &r
				return true
			}
			w.write(r)
		default:
			return true
		}
	}
}

// write appends one ordinary record. A context group stays buffered until its
// final record, then is written in one go; after a completed group the writer
// reports drop and rotation conditions.
func (w *fileWriter) write(r fileRecord) {
	if w.beforeWrite != nil {
		w.beforeWrite()
	}
	w.buf = appendEntry(w.buf, r.e.wall, r.e)
	if r.more {
		return
	}
	w.flush()
	w.reportIssues()
}

// writeCritical writes the watchdog record after the ordinary records already
// accepted before it and then fsyncs it. This runs even when the ordinary
// queue is full because the record arrived on its own channel.
func (w *fileWriter) writeCritical(r fileRecord) {
	if w.beforeWrite != nil {
		w.beforeWrite()
	}
	w.buf = appendEntry(w.buf, r.e.wall, r.e)
	w.flush()
	w.reportIssues()
	w.sync()
}

// reportIssues reports, in the file, records dropped since the last completed
// group and a pending rotation failure; the latter is also surfaced once in
// the ring so the Log RPC shows why archives stopped.
func (w *fileWriter) reportIssues() {
	if n := w.dropped.Swap(0); n > 0 {
		now := time.Now()
		w.buf = appendEntry(w.buf, now, Entry{
			TimeNS:    w.bus.clock.NowNS(),
			Component: "logbus",
			Severity:  Warn.String(),
			Message:   fmt.Sprintf("%d log records were not written to this file because the writer fell behind", n),
		})
		w.flush()
	}
	if err := w.out.takeRotateError(); err != nil {
		// Rotation failures are surfaced once in the ring so the Log RPC and
		// the file both show why archives stopped; appending continues. The
		// warning describes the file itself, so it is written there whatever
		// FileMinLevel is: it is rare and explains an oversized file.
		now := time.Now()
		warn := Entry{
			TimeNS:    w.bus.clock.NowNS(),
			Component: "logbus",
			Severity:  Warn.String(),
			Message:   fmt.Sprintf("log rotation failed: %v; appending to %s without rotating", err, w.out.path),
			wall:      now,
		}
		w.buf = appendEntry(w.buf, now, warn)
		w.flush()
		w.bus.mu.Lock()
		w.bus.appendLocked(warn)
		// The warning is already in the file: it is not error context.
		w.bus.sinceFile = 0
		w.bus.publishLocked(warn)
		w.bus.mu.Unlock()
	}
}

func (w *fileWriter) flush() {
	if len(w.buf) == 0 {
		return
	}
	_, _ = w.out.Write(w.buf)
	if cap(w.buf) > 64<<10 {
		// Do not keep a buffer sized by one oversized group.
		w.buf = nil
		return
	}
	w.buf = w.buf[:0]
}

func (w *fileWriter) sync() {
	if w.out.f != nil {
		_ = w.out.f.Sync()
	}
	if w.afterSync != nil {
		w.afterSync()
	}
}

// appendEntry formats one file line; the format is unchanged by context
// records, which differ from their error only in their own severity.
func appendEntry(buf []byte, now time.Time, e Entry) []byte {
	return fmt.Appendf(buf, "%s %-5s %-14s %-28s %s\n",
		now.UTC().Format(time.RFC3339Nano), e.Severity, e.Component, e.AppID, e.Message)
}

func (b *Bus) Debugf(component, appID, format string, args ...any) {
	b.Log(component, appID, Debug, format, args...)
}
func (b *Bus) Infof(component, appID, format string, args ...any) {
	b.Log(component, appID, Info, format, args...)
}
func (b *Bus) Warnf(component, appID, format string, args ...any) {
	b.Log(component, appID, Warn, format, args...)
}
func (b *Bus) Errorf(component, appID, format string, args ...any) {
	b.Log(component, appID, Error, format, args...)
}

// Snapshot returns the retained entries, oldest first, with the given app
// filter applied. An empty appID means all entries; framework entries have an
// empty app ID and are included when filtering by app so diagnostics show
// surrounding context.
func (b *Bus) Snapshot(appID string) []Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Entry, 0, len(b.ring))
	keep := func(part []Entry) {
		for _, e := range part {
			if appID == "" || e.AppID == appID || e.AppID == "" {
				out = append(out, e)
			}
		}
	}
	keep(b.ring[b.head:])
	keep(b.ring[:b.head])
	return out
}

// Subscription receives entries as they are logged.
type Subscription struct {
	C    <-chan Entry
	id   int
	bus  *Bus
	once sync.Once
}

func (s *Subscription) Close() {
	s.once.Do(func() {
		s.bus.mu.Lock()
		if sub, ok := s.bus.subs[s.id]; ok {
			close(sub.ch)
			delete(s.bus.subs, s.id)
		}
		s.bus.mu.Unlock()
	})
}

func (b *Bus) Subscribe(appID string, buffer int) *Subscription {
	if buffer <= 0 {
		buffer = 64
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	ch := make(chan Entry, buffer)
	b.subs[b.nextID] = &subscriber{appID: appID, ch: ch}
	return &Subscription{C: ch, id: b.nextID, bus: b}
}

// FormatLine renders one record for CLI output.
func (e Entry) FormatLine() string {
	ts := time.Duration(e.TimeNS).Truncate(time.Millisecond)
	comp := e.Component
	if e.AppID != "" {
		comp = comp + "/" + e.AppID
	}
	return fmt.Sprintf("%10s  %-5s  %-40s %s", ts, e.Severity, comp, e.Message)
}
