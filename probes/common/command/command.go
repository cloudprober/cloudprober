// Copyright 2017-2024 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/*
Package command implements functionality to run a command for probes.

This package is used by the external and browser probe types.
*/
package command

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"time"

	"github.com/cloudprober/cloudprober/logger"
)

const (
	maxLineSize = 256 * 1024
	// defaultStreamingWaitDelay bounds how long cmd.Wait waits for
	// stdout/stderr pipes to reach EOF after the child process exits
	// (for example, if an orphaned grandchild inherited the pipes).
	defaultStreamingWaitDelay = 1 * time.Second
)

// lineWriter is an io.Writer that splits written bytes on '\n' (stripping an
// optional trailing '\r') and invokes fn for each line. Lines longer than
// maxSize bytes are dropped and reported via onTooLong without returning an
// error from Write, so os/exec continues draining the pipe and preserves the
// child's exit status. Lines of exactly maxSize bytes are accepted.
type lineWriter struct {
	buf       []byte
	maxSize   int
	dropping  bool
	fn        func([]byte)
	onTooLong func()
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if w.dropping {
			if i < 0 {
				break
			}
			w.dropping = false
			p = p[i+1:]
			continue
		}

		if i < 0 {
			if len(w.buf)+len(p) > w.maxSize {
				w.buf = w.buf[:0]
				w.dropping = true
				if w.onTooLong != nil {
					w.onTooLong()
				}
				break
			}
			w.buf = append(w.buf, p...)
			break
		}

		if len(w.buf)+i > w.maxSize {
			w.buf = w.buf[:0]
			if w.onTooLong != nil {
				w.onTooLong()
			}
			p = p[i+1:]
			continue
		}

		var line []byte
		if len(w.buf) > 0 {
			w.buf = append(w.buf, p[:i]...)
			line = w.buf
			w.buf = w.buf[:0]
		} else {
			line = p[:i:i]
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		w.fn(line)
		p = p[i+1:]
	}
	return n, nil
}

// Flush emits any trailing buffered data that did not end with '\n' and
// resets the writer for reuse (e.g. clearing a dropping oversized line).
// Must be called after cmd.Wait has returned and joined its copying goroutines.
func (w *lineWriter) Flush() {
	w.dropping = false
	if len(w.buf) > 0 {
		line := w.buf
		if line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		w.fn(line)
		w.buf = w.buf[:0]
	}
}

type Command struct {
	CmdLine                []string
	EnvVars                []string
	WorkDir                string
	ProcessStreamingOutput func([]byte)
	// ProcessStderr, if set, is called for each stderr line (in addition to
	// the usual logging). It lets callers inspect stderr while streaming, e.g.
	// to classify known failure signatures. Only used in streaming mode. The
	// passed slice's backing array is reused on the next line (same as
	// ProcessStreamingOutput), so callers must not retain it without copying.
	ProcessStderr func([]byte)

	// StderrLogLevel, if set, decides the log level for each stderr line, and
	// returns the line to log (e.g. with a level prefix stripped). If not
	// set, stderr lines are logged at the Warning level. Not used if
	// RawStderrOutput is set.
	StderrLogLevel  func(line string) (slog.Level, string)
	RawStderrOutput bool

	// We create a goroutine to wait for child processes to finish. This field
	// dictates how long will that goroutine wait for child processes to finish
	// before giving up. This is to avoid unbounded number of goroutines in case
	// child processes misbehave.
	ChildProcessWaitTime time.Duration

	// streamingWaitDelay overrides defaultStreamingWaitDelay for cmd.WaitDelay
	// in streaming mode. Zero means use the default.
	streamingWaitDelay time.Duration
}

// setupStreaming wires up stdout/stderr streaming for cmd using line-splitting
// io.Writers so os/exec owns the OS pipes and drains both to EOF before
// cmd.Wait returns. It also sets cmd.WaitDelay to bound waiting when an
// orphaned grandchild keeps a pipe open after the child exits. The returned
// flush function delivers any trailing unterminated line and must be called
// after runCommand returns.
//
// Note: WaitDelay only bounds waiting for pipe reads after the child
// exits. It does not unblock a blocked fn: cmd.Wait waits for os/exec's
// copying goroutines, so Execute blocks until ProcessStreamingOutput /
// ProcessStderr returns. When the delay expires, os/exec closes the parent
// pipe ends (unblocking a Read on an orphan-held pipe); data still unread
// in the pipe at that point is dropped and Wait returns ErrWaitDelay, which
// Execute swallows with a warning.
func (c *Command) setupStreaming(cmd *exec.Cmd, l *logger.Logger) func() {
	stdoutW := &lineWriter{
		maxSize: maxLineSize,
		fn:      c.ProcessStreamingOutput,
		onTooLong: func() {
			l.Errorf("Error reading from stdout: %v", bufio.ErrTooLong)
		},
	}

	stderrW := &lineWriter{
		maxSize: maxLineSize,
		fn: func(line []byte) {
			if c.RawStderrOutput {
				fmt.Fprintln(logger.Stderr(), string(line))
			} else {
				c.logStderr(l, string(line))
			}
			if c.ProcessStderr != nil {
				c.ProcessStderr(line)
			}
		},
		onTooLong: func() {
			l.ErrorAttrs(fmt.Sprintf("Error reading from stderr: %v", bufio.ErrTooLong), slog.String("process_path", c.CmdLine[0]))
		},
	}

	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	cmd.WaitDelay = c.streamingWaitDelay
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = defaultStreamingWaitDelay
	}

	return func() {
		stdoutW.Flush()
		stderrW.Flush()
	}
}

func (c *Command) logStderr(l *logger.Logger, line string) {
	level := slog.LevelWarn
	if c.StderrLogLevel != nil {
		level, line = c.StderrLogLevel(line)
	}

	logFn := l.WarningAttrs
	switch level {
	case slog.LevelDebug:
		logFn = l.DebugAttrs
	case slog.LevelInfo:
		logFn = l.InfoAttrs
	case slog.LevelError:
		logFn = l.ErrorAttrs
	}
	logFn("process stderr", slog.String("process_stderr", line), slog.String("process_path", c.CmdLine[0]))
}

func (c *Command) Execute(ctx context.Context, l *logger.Logger) (string, error) {
	if len(c.CmdLine) == 0 {
		return "", errors.New("no command specified)")
	}
	cmd := exec.CommandContext(ctx, c.CmdLine[0], c.CmdLine[1:]...)
	if c.EnvVars != nil {
		cmd.Env = append(append(cmd.Env, os.Environ()...), c.EnvVars...)
	}

	if c.WorkDir != "" {
		cmd.Dir = c.WorkDir
	}

	var stdoutBuf, stderrBuf bytes.Buffer

	var flushStreaming func()
	if c.ProcessStreamingOutput != nil {
		flushStreaming = c.setupStreaming(cmd, l)
	} else {
		cmd.Stdout, cmd.Stderr = &stdoutBuf, &stderrBuf
	}

	l.Debugf("Running command: %v", cmd)
	err := runCommand(ctx, cmd, c.ChildProcessWaitTime)
	if flushStreaming != nil {
		if errors.Is(err, exec.ErrWaitDelay) {
			l.Warningf("Command %v exited, but stdout/stderr pipes stayed open past %v; ignoring remaining output", c.CmdLine[0], cmd.WaitDelay)
			err = nil
		}
		flushStreaming()
	}

	if err != nil {
		stdout, stderr := stdoutBuf.String(), stderrBuf.String()
		stderrout := ""
		if stdout != "" || stderr != "" {
			stderrout = fmt.Sprintf(" Stdout: %s, Stderr: %s", stdout, stderr)
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("external probe process died with the status (%s). Stderr: %s", exitErr.Error(), stderrout)
		} else {
			return "", fmt.Errorf("error executing the external program. Err: %v. Stderr: %s", err, stderrout)
		}
	}

	return stdoutBuf.String(), nil
}
