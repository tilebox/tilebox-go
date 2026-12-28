package workflows

import (
	"log/slog"
	"reflect"
	"sync"

	"github.com/tilebox/tilebox-go/observability/logger"
)

type slogFanout struct {
	mu          sync.Mutex
	external    slog.Handler
	managed     []slog.Handler
	original    *slog.Logger
	consoleOnce sync.Once
}

var defaultSlogFanout slogFanout

// ConfigureConsoleLogging configures the default slog logger to write colored text logs to stdout at level and above.
// Only the first call takes effect. Calling both ConfigureConsoleLogging and ConfigureTileboxTelemetry (or creating a TaskRunner)
// in either order sends logs to both stdout and Tilebox.
func ConfigureConsoleLogging(level slog.Level) {
	defaultSlogFanout.configureConsole(level)
}

func (f *slogFanout) configureConsole(level slog.Level) {
	f.consoleOnce.Do(func() {
		f.add(logger.NewConsoleHandler(logger.WithLevel(level)))
	})
}

func (f *slogFanout) add(handler slog.Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.managed) == 0 {
		existingLogger := slog.Default()
		f.original = existingLogger
		existingHandler := existingLogger.Handler()
		if !isDefaultSlogHandler(existingHandler) {
			f.external = existingHandler
		} else {
			f.external = nil
		}
	}

	f.managed = append(f.managed, handler)
	f.applyLocked()
}

func (f *slogFanout) remove(target slog.Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()

	filtered := make([]slog.Handler, 0, len(f.managed))
	for _, handler := range f.managed {
		if handler == target {
			continue
		}
		filtered = append(filtered, handler)
	}
	f.managed = filtered

	if len(f.managed) > 0 {
		f.applyLocked()
		return
	}
	if f.original != nil {
		slog.SetDefault(f.original)
		f.original = nil
		f.external = nil
	}
}

func (f *slogFanout) applyLocked() {
	handlers := make([]slog.Handler, 0, len(f.managed)+1)
	if f.external != nil {
		handlers = append(handlers, f.external)
	}
	handlers = append(handlers, f.managed...)
	slog.SetDefault(logger.New(handlers...))
}

func isDefaultSlogHandler(handler slog.Handler) bool {
	handlerType := reflect.TypeOf(handler)
	if handlerType == nil || handlerType.Kind() != reflect.Pointer {
		return false
	}

	handlerType = handlerType.Elem()
	return handlerType.PkgPath() == "log/slog" && handlerType.Name() == "defaultHandler"
}
