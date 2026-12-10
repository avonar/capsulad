package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"capsulad/internal/firstparty"
	"capsulad/internal/updater"
)

func runUpdate(args []string, dataDir, socket string, jsonOut bool) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: capsulad-cli update check | apply VERSION | status")
	}
	dataDir = resolveDataDir(dataDir)
	socket = resolveSocket(dataDir, socket)
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return fmt.Errorf("usage: capsulad-cli update status")
		}
		s, err := updater.ReadStatus(dataDir)
		if err != nil {
			return err
		}
		return printJSON(s)
	case "check", "apply":
		canonical, err := filepath.Abs(filepath.Join(dataDir, "run", "hal.sock"))
		if err != nil {
			return err
		}
		requested, err := filepath.Abs(socket)
		if err != nil {
			return err
		}
		if requested != canonical {
			return fmt.Errorf("core update requires the managed socket %s", canonical)
		}
		if (args[0] == "check" && len(args) != 1) || (args[0] == "apply" && len(args) != 2) {
			return fmt.Errorf("usage: capsulad-cli update check | apply VERSION | status")
		}
		conn, err := updater.Dial(socket)
		if err != nil {
			return err
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		offer, err := updater.Check(ctx, conn, dataDir)
		if err != nil {
			return err
		}
		if args[0] == "check" {
			return printJSON(map[string]any{"current": offer.Current, "latest": offer.Latest, "available": offer.Available})
		}
		if !offer.Available || offer.Latest != args[1] {
			return fmt.Errorf("requested version is not the currently available update; run update check again")
		}
		s, err := updater.Start(dataDir, socket, args[1])
		if err != nil {
			return err
		}
		return printJSON(s)
	default:
		return fmt.Errorf("usage: capsulad-cli update check | apply VERSION | status")
	}
}

// runUpdateWorker is launched only by Start with the lock inherited as fd 3.
// The deployment itself remains the same transaction used by deploy.
func runUpdateWorker(args []string, dataDir, socket string) error {
	if len(args) != 2 || filepath.Dir(args[1]) != "/tmp" || !strings.HasPrefix(filepath.Base(args[1]), "capsulad-update-") {
		return fmt.Errorf("invalid update worker arguments")
	}
	lock := os.NewFile(3, "update lock")
	if lock == nil {
		return fmt.Errorf("missing update lock")
	}
	defer lock.Close()
	dir := resolveDataDir(dataDir)
	defer os.RemoveAll(args[1])
	conn, err := updater.Dial(resolveSocket(dir, socket))
	if err != nil {
		return err
	}
	defer conn.Close()
	deps := updateWorkerDeps{
		client:   firstparty.NewClient(),
		identity: func(ctx context.Context) (string, string, error) { return updater.Identity(ctx, conn, dir) },
		space: func(platform string, size int64) error {
			if _, err := selectDeployProfile(platform); err != nil {
				return err
			}
			free, known, err := freeSpace(args[1])
			if err != nil || !known {
				return fmt.Errorf("cannot determine update staging free space")
			}
			// The helper copy is already allocated. Reserve the archive, estimated
			// extracted tree and compressed rollback backup on the same tmpfs.
			need := uint64(size)*(1+uint64(extractionRatio)) + stagingReserve
			if free < need {
				return fmt.Errorf("update staging needs %s free for archive, extraction and rollback reserve; only %s available", mib(need), mib(free))
			}
			return nil
		},
		deploy: func(archive, platform, fromVersion, toVersion string) error {
			preflight := func(path string) error { return checkStagedRelease(path, args[0]) }
			gate := func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				board, running, err := updater.Identity(ctx, conn, dir)
				if err != nil {
					return fmt.Errorf("verify restarted daemon before accepting deployment: %w", err)
				}
				if board != platform {
					return fmt.Errorf("restarted daemon board %q does not match %q", board, platform)
				}
				if cmp, err := firstparty.CompareVersions(running, args[0]); err != nil || cmp != 0 {
					return fmt.Errorf("restarted daemon version %q does not match %q", running, args[0])
				}
				return nil
			}
			// Deployment owns a separate sibling staging directory. It preserves that
			// directory only when recovery needs it; the helper and archive can go.
			deployArgs := []string{archive, "-platform", platform, "-restart", "always", "-staging", "/tmp"}
			if fromVersion != "" {
				deployArgs = append(deployArgs, "-migration-from-version", fromVersion)
			}
			if toVersion != "" {
				deployArgs = append(deployArgs, "-migration-to-version", toVersion)
			}
			if err := runDeployWithCheck(deployArgs, dir, socket, preflight, gate); err != nil {
				return fmt.Errorf("deployment failed (rollback may have been attempted): %w", err)
			}
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return executeUpdate(ctx, dir, args[1], args[0], deps)
}

type updateWorkerDeps struct {
	client   *firstparty.Client
	identity func(context.Context) (string, string, error)
	space    func(string, int64) error
	deploy   func(archive, platform, fromVersion, toVersion string) error
}

func executeUpdate(ctx context.Context, dir, staging, version string, deps updateWorkerDeps) (result error) {
	s := updater.Status{State: "downloading", Version: version}
	defer func() {
		if result != nil {
			s.State = "failed"
			s.Error = result.Error()
			if err := updater.Store(dir, s); err != nil {
				fmt.Fprintf(os.Stderr, "record update failure: %v\n", err)
			}
		}
	}()
	if err := updater.Store(dir, s); err != nil {
		return err
	}
	platform, current, err := deps.identity(ctx)
	if err != nil {
		return err
	}
	offer, err := deps.client.Core(ctx, platform, current)
	if err != nil {
		return err
	}
	if !offer.Available || offer.Latest != version {
		return fmt.Errorf("release changed or is no longer an upgrade; run update check again")
	}
	if err := deps.space(platform, offer.File.Size()); err != nil {
		return err
	}
	archive := filepath.Join(staging, "bundle.tar.gz")
	if err := downloadUpdate(ctx, deps.client, offer.File, archive); err != nil {
		return fmt.Errorf("download verified release: %w", err)
	}
	s.State = "deploying"
	if err := updater.Store(dir, s); err != nil {
		return err
	}
	if err := deps.deploy(archive, platform, current, version); err != nil {
		return err
	}
	verifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runningPlatform, running, err := deps.identity(verifyCtx)
	if err != nil {
		return fmt.Errorf("deployment returned but running version could not be verified: %w", err)
	}
	if runningPlatform != platform {
		return fmt.Errorf("deployment returned but board identity changed from %q to %q", platform, runningPlatform)
	}
	if cmp, err := firstparty.CompareVersions(running, version); err != nil || cmp != 0 {
		return fmt.Errorf("deployment returned but running daemon version is %q, expected %q", running, version)
	}
	s.State = "succeeded"
	return updater.Store(dir, s)
}

// checkStagedRelease checks the daemon before stopping the managed service.
func checkStagedRelease(path, expected string) error {
	env, cleanup := probeEnv()
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-version")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("probe staged daemon version: %w", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 || fields[0] != "capsulad" {
		return fmt.Errorf("staged daemon returned an invalid version")
	}
	if cmp, err := firstparty.CompareVersions(fields[1], expected); err != nil || cmp != 0 {
		return fmt.Errorf("staged daemon version %q does not match release %q", fields[1], expected)
	}
	return nil
}

// downloadUpdate never leaves a partial or unverified archive available to deploy.
func downloadUpdate(ctx context.Context, client *firstparty.Client, file firstparty.PinnedFile, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = client.Download(ctx, file, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}
