// Package trainworker runs one wake-word training in a short-lived child
// process, so the fit's peak heap, its GC pressure and its four busy cores live
// in a process that exits (returning every page to the kernel) instead of in
// the always-on daemon that also carries audio, LEDs and the watchdog beat.
//
// The child is normally the daemon's own executable re-executed with the
// hidden argument Arg; nothing new is packaged or deployed and the two sides
// cannot be version-skewed. The parent decides everything that touches device
// state: it validates the selection, loads and preprocesses the takes, picks a
// private output path and, afterwards, validates and installs the artifact. The
// child only runs wakeword.Train on exactly the inputs it is handed and writes
// the classifier to the output path. It opens no socket, no hardware, no
// settings store and no model store.
//
// # Protocol
//
// stdin carries one job: a little-endian uint32 header length, the JSON Job
// header, then every take's PCM as little-endian int16 in partition order
// (Takes, Ambient, Speech, False), each take's length given by the header. The
// parent keeps stdin open afterwards; it is the child's lifeline. EOF (the
// parent closed it or died) cancels the training and the child exits.
//
// stdout carries newline-delimited JSON Events: progress (the stage and the
// stage-local 0..1 fraction exactly as wakeword.Train reported them), log
// (human-readable diagnostics at info or warn) and exactly one terminal
// result. stderr is not part of the protocol: only the Go runtime writes there
// (panics, fatal out-of-memory), and the parent routes it to its log.
package trainworker

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"capsulad/internal/wakeword"
)

// Arg is the hidden first argument that turns the daemon executable into a
// training worker. It is dispatched before any daemon initialisation.
const Arg = "__capsulad_wakeword_train"

// ProcessName is the child's argv[0], so ps and top identify it.
const ProcessName = "capsulad-wakeword-train"

// ProtocolVersion is bumped when the job or event shape changes. Parent and
// child are the same executable in production, so a mismatch means a test or
// deployment fault and is refused.
const ProtocolVersion = 1

// Bounds on one job. The daemon itself admits at most 64 takes of at most ten
// seconds; the child refuses anything larger instead of allocating it.
const (
	MaxTakes          = 64
	maxTakeSamples    = 60 * 16000
	maxTotalSamples   = 32 << 20 // 64 MiB of PCM
	maxHeaderBytes    = 1 << 20
	maxEventLineBytes = 1 << 20
	// MaxArtifactBytes bounds the classifier file the parent reads back. A
	// version-3 artifact is about 130 KB of JSON.
	MaxArtifactBytes = 4 << 20
)

// Limits shapes the child's resources. The values come from the board profile
// through the composition root; zero leaves the runtime or kernel default.
type Limits struct {
	// HeapLimitMB is the child's soft Go heap limit (debug.SetMemoryLimit).
	HeapLimitMB int `json:"heap_limit_mb"`
	// GCPercent is the child's GC target (debug.SetGCPercent); 0 keeps 100.
	GCPercent int `json:"gc_percent"`
	// MaxProcs caps GOMAXPROCS; 0 uses every core.
	MaxProcs int `json:"max_procs"`
	// Nice is the CPU niceness applied to every thread of the child (0..19).
	Nice int `json:"nice"`
	// Batch selects SCHED_BATCH on Linux for every thread of the child.
	Batch bool `json:"batch"`
	// OOMScoreAdj raises the child's oom_score_adj on Linux (0..1000) so the
	// kernel OOM killer picks the training before the daemon.
	OOMScoreAdj int `json:"oom_score_adj"`
}

// Job is the header of one training request. Its option fields map one to one
// onto wakeword.TrainOptions (see Options).
type Job struct {
	Version    int    `json:"version"`
	Generation uint64 `json:"generation"`
	// Output is the path the child creates (exclusively) for the classifier.
	Output string `json:"output"`
	Limits Limits `json:"limits"`

	ID                string `json:"id"`
	Display           string `json:"display"`
	Language          string `json:"language"`
	Seed              uint64 `json:"seed"`
	NegativesPath     string `json:"negatives_path"`
	InputProcessing   string `json:"input_processing"`
	RawTakesConverted int    `json:"raw_takes_converted"`

	// Per-take sample counts; the PCM follows the header in this order.
	Takes   []int `json:"takes"`
	Ambient []int `json:"ambient"`
	Speech  []int `json:"speech"`
	False   []int `json:"false"`
}

// NewJob describes opts and en as a job. Progress is not part of a job: the
// child reports progress as events.
func NewJob(generation uint64, output string, limits Limits, opts wakeword.TrainOptions, en wakeword.Enrollment) Job {
	return Job{
		Version: ProtocolVersion, Generation: generation, Output: output, Limits: limits,
		ID: opts.ID, Display: opts.Display, Language: opts.Language, Seed: opts.Seed,
		NegativesPath: opts.NegativesPath, InputProcessing: opts.InputProcessing,
		RawTakesConverted: opts.RawTakesConverted,
		Takes:             lengths(en.Takes), Ambient: lengths(en.Ambient),
		Speech: lengths(en.Speech), False: lengths(en.False),
	}
}

// Options returns the training options the job describes, without Progress.
func (j Job) Options() wakeword.TrainOptions {
	return wakeword.TrainOptions{
		ID: j.ID, Display: j.Display, Language: j.Language, Seed: j.Seed,
		NegativesPath: j.NegativesPath, InputProcessing: j.InputProcessing,
		RawTakesConverted: j.RawTakesConverted,
	}
}

func lengths(takes [][]int16) []int {
	if len(takes) == 0 {
		return nil
	}
	out := make([]int, len(takes))
	for i, pcm := range takes {
		out[i] = len(pcm)
	}
	return out
}

// WriteJob writes the header and the takes' PCM. It streams the samples
// through a small buffer, so the parent never holds a second copy of the
// enrollment audio.
func WriteJob(w io.Writer, job Job, en wakeword.Enrollment) error {
	header, err := json.Marshal(job)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(w, 32<<10)
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], uint32(len(header)))
	if _, err := bw.Write(size[:]); err != nil {
		return err
	}
	if _, err := bw.Write(header); err != nil {
		return err
	}
	var sample [2]byte
	for _, part := range [][][]int16{en.Takes, en.Ambient, en.Speech, en.False} {
		for _, pcm := range part {
			for _, v := range pcm {
				binary.LittleEndian.PutUint16(sample[:], uint16(v))
				if _, err := bw.Write(sample[:]); err != nil {
					return err
				}
			}
		}
	}
	return bw.Flush()
}

// ReadJob reads exactly one job and leaves r positioned after it, so the
// caller can keep reading r as the lifeline.
func ReadJob(r io.Reader) (Job, wakeword.Enrollment, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("read job header length: %w", err)
	}
	n := binary.LittleEndian.Uint32(size[:])
	if n == 0 || n > maxHeaderBytes {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("job header is %d bytes", n)
	}
	header := make([]byte, n)
	if _, err := io.ReadFull(r, header); err != nil {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("read job header: %w", err)
	}
	var job Job
	if err := json.Unmarshal(header, &job); err != nil {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("decode job header: %w", err)
	}
	if job.Version != ProtocolVersion {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("job protocol version %d, want %d", job.Version, ProtocolVersion)
	}
	if job.Output == "" {
		return Job{}, wakeword.Enrollment{}, errors.New("job names no output path")
	}
	count := len(job.Takes) + len(job.Ambient) + len(job.Speech) + len(job.False)
	if count > MaxTakes {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("job has %d takes, more than %d", count, MaxTakes)
	}
	total := 0
	for _, part := range [][]int{job.Takes, job.Ambient, job.Speech, job.False} {
		for _, samples := range part {
			if samples < 0 || samples > maxTakeSamples {
				return Job{}, wakeword.Enrollment{}, fmt.Errorf("take of %d samples is out of range", samples)
			}
			total += samples
		}
	}
	if total > maxTotalSamples {
		return Job{}, wakeword.Enrollment{}, fmt.Errorf("job carries %d samples, more than %d", total, maxTotalSamples)
	}
	br := bufio.NewReaderSize(r, 32<<10)
	read := func(counts []int) ([][]int16, error) {
		if len(counts) == 0 {
			return nil, nil
		}
		out := make([][]int16, len(counts))
		var sample [2]byte
		for i, samples := range counts {
			pcm := make([]int16, samples)
			for k := range pcm {
				if _, err := io.ReadFull(br, sample[:]); err != nil {
					return nil, fmt.Errorf("read take PCM: %w", err)
				}
				pcm[k] = int16(binary.LittleEndian.Uint16(sample[:]))
			}
			out[i] = pcm
		}
		return out, nil
	}
	var en wakeword.Enrollment
	var err error
	if en.Takes, err = read(job.Takes); err != nil {
		return Job{}, wakeword.Enrollment{}, err
	}
	if en.Ambient, err = read(job.Ambient); err != nil {
		return Job{}, wakeword.Enrollment{}, err
	}
	if en.Speech, err = read(job.Speech); err != nil {
		return Job{}, wakeword.Enrollment{}, err
	}
	if en.False, err = read(job.False); err != nil {
		return Job{}, wakeword.Enrollment{}, err
	}
	// The bufio reader may have consumed bytes past the job; the parent writes
	// nothing after it, so anything buffered here is a protocol violation.
	if br.Buffered() > 0 {
		return Job{}, wakeword.Enrollment{}, errors.New("unexpected data after the job")
	}
	return job, en, nil
}

// Event types on the child's stdout.
const (
	EventProgress = "progress"
	EventLog      = "log"
	EventResult   = "result"
)

// Result statuses.
const (
	// StatusTrained: the classifier was written to Job.Output.
	StatusTrained = "trained"
	// StatusRefused: training refused; Failure carries the structured reason.
	StatusRefused = "refused"
	// StatusError: an unstructured trainer error; Error carries its text.
	StatusError = "error"
)

// Event is one line on the child's stdout.
type Event struct {
	Type string `json:"type"`
	// Progress.
	Stage    string  `json:"stage,omitempty"`
	Fraction float64 `json:"fraction,omitempty"`
	// Log.
	Level   string `json:"level,omitempty"`
	Message string `json:"message,omitempty"`
	// Result.
	Result *Result `json:"result,omitempty"`
}

// Result is the child's terminal report.
type Result struct {
	Generation uint64                    `json:"generation"`
	Status     string                    `json:"status"`
	Failure    *wakeword.TrainingFailure `json:"failure,omitempty"`
	Error      string                    `json:"error,omitempty"`
	// SHA256 and Size describe the artifact bytes the child wrote, so the
	// parent can tell a complete file from a truncated or replaced one.
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	// PeakRSSKB is the child's own high-water resident set (Linux VmHWM), 0
	// where unknown. It is diagnostics, not a contract.
	PeakRSSKB int64 `json:"peak_rss_kb,omitempty"`
}
