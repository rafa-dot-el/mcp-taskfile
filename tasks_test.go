package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const tasksTaskfile = `version: "3"
tasks:
  fast:
    desc: "Ends at once"
    cmds: [echo fast-output]
  slow:
    desc: "Ends after the handoff"
    cmds: [sleep 0.4, echo slow-output]
  broken:
    desc: "Fails after the handoff"
    cmds: [sleep 0.2, exit 3]
  long:
    desc: "Runs until it is stopped"
    cmds: [echo > started, sleep 1, echo > finished]
`

// testHandoff is shorter than the slow tasks of tasksTaskfile.
const testHandoff = 50 * time.Millisecond

// rawClient speaks JSON-RPC over an in-memory transport, so the tests see the
// wire: the SDK client drops the resultType of a task handle.
type rawClient struct {
	t      *testing.T
	conn   mcp.Connection
	msgs   chan jsonrpc.Message
	nextID int
}

// startTasksServer serves tasksTaskfile to a raw client.
func startTasksServer(t *testing.T, configure func(*Server)) (*rawClient, *Server, string) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Taskfile.yml"), tasksTaskfile)
	srv := NewServer(dir, testLogger())
	srv.handoff = testHandoff
	if configure != nil {
		configure(srv)
	}
	if err := srv.LoadTools(); err != nil {
		t.Fatal(err)
	}

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	session, err := srv.mcp.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := clientTransport.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := newRawClient(t, conn)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = session.Close()
	})
	return c, srv, dir
}

func newRawClient(t *testing.T, conn mcp.Connection) *rawClient {
	c := &rawClient{t: t, conn: conn, msgs: make(chan jsonrpc.Message, 256)}
	go func() {
		for {
			msg, err := conn.Read(context.Background())
			if err != nil {
				close(c.msgs)
				return
			}
			c.msgs <- msg
		}
	}()
	return c
}

// meta is the per-request _meta of protocol 2026-07-28; withTasks declares the
// Tasks extension.
func meta(withTasks bool) map[string]any {
	caps := map[string]any{}
	if withTasks {
		caps["extensions"] = map[string]any{tasksExtension: map[string]any{}}
	}
	return map[string]any{
		mcp.MetaKeyProtocolVersion:    "2026-07-28",
		mcp.MetaKeyClientCapabilities: caps,
	}
}

func (c *rawClient) write(method string, id jsonrpc.ID, params map[string]any) {
	c.t.Helper()
	var raw json.RawMessage
	if params != nil {
		var err error
		if raw, err = json.Marshal(params); err != nil {
			c.t.Fatal(err)
		}
	}
	if err := c.conn.Write(context.Background(), &jsonrpc.Request{ID: id, Method: method, Params: raw}); err != nil {
		c.t.Fatal(err)
	}
}

// send issues a request and returns its id.
func (c *rawClient) send(method string, params map[string]any) int {
	c.t.Helper()
	c.nextID++
	id, err := jsonrpc.MakeID(float64(c.nextID))
	if err != nil {
		c.t.Fatal(err)
	}
	c.write(method, id, params)
	return c.nextID
}

func (c *rawClient) read() jsonrpc.Message {
	c.t.Helper()
	select {
	case msg, ok := <-c.msgs:
		if !ok {
			c.t.Fatal("connection closed")
		}
		return msg
	case <-time.After(3 * time.Second):
		c.t.Fatal("no message within 3s")
		return nil
	}
}

// await returns the response to the request with the given id.
func (c *rawClient) await(id int) (map[string]any, *jsonrpc.Error) {
	c.t.Helper()
	for {
		resp, ok := c.read().(*jsonrpc.Response)
		if !ok || resp.ID.Raw() != int64(id) {
			continue
		}
		if resp.Error != nil {
			var wireErr *jsonrpc.Error
			if !errors.As(resp.Error, &wireErr) {
				c.t.Fatalf("error %T: %v", resp.Error, resp.Error)
			}
			return nil, wireErr
		}
		var result map[string]any
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			c.t.Fatal(err)
		}
		return result, nil
	}
}

// result is await for a request that must succeed.
func (c *rawClient) result(method string, params map[string]any) map[string]any {
	c.t.Helper()
	result, wireErr := c.await(c.send(method, params))
	if wireErr != nil {
		c.t.Fatalf("%s: %v", method, wireErr)
	}
	return result
}

func (c *rawClient) call(withTasks bool, tool string) map[string]any {
	c.t.Helper()
	return c.result("tools/call", map[string]any{"name": tool, "arguments": map[string]any{}, "_meta": meta(withTasks)})
}

func taskParamsFor(id any) map[string]any {
	return map[string]any{"taskId": id, "_meta": meta(true)}
}

// poll returns the first tasks/get answer whose status is not working.
func (c *rawClient) poll(id any) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		task := c.result("tasks/get", taskParamsFor(id))
		if task["status"] != "working" {
			return task
		}
		if time.Now().After(deadline) {
			c.t.Fatal("task still working after 3s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func text(result any) string {
	raw, _ := json.Marshal(result)
	var res struct{ Content []struct{ Text string } }
	_ = json.Unmarshal(raw, &res)
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func assertPlainResult(t *testing.T, result map[string]any, want string) {
	t.Helper()
	if result["taskId"] != nil || result["resultType"] != "complete" {
		t.Errorf("want a plain CallToolResult, got %v", result)
	}
	if got := text(result); !strings.Contains(got, want) {
		t.Errorf("text = %q, want it to contain %q", got, want)
	}
}

// assertTask checks the fields every task carries.
func assertTask(t *testing.T, task map[string]any, resultType, status string) {
	t.Helper()
	if task["resultType"] != resultType || task["status"] != status {
		t.Errorf("resultType, status = %v, %v; want %s, %s", task["resultType"], task["status"], resultType, status)
	}
	if id, _ := task["taskId"].(string); len(id) < 20 {
		t.Errorf("taskId = %q, want an unguessable id", id)
	}
	for _, field := range []string{"createdAt", "lastUpdatedAt"} {
		stamp, _ := task[field].(string)
		if _, err := time.Parse(time.RFC3339, stamp); err != nil {
			t.Errorf("%s = %q, want ISO 8601", field, stamp)
		}
	}
	if ttl, ok := task["ttlMs"]; !ok || ttl != nil {
		t.Errorf("ttlMs = %v (present %v), want null", ttl, ok)
	}
	if task["pollIntervalMs"] != float64(2000) {
		t.Errorf("pollIntervalMs = %v, want 2000", task["pollIntervalMs"])
	}
}

// assertRunStopped waits past the sleep of the long task and fails if the task
// went on to its last command.
func assertRunStopped(t *testing.T, dir string) {
	t.Helper()
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "finished")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run went on after it was cancelled (stat: %v)", err)
	}
}

func assertServerCapabilities(t *testing.T, result map[string]any) {
	t.Helper()
	caps, _ := result["capabilities"].(map[string]any)
	extensions, _ := caps["extensions"].(map[string]any)
	if _, ok := extensions[tasksExtension]; !ok {
		t.Errorf("capabilities = %v, want the Tasks extension", caps)
	}
	if _, ok := caps["logging"]; !ok {
		t.Errorf("capabilities = %v, want logging", caps)
	}
}

func TestCallWithoutTasksExtensionIsSynchronous(t *testing.T) {
	t.Parallel()
	c, _, _ := startTasksServer(t, nil)
	assertPlainResult(t, c.call(false, "slow"), "slow-output")
}

// Only the capabilities of the request count, not those of initialize.
func TestInitializeCapabilitiesDoNotStartTasks(t *testing.T) {
	t.Parallel()
	c, _, _ := startTasksServer(t, nil)
	initialized := c.result("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"clientInfo":      map[string]any{"name": "raw", "version": "1"},
		"capabilities":    map[string]any{"extensions": map[string]any{tasksExtension: map[string]any{}}},
	})
	assertServerCapabilities(t, initialized)
	result := c.result("tools/call", map[string]any{"name": "slow"})
	if result["taskId"] != nil || !strings.Contains(text(result), "slow-output") {
		t.Errorf("want a plain CallToolResult, got %v", result)
	}
}

func TestFastCallReturnsResult(t *testing.T) {
	t.Parallel()
	c, _, _ := startTasksServer(t, func(s *Server) { s.handoff = 2 * time.Second })
	assertPlainResult(t, c.call(true, "fast"), "fast-output")
}

func TestSlowCallReturnsTaskThatCompletes(t *testing.T) {
	t.Parallel()
	c, _, _ := startTasksServer(t, nil)
	want := text(c.call(false, "slow"))

	handle := c.call(true, "slow")
	assertTask(t, handle, "task", "working")
	id := handle["taskId"]

	working := c.result("tasks/get", taskParamsFor(id))
	assertTask(t, working, "complete", "working")
	if working["result"] != nil {
		t.Errorf("working task has a result: %v", working["result"])
	}

	done := c.poll(id)
	assertTask(t, done, "complete", "completed")
	if got := text(done["result"]); got != want {
		t.Errorf("task result = %q, want %q as from a synchronous call", got, want)
	}
	if done["taskId"] != id || done["createdAt"] != handle["createdAt"] {
		t.Errorf("task identity changed: %v, was %v", done, handle)
	}
}

func TestFailedRunCompletesWithToolError(t *testing.T) {
	cases := []struct {
		name, tool, want string
		timeout          time.Duration
	}{
		{"failing task", "broken", "failed", 0},
		{"timed out task", "long", "timed out after 300ms", 300 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _, _ := startTasksServer(t, func(s *Server) { s.taskTimeout = tc.timeout })
			done := c.poll(c.call(true, tc.tool)["taskId"])
			assertTask(t, done, "complete", "completed")
			result, _ := done["result"].(map[string]any)
			if result["isError"] != true || !strings.Contains(text(result), tc.want) {
				t.Errorf("result = %v, want isError with %q", result, tc.want)
			}
		})
	}
}

func assertAck(t *testing.T, result map[string]any) {
	t.Helper()
	delete(result, "_meta")
	if want := map[string]any{"resultType": "complete"}; !reflect.DeepEqual(result, want) {
		t.Errorf("acknowledgement = %v, want %v", result, want)
	}
}

func TestCancelTask(t *testing.T) {
	t.Parallel()
	c, _, dir := startTasksServer(t, nil)
	id := c.call(true, "long")["taskId"]

	assertAck(t, c.result("tasks/cancel", taskParamsFor(id)))
	assertTask(t, c.result("tasks/get", taskParamsFor(id)), "complete", "cancelled")

	assertRunStopped(t, dir)
	after := c.result("tasks/get", taskParamsFor(id))
	assertTask(t, after, "complete", "cancelled")
	if after["result"] != nil {
		t.Errorf("cancelled task has a result: %v", after["result"])
	}
	assertAck(t, c.result("tasks/cancel", taskParamsFor(id)))
}

func TestCancelledRequestStopsRun(t *testing.T) {
	t.Parallel()
	c, _, dir := startTasksServer(t, func(s *Server) { s.handoff = 5 * time.Second })
	id := c.send("tools/call", map[string]any{"name": "long", "_meta": meta(true)})
	waitForCondition(t, 3*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	})

	c.write("notifications/cancelled", jsonrpc.ID{}, map[string]any{"requestId": id})
	assertRunStopped(t, dir)
}

func TestTaskMethodErrors(t *testing.T) {
	t.Parallel()
	c, _, _ := startTasksServer(t, nil)
	methods := []string{"tasks/get", "tasks/update", "tasks/cancel"}
	// A request without params carries no protocol version: the session needs one
	// earlier request that does.
	c.result("server/discover", map[string]any{"_meta": meta(false)})

	for _, method := range methods {
		for _, params := range []map[string]any{{"taskId": "nope", "_meta": meta(false)}, nil} {
			_, wireErr := c.await(c.send(method, params))
			if wireErr == nil || wireErr.Code != mcp.CodeMissingRequiredClientCapabilities {
				t.Errorf("%s %v: error = %v, want -32021", method, params, wireErr)
				continue
			}
			want := `{"requiredCapabilities":{"extensions":{"io.modelcontextprotocol/tasks":{}}}}`
			if string(wireErr.Data) != want {
				t.Errorf("%s %v: data = %s, want %s", method, params, wireErr.Data, want)
			}
		}
		_, wireErr := c.await(c.send(method, taskParamsFor("nope")))
		if wireErr == nil || wireErr.Code != jsonrpc.CodeInvalidParams {
			t.Errorf("%s unknown id: error = %v, want -32602", method, wireErr)
		}
	}

	id := c.call(true, "slow")["taskId"]
	update := taskParamsFor(id)
	update["inputResponses"] = map[string]any{}
	assertAck(t, c.result("tasks/update", update))
	c.poll(id)
}

func TestDiscoverAndToolListChanges(t *testing.T) {
	t.Parallel()
	c, srv, dir := startTasksServer(t, nil)
	assertServerCapabilities(t, c.result("server/discover", map[string]any{"_meta": meta(false)}))

	awaitNotification := func(method string) {
		t.Helper()
		for {
			if req, ok := c.read().(*jsonrpc.Request); ok && req.Method == method {
				return
			}
		}
	}
	c.send("subscriptions/listen", map[string]any{
		"notifications": map[string]any{"toolsListChanged": true},
		"_meta":         meta(false),
	})
	awaitNotification("notifications/subscriptions/acknowledged")
	writeFile(t, filepath.Join(dir, "Taskfile.yml"), "version: \"3\"\ntasks: {other: {desc: d}}\n")
	if _, err := srv.ReloadTools(); err != nil {
		t.Fatal(err)
	}
	awaitNotification("notifications/tools/list_changed")
}

func TestConcurrentPollsDuringCompletion(t *testing.T) {
	t.Parallel()
	c, _, _ := startTasksServer(t, nil)
	id := c.call(true, "slow")["taskId"]
	deadline := time.Now().Add(3 * time.Second)
	for completed := false; !completed; time.Sleep(10 * time.Millisecond) {
		var sent []int
		for range 8 {
			sent = append(sent, c.send("tasks/get", taskParamsFor(id)))
		}
		pending := map[int64]bool{}
		for _, n := range sent {
			pending[int64(n)] = true
		}
		for len(pending) > 0 {
			resp, ok := c.read().(*jsonrpc.Response)
			if !ok {
				continue
			}
			n, _ := resp.ID.Raw().(int64)
			delete(pending, n)
			completed = completed || strings.Contains(string(resp.Result), `"status":"completed"`)
		}
		if time.Now().After(deadline) {
			t.Fatal("task not completed after 3s")
		}
	}
}

func TestDeclaresTasks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		meta map[string]any
		want bool
	}{
		{"declared", meta(true), true},
		{"not declared", meta(false), false},
		{"no meta", nil, false},
		{"settings not an object", map[string]any{mcp.MetaKeyClientCapabilities: map[string]any{
			"extensions": map[string]any{tasksExtension: nil},
		}}, false},
	}
	for _, tc := range cases {
		if got := declaresTasks(tc.meta); got != tc.want {
			t.Errorf("%s: declaresTasks = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A run that ends in a JSON-RPC error fails the task and carries the error.
func TestFailedTaskOnWire(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		err  error
		code float64
	}{
		{errors.New("boom"), float64(jsonrpc.CodeInternalError)},
		{fmt.Errorf("wrapped: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "boom"}), float64(jsonrpc.CodeInvalidParams)},
	}
	for _, tc := range cases {
		rec := finishTask(taskRecord{id: "x", status: statusWorking, createdAt: start}, nil, tc.err, start.Add(time.Second))
		raw, err := json.Marshal(wireTask(rec, "complete"))
		if err != nil {
			t.Fatal(err)
		}
		var task map[string]any
		if err := json.Unmarshal(raw, &task); err != nil {
			t.Fatal(err)
		}
		wireErr, _ := task["error"].(map[string]any)
		if task["status"] != "failed" || wireErr["code"] != tc.code || task["statusMessage"] == "" || task["result"] != nil {
			t.Errorf("task = %s, want failed with code %v", raw, tc.code)
		}
		if task["createdAt"] != "2026-01-02T03:04:05Z" || task["lastUpdatedAt"] != "2026-01-02T03:04:06Z" {
			t.Errorf("timestamps = %v, %v", task["createdAt"], task["lastUpdatedAt"])
		}
		if later := finishTask(rec, &mcp.CallToolResult{}, nil, start); later.status != statusFailed {
			t.Errorf("a final status changed to %s", later.status)
		}
	}
}

const taskListen = `{"jsonrpc":"2.0","id":7,"method":"subscriptions/listen","params":{"notifications":{"taskIds":["a"]},"_meta":%s}}`

func listenLine(t *testing.T, withTasks bool) string {
	t.Helper()
	raw, err := json.Marshal(meta(withTasks))
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(taskListen, raw)
}

func TestRejectTaskListen(t *testing.T) {
	t.Parallel()
	reply := string(rejectTaskListen([]byte(listenLine(t, false))))
	for _, want := range []string{`"id":7`, `"code":-32021`, `"requiredCapabilities"`} {
		if !strings.Contains(reply, want) {
			t.Errorf("reply = %q, want it to contain %s", reply, want)
		}
	}
	for name, line := range map[string]string{
		"declared":       listenLine(t, true),
		"no task ids":    `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`,
		"other method":   `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"notifications":{"taskIds":["a"]}}}`,
		"notification":   `{"jsonrpc":"2.0","method":"subscriptions/listen","params":{"notifications":{"taskIds":["a"]}}}`,
		"not JSON":       `{`,
		"missing params": `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen"}`,
	} {
		if got := rejectTaskListen([]byte(line)); got != nil {
			t.Errorf("%s: rejected with %s", name, got)
		}
	}
}

// The stdio transport answers a rejected listen itself and passes every other
// message to the server.
func TestStdioTransportRejectsTaskListen(t *testing.T) {
	t.Parallel()
	srv := NewServer(t.TempDir(), testLogger())
	in, toServer := io.Pipe()
	fromServer, out := io.Pipe()
	session, err := srv.mcp.Connect(context.Background(), newStdioTransport(in, out), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = toServer.Close()
		_ = fromServer.Close()
		_ = session.Close()
	})

	discover, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "server/discover",
		"params": map[string]any{"_meta": meta(false)},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = fmt.Fprintf(toServer, "%s\n%s\n", listenLine(t, false), discover) }()

	answers := make(chan string, 2)
	go func() {
		lines := bufio.NewScanner(fromServer)
		for lines.Scan() {
			answers <- lines.Text()
		}
	}()
	for _, want := range []string{`"code":-32021`, `"supportedVersions"`} {
		select {
		case got := <-answers:
			if !strings.Contains(got, want) {
				t.Errorf("answer = %q, want it to contain %s", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no answer with %s within 3s", want)
		}
	}
}
