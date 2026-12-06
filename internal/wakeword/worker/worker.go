// Package worker implements the local daemon-to-trainer protocol.
package worker

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"capsulad/internal/wakeword"
)

const Command = "_training-worker"

type request struct {
	Options wakeword.TrainOptions // Gob omits the process-local Progress callback.
	Counts  [4]int
}

type Event struct {
	Stage      string                    `json:",omitempty"`
	Fraction   float64                   `json:",omitempty"`
	Failure    *wakeword.TrainingFailure `json:",omitempty"`
	Classifier json.RawMessage           `json:",omitempty"`
}

func ReadRequest(in io.Reader) (wakeword.Enrollment, wakeword.TrainOptions, error) {
	decoder := gob.NewDecoder(in)
	var req request
	var en wakeword.Enrollment
	if err := decoder.Decode(&req); err != nil {
		return en, req.Options, err
	}
	remaining := 64
	for i, group := range []*[][]int16{&en.Takes, &en.Ambient, &en.Speech, &en.False} {
		n := req.Counts[i]
		if n < 0 || n > remaining {
			return en, req.Options, fmt.Errorf("invalid enrollment take count")
		}
		remaining -= n
		if n != 0 {
			*group = make([][]int16, n)
		}
		for j := range *group {
			if err := decoder.Decode(&(*group)[j]); err != nil {
				return en, req.Options, err
			}
		}
	}
	return en, req.Options, nil
}

func sendRequest(in io.WriteCloser, en wakeword.Enrollment, opts wakeword.TrainOptions) error {
	defer in.Close()
	enc := gob.NewEncoder(in)
	groups := [4][][]int16{en.Takes, en.Ambient, en.Speech, en.False}
	req := request{Options: opts}
	for i, group := range groups {
		req.Counts[i] = len(group)
	}
	if err := enc.Encode(req); err != nil {
		return err
	}
	for _, group := range groups {
		for _, take := range group {
			if err := enc.Encode(take); err != nil {
				return err
			}
		}
	}
	return nil
}

func Train(ctx context.Context, path string, en wakeword.Enrollment, opts wakeword.TrainOptions, progress func(string, float64)) (*wakeword.Classifier, error) {
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(workerCtx, path, Command)
	cmd.Env = []string{"GOGC=50"}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, &wakeword.TrainingFailure{Causes: []wakeword.FailureCause{wakeword.CauseConfiguration}, Detail: "wakeword training worker is not installed; install the matching capsulad core"}
		}
		return nil, fmt.Errorf("start wakeword trainer: %w", err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	}()
	if err := sendRequest(in, en, opts); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("send wakeword training input: %w", err)
	}
	dec := json.NewDecoder(out)
	for {
		var event Event
		if err := dec.Decode(&event); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("wakeword trainer ended without a result: %w", err)
		}
		if event.Stage != "" {
			progress(event.Stage, event.Fraction)
			continue
		}
		waitErr := cmd.Wait()
		waited = true
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if waitErr != nil {
			return nil, fmt.Errorf("wakeword trainer: %w", waitErr)
		}
		if event.Failure != nil {
			return nil, event.Failure
		}
		return wakeword.DecodeClassifier(event.Classifier)
	}
}
