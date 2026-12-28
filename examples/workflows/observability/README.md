# Workflow Observability

`Client.NewTaskRunner` automatically enables Tilebox OTLP trace and log export using the HTTP(S) URL and API key
configured on `client.New(...)`, composing with any existing SDK tracer provider and `slog` handlers. Call
`defer runner.Close()` to flush pending telemetry on exit. For standalone clients (such as job submission without a
runner) or to customize the exported log level, call `workflows.ConfigureTileboxTelemetry(ctx)` explicitly.
The query example only reads existing telemetry and does not configure export.

This folder contains examples for querying workflow telemetry and for exporting telemetry to custom third-party backends:

- [query](query): Query logs and traces for an existing workflow job.
- [axiom](axiom): Export workflow traces and logs to [Axiom](https://axiom.co/).
- [opentelemetry](opentelemetry): Export workflow traces and logs to an OpenTelemetry-compatible endpoint.

The custom-backend examples configure their own providers before calling `client.NewTaskRunner`, which automatically
composes Tilebox export alongside them. Pass `runner.WithDisableTelemetry()` to export only to the custom backend.
