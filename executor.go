package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	task "github.com/go-task/task/v3"
	"github.com/go-task/task/v3/taskfile/ast"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// abandonAfter is how long RunTask waits for go-task once the context has
// ended. go-task kills a signalled process after 2s, but a child of that process
// can hold the output pipe open for longer.
const abandonAfter = 2500 * time.Millisecond

// RunTask executes a single task by its Taskfile name (not the sanitized tool name), capturing its output.
// A timeout > 0 bounds the run; on expiry the task's processes are killed via the context.
// It returns at most abandonAfter after the context ends, with the output so far.
func RunTask(ctx context.Context, dir, taskName, cliArgs string, vars map[string]string, timeout time.Duration, logger *slog.Logger) (*mcp.CallToolResult, error) {
	var stdout, stderr syncBuffer

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	e := &task.Executor{
		Dir:     dir,
		Stdout:  &stdout,
		Stderr:  &stderr,
		Stdin:   emptyStdin{},
		Silent:  true,
		Timeout: taskfileLoadTimeout, // Taskfile loading only; the run is bounded by ctx above
	}

	if err := e.Setup(); err != nil {
		return nil, fmt.Errorf("task executor setup: %w", err)
	}

	call := &task.Call{
		Task: taskName,
	}

	// Build vars map: CLI_ARGS is a special variable the task template expands.
	varMap := ast.NewVars()
	if cliArgs != "" {
		varMap.Set("CLI_ARGS", ast.Var{Value: cliArgs})
	}
	for k, v := range vars {
		varMap.Set(k, ast.Var{Value: v})
	}
	if varMap.Len() > 0 {
		call.Vars = varMap
	}

	logger.Debug("executing task", "task", taskName, "dir", dir, "cli_args", cliArgs)

	run := func() error { return e.RunTask(ctx, call) }
	if err := waitWithGrace(ctx, abandonAfter, run); err != nil {
		output := combineOutput(stdout.Bytes(), stderr.Bytes())
		errMsg := fmt.Sprintf("task %q failed: %v\n\n%s", taskName, err, output)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			errMsg = fmt.Sprintf("task %q timed out after %s\n\n%s", taskName, timeout, output)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: errMsg},
			},
			IsError: true,
		}, nil
	}

	output := combineOutput(stdout.Bytes(), stderr.Bytes())
	if output == "" {
		output = fmt.Sprintf("task %q completed successfully (no output)", taskName)
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: output},
		},
	}, nil
}

// waitWithGrace returns the result of run. If run is still going grace after ctx
// ended, it returns ctx's error and leaves run to finish on its own.
func waitWithGrace(ctx context.Context, grace time.Duration, run func() error) error {
	done := make(chan error, 1)
	go func() { done <- run() }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}

	select {
	case err := <-done:
		return err
	case <-time.After(grace):
		return ctx.Err()
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent use: go-task runs deps in
// parallel on the same writer.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// Bytes returns a copy of what has been written so far.
func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

// emptyStdin is at end of file and has no state, so parallel commands can
// share it.
type emptyStdin struct{}

func (emptyStdin) Read([]byte) (int, error) { return 0, io.EOF }

func combineOutput(stdout, stderr []byte) string {
	var parts []string
	if len(stdout) > 0 {
		parts = append(parts, string(stdout))
	}
	if len(stderr) > 0 {
		parts = append(parts, "[stderr]\n"+string(stderr))
	}
	return strings.Join(parts, "\n")
}
