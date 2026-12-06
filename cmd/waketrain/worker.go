package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"

	"capsulad/internal/wakeword"
	"capsulad/internal/wakeword/worker"
)

func runWorker() error {
	en, opts, err := worker.ReadRequest(os.Stdin)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enc := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	opts.Progress = func(stage string, fraction float64) {
		mu.Lock()
		defer mu.Unlock()
		if err := enc.Encode(worker.Event{Stage: stage, Fraction: fraction}); err != nil {
			cancel()
		}
	}
	classifier, err := wakeword.Train(ctx, en, opts)
	if err != nil {
		var failure *wakeword.TrainingFailure
		if errors.As(err, &failure) {
			return enc.Encode(worker.Event{Failure: failure})
		}
		return err
	}
	raw, err := json.Marshal(classifier)
	if err != nil {
		return err
	}
	return enc.Encode(worker.Event{Classifier: raw})
}
