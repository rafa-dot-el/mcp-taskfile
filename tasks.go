package main

// The MCP Tasks extension: a tools/call that outlives the handoff delay is
// answered with a task handle, which the client polls with tasks/get.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	tasksExtension = "io.modelcontextprotocol/tasks"
	// taskHandoff is how long a call runs before it becomes a task.
	taskHandoff  = 20 * time.Second
	pollInterval = 2 * time.Second
)

const (
	methodInitialize = "initialize"
	methodDiscover   = "server/discover"
	methodCallTool   = "tools/call"
	methodListen     = "subscriptions/listen"
	methodTaskGet    = "tasks/get"
	methodTaskUpdate = "tasks/update"
	methodTaskCancel = "tasks/cancel"
)

type taskStatus string

const (
	statusWorking   taskStatus = "working"
	statusCompleted taskStatus = "completed"
	statusFailed    taskStatus = "failed"
	statusCancelled taskStatus = "cancelled"
)

// taskRecord is the state of one task. Only a working task changes.
type taskRecord struct {
	id        string
	status    taskStatus
	createdAt time.Time
	updatedAt time.Time
	result    mcp.Result // set when completed
	err       error      // set when failed
	cancel    context.CancelFunc
}

// finishTask records the outcome of the run. A tool error is a result, so only
// a JSON-RPC error fails the task.
func finishTask(rec taskRecord, result mcp.Result, err error, now time.Time) taskRecord {
	if rec.status != statusWorking {
		return rec
	}
	rec.updatedAt = now
	if err != nil {
		rec.status, rec.err = statusFailed, err
		return rec
	}
	rec.status, rec.result = statusCompleted, result
	return rec
}

func cancelTask(rec taskRecord, now time.Time) taskRecord {
	if rec.status == statusWorking {
		rec.status, rec.updatedAt = statusCancelled, now
	}
	return rec
}

// taskResult is a task on the wire: the CreateTaskResult of tools/call and the
// answer to tasks/get.
type taskResult struct {
	mcp.ResultBase
	ResultType     string         `json:"resultType"`
	TaskID         string         `json:"taskId"`
	Status         taskStatus     `json:"status"`
	StatusMessage  string         `json:"statusMessage,omitempty"`
	CreatedAt      string         `json:"createdAt"`
	LastUpdatedAt  string         `json:"lastUpdatedAt"`
	TTLMs          *int64         `json:"ttlMs"` // null: kept until the server exits
	PollIntervalMs int64          `json:"pollIntervalMs"`
	Result         mcp.Result     `json:"result,omitempty"`
	Error          *jsonrpc.Error `json:"error,omitempty"`
}

// wireTask returns a new value on every call: the SDK writes to the _meta of
// the results it sends.
func wireTask(rec taskRecord, resultType string) *taskResult {
	task := &taskResult{
		ResultType:     resultType,
		TaskID:         rec.id,
		Status:         rec.status,
		CreatedAt:      rec.createdAt.UTC().Format(time.RFC3339),
		LastUpdatedAt:  rec.updatedAt.UTC().Format(time.RFC3339),
		PollIntervalMs: pollInterval.Milliseconds(),
		Result:         rec.result,
	}
	if rec.err != nil {
		task.StatusMessage = rec.err.Error()
		if !errors.As(rec.err, &task.Error) {
			task.Error = &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: rec.err.Error()}
		}
	}
	return task
}

// ackResult is the empty acknowledgement of tasks/update and tasks/cancel.
type ackResult struct {
	mcp.ResultBase
	ResultType string `json:"resultType"`
}

type taskParams struct {
	mcp.ParamsBase
	TaskID string `json:"taskId"`
}

// declaresTasks reports whether the _meta of a request declares the extension.
func declaresTasks(meta map[string]any) bool {
	capabilities, _ := meta[mcp.MetaKeyClientCapabilities].(map[string]any)
	extensions, _ := capabilities["extensions"].(map[string]any)
	_, declared := extensions[tasksExtension].(map[string]any)
	return declared
}

func missingTasksCapability() *jsonrpc.Error {
	return &jsonrpc.Error{
		Code:    mcp.CodeMissingRequiredClientCapabilities,
		Message: "Missing required client capability",
		Data:    json.RawMessage(`{"requiredCapabilities":{"extensions":{"` + tasksExtension + `":{}}}}`),
	}
}

// taskStore holds the tasks until the server exits.
type taskStore struct {
	mu      sync.Mutex
	records map[string]taskRecord
}

func (s *taskStore) add(cancel context.CancelFunc, now time.Time) taskRecord {
	rec := taskRecord{id: rand.Text(), status: statusWorking, createdAt: now, updatedAt: now, cancel: cancel}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]taskRecord{}
	}
	s.records[rec.id] = rec
	return rec
}

// update applies change to a task and returns the new state.
func (s *taskStore) update(id string, change func(taskRecord) taskRecord) (taskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok {
		return taskRecord{}, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "task not found"}
	}
	rec = change(rec)
	s.records[id] = rec
	return rec, nil
}

func unchanged(rec taskRecord) taskRecord { return rec }

// registerTasks adds the tasks/* methods and the middleware that creates tasks.
func (s *Server) registerTasks() {
	s.mcp.AddReceivingMiddleware(s.tasksMiddleware)
	err := errors.Join(
		mcp.AddReceivingCustomMethod(s.mcp, methodTaskGet,
			func(_ context.Context, _ *mcp.ServerSession, p *taskParams) (*taskResult, error) {
				rec, err := s.handles.update(p.TaskID, unchanged)
				if err != nil {
					return nil, err
				}
				return wireTask(rec, "complete"), nil
			}),
		// Tasks never ask for input, so there is nothing to update.
		mcp.AddReceivingCustomMethod(s.mcp, methodTaskUpdate,
			func(_ context.Context, _ *mcp.ServerSession, p *taskParams) (*ackResult, error) {
				if _, err := s.handles.update(p.TaskID, unchanged); err != nil {
					return nil, err
				}
				return &ackResult{ResultType: "complete"}, nil
			}),
		mcp.AddReceivingCustomMethod(s.mcp, methodTaskCancel,
			func(_ context.Context, _ *mcp.ServerSession, p *taskParams) (*ackResult, error) {
				rec, err := s.handles.update(p.TaskID, func(r taskRecord) taskRecord {
					return cancelTask(r, time.Now())
				})
				if err != nil {
					return nil, err
				}
				rec.cancel()
				return &ackResult{ResultType: "complete"}, nil
			}),
	)
	if err != nil {
		panic(err) // a method name shadows a standard one
	}
}

func (s *Server) tasksMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case methodInitialize, methodDiscover:
			return declareExtension(next(ctx, method, req))
		case methodCallTool:
			return s.runTool(ctx, method, req, next)
		case methodTaskGet, methodTaskUpdate, methodTaskCancel:
			if !declaresTasks(requestMeta(req)) {
				return nil, missingTasksCapability()
			}
		}
		return next(ctx, method, req)
	}
}

// declareExtension adds the extension to the capabilities the server reports.
// Setting mcp.ServerOptions.Capabilities instead would drop the SDK default
// capabilities.
func declareExtension(result mcp.Result, err error) (mcp.Result, error) {
	if err != nil {
		return nil, err
	}
	switch r := result.(type) {
	case *mcp.InitializeResult:
		r.Capabilities.AddExtension(tasksExtension, nil)
	case *mcp.DiscoverResult:
		r.Capabilities.AddExtension(tasksExtension, nil)
	}
	return result, nil
}

func requestMeta(req mcp.Request) map[string]any {
	// A tasks/* request may come without params.
	if p, ok := req.GetParams().(*taskParams); ok && p == nil {
		return nil
	}
	return req.GetParams().GetMeta()
}

// runTool runs a tools/call detached from its request, so that the run can go
// on as a task. Until the handoff, cancelling the request cancels the run.
// Stopping the server cancels it at any time.
func (s *Server) runTool(ctx context.Context, method string, req mcp.Request, next mcp.MethodHandler) (mcp.Result, error) {
	type outcome struct {
		result mcp.Result
		err    error
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopWithServer := context.AfterFunc(s.life, cancel)
	done := make(chan outcome, 1)
	s.runs.Add(1)
	go func() {
		defer s.runs.Done()
		defer stopWithServer()
		defer cancel()
		result, err := next(runCtx, method, req)
		done <- outcome{result, err}
	}()

	var handoff <-chan time.Time
	if declaresTasks(requestMeta(req)) {
		handoff = time.After(s.handoff)
	}
	select {
	case o := <-done:
		return o.result, o.err
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	case <-handoff:
	}

	rec := s.handles.add(cancel, time.Now())
	go func() {
		o := <-done
		// The task exists: add created it and tasks are never removed.
		_, _ = s.handles.update(rec.id, func(r taskRecord) taskRecord {
			return finishTask(r, o.result, o.err, time.Now())
		})
	}()
	return wireTask(rec, "task"), nil
}

// rejectTaskListen returns the error answer to a subscriptions/listen that asks
// for task notifications without declaring the extension, and nil for any other
// message. The SDK drops taskIds while decoding, so the check needs the raw
// message.
func rejectTaskListen(message []byte) []byte {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Meta          map[string]any `json:"_meta"`
			Notifications struct {
				TaskIDs []string `json:"taskIds"`
			} `json:"notifications"`
		} `json:"params"`
	}
	if json.Unmarshal(message, &req) != nil || req.Method != methodListen || req.ID == nil ||
		len(req.Params.Notifications.TaskIDs) == 0 || declaresTasks(req.Params.Meta) {
		return nil
	}
	// Cannot fail: the id was decoded from valid JSON.
	reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": missingTasksCapability()})
	return reply
}

// listenGate is the input of the stdio transport: it answers the messages that
// rejectTaskListen refuses and hands every other line to the SDK.
type listenGate struct {
	io.Closer
	lines   *bufio.Scanner
	out     io.Writer
	pending []byte
}

func (g *listenGate) Read(p []byte) (int, error) {
	for len(g.pending) == 0 {
		if !g.lines.Scan() {
			if err := g.lines.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		line := g.lines.Bytes()
		if reply := rejectTaskListen(line); reply != nil {
			if _, err := g.out.Write(append(reply, '\n')); err != nil {
				return 0, err
			}
			continue
		}
		g.pending = append(bytes.Clone(line), '\n')
	}
	n := copy(p, g.pending)
	g.pending = g.pending[n:]
	return n, nil
}

// lockedWriter serializes the writes of the SDK and of listenGate. Each writes
// one whole message per call.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Close leaves the output open, as the SDK stdio transport does.
func (*lockedWriter) Close() error { return nil }

func newStdioTransport(in io.ReadCloser, out io.Writer) mcp.Transport {
	writer := &lockedWriter{w: out}
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, mcp.DefaultMaxLineLength)
	return &mcp.IOTransport{
		Reader: &listenGate{Closer: in, lines: lines, out: writer},
		Writer: writer,
	}
}
