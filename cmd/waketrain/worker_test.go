package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"capsulad/internal/audio"
	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/worker"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == worker.Command {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestTrainingWorkerReportsFailureAndCancels(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	opts := wakeword.TrainOptions{ID: "test", InputProcessing: audio.CaptureProcessingTap, NegativesPath: "/unused"}
	enrollment := wakeword.Enrollment{Takes: [][]int16{{10, 20}}}
	withDeadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	var progress bool
	model, err := worker.Train(withDeadline, exe, enrollment, opts, func(stage string, _ float64) {
		progress = progress || stage == "validate"
	})
	var failure *wakeword.TrainingFailure
	if model != nil || !progress || !errors.As(err, &failure) || !failure.HasCause(wakeword.CauseTooFewWordTakes) || len(failure.Takes) != 1 || failure.Takes[0].Index != 1 {
		t.Fatalf("progress=%v, model=%v, failure=%+v, err=%v", progress, model, failure, err)
	}
	ctx, cancel := context.WithCancel(withDeadline)
	defer cancel()
	model, err = worker.Train(ctx, exe, enrollment, opts, func(_ string, _ float64) { cancel() })
	if model != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled training returned model=%v, err=%v", model, err)
	}
}
