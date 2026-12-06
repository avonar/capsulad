package websecurity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const PasswordWorkerCommand = "_password-kdf"

// Only one password hash can use device-scale memory at a time.
var kdfMu sync.Mutex

type passwordJob struct {
	Password             []byte
	Salt                 []byte
	Time, Memory, KeyLen uint32
	Threads              uint8
}

func (j passwordJob) run() ([]byte, error) {
	if len(j.Password) > 1024 || len(j.Salt) != 16 || j.Time == 0 || j.Time > 3 ||
		j.Memory == 0 || j.Memory > 32*1024 || j.Threads == 0 || j.Threads > 2 || j.KeyLen != 32 {
		return nil, fmt.Errorf("invalid password hash parameters")
	}
	return argon2.IDKey(j.Password, j.Salt, j.Time, j.Memory, j.Threads, j.KeyLen), nil
}

// RunPasswordWorker handles one private request on inherited pipes. Neither
// the password nor the derived key goes through arguments, environment or disk.
func RunPasswordWorker(in io.Reader, out io.Writer) error {
	var job passwordJob
	decoder := json.NewDecoder(io.LimitReader(in, 4096))
	if err := decoder.Decode(&job); err != nil {
		return err
	}
	key, err := job.run()
	if err != nil {
		return err
	}
	_, err = out.Write(key)
	return err
}

func (s *Store) derivePassword(password string, salt []byte, rounds, memory uint32, threads uint8, keyLen uint32) ([]byte, error) {
	job := passwordJob{[]byte(password), salt, rounds, memory, keyLen, threads}
	kdfMu.Lock()
	defer kdfMu.Unlock()
	if s.opts.PasswordWorker == "" {
		return job.run()
	}
	input, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.opts.PasswordWorker, PasswordWorkerCommand)
	cmd.Env = []string{"GOMAXPROCS=2"}
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("password worker: %w", err)
	}
	if len(out) != int(keyLen) {
		return nil, fmt.Errorf("password worker returned an invalid key")
	}
	return out, nil
}
