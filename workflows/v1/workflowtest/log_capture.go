package workflowtest

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/tilebox/tilebox-go/internal/workflowbridge"
)

// LogEntry holds a structured log record written via slog.*Context(ctx, ...) during a test task run.
type LogEntry struct {
	// Level is the slog severity level of the record.
	Level slog.Level
	// Message is the log message text.
	Message string
	// Attrs holds structured key-value attributes attached to the record, with slog groups nested as maps.
	Attrs map[string]any
}

type logSinkContextKey struct{}

type logSink struct {
	mu      sync.Mutex
	entries []LogEntry
}

func (s *logSink) append(entry LogEntry) {
	s.mu.Lock()
	s.entries = append(s.entries, entry)
	s.mu.Unlock()
}

func (s *logSink) snapshot() []LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		return nil
	}
	out := make([]LogEntry, len(s.entries))
	for i, e := range s.entries {
		out[i] = LogEntry{
			Level:   e.Level,
			Message: e.Message,
			Attrs:   maps.Clone(e.Attrs),
		}
	}
	return out
}

func withLogSink(ctx context.Context, sink *logSink) context.Context {
	return context.WithValue(ctx, logSinkContextKey{}, sink)
}

func logSinkFromContext(ctx context.Context) *logSink {
	if ctx == nil {
		return nil
	}
	sink, _ := ctx.Value(logSinkContextKey{}).(*logSink)
	return sink
}

type scopedAttr struct {
	groups []string
	attr   slog.Attr
}

// contextLogCaptureHandler captures slog records only for contexts carrying a test logSink,
// keeping parallel tests isolated while forwarding to any existing default slog handler.
type contextLogCaptureHandler struct {
	attrs  []scopedAttr
	groups []string
}

func (h *contextLogCaptureHandler) Enabled(ctx context.Context, _ slog.Level) bool {
	return logSinkFromContext(ctx) != nil
}

func (h *contextLogCaptureHandler) Handle(ctx context.Context, record slog.Record) error {
	sink := logSinkFromContext(ctx)
	if sink == nil {
		return nil
	}
	attrs := make(map[string]any)
	for _, sa := range h.attrs {
		insertAttr(attrs, sa.groups, sa.attr)
	}
	record.Attrs(func(a slog.Attr) bool {
		insertAttr(attrs, h.groups, a)
		return true
	})
	sink.append(LogEntry{
		Level:   record.Level,
		Message: record.Message,
		Attrs:   attrs,
	})
	return nil
}

func (h *contextLogCaptureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	combined := make([]scopedAttr, len(h.attrs), len(h.attrs)+len(attrs))
	copy(combined, h.attrs)
	activeGroups := slices.Clone(h.groups)
	for _, a := range attrs {
		combined = append(combined, scopedAttr{groups: activeGroups, attr: a})
	}
	return &contextLogCaptureHandler{
		attrs:  combined,
		groups: activeGroups,
	}
}

func (h *contextLogCaptureHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	groups := make([]string, len(h.groups), len(h.groups)+1)
	copy(groups, h.groups)
	groups = append(groups, name)
	return &contextLogCaptureHandler{
		attrs:  slices.Clone(h.attrs),
		groups: groups,
	}
}

func hasNonEmptyAttr(attr slog.Attr) bool {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return false
	}
	if attr.Value.Kind() == slog.KindGroup {
		return slices.ContainsFunc(attr.Value.Group(), hasNonEmptyAttr)
	}
	return true
}

func insertAttr(dst map[string]any, groups []string, attr slog.Attr) {
	if !hasNonEmptyAttr(attr) {
		return
	}
	attr.Value = attr.Value.Resolve()
	target := dst
	for _, group := range groups {
		sub, ok := target[group].(map[string]any)
		if !ok {
			sub = make(map[string]any)
			target[group] = sub
		}
		target = sub
	}
	if attr.Value.Kind() == slog.KindGroup {
		if attr.Key != "" {
			sub, ok := target[attr.Key].(map[string]any)
			if !ok {
				sub = make(map[string]any)
				target[attr.Key] = sub
			}
			target = sub
		}
		for _, child := range attr.Value.Group() {
			insertAttr(target, nil, child)
		}
		return
	}
	target[attr.Key] = attr.Value.Any()
}

var (
	logCaptureMu      sync.Mutex
	logCaptureRefs    int
	logCaptureCleanup func()
)

func acquireLogCapture() func() {
	logCaptureMu.Lock()
	if logCaptureRefs == 0 {
		logCaptureCleanup = workflowbridge.RegisterLogHandler(&contextLogCaptureHandler{})
	}
	logCaptureRefs++
	logCaptureMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			logCaptureMu.Lock()
			defer logCaptureMu.Unlock()
			logCaptureRefs--
			if logCaptureRefs == 0 && logCaptureCleanup != nil {
				cleanup := logCaptureCleanup
				logCaptureCleanup = nil
				cleanup()
			}
		})
	}
}
