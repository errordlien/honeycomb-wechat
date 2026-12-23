package agentwechat

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rs/zerolog"
)

// Config says how to run agent-wechat.
type Config struct {
	// Binary is the wx program.
	Binary string `yaml:"binary"`
	// DataDir holds the WeChat sessions. Whoever can read it can use them.
	DataDir string `yaml:"data_dir"`
	// Listen is the loopback address the bridge reaches it on.
	Listen string `yaml:"listen"`
	// ComputerName is what WeChat on the phone calls this login.
	ComputerName string `yaml:"computer_name"`
}

// daemon keeps `wx serve` running.
type daemon struct {
	cfg    Config
	log    zerolog.Logger
	cancel context.CancelFunc
	done   chan struct{}
}

// Start runs agent-wechat and returns once it answers.
func Start(ctx context.Context, log zerolog.Logger, cfg Config) (*Backend, error) {
	dir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	cfg.DataDir = dir
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create the WeChat data folder: %w", err)
	}
	// agent-wechat refuses a folder that others can read.
	if err = os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to make the WeChat data folder private: %w", err)
	}
	binary, err := exec.LookPath(cfg.Binary)
	if err != nil {
		return nil, fmt.Errorf("agent-wechat isn't installed: %w", err)
	}
	cfg.Binary = binary
	// A new token each time: nothing but this process needs it.
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	token := hex.EncodeToString(secret)

	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	d := &daemon{cfg: cfg, log: log, cancel: cancel, done: make(chan struct{})}
	b := newBackend(newAPI("http://"+cfg.Listen, token), log, dir)
	b.daemon = d
	failed := make(chan error, 1)
	go d.keepRunning(runCtx, token, failed)

	deadline := time.Now().Add(time.Minute)
	for {
		if err = b.api.get(ctx, "/v1/status", nil, nil); err == nil {
			break
		}
		select {
		case err = <-failed:
			d.stop()
			return nil, fmt.Errorf("agent-wechat didn't start: %w", err)
		case <-ctx.Done():
			d.stop()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		// Someone else's daemon would never accept the token.
		if time.Now().After(deadline) || isStatus(err, http.StatusUnauthorized) {
			d.stop()
			return nil, fmt.Errorf("agent-wechat didn't start: %w", err)
		}
	}
	go b.removeUnfinished()
	return b, nil
}

func (d *daemon) stop() {
	d.cancel()
	<-d.done
}

// keepRunning starts the program again whenever it ends. The first exit also
// goes to failed.
func (d *daemon) keepRunning(ctx context.Context, token string, failed chan<- error) {
	defer close(d.done)
	const shortest, longest = time.Second, time.Minute
	pause := shortest
	for {
		started := time.Now()
		err := d.run(ctx, token)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("it ended by itself")
		}
		select {
		case failed <- err:
		default:
		}
		if time.Since(started) > longest {
			pause = shortest
		}
		d.log.Err(err).Stringer("restart_in", pause).Msg("agent-wechat stopped")
		if wait(ctx, pause) != nil {
			return
		}
		pause = min(pause*2, longest)
	}
}

func (d *daemon) run(ctx context.Context, token string) error {
	cmd := exec.CommandContext(ctx, d.cfg.Binary, "serve",
		"--listen", d.cfg.Listen, "--data-dir", d.cfg.DataDir, "--token-stdin",
		// If it outlived the bridge, the next start would find the port taken.
		"--exit-with-parent")
	cmd.Env = append(os.Environ(),
		"AGENT_WECHAT_COMPUTER_NAME="+d.cfg.ComputerName,
		"XDG_CONFIG_HOME="+filepath.Join(d.cfg.DataDir, "config"),
		"XDG_DATA_HOME="+filepath.Join(d.cfg.DataDir, "share"),
	)
	// Killing it could tear a write to the session files, so it's asked first.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, in := io.Pipe()
	cmd.Stdout, cmd.Stderr = in, in
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			d.log.Info().Str("line", lines.Text()).Msg("agent-wechat")
		}
		// Keep draining after a line that was too long.
		_, _ = io.Copy(io.Discard, out)
	}()
	defer func() {
		_ = in.Close()
		<-logged
	}()
	if err = cmd.Start(); err != nil {
		return err
	}
	_, err = io.WriteString(stdin, token+"\n")
	_ = stdin.Close()
	return errors.Join(err, cmd.Wait())
}
