package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"capsulad/internal/audio"
	"capsulad/internal/logbus"
	"capsulad/internal/settings"
	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/trainworker"
)

// negativesPath resolves the license-clean negative-training corpus. It ships
// separately from the daemon: training input, not a runtime requirement. The
// path is configurable because the corpus is large (tens of MiB) and /data is
// 78.5 MiB on the Mini; it normally lives outside the device until a training
// session.
func (d *Daemon) negativesPath() string {
	if d.cfg.WakewordNegatives != "" {
		return d.cfg.WakewordNegatives
	}
	return filepath.Join(d.cfg.DataDir, "wakeword", "negatives.bin")
}

// wakeTrainMu serializes on-device fits. Two concurrent trainings would exceed
// the Mini's memory long before either finished, so the second caller is
// rejected instead of queued. Deleting a model takes the same lock: the file a
// running fit is about to install must not be removed underneath it.
var wakeTrainMu sync.Mutex

// errWakeTrainingBusy marks a delete refused because a fit owns the training
// lock. It is a precondition of the device's state, not a bad request, so the
// RPC layer maps it to FAILED_PRECONDITION instead of INVALID_ARGUMENT.
var errWakeTrainingBusy = errors.New("training is running")

// trainStageLog explains each enrollment stage in the browser log. The stages
// come from wakeword.Train; unknown stages are still reported verbatim.
var trainStageLog = map[string]string{
	"load":      "reading the selected takes",
	"validate":  "validating takes and rejecting silent or clipped ones",
	"prepare":   "finding the word and building train, tuning and final-test splits",
	"augment":   "augmenting speed, gain, room noise and preceding speech",
	"embed":     "extracting 96-dimensional embeddings on the device",
	"negatives": "loading the license-clean negative corpus",
	"train":     "fitting the embedding classifier",
	"calibrate": "calibrating the threshold on held-out recordings",
	"finaltest": "checking held-out words and false activations",
	"install":   "installing the classifier and restarting detection",
}

// trainStageRange maps an enrollment stage's own 0..1 fraction into the whole
// job, so the browser progress bar advances monotonically instead of resetting
// when each stage starts.
var trainStageRange = map[string][2]float64{
	"load":      {0.00, 0.02},
	"validate":  {0.02, 0.10},
	"prepare":   {0.10, 0.18},
	"augment":   {0.18, 0.30},
	"embed":     {0.30, 0.58},
	"negatives": {0.58, 0.62},
	"train":     {0.62, 0.82},
	"calibrate": {0.82, 0.92},
	"finaltest": {0.92, 0.96},
	"install":   {0.96, 0.99},
}

// TrainWakeword trains and installs one classifier from the explicitly selected
// takes. Training and the quality gates run on the device, in a short-lived
// child process so the fit's peak memory and CPU leave the daemon with it
// (fitWakewordInWorker); nothing is uploaded.
//
// sel.ModelID selects the target: empty creates a new word with a fresh id, an
// existing id replaces exactly that artifact. Every other artifact, including
// its enablement and calibration, is left byte-identical: installing one word
// never re-gates another. The artifact is written only after Train returns a
// gated classifier and the install's final cancellation check passes, so a
// failed or cancelled run leaves the previous artifact untouched. Cancellation
// that lands after the atomic commit cannot undo the install: that run reports
// success because the model is live.
func (d *Daemon) TrainWakeword(ctx context.Context, sel trainSelection, progress func(stage string, fraction float64)) (*wakeword.Classifier, error) {
	if !wakeTrainMu.TryLock() {
		return nil, fmt.Errorf("training is already running; wait for it to finish")
	}
	defer wakeTrainMu.Unlock()
	if err := d.requireFreeSpace("training"); err != nil {
		return nil, err
	}
	valid, _ := d.rescanWakewords()
	modelID := trimModelID(sel.ModelID)
	if modelID == "" {
		modelID = d.newWakewordID(valid)
	} else if err := wakeword.ValidateModelID(modelID); err != nil {
		return nil, &wakeword.TrainingFailure{
			Causes: []wakeword.FailureCause{wakeword.CauseInvalidRequest},
			Detail: err.Error(),
		}
	}
	// Refuse a ninth artifact before the expensive fit. The settings layer caps
	// the per-word list at MaxWakewordBindings, so an extra file could never be
	// named by a binding and would just sit in the store unselectable.
	if !wakewordInstalled(valid, modelID) && len(valid) >= settings.MaxWakewordBindings {
		return nil, &wakeword.TrainingFailure{
			Causes: []wakeword.FailureCause{wakeword.CauseConfiguration},
			Detail: fmt.Sprintf("all %d wakeword slots are in use; delete a word before training another",
				settings.MaxWakewordBindings),
		}
	}
	if progress == nil {
		progress = func(string, float64) {}
	}
	var lastFraction float64
	var reportMu sync.Mutex
	report := func(stage string, fraction float64) {
		reportMu.Lock()
		defer reportMu.Unlock()
		if fraction < 0 {
			fraction = 0
		} else if fraction > 1 {
			fraction = 1
		}
		bounds, ok := trainStageRange[stage]
		lo, hi := bounds[0], bounds[1]
		if !ok {
			lo, hi = 0, 1
		}
		value := lo + (hi-lo)*fraction
		if value < lastFraction {
			value = lastFraction
		}
		lastFraction = value
		progress(stage, value)
	}
	report("load", 0)
	sel.Display = trimModelID(sel.Display)
	opts, raw, err := d.fitWakewordInWorker(ctx, sel, modelID, report)
	if err != nil {
		return nil, err
	}
	// The child's file is untrusted input: it must load through the normal
	// artifact loader and describe exactly the word this request trained.
	clf, err := acceptTrainedArtifact(raw, opts)
	if err != nil {
		return nil, err
	}
	// A cancelled browser request is a failure: do not install its result.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report("install", 1)
	// installClassifier gates the atomic commit on ctx itself: cancellation
	// during its validation/engine build or immediately before the rename
	// leaves every installed artifact untouched. If the commit wins that race
	// the classifier is installed, so returning success is the truthful outcome
	// even when a late cancellation has already detached the browser stream.
	// The installed bytes are the validated bytes the child wrote, so the
	// artifact is exactly what an in-process fit would have encoded.
	if err := d.installClassifier(ctx, clf, raw); err != nil {
		return nil, err
	}
	return clf, nil
}

// wakeTrainCommand starts the training child. Production re-executes the
// daemon's own image; tests substitute the test binary.
var wakeTrainCommand = trainworker.SelfCommand

// wakeTrainGeneration numbers training runs. The child echoes its run's number
// and a result for any other run is discarded, so output from an old child can
// never be installed by a newer run.
var wakeTrainGeneration atomic.Uint64

// wakeTrainTimeout is the daemon's own bound on one training child, behind the
// Web UI's 30-minute request bound, so a wedged child cannot hold the training
// lock when a client never cancels.
var wakeTrainTimeout = 45 * time.Minute

// wakeTrainDirPrefix names the per-run private directory under the run dir
// that receives the child's artifact.
const wakeTrainDirPrefix = "wakeword-train-"

// fitWakewordInWorker loads the selection exactly as before, then runs the fit
// in a short-lived child process and returns the options it trained with and
// the artifact bytes it wrote. The daemon keeps every decision that touches
// device state; the child sees only the decoded takes and the options.
//
// Every terminal path — success, refusal, cancellation, client disconnect,
// daemon shutdown, timeout, a crashed or OOM-killed child — returns only after
// the child is reaped and its private directory is removed.
func (d *Daemon) fitWakewordInWorker(ctx context.Context, sel trainSelection, modelID string, report func(string, float64)) (wakeword.TrainOptions, []byte, error) {
	en, inputs, err := d.loadSelection(sel)
	if err != nil {
		return wakeword.TrainOptions{}, nil, err
	}
	report("load", 1)
	seed := sel.Seed
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	// Trimmed so the language the artifact records is the one validated
	// below; a blank language means the daemon default.
	language := strings.TrimSpace(sel.Language)
	if language == "" {
		language = "ru"
	}
	opts := wakeword.TrainOptions{
		ID:                modelID,
		Display:           sel.Display,
		Language:          language,
		Seed:              seed,
		NegativesPath:     d.negativesPath(),
		InputProcessing:   inputs.Tap,
		RawTakesConverted: inputs.RawTakesConverted,
	}
	command, err := wakeTrainCommand()
	if err != nil {
		return opts, nil, &wakeword.TrainingFailure{Causes: []wakeword.FailureCause{wakeword.CauseInternal},
			Detail: "cannot locate the daemon executable for the training process: " + err.Error()}
	}
	dir, err := d.wakeTrainDir()
	if err != nil {
		return opts, nil, err
	}
	defer os.RemoveAll(dir)

	runCtx, cancel := context.WithTimeout(ctx, wakeTrainTimeout)
	defer cancel()
	if d.ctx != nil {
		// Daemon shutdown ends the run like a cancellation.
		stop := context.AfterFunc(d.ctx, cancel)
		defer stop()
	}
	generation := wakeTrainGeneration.Add(1)
	var limits trainworker.Limits
	if d.cfg.Profile != nil {
		t := d.cfg.Profile.WakewordTraining
		limits = trainworker.Limits{HeapLimitMB: t.HeapLimitMB, GCPercent: t.GCPercent, MaxProcs: t.MaxProcs,
			Nice: t.Nice, Batch: t.Batch, OOMScoreAdj: t.OOMScoreAdj}
	}
	job := trainworker.NewJob(generation, filepath.Join(dir, "classifier.json"), limits, opts, en)
	d.logWakeword(logbus.Info, "training %s in a separate process (run %d)", modelID, generation)
	out, err := trainworker.Run(runCtx, command, job, en, trainworker.Hooks{
		Progress: report,
		Log: func(level, message string) {
			if level == "warn" {
				d.logWakeword(logbus.Warn, "%s", message)
			} else {
				d.logWakeword(logbus.Info, "%s", message)
			}
		},
	})
	d.logWakeword(logbus.Info, "training process for %s finished: %s", modelID, out.Usage)
	if err != nil {
		var failure *wakeword.TrainingFailure
		if errors.As(err, &failure) && failure.Cause() == wakeword.CauseInternal {
			d.logWakeword(logbus.Warn, "training %s failed: %v", modelID, err)
		}
		// A run the daemon ended for shutdown or its own timeout reports why,
		// even though the request itself is still live.
		if ctx.Err() == nil && runCtx.Err() != nil {
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return opts, nil, fmt.Errorf("training process exceeded %v: %w", wakeTrainTimeout, context.DeadlineExceeded)
			}
			return opts, nil, fmt.Errorf("daemon stopping: %w", context.Canceled)
		}
		return opts, nil, err
	}
	if wakeTrainGeneration.Load() != generation {
		return opts, nil, &wakeword.TrainingFailure{Causes: []wakeword.FailureCause{wakeword.CauseInternal},
			Detail: "a newer training run started; this run's result was discarded"}
	}
	return opts, out.Artifact, nil
}

// wakeTrainDir creates the private directory for one run's artifact under the
// run dir, after removing what a crashed daemon may have left behind. The
// training lock is held, so no other run owns a directory there.
func (d *Daemon) wakeTrainDir() (string, error) {
	base := d.cfg.RunDir
	if base == "" {
		base = filepath.Join(d.cfg.DataDir, "run")
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	if stale, err := filepath.Glob(filepath.Join(base, wakeTrainDirPrefix+"*")); err == nil {
		for _, path := range stale {
			_ = os.RemoveAll(path)
		}
	}
	return os.MkdirTemp(base, wakeTrainDirPrefix)
}

// acceptTrainedArtifact validates the child's artifact through the same
// loader every start-up uses, refuses fields the format does not define, and
// requires that it describes exactly the word, language and capture policy the
// daemon asked for and carries the gate certificate a passing fit records.
func acceptTrainedArtifact(raw []byte, opts wakeword.TrainOptions) (*wakeword.Classifier, error) {
	refuse := func(format string, args ...any) error {
		return &wakeword.TrainingFailure{Causes: []wakeword.FailureCause{wakeword.CauseInternal},
			Detail: "the training process produced an unusable classifier: " + fmt.Sprintf(format, args...)}
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	var probe wakeword.Classifier
	if err := strict.Decode(&probe); err != nil {
		return nil, refuse("%v", err)
	}
	clf, err := wakeword.DecodeClassifier(raw)
	if err != nil {
		return nil, refuse("%v", err)
	}
	if clf.ID != opts.ID || clf.Display != opts.Display || clf.Language != opts.Language {
		return nil, refuse("it describes %q (%q, %s), expected %q (%q, %s)",
			clf.ID, clf.Display, clf.Language, opts.ID, opts.Display, opts.Language)
	}
	if tap, declared := clf.InputProcessingTap(); !declared || tap != opts.InputProcessing {
		return nil, refuse("it declares capture tap %q, expected %q", tap, opts.InputProcessing)
	}
	if _, ok := clf.GateReport(); !ok {
		return nil, refuse("it carries no quality-gate certificate")
	}
	return clf, nil
}

// logWakeword logs under the wakeword component; daemons built by tests may
// have no log bus.
func (d *Daemon) logWakeword(level logbus.Level, format string, args ...any) {
	if d.logs != nil {
		d.logs.Log("wakeword", "", level, format, args...)
	}
}

// classifierGate returns the model's training certificate for the model list,
// or nil when the artifact predates it.
func classifierGate(clf *wakeword.Classifier) *wakeword.GateReport {
	if report, ok := clf.GateReport(); ok {
		return &report
	}
	return nil
}

// restartWakewordEngine replaces the running ensemble after an install or a
// delete. Rebuilding the shared frontend and re-subscribing costs the whole
// ensemble about two seconds of warm-up before any word can score again; a
// per-word enable toggle or rebinding does not restart anything.
func (d *Daemon) restartWakewordEngine() {
	if d.wakeCancel != nil {
		d.wakeCancel()
		d.wakeCancel = nil
	}
	d.startWakewordEngine()
}

// assistantAudioActive reports whether an app a detection could address
// currently holds a capture or playback stream. Detection pauses while one
// does, so the device cannot hear its own output and re-trigger itself.
func (d *Daemon) assistantAudioActive() bool { return d.voiceAudioActive() }

// buildWakewordEngine constructs the shared-frontend ensemble over every valid
// artifact. A returned error detail means no inference may run: the words stay
// listed but unavailable, because scoring undeclared audio would be a silent
// policy violation.
func (d *Daemon) buildWakewordEngine(valid []wakeword.StoredModel) (*wakeword.Ensemble, string, string) {
	if len(valid) == 0 {
		return nil, "", ""
	}
	classifiers := make([]*wakeword.Classifier, 0, len(valid))
	for _, stored := range valid {
		classifiers = append(classifiers, stored.Classifier)
	}
	engine, err := wakeword.NewEnsemble(classifiers)
	if err != nil {
		d.logs.Errorf("wakeword", "", "ensemble: %v", err)
		return nil, "", err.Error()
	}
	// Inference consumes the same declared cleanup as application capture and
	// enrollment. Raw audio is not an accepted detection path: if the profile is
	// unavailable, fail closed and say so rather than score the vendor tap under
	// an unverified calibration.
	tap := d.captureTap()
	if tap == "" {
		d.logs.Errorf("wakeword", "", "capture preprocessing %q is unavailable; inference not started (raw audio is not an accepted detection path)", audio.CaptureProcessingTap)
		return nil, "", fmt.Sprintf("capture preprocessing %q is unavailable", audio.CaptureProcessingTap)
	}
	for _, stored := range valid {
		clf := stored.Classifier
		if declared, ok := clf.InputProcessingTap(); !ok {
			d.logs.Warnf("wakeword", "", "model %s has no input_audio provenance: it was trained on the physical raw tap, detection now runs on %s, so its calibrated threshold is unverified; detection stays enabled, retrain when convenient",
				clf.ID, tap)
		} else if declared != tap {
			d.logs.Warnf("wakeword", "", "model %s declares capture tap %q but the runtime delivers %q; threshold calibration is unverified; detection stays enabled",
				clf.ID, declared, tap)
		}
	}
	return engine, tap, ""
}

// startWakewordEngine installs the ensemble over every trained artifact. Without
// an artifact nothing is advertised and no audio is analysed: the framework does
// not pretend to detect a keyword it does not have.
func (d *Daemon) startWakewordEngine() {
	valid, invalid := d.rescanWakewords()
	engine, tap, detail := d.buildWakewordEngine(valid)
	// Remember why detection cannot run, so a later settings refresh does not
	// advertise a word as available while nothing scores.
	d.wkArtifacts.mu.Lock()
	d.wkArtifacts.unavailable = detail
	d.wkArtifacts.mu.Unlock()
	// The advertised list is applied even when no engine starts, so the setup
	// page can explain an unusable artifact and a per-word toggle always has an
	// authoritative state to edit.
	d.applyWakewordModels(valid, invalid, detail)
	if engine == nil {
		return
	}
	// Training records from the same capture tap. Suppress detections during a
	// take so saying the word cannot start assistant capture/playback inside it.
	d.wake.SetGate(func() bool {
		d.wkSampleMu.Lock()
		recording := d.recording
		d.wkSampleMu.Unlock()
		return !recording && !d.voiceAudioActive()
	})
	specs := make([]wakeword.DetectionSpec, 0, len(valid))
	for _, stored := range valid {
		specs = append(specs, wakeword.DetectionSpec{
			ModelID:   stored.ID,
			Threshold: stored.Classifier.Threshold,
		})
	}
	frames, cancel := d.audio.SubscribeFrames(16)
	// Two consecutive 80 ms windows above a word's calibrated threshold match the
	// policy training validated that model against. The cooldown is global: one
	// utterance must not activate two words.
	runner := wakeword.NewEnsembleRunner(d.wake, engine, specs, wakeword.RunnerOptions{
		MinConsecutive: 2, Trace: d.cfg.WakewordTrace, ProcessingTap: tap,
	})
	stop := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	d.wakeCancel = func() {
		once.Do(func() {
			close(stop)
			cancel()
			<-done
		})
	}
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case frame, ok := <-frames:
				if !ok {
					return
				}
				// Cancellation closes a buffered subscription. Do not drain old
				// audio into a replaced ensemble or overlap the two runners.
				select {
				case <-stop:
					return
				default:
				}
				runner.HandleFrame(frame)
			}
		}
	}()
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ModelID)
		d.logs.Infof("wakeword", "", "classifier %s ready (threshold=%.2f)", spec.ModelID, spec.Threshold)
	}
	d.logs.Infof("wakeword", "", "detection running for %d word(s) over one shared frontend", len(specs))
}

// InstallClassifier validates a fully trained classifier and atomically replaces
// that word's artifact. Callers must only pass a classifier that came out of a
// successful Train, whose quality gates ran on held-out recordings.
//
// ctx is the training request's lifetime, not an installation budget: it is
// checked after the expensive validation/ensemble-build work and again by
// writeClassifier immediately before the atomic rename. A cancellation that wins
// either check leaves every installed artifact and the running ensemble
// untouched. Once the rename commits, the install is complete and the engine is
// restarted even if the request has gone away in the meantime; the persisted
// artifact and the running detection must never disagree.
func (d *Daemon) InstallClassifier(ctx context.Context, clf *wakeword.Classifier) error {
	return d.installClassifier(ctx, clf, nil)
}

// installClassifier installs clf. raw, when non-nil, is the already validated
// encoding of clf to write byte for byte (the training child's artifact);
// otherwise clf is encoded here.
func (d *Daemon) installClassifier(ctx context.Context, clf *wakeword.Classifier, raw []byte) error {
	if clf == nil {
		return fmt.Errorf("no classifier to install")
	}
	if err := clf.Validate(); err != nil {
		return err
	}
	if err := wakeword.ValidateModelID(clf.ID); err != nil {
		return err
	}
	// Building the ensemble that will run after the rename proves the artifact
	// is runnable on this device and that the other words still coexist with it,
	// before any file is touched.
	valid, _ := d.rescanWakewords()
	classifiers := make([]*wakeword.Classifier, 0, len(valid)+1)
	for _, stored := range valid {
		if stored.ID == clf.ID {
			continue
		}
		classifiers = append(classifiers, stored.Classifier)
	}
	classifiers = append(classifiers, clf)
	if _, err := wakeword.NewEnsemble(classifiers); err != nil {
		return fmt.Errorf("classifier is not runnable on this device: %w", err)
	}
	// The validation and engine build above are the costly preparation; a
	// browser cancellation that arrived while they ran must not install.
	if err := ctx.Err(); err != nil {
		return err
	}
	if raw == nil {
		encoded, err := json.Marshal(clf)
		if err != nil {
			return fmt.Errorf("encode classifier: %w", err)
		}
		raw = encoded
	}
	// Capture whether this replaces an artifact *before* the write, so the
	// durable list can tell "new word" from "retrained word". Checking after the
	// atomic rename would always find the file and treat a new word as an
	// existing one, leaving it live under legacy semantics.
	storeTarget := d.classifierPath(clf.ID)
	replacing := false
	if _, err := os.Stat(storeTarget); err == nil {
		replacing = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check installed artifact %s: %w", storeTarget, err)
	}
	if err := d.writeClassifier(ctx, clf.ID, raw); err != nil {
		return err
	}
	// The new artifact is committed. Refresh the installed set and keep the
	// durable per-word list containing every installed word; a new word starts
	// disabled and no other word is re-gated.
	freshID := clf.ID
	if replacing {
		// An in-place retrain keeps its entry and its binding.
		freshID = ""
	}
	d.invalidateWakewords()
	valid, _ = d.rescanWakewords()
	d.materializeWakewords(installedWakewordIDs(valid), freshID)
	d.restartWakewordEngine()
	return nil
}

// writeClassifier atomically replaces one artifact. The previous file stays
// readable until the fully written temporary file is renamed over it, so a failed
// write or a crash mid-write cannot leave a half model installed. Cancellation is
// checked after the temporary file exists but before the rename, so a cancel that
// lands during preparation removes the temporary file and keeps the previous
// artifact installed.
func (d *Daemon) writeClassifier(ctx context.Context, id string, raw []byte) error {
	if err := wakeword.ValidateModelID(id); err != nil {
		return err
	}
	store := d.wakewordStore()
	if err := os.MkdirAll(store.Dir(), 0o755); err != nil {
		return err
	}
	target := store.Path(id)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// DeleteWakewordClassifier removes one trained word: its artifact and, when the
// durable list is authoritative, its entry. Recordings are global training data
// and are never deleted here. The artifact of every other word stays
// byte-identical.
func (d *Daemon) DeleteWakewordClassifier(modelID string) error {
	id := trimModelID(modelID)
	if err := wakeword.ValidateModelID(id); err != nil {
		return err
	}
	// A running fit may be about to install this id; refuse instead of racing it.
	if !wakeTrainMu.TryLock() {
		return fmt.Errorf("%w; delete the wakeword after it finishes", errWakeTrainingBusy)
	}
	defer wakeTrainMu.Unlock()
	store := d.wakewordStore()
	if err := store.Delete(id); err != nil {
		return err
	}
	d.invalidateWakewords()
	valid, _ := d.rescanWakewords()
	d.materializeWakewords(installedWakewordIDs(valid), "")
	d.restartWakewordEngine()
	d.logs.Infof("wakeword", "", "classifier %s deleted; recordings were kept", id)
	return nil
}
