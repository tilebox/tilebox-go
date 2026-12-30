package runner

import (
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"go.opentelemetry.io/otel/metric/noop"
)

func Test_Options(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	memCache := cache.Memory()
	scratchCache := cache.URI("tbx://scratch/tmp")

	tests := []struct {
		name    string
		options []Option
		want    Options
	}{
		{
			name: "with cluster slug",
			options: []Option{
				WithClusterSlug("slug"),
			},
			want: Options{
				ClusterSlug: "slug",
			},
		},
		{
			name: "with logger",
			options: []Option{
				WithRunnerLogger(logger),
			},
			want: Options{
				Logger: logger,
			},
		},
		{
			name: "with disable metrics",
			options: []Option{
				WithDisableMetrics(),
			},
			want: Options{
				MeterProvider: noop.NewMeterProvider(),
			},
		},
		{
			name: "with disable telemetry",
			options: []Option{
				WithDisableTelemetry(),
			},
			want: Options{
				DisableTelemetry: true,
			},
		},
		{
			name: "with disable cluster environment",
			options: []Option{
				WithDisableClusterEnvironment(),
			},
			want: Options{
				DisableClusterEnvironment: true,
			},
		},
		{
			name: "with disable cache",
			options: []Option{
				WithDisableCache(),
			},
			want: Options{
				DisableCache: true,
			},
		},
		{
			name: "with cache uri",
			options: []Option{
				WithCache("tbx://workflow-cache/cache", cache.WithCodec(cache.DefaultCodec())),
			},
			want: Options{
				NamedCaches: []NamedCache{{
					Name:   cache.DefaultName,
					Target: cache.URI("tbx://workflow-cache/cache", cache.WithCodec(cache.DefaultCodec())),
				}},
			},
		},
		{
			name: "with custom cache",
			options: []Option{
				WithCustomCache(memCache),
			},
			want: Options{
				NamedCaches: []NamedCache{{Name: cache.DefaultName, Target: memCache}},
			},
		},
		{
			name: "with named cache",
			options: []Option{
				WithNamedCache("scratch", "tbx://scratch/tmp"),
			},
			want: Options{
				NamedCaches: []NamedCache{{Name: "scratch", Target: scratchCache}},
			},
		},
		{
			name: "with named custom cache",
			options: []Option{
				WithNamedCustomCache("mem", memCache),
			},
			want: Options{
				NamedCaches: []NamedCache{{Name: "mem", Target: memCache}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var options Options
			for _, option := range tt.options {
				option(&options)
			}
			assert.Equal(t, tt.want, options)
		})
	}
}
