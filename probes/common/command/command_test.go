// Copyright 2017-2026 The Cloudprober Authors.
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

package command

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudprober/cloudprober/logger"
	"github.com/stretchr/testify/assert"
)

// TestShellProcessSuccess is just a helper function that we use to test the
// actual command execution (from startCmdIfNotRunning, e.g.).
func TestShellProcessSuccess(t *testing.T) {
	// Ignore this test if it's not being run as a subprocess for another test.
	if os.Getenv("GO_CP_TEST_PROCESS") != "1" {
		return
	}

	exportEnvList := []string{}
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "GO_CP_TEST") {
			exportEnvList = append(exportEnvList, env)
		}
	}
	// Sort the env list to make the output independent of the order in which
	// os.Environ() returns the variables. On Windows the environment block is
	// sorted by the OS, while on Unix it preserves the insertion order.
	slices.Sort(exportEnvList)

	fmt.Fprintf(os.Stderr, "Running test command. Env: %s\n", strings.Join(exportEnvList, ","))

	pauseTime := 50 * time.Millisecond
	pauseSec, _ := strconv.Atoi(os.Getenv("GO_CP_TEST_PAUSE"))
	if pauseSec != 0 {
		pauseTime = time.Duration(pauseSec) * time.Second
	}

	if n, _ := strconv.Atoi(os.Getenv("GO_CP_TEST_NUM_LINES")); n > 0 {
		for i := range n {
			fmt.Printf("line %d\n", i)
		}
		os.Exit(0)
	}

	if len(os.Args) > 4 {
		fmt.Printf("cmd \"%s\"\n", os.Args[3])
		time.Sleep(pauseTime)
		fmt.Printf("args \"%s\"\n", strings.Join(os.Args[4:], ","))
		fmt.Printf("env \"%s\"\n", strings.Join(exportEnvList, ","))
	}

	if os.Getenv("GO_CP_TEST_PROCESS_FAIL") != "" {
		os.Exit(1)
	}
	os.Exit(0)
}

func testCommandExecute(t *testing.T, disableStreaming bool) {
	t.Helper()

	// This is the base command, it gets appended to the test command.
	cmd := []string{"/test/cmd", "--address=a.com", "--arg2"}

	p := &Command{
		CmdLine: append([]string{os.Args[0], "-test.run=TestShellProcessSuccess", "--", cmd[0]}, cmd[1:]...), // prepend os.Args[0],
		EnvVars: []string{
			"GO_CP_TEST_PROCESS=1",
			"GO_CP_TEST_PIDS_FILE=pidsFile",
		},
	}

	// Output by TestShellProcessSuccess from the first run
	wantOutput := []string{
		"cmd \"/test/cmd\"",
		"args \"--address=a.com,--arg2\"",
		"env \"GO_CP_TEST_PIDS_FILE=pidsFile,GO_CP_TEST_PROCESS=1\"",
	}

	var output []string
	var outputTS []int64
	var outputMu sync.RWMutex
	if !disableStreaming {
		p.ProcessStreamingOutput = func(line []byte) {
			outputMu.Lock()
			defer outputMu.Unlock()
			output = append(output, string(line))
			outputTS = append(outputTS, time.Now().UnixMilli())
		}
	}

	t.Run("first-run", func(t *testing.T) {
		payload, err := p.Execute(context.Background(), nil)
		assert.NoError(t, err)

		if !disableStreaming {
			assert.Equal(t, "", payload)
		} else {
			assert.Equal(t, strings.Join(wantOutput, "\n")+"\n", payload)
		}
	})

	wantOutput = append(wantOutput, wantOutput...)
	wantOutput[len(wantOutput)-1] = "env \"GO_CP_TEST_PIDS_FILE=pidsFile,GO_CP_TEST_PROCESS=1,GO_CP_TEST_PROCESS_FAIL=1\""
	t.Run("second-run", func(t *testing.T) {
		os.Setenv("GO_CP_TEST_PROCESS_FAIL", "1")
		defer os.Unsetenv("GO_CP_TEST_PROCESS_FAIL")

		payload, err := p.Execute(context.Background(), nil)
		assert.Error(t, err)
		assert.Equal(t, "", payload)
	})

	// Make process timeout between "cmd" and "args" output
	wantOutput = append(wantOutput, wantOutput[0])
	t.Run("third-run-with-timeout", func(t *testing.T) {
		os.Setenv("GO_CP_TEST_PAUSE", "1")
		defer os.Unsetenv("GO_CP_TEST_PAUSE")

		// Give process enough time to get the first line
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		payload, err := p.Execute(ctx, nil)
		assert.Error(t, err)
		assert.Equal(t, "", payload)
	})

	if !disableStreaming {
		outputMu.RLock()
		defer outputMu.RUnlock()
		assert.Equal(t, wantOutput, output)

		// Windows test environment is bad with timestamps.
		if runtime.GOOS != "windows" {
			// Subprocess sleeps 50ms between cmd and args; use a 25ms
			// threshold to tolerate scheduling jitter on busy CI runners.
			assert.True(t, outputTS[1] >= outputTS[0]+25, "gap between cmd and args is less than 25ms")
			assert.True(t, outputTS[2] < outputTS[1]+25, "gap between args and env is not less than 25ms")
		}
	}
}

func TestCommand(t *testing.T) {
	for _, disableStreaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("disable-streaming:%v", disableStreaming), func(t *testing.T) {
			testCommandExecute(t, disableStreaming)
		})
	}
}

// TestProcessStderr verifies that, in streaming mode, ProcessStderr receives
// the child's stderr lines and that Execute drains them before returning (so
// reading the captured lines afterwards is race-free). TestShellProcessSuccess
// writes a "Running test command." line to stderr.
func TestProcessStderr(t *testing.T) {
	var stderr []string
	p := &Command{
		CmdLine:                []string{os.Args[0], "-test.run=TestShellProcessSuccess", "--", "/test/cmd"},
		EnvVars:                []string{"GO_CP_TEST_PROCESS=1"},
		ProcessStreamingOutput: func([]byte) {},
		ProcessStderr: func(line []byte) {
			stderr = append(stderr, string(line))
		},
	}

	_, err := p.Execute(context.Background(), nil)
	assert.NoError(t, err)

	found := false
	for _, line := range stderr {
		if strings.Contains(line, "Running test command.") {
			found = true
		}
	}
	assert.True(t, found, "ProcessStderr did not receive the expected stderr line, got: %v", stderr)
}

// TestStreamingOutputLines verifies that ProcessStreamingOutput gets stdout
// lines intact and in order.
func TestStreamingOutputLines(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	p := &Command{
		CmdLine: []string{os.Args[0], "-test.run=TestShellProcessSuccess", "--", "/test/cmd"},
		EnvVars: []string{"GO_CP_TEST_PROCESS=1", "GO_CP_TEST_NUM_LINES=10000"},
		ProcessStreamingOutput: func(line []byte) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, string(line))
		},
	}

	_, err := p.Execute(context.Background(), nil)
	assert.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, lines, 10000)
	for i, line := range lines {
		if want := fmt.Sprintf("line %d", i); line != want {
			t.Fatalf("line %d: got %q, want %q", i, line, want)
		}
	}
}

// TestRawStderrOutput verifies that, with RawStderrOutput set, the child's
// stderr lines are relayed through the logger's stderr writer (queued, so a
// stalled stderr can't block the relay goroutine or the probe), and that
// ProcessStderr still sees them. The relayed lines land on the test binary's
// own stderr, which is why this test's output carries a stray
// "Running test command." line.
func TestRawStderrOutput(t *testing.T) {
	var stderr []string
	p := &Command{
		CmdLine:                []string{os.Args[0], "-test.run=TestShellProcessSuccess", "--", "/test/cmd"},
		EnvVars:                []string{"GO_CP_TEST_PROCESS=1"},
		ProcessStreamingOutput: func([]byte) {},
		RawStderrOutput:        true,
		ProcessStderr: func(line []byte) {
			stderr = append(stderr, string(line))
		},
	}

	_, err := p.Execute(context.Background(), nil)
	assert.NoError(t, err)

	found := false
	for _, line := range stderr {
		if strings.Contains(line, "Running test command.") {
			found = true
		}
	}
	assert.True(t, found, "ProcessStderr did not receive the expected stderr line, got: %v", stderr)
}

func TestLogStderr(t *testing.T) {
	stripPrefix := func(line string) (slog.Level, string) {
		level, rest, _ := strings.Cut(line, " ")
		switch level {
		case "DEBUG":
			return slog.LevelDebug, rest
		case "INFO":
			return slog.LevelInfo, rest
		case "ERROR":
			return slog.LevelError, rest
		}
		return slog.LevelWarn, line
	}

	tests := []struct {
		name           string
		stderrLogLevel func(string) (slog.Level, string)
		line           string
		wantLevel      string
		wantLine       string
	}{
		{name: "default", line: "INFO hello world", wantLevel: "WARN", wantLine: "INFO hello world"},
		{name: "info", stderrLogLevel: stripPrefix, line: "INFO hello world", wantLevel: "INFO", wantLine: "hello world"},
		{name: "error", stderrLogLevel: stripPrefix, line: "ERROR hello world", wantLevel: "ERROR", wantLine: "hello world"},
		{name: "unknown", stderrLogLevel: stripPrefix, line: "hello there", wantLevel: "WARN", wantLine: "hello there"},
		// Debug logs are not enabled for this logger.
		{name: "debug", stderrLogLevel: stripPrefix, line: "DEBUG hello"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			c := &Command{CmdLine: []string{"/test/cmd"}, StderrLogLevel: tt.stderrLogLevel}
			c.logStderr(logger.New(logger.WithWriter(&buf)), tt.line)

			if tt.wantLevel == "" {
				assert.Empty(t, buf.String())
				return
			}
			assert.Contains(t, buf.String(), "level="+tt.wantLevel+" ")
			assert.Contains(t, buf.String(), fmt.Sprintf("process_stderr=%q", tt.wantLine))
		})
	}
}

func TestLineWriter(t *testing.T) {
	t.Run("chunks-and-oversized", func(t *testing.T) {
		var lines []string
		tooLongCount := 0
		w := &lineWriter{
			maxSize: 10,
			fn: func(line []byte) {
				// Append to line to ensure capped capacity doesn't clobber unread bytes.
				_ = append(line, '!')
				lines = append(lines, string(line))
			},
			onTooLong: func() {
				tooLongCount++
			},
		}

		chunks := []string{
			"hel", "lo\nwor", "ld\r\n",
			"split\r", "\n", // \r\n split across chunks
			"\n",
			"1234567890\n",      // exact maxSize
			"12345678901\n",     // single-chunk oversized
			"after1\n",          // resumes normally
			"123456", "78901\n", // buffered partial, oversized only once newline arrives
			"after3\n",
			"123456", "78901", "234\n", // multi-chunk oversized
			"after2\ntrailing\r", // trailing unterminated line with \r
		}
		for _, c := range chunks {
			n, err := w.Write([]byte(c))
			assert.NoError(t, err)
			assert.Equal(t, len(c), n)
		}
		w.Flush()

		assert.Equal(t, []string{"hello", "world", "split", "", "1234567890", "after1", "after3", "after2", "trailing"}, lines)
		assert.Equal(t, 3, tooLongCount)
	})

	t.Run("unterminated-oversized-at-eof", func(t *testing.T) {
		var lines []string
		tooLongCount := 0
		w := &lineWriter{
			maxSize: 10,
			fn: func(line []byte) {
				lines = append(lines, string(line))
			},
			onTooLong: func() {
				tooLongCount++
			},
		}

		_, err := w.Write([]byte("12345678901"))
		assert.NoError(t, err)
		w.Flush()

		assert.Empty(t, lines)
		assert.Equal(t, 1, tooLongCount)
	})

	t.Run("flush-resets-dropping", func(t *testing.T) {
		var lines []string
		tooLongCount := 0
		w := &lineWriter{
			maxSize: 10,
			fn: func(line []byte) {
				lines = append(lines, string(line))
			},
			onTooLong: func() {
				tooLongCount++
			},
		}

		w.Write([]byte("abc"))
		w.Flush()
		// A dropped unterminated oversized line must not swallow the
		// next line written after Flush.
		w.Write([]byte("12345678901"))
		w.Flush()
		w.Write([]byte("hello\n"))
		w.Flush()

		assert.Equal(t, []string{"abc", "hello"}, lines)
		assert.Equal(t, 1, tooLongCount)
	})
}

func TestStreamingOrphanedGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}

	tests := []struct {
		name    string
		script  string
		wantErr bool
	}{
		{
			name:    "exit-zero",
			script:  "echo hello; (sleep 2 &)",
			wantErr: false,
		},
		{
			name:    "exit-nonzero",
			script:  "echo hello; (sleep 2 &); exit 1",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lines []string
			p := &Command{
				CmdLine:              []string{"sh", "-c", tt.script},
				ChildProcessWaitTime: 100 * time.Millisecond,
				streamingWaitDelay:   100 * time.Millisecond,
				ProcessStreamingOutput: func(line []byte) {
					lines = append(lines, string(line))
				},
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			start := time.Now()
			_, err := p.Execute(ctx, nil)
			elapsed := time.Since(start)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Less(t, elapsed, time.Second, "Execute should not wait for orphaned grandchild past streamingWaitDelay")
			assert.Equal(t, []string{"hello"}, lines)
		})
	}
}
