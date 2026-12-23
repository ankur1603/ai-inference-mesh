package telemetry

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const nodeLogLimit = 100
const nodeLogLineLimit = 1024

type nodeLogKey struct{}

type NodeLogEntry struct {
	Time    time.Time      `json:"time"`
	Source  string         `json:"source"`
	Message string         `json:"message,omitempty"`
	Stage   *StageDecision `json:"stage,omitempty"`
}

type NodeLogs struct {
	mu        sync.Mutex
	entries   [nodeLogLimit]NodeLogEntry
	next      int
	count     int
	decisions []NodeLogEntry
}

// CaptureNodeLogs retains a short local tail alongside normal console logging.
func CaptureNodeLogs(ctx context.Context) (context.Context, *NodeLogs, func()) {
	logs := &NodeLogs{}
	ctx = context.WithValue(ctx, nodeLogKey{}, logs)
	output := log.Writer()
	log.SetOutput(NodeLogOutput(ctx, output, "mesh"))
	return ctx, logs, func() { log.SetOutput(output) }
}

func LogsFromContext(ctx context.Context) *NodeLogs {
	logs, _ := ctx.Value(nodeLogKey{}).(*NodeLogs)
	return logs
}

func NodeLogOutput(ctx context.Context, output io.Writer, source string) io.Writer {
	if logs := LogsFromContext(ctx); logs != nil {
		return io.MultiWriter(output, &nodeLogWriter{logs: logs, source: source})
	}
	return output
}

func (l *NodeLogs) Tail() []NodeLogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries := make([]NodeLogEntry, l.count)
	start := (l.next - l.count + nodeLogLimit) % nodeLogLimit
	for i := range entries {
		entries[i] = l.entries[(start+i)%nodeLogLimit]
	}
	for _, entry := range l.decisions {
		stage := *entry.Stage
		entry.Stage = &stage
		entries = append(entries, entry)
	}
	slices.SortStableFunc(entries, func(a, b NodeLogEntry) int {
		return cmp.Compare(a.Time.UnixNano(), b.Time.UnixNano())
	})
	return entries
}

var logURL = regexp.MustCompile(`https?://[^\s"<>]+`)
var logSecret = regexp.MustCompile(`(?i)(bearer[ \t]+|(?:token|password|secret|api[_-]?key)["']?[ \t]*[=:][ \t]*["']?)[^\s,"']+`)

func safeLogLine(line string) string {
	line = strings.ToValidUTF8(strings.TrimSpace(line), "\uFFFD")
	line = logURL.ReplaceAllStringFunc(line, func(value string) string {
		address, err := url.Parse(value)
		if err != nil {
			return "[redacted URL]"
		}
		address.User, address.RawQuery, address.Fragment = nil, "", ""
		address.ForceQuery = false
		return address.String()
	})
	return logSecret.ReplaceAllString(line, "${1}[redacted]")
}

type nodeLogWriter struct {
	mu      sync.Mutex
	logs    *NodeLogs
	source  string
	pending []byte
}

func (w *nodeLogWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	size := len(data)
	for len(data) > 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		room := nodeLogLineLimit - len(w.pending)
		w.pending = append(w.pending, line[:min(room, len(line))]...)
		if !complete {
			break
		}
		if message := safeLogLine(string(w.pending)); message != "" {
			w.logs.mu.Lock()
			w.logs.entries[w.logs.next] = NodeLogEntry{Time: time.Now().UTC(), Source: w.source, Message: message}
			w.logs.next = (w.logs.next + 1) % nodeLogLimit
			w.logs.count = min(w.logs.count+1, nodeLogLimit)
			w.logs.mu.Unlock()
		}
		w.pending = w.pending[:0]
		data = rest
	}
	return size, nil
}
