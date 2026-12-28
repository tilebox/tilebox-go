package workflows

import (
	"context"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/observability"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"
)

type taskTracer struct {
	embedded.Tracer

	delegate trace.Tracer
	taskID   uuid.UUID
}

// Tracer returns an OpenTelemetry trace.Tracer scoped to the current task.
// Spans created with the returned tracer automatically include the task_id attribute
// so they appear under the task in Tilebox Console and job span queries.
// Outside a task execution context (or when tracing is disabled), Tracer returns a no-op tracer.
func Tracer(ctx context.Context) trace.Tracer {
	tracer, ok := taskTracerFromContext(ctx)
	if !ok {
		return noop.NewTracerProvider().Tracer(otelTracerName)
	}
	return tracer
}

// WithSpanResult wraps f with a tracing span using the current task's tracer and
// automatically attaches the task_id attribute.
// If ctx is not a task execution context or the task runner has no tracer, f is called without creating a span.
func WithSpanResult[Result any](ctx context.Context, name string, f func(ctx context.Context) (Result, error), options ...trace.SpanStartOption) (Result, error) {
	tracer, ok := taskTracerFromContext(ctx)
	if !ok {
		return f(ctx)
	}

	return observability.WithSpanResult(ctx, tracer, name, f, options...)
}

// WithSpan wraps f with a tracing span using the current task's tracer and
// automatically attaches the task_id attribute.
// If ctx is not a task execution context or the task runner has no tracer, f is called without creating a span.
func WithSpan(ctx context.Context, name string, f func(ctx context.Context) error, options ...trace.SpanStartOption) error {
	tracer, ok := taskTracerFromContext(ctx)
	if !ok {
		return f(ctx)
	}

	return observability.WithSpan(ctx, tracer, name, f, options...)
}

func (t taskTracer) Start(ctx context.Context, spanName string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if t.taskID != uuid.Nil {
		spanOpts := make([]trace.SpanStartOption, 0, len(opts)+1)
		spanOpts = append(spanOpts, opts...)
		spanOpts = append(spanOpts, trace.WithAttributes(attribute.String("task_id", t.taskID.String())))
		return t.delegate.Start(ctx, spanName, spanOpts...) //nolint:spancheck // Caller owns ending the span returned by trace.Tracer.Start.
	}
	return t.delegate.Start(ctx, spanName, opts...) //nolint:spancheck // Caller owns ending the span returned by trace.Tracer.Start.
}

func taskTracerFromContext(ctx context.Context) (trace.Tracer, bool) {
	executionContext := getTaskExecutionContext(ctx)
	if executionContext == nil || executionContext.runner == nil || executionContext.runner.tracer == nil {
		return nil, false
	}

	return taskTracer{
		delegate: executionContext.runner.tracer,
		taskID:   executionContext.CurrentTask.GetId().AsUUID(),
	}, true
}
