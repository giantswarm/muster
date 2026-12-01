package aggregator

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
)

// taskWriter passes mcp-go's answer to a task-augmented call of a workflow
// tool through, but answers the call itself with the task once the call
// started its run. A JSON answer is held until it is complete; on an event
// stream the events before the answer -- notifications, requests such as an
// approval's elicitation -- go through as they come.
type taskWriter struct {
	w    http.ResponseWriter
	id   json.RawMessage
	task *api.WorkflowTask

	status      int
	wroteHeader bool
	stream      bool
	buf         bytes.Buffer
}

func (t *taskWriter) Header() http.Header { return t.w.Header() }

func (t *taskWriter) WriteHeader(status int) {
	if t.wroteHeader {
		return
	}
	t.wroteHeader, t.status = true, status
	t.stream = strings.HasPrefix(t.w.Header().Get("Content-Type"), "text/event-stream")
	if t.stream {
		t.w.WriteHeader(status)
	}
}

func (t *taskWriter) Write(p []byte) (int, error) {
	if !t.wroteHeader {
		t.WriteHeader(http.StatusOK)
	}
	t.buf.Write(p)
	if t.stream {
		return len(p), t.writeEvents()
	}
	return len(p), nil
}

// Flush implements http.Flusher: an event stream's complete events go out.
func (t *taskWriter) Flush() {
	if !t.stream {
		return
	}
	_ = t.writeEvents()
	if f, ok := t.w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeEvents writes the complete events buffered, the call's answer
// replaced by the task.
func (t *taskWriter) writeEvents() error {
	for {
		end := bytes.Index(t.buf.Bytes(), []byte("\n\n"))
		if end < 0 {
			return nil
		}
		event := t.rewriteEvent(t.buf.Next(end + 2))
		if _, err := t.w.Write(event); err != nil {
			return err
		}
	}
}

// rewriteEvent replaces the data of an event that answers the call.
func (t *taskWriter) rewriteEvent(event []byte) []byte {
	lines := strings.Split(string(event), "\n")
	for i, line := range lines {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if answer, ok := t.answer([]byte(data)); ok {
			lines[i] = "data: " + string(answer)
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// finish writes a held JSON answer, replaced by the task, and what is left
// of a stream.
func (t *taskWriter) finish() {
	if !t.wroteHeader {
		return
	}
	if t.stream {
		_ = t.writeEvents()
		_, _ = t.w.Write(t.buf.Bytes())
		return
	}
	body := t.buf.Bytes()
	if answer, ok := t.answer(body); ok {
		body = answer
		t.w.Header().Del("Content-Length")
	}
	t.w.WriteHeader(t.status)
	_, _ = t.w.Write(body)
}

// answer is the task answering the call, when message is the call's own
// answer and the call started a run.
func (t *taskWriter) answer(message []byte) ([]byte, bool) {
	runID, created, started := t.task.Run()
	if !started {
		return nil, false
	}
	var reply struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(message, &reply) != nil || reply.Method != "" || reply.Result == nil || !bytes.Equal(reply.ID, t.id) {
		return nil, false
	}
	poll := taskPollInterval.Milliseconds()
	at := created.Format(time.RFC3339Nano)
	answer, err := json.Marshal(map[string]interface{}{
		"jsonrpc": mcp.JSONRPC_VERSION,
		"id":      t.id,
		"result": mcp.CreateTaskResult{Task: mcp.Task{
			TaskId: runID, Status: mcp.TaskStatusWorking, CreatedAt: at, LastUpdatedAt: at, PollInterval: &poll,
		}},
	})
	return answer, err == nil
}
