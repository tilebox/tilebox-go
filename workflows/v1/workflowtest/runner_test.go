package workflowtest_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	examplesv1 "github.com/tilebox/tilebox-go/protogen/examples/v1"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	workflows "github.com/tilebox/tilebox-go/workflows/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/automation"
	"github.com/tilebox/tilebox-go/workflows/v1/cache"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
	"github.com/tilebox/tilebox-go/workflows/v1/subtask"
	"github.com/tilebox/tilebox-go/workflows/v1/workflowtest"
	"pgregory.net/rapid"
)

type depContextKey struct{}

type fanOutTask struct {
	SceneIDs []string
	Custom   string
}

func (t *fanOutTask) Execute(ctx context.Context) error {
	workflows.SetTaskDisplay(ctx, "fan-out:"+t.Custom)
	workflows.DefaultProgress().Add(ctx, uint64(len(t.SceneIDs)))
	workflows.Progress("scenes").Add(ctx, uint64(len(t.SceneIDs)))

	slog.InfoContext(ctx, "fanning out scenes", slog.Int("count", len(t.SceneIDs)), slog.Group("meta", slog.String("custom", t.Custom)))

	var deps []subtask.FutureTask
	for _, id := range t.SceneIDs {
		ft, err := workflows.SubmitSubtask(ctx, &prepareSceneTask{SceneID: id})
		if err != nil {
			return err
		}
		deps = append(deps, ft)
		workflows.DefaultProgress().Done(ctx, 1)
		workflows.Progress("scenes").Done(ctx, 1)
	}
	_, err := workflows.SubmitSubtask(ctx, &mergeMosaicTask{Count: len(t.SceneIDs)}, subtask.WithDependencies(deps...))
	return err
}

type prepareSceneTask struct {
	SceneID string
}

type sceneStats struct {
	SceneID     string `json:"scene_id"`
	ValidPixels int    `json:"valid_pixels"`
}

func (t *prepareSceneTask) Execute(ctx context.Context) error {
	if t.SceneID == "" {
		workflows.DefaultProgress().Add(ctx, 1)
		slog.WarnContext(ctx, "missing scene id")
		_, _ = workflows.SubmitSubtask(ctx, &mergeMosaicTask{Count: 0})
		return errors.New("scene_id must not be empty")
	}
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	if err := c.Group("stats").Set(ctx, t.SceneID, sceneStats{SceneID: t.SceneID, ValidPixels: len(t.SceneID) * 10}); err != nil {
		return err
	}
	workflows.Progress("scenes").Add(ctx, 1)
	workflows.Progress("scenes").Done(ctx, 1)
	return nil
}

type mergeMosaicTask struct {
	Count int
}

func (t *mergeMosaicTask) Execute(ctx context.Context) error {
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	stats := cache.Typed[sceneStats](c.Group("stats"))
	total := 0
	for entry, err := range stats.Items(ctx) {
		if err != nil {
			return err
		}
		total += entry.Value.ValidPixels
	}
	return c.Set(ctx, "total_pixels", total)
}

type panicTask struct {
	Message string
}

func (t *panicTask) Execute(_ context.Context) error {
	panic(t.Message)
}

type contextEchoTask struct {
	SawValue   string
	SawCluster string
	SawJobID   uuid.UUID
}

func (t *contextEchoTask) Execute(ctx context.Context) error {
	val, _ := ctx.Value(depContextKey{}).(string)
	info := workflows.GetTaskInfo(ctx)
	cluster, err := workflows.GetCurrentCluster(ctx)
	if err != nil {
		return err
	}
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	return c.Set(ctx, "echo", map[string]string{
		"value":   val,
		"cluster": cluster,
		"job_id":  info.JobID.String(),
	})
}

type flakyState struct {
	mu       sync.Mutex
	attempts map[string][]int64
	failFor  map[string]int
}

type flakyKey struct{}

type flakyTask struct {
	Name string
}

func (t *flakyTask) Execute(ctx context.Context) error {
	state := ctx.Value(flakyKey{}).(*flakyState)
	info := workflows.GetTaskInfo(ctx)
	slog.InfoContext(ctx, "attempt", slog.String("name", t.Name), slog.Int64("retry_count", info.RetryCount))

	state.mu.Lock()
	state.attempts[t.Name] = append(state.attempts[t.Name], info.RetryCount)
	count := len(state.attempts[t.Name])
	failLimit := state.failFor[t.Name]
	state.mu.Unlock()

	if count <= failLimit {
		return fmt.Errorf("flaky %s failed on attempt %d", t.Name, count)
	}
	return nil
}

type retryParentTask struct {
	Name       string
	MaxRetries int64
	Optional   bool
	Then       string
}

func (t *retryParentTask) Execute(ctx context.Context) error {
	opts := []subtask.SubmitOption{subtask.WithMaxRetries(t.MaxRetries)}
	if t.Optional {
		opts = append(opts, subtask.WithOptional())
	}
	first, err := workflows.SubmitSubtask(ctx, &flakyTask{Name: t.Name}, opts...)
	if err != nil {
		return err
	}
	if t.Then != "" {
		_, err = workflows.SubmitSubtask(ctx, &flakyTask{Name: t.Then}, subtask.WithDependencies(first))
	}
	return err
}

type optionalBranchParent struct{}

func (t *optionalBranchParent) Execute(ctx context.Context) error {
	if _, err := workflows.SubmitSubtask(ctx, &optionalSubBranch{}, subtask.WithOptional()); err != nil {
		return err
	}
	_, err := workflows.SubmitSubtask(ctx, &flakyTask{Name: "mandatory-sibling"})
	return err
}

type optionalSubBranch struct{}

func (t *optionalSubBranch) Execute(ctx context.Context) error {
	bad, err := workflows.SubmitSubtask(ctx, &flakyTask{Name: "branch-fail"})
	if err != nil {
		return err
	}
	if _, err := workflows.SubmitSubtask(ctx, &flakyTask{Name: "branch-after"}, subtask.WithDependencies(bad)); err != nil {
		return err
	}
	// Independent sibling inside the same optional branch should also be skipped once branch-fail fails.
	_, err = workflows.SubmitSubtask(ctx, &flakyTask{Name: "branch-independent-sibling"})
	return err
}

type scopedLogTask struct{}

func (t *scopedLogTask) Execute(ctx context.Context) error {
	slog.Default().
		With(slog.String("service", "ingest")).
		WithGroup("req").
		InfoContext(ctx, "done", slog.Int("id", 7), slog.Group("empty"))
	return nil
}

type protoTask struct {
	examplesv1.SpawnWorkflowTreeTask
}

func (t *protoTask) Execute(ctx context.Context) error {
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	return c.Set(ctx, "depth", t.GetDepth())
}

type storageEventConsumer struct {
	automation.StorageEventTask

	OutputURI string
}

func (t *storageEventConsumer) Execute(ctx context.Context) error {
	inBucket, err := workflows.Storage(ctx).OpenBucketByID(ctx, t.Trigger.StorageLocationID, storage.WithReadAccess())
	if err != nil {
		return err
	}
	defer func() { _ = inBucket.Close() }()

	data, err := inBucket.ReadAll(ctx, t.Trigger.ObjectKey)
	if err != nil {
		return err
	}
	outBucket, err := workflows.Storage(ctx).OpenURI(ctx, t.OutputURI, storage.WithWriteAccess())
	if err != nil {
		return err
	}
	defer func() { _ = outBucket.Close() }()

	return outBucket.WriteAll(ctx, "copied.txt", data, nil)
}

type cronConsumer struct {
	automation.CronTask

	Label string
}

func (t *cronConsumer) Execute(ctx context.Context) error {
	c, err := cache.Default(ctx)
	if err != nil {
		return err
	}
	return c.Set(ctx, t.Label, t.Trigger.Time.UTC().Format(time.RFC3339))
}

type infiniteRecursionTask struct {
	Depth int
}

func (t *infiniteRecursionTask) Execute(ctx context.Context) error {
	_, err := workflows.SubmitSubtask(ctx, &infiniteRecursionTask{Depth: t.Depth + 1})
	return err
}

type unserializableTask struct {
	Ch chan int
}

func (t *unserializableTask) Execute(_ context.Context) error {
	return nil
}

type unregisteredSubtaskParent struct{}

func (t *unregisteredSubtaskParent) Execute(ctx context.Context) error {
	_, err := workflows.SubmitSubtask(ctx, &mergeMosaicTask{Count: 1})
	return err
}

// fakeTB captures t.Fatalf without failing the outer test, matching standard testing.TB behavior.
type fakeTB struct {
	testing.TB

	mu       sync.Mutex
	failed   bool
	messages []string
	cleanups []func()
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Cleanup(fn func()) {
	f.mu.Lock()
	f.cleanups = append(f.cleanups, fn)
	f.mu.Unlock()
}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.mu.Lock()
	f.failed = true
	f.messages = append(f.messages, fmt.Sprintf(format, args...))
	f.mu.Unlock()
	runtime.Goexit()
}

func (f *fakeTB) runCleanups() {
	f.mu.Lock()
	fns := append([]func(){}, f.cleanups...)
	f.cleanups = nil
	f.mu.Unlock()
	for _, fn := range slices.Backward(fns) {
		fn()
	}
}

func captureFatal(t *testing.T, fn func(tb testing.TB)) (bool, string) {
	t.Helper()
	fb := &fakeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(fb)
	}()
	<-done
	fb.runCleanups()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.failed, strings.Join(fb.messages, "; ")
}

func TestRunTaskCapturesSubtasksProgressDisplayLogsAndContextValues(t *testing.T) {
	tr := workflowtest.NewTestRunner(t,
		workflowtest.WithTasks(&fanOutTask{}, &prepareSceneTask{}, &mergeMosaicTask{}),
		workflowtest.WithCluster("gpu-cluster"),
	)

	res := tr.RunTask(t.Context(), &fanOutTask{SceneIDs: []string{"S2A_1", "S2A_2"}, Custom: "v1"})

	require.NoError(t, res.Err)
	assert.Equal(t, workflows.TaskComputed, res.State)
	assert.Equal(t, 1, res.Attempts)
	assert.Equal(t, "fan-out:v1", res.Display)

	// Subtasks are recorded and round-tripped without executing them.
	require.Len(t, res.Subtasks, 3)
	prepared := workflowtest.SubtasksOf[*prepareSceneTask](res)
	require.Len(t, prepared, 2)
	assert.Equal(t, "S2A_1", prepared[0].SceneID)
	assert.Equal(t, "S2A_2", prepared[1].SceneID)
	assert.Equal(t, []int{0, 1}, res.Subtasks[2].Dependencies)
	assert.Equal(t, "gpu-cluster", res.Subtasks[0].Cluster)

	// Cache was not written because subtasks did not run.
	c, err := tr.Cache()
	require.NoError(t, err)
	exists, err := c.Group("stats").Exists(t.Context(), "S2A_1")
	require.NoError(t, err)
	assert.False(t, exists)

	// Progress & structured logs were captured.
	require.Len(t, res.Progress, 2)
	assert.Empty(t, res.Progress[0].Label)
	assert.Equal(t, uint64(2), res.Progress[0].Total)
	assert.Equal(t, uint64(2), res.Progress[0].Done)
	assert.Equal(t, "scenes", res.Progress[1].Label)
	assert.Equal(t, uint64(2), res.Progress[1].Done)

	require.Len(t, res.Logs, 1)
	assert.Equal(t, slog.LevelInfo, res.Logs[0].Level)
	assert.Equal(t, "fanning out scenes", res.Logs[0].Message)
	assert.Equal(t, int64(2), res.Logs[0].Attrs["count"])
	assert.Equal(t, map[string]any{"custom": "v1"}, res.Logs[0].Attrs["meta"])
}

func TestRunTaskFailureAndPanicRecovery(t *testing.T) {
	tr := workflowtest.NewTestRunner(t)

	t.Run("error discards subtasks but keeps progress and logs", func(t *testing.T) {
		res := tr.RunTask(t.Context(), &prepareSceneTask{SceneID: ""})
		require.ErrorContains(t, res.Err, "scene_id")
		assert.Equal(t, workflows.TaskFailed, res.State)
		assert.Empty(t, res.Subtasks)
		require.Len(t, res.Progress, 1)
		assert.Equal(t, uint64(1), res.Progress[0].Total)
		require.Len(t, res.Logs, 1)
		assert.Equal(t, slog.LevelWarn, res.Logs[0].Level)
	})

	t.Run("panic converts to failed TaskResult", func(t *testing.T) {
		res := tr.RunTask(t.Context(), &panicTask{Message: "boom"})
		require.ErrorContains(t, res.Err, "boom")
		assert.Equal(t, workflows.TaskFailed, res.State)
		assert.Equal(t, 1, res.Attempts)
	})
}

func TestRunJobExecutesDAGAndIsolatesCaches(t *testing.T) {
	tr := workflowtest.NewTestRunner(t,
		workflowtest.WithTasks(&fanOutTask{}, &prepareSceneTask{}, &mergeMosaicTask{}),
	)

	job1 := tr.RunJob(t.Context(), &fanOutTask{SceneIDs: []string{"S2A_1", "S2A_22"}, Custom: "run1"})
	require.NoError(t, job1.Err)
	assert.Equal(t, job.Completed, job1.State)
	assert.Len(t, job1.Tasks, 4)

	prepared := workflowtest.TasksOf[*prepareSceneTask](job1, workflowtest.WithState(workflows.TaskComputed))
	require.Len(t, prepared, 2)
	assert.Equal(t, "S2A_1", prepared[0].Task.SceneID)
	assert.Equal(t, "S2A_22", prepared[1].Task.SceneID)

	c1, err := job1.Cache()
	require.NoError(t, err)
	total1, err := cache.Get[int](t.Context(), c1, "total_pixels")
	require.NoError(t, err)
	assert.Equal(t, (5+6)*10, total1)

	// Second job gets a distinct JobID and an isolated cache.
	job2 := tr.RunJob(t.Context(), &fanOutTask{SceneIDs: []string{"A"}, Custom: "run2"})
	require.NoError(t, job2.Err)
	assert.NotEqual(t, job1.JobID, job2.JobID)
	c2, err := job2.Cache()
	require.NoError(t, err)
	total2, err := cache.Get[int](t.Context(), c2, "total_pixels")
	require.NoError(t, err)
	assert.Equal(t, 10, total2)
}

func TestRunJobRetriesOptionalAndSkippingSemantics(t *testing.T) {
	t.Run("retries succeed before limit and record RetryCount", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		state := &flakyState{
			attempts: make(map[string][]int64),
			failFor:  map[string]int{"step": 2},
		}
		ctx := context.WithValue(t.Context(), flakyKey{}, state)

		jobRes := tr.RunJob(ctx, &retryParentTask{Name: "step", MaxRetries: 2, Then: "after"})
		require.NoError(t, jobRes.Err)
		assert.Equal(t, job.Completed, jobRes.State)

		flakyResults := workflowtest.TasksOf[*flakyTask](jobRes)
		require.Len(t, flakyResults, 2)
		assert.Equal(t, 3, flakyResults[0].Attempts)
		assert.Equal(t, workflows.TaskComputed, flakyResults[0].State)
		assert.Equal(t, []int64{0, 1, 2}, state.attempts["step"])
		assert.Len(t, flakyResults[0].Logs, 3)
		assert.Equal(t, workflows.TaskComputed, flakyResults[1].State)
	})

	t.Run("mandatory failure skips dependents and remaining roots", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		state := &flakyState{
			attempts: make(map[string][]int64),
			failFor:  map[string]int{"step": 5},
		}
		ctx := context.WithValue(t.Context(), flakyKey{}, state)

		jobRes := tr.RunJobWithRoots(ctx, []workflows.Task{
			&retryParentTask{Name: "step", MaxRetries: 1, Then: "dependent"},
			&flakyTask{Name: "second-root"},
		})
		require.ErrorContains(t, jobRes.Err, "flaky step failed on attempt 2")
		assert.Equal(t, job.Failed, jobRes.State)

		skipped := workflowtest.TasksOf[*flakyTask](jobRes, workflowtest.WithState(workflows.TaskSkipped))
		require.Len(t, skipped, 2)
		assert.Equal(t, "dependent", skipped[0].Task.Name)
		assert.Equal(t, 0, skipped[0].Attempts)
		assert.Equal(t, "second-root", skipped[1].Task.Name)
	})

	t.Run("optional sub-branch fails gracefully without failing job", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		state := &flakyState{
			attempts: make(map[string][]int64),
			failFor:  map[string]int{"branch-fail": 1},
		}
		ctx := context.WithValue(t.Context(), flakyKey{}, state)

		jobRes := tr.RunJob(ctx, &optionalBranchParent{})
		require.NoError(t, jobRes.Err)
		assert.Equal(t, job.Completed, jobRes.State)

		failedOpt := workflowtest.TasksOf[*flakyTask](jobRes, workflowtest.WithState(workflows.TaskFailedOptional))
		require.Len(t, failedOpt, 1)
		assert.Equal(t, "branch-fail", failedOpt[0].Task.Name)

		skipped := workflowtest.TasksOf[*flakyTask](jobRes, workflowtest.WithState(workflows.TaskSkipped))
		require.Len(t, skipped, 2)
		assert.Equal(t, "branch-after", skipped[0].Task.Name)
		assert.Equal(t, "branch-independent-sibling", skipped[1].Task.Name)

		computed := workflowtest.TasksOf[*flakyTask](jobRes, workflowtest.WithState(workflows.TaskComputed))
		require.Len(t, computed, 1)
		assert.Equal(t, "mandatory-sibling", computed[0].Task.Name)
	})

	t.Run("value-passed pointer-receiver task works without WithTasks", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		res := tr.RunTask(t.Context(), prepareSceneTask{SceneID: "S2A_VAL"})
		require.NoError(t, res.Err)
		assert.Equal(t, workflows.TaskComputed, res.State)
	})

	t.Run("canceled context stops retries and skips remaining work", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		jobRes := tr.RunJobWithRoots(ctx, []workflows.Task{&prepareSceneTask{SceneID: "S2A_1"}})
		require.ErrorIs(t, jobRes.Err, context.Canceled)
		assert.Equal(t, job.Failed, jobRes.State)
		assert.Equal(t, workflows.TaskSkipped, jobRes.Tasks[0].State)
	})

	t.Run("excessive retries are bounded by WithMaxTasks", func(t *testing.T) {
		failed, msg := captureFatal(t, func(tb testing.TB) {
			tr := workflowtest.NewTestRunner(tb)
			state := &flakyState{
				attempts: make(map[string][]int64),
				failFor:  map[string]int{"step": 100},
			}
			ctx := context.WithValue(t.Context(), flakyKey{}, state)
			tr.RunJob(ctx, &retryParentTask{Name: "step", MaxRetries: 50}, workflowtest.WithMaxTasks(4))
		})
		assert.True(t, failed)
		assert.Contains(t, msg, "max tasks limit (4)")
	})
}

func TestRoundTripProtobufAutomationAndContextValues(t *testing.T) {
	t.Run("protobuf task", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		task := &protoTask{}
		task.SetDepth(4)
		res := tr.RunTask(t.Context(), task)
		require.NoError(t, res.Err)

		c, err := tr.Cache()
		require.NoError(t, err)
		depth, err := cache.Get[int64](t.Context(), c, "depth")
		require.NoError(t, err)
		assert.Equal(t, int64(4), depth)
	})

	t.Run("OnceStorageEvent resolves slug against TestRunner storage", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		require.NoError(t, tr.Storage().WriteBytes(t.Context(), "tbx://raw/scenes/a.txt", []byte("hello-scene")))

		res := tr.RunTask(t.Context(), automation.OnceStorageEvent(&storageEventConsumer{
			OutputURI: "tbx://processed/out",
		}, "tbx://raw/scenes/a.txt"))
		require.NoError(t, res.Err)

		got, err := tr.Storage().ReadBytes(t.Context(), "tbx://processed/out/copied.txt")
		require.NoError(t, err)
		assert.Equal(t, []byte("hello-scene"), got)
		assert.Equal(t, []workflowtest.StorageOpen{
			{Location: "raw", Permission: storage.AccessRead},
			{Location: "processed", Permission: storage.AccessReadWrite},
		}, tr.Storage().Opened())
	})

	t.Run("OnceCron populates trigger time", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		when := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		res := tr.RunTask(t.Context(), automation.OnceCron(&cronConsumer{Label: "ts"}, when))
		require.NoError(t, res.Err)

		c, err := tr.Cache()
		require.NoError(t, err)
		got, err := cache.Get[string](t.Context(), c, "ts")
		require.NoError(t, err)
		assert.Equal(t, "2026-12-30T12:00:00Z", got)
	})

	t.Run("caller context.WithValue flows into Execute", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t, workflowtest.WithCluster("eu-west"))
		ctx := context.WithValue(t.Context(), depContextKey{}, "injected-db")
		res := tr.RunTask(ctx, &contextEchoTask{})
		require.NoError(t, res.Err)

		c, err := tr.Cache()
		require.NoError(t, err)
		got, err := cache.Get[map[string]string](t.Context(), c, "echo")
		require.NoError(t, err)
		assert.Equal(t, "injected-db", got["value"])
		assert.Equal(t, "eu-west", got["cluster"])
		assert.Equal(t, tr.JobID().String(), got["job_id"])
	})
}

func TestCacheOptionsAndHelperContext(t *testing.T) {
	t.Run("local dir, named cache, tbx URI cache, and disabled cache", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t,
			workflowtest.WithCache(cache.LocalDir(t.TempDir())),
			workflowtest.WithNamedCache("scratch", cache.URI("tbx://scratch/cache")),
		)
		c, err := tr.Cache()
		require.NoError(t, err)
		require.NoError(t, c.Set(t.Context(), "k", "v"))

		scratch, err := tr.NamedCache("scratch")
		require.NoError(t, err)
		require.NoError(t, scratch.Set(t.Context(), "s", 42))

		keys, err := tr.Storage().ListKeys(t.Context(), "tbx://scratch/cache")
		require.NoError(t, err)
		assert.NotEmpty(t, keys)

		disabled := workflowtest.NewTestRunner(t, workflowtest.WithDisableCache())
		_, err = disabled.Cache()
		require.ErrorIs(t, err, cache.ErrNoCache)
	})

	t.Run("Context helper wires clients, cache, display, and TaskInfo", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t, workflowtest.WithCluster("staging"))
		customJobID := uuid.Must(uuid.NewV7())
		ctx := tr.Context(t.Context(),
			workflowtest.WithDisplay("helper-fn"),
			workflowtest.WithTaskInfo(workflows.TaskInfo{JobID: customJobID, RetryCount: 2}),
		)

		assert.Equal(t, "helper-fn", workflows.TaskDisplay(ctx))
		info := workflows.GetTaskInfo(ctx)
		assert.Equal(t, customJobID, info.JobID)
		assert.Equal(t, "staging", info.Cluster)
		assert.Equal(t, int64(2), info.RetryCount)

		c, err := cache.Default(ctx)
		require.NoError(t, err)
		require.NoError(t, c.Set(ctx, "ok", true))
		got, err := cache.Get[bool](ctx, c, "ok")
		require.NoError(t, err)
		assert.True(t, got)
	})

	t.Run("Close is idempotent", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		require.NoError(t, tr.Close())
		require.NoError(t, tr.Close())
	})
}

func TestHarnessErrorsFailFast(t *testing.T) {
	t.Run("unregistered root task", func(t *testing.T) {
		failed, msg := captureFatal(t, func(tb testing.TB) {
			tr := workflowtest.NewTestRunner(tb, workflowtest.WithTasks(&prepareSceneTask{}))
			tr.RunTask(t.Context(), &mergeMosaicTask{Count: 1})
		})
		assert.True(t, failed)
		assert.Contains(t, msg, "not registered")
	})

	t.Run("unregistered subtask", func(t *testing.T) {
		failed, msg := captureFatal(t, func(tb testing.TB) {
			tr := workflowtest.NewTestRunner(tb, workflowtest.WithTasks(&unregisteredSubtaskParent{}))
			tr.RunTask(t.Context(), &unregisteredSubtaskParent{})
		})
		assert.True(t, failed)
		assert.Contains(t, msg, "not registered")
	})

	t.Run("non-serializable task", func(t *testing.T) {
		failed, msg := captureFatal(t, func(tb testing.TB) {
			tr := workflowtest.NewTestRunner(tb)
			tr.RunTask(t.Context(), &unserializableTask{Ch: make(chan int)})
		})
		assert.True(t, failed)
		assert.Contains(t, msg, "non-serializable")
	})

	t.Run("max tasks cycle guard", func(t *testing.T) {
		failed, msg := captureFatal(t, func(tb testing.TB) {
			tr := workflowtest.NewTestRunner(tb)
			tr.RunJob(t.Context(), &infiniteRecursionTask{}, workflowtest.WithMaxTasks(5))
		})
		assert.True(t, failed)
		assert.Contains(t, msg, "max tasks limit (5)")
	})

	t.Run("mutually exclusive options", func(t *testing.T) {
		failed, msg := captureFatal(t, func(tb testing.TB) {
			workflowtest.NewTestRunner(tb, workflowtest.WithDisableCache(), workflowtest.WithCache(cache.Memory()))
		})
		assert.True(t, failed)
		assert.Contains(t, msg, "cannot be combined")
	})
}

func TestParallelLogCaptureIsolation(t *testing.T) {
	t.Run("WithAttrs before WithGroup preserves nesting and omits empty groups", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		res := tr.RunTask(t.Context(), &scopedLogTask{})
		require.NoError(t, res.Err)
		require.Len(t, res.Logs, 1)
		assert.Equal(t, "ingest", res.Logs[0].Attrs["service"])
		assert.Equal(t, map[string]any{"id": int64(7)}, res.Logs[0].Attrs["req"])
		assert.NotContains(t, res.Logs[0].Attrs, "empty")
	})

	t.Run("concurrent TestRunner create and close never duplicates logs", func(t *testing.T) {
		const workers = 8
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				for iter := range 4 {
					tr := workflowtest.NewTestRunner(t)
					tag := fmt.Sprintf("worker-%d-%d", i, iter)
					res := tr.RunTask(t.Context(), &fanOutTask{SceneIDs: []string{tag}, Custom: tag})
					if res.Err != nil {
						t.Errorf("worker %s failed: %v", tag, res.Err)
					}
					if assert.Len(t, res.Logs, 1) {
						assert.Equal(t, map[string]any{"custom": tag}, res.Logs[0].Attrs["meta"])
					}
					if closeErr := tr.Close(); closeErr != nil {
						t.Errorf("worker %s close failed: %v", tag, closeErr)
					}
				}
			})
		}
		wg.Wait()
	})
}

type propNode struct {
	FailAfter  int
	MaxRetries int64
	Optional   bool
	DependsOn  []int
	Work       uint64
}

type propDAGTask struct {
	Nodes []propNode
}

type propLeafTask struct {
	ID         int
	FailAfter  int
	Work       uint64
	MaxRetries int64
}

type propCounterKey struct{}

func (t *propDAGTask) Execute(ctx context.Context) error {
	futures := make([]subtask.FutureTask, len(t.Nodes))
	for i, n := range t.Nodes {
		opts := []subtask.SubmitOption{subtask.WithMaxRetries(n.MaxRetries)}
		if n.Optional {
			opts = append(opts, subtask.WithOptional())
		}
		if len(n.DependsOn) > 0 {
			deps := make([]subtask.FutureTask, len(n.DependsOn))
			for j, idx := range n.DependsOn {
				deps[j] = futures[idx]
			}
			opts = append(opts, subtask.WithDependencies(deps...))
		}
		ft, err := workflows.SubmitSubtask(ctx, &propLeafTask{ID: i, FailAfter: n.FailAfter, Work: n.Work, MaxRetries: n.MaxRetries}, opts...)
		if err != nil {
			return err
		}
		futures[i] = ft
	}
	return nil
}

func (t *propLeafTask) Execute(ctx context.Context) error {
	counters := ctx.Value(propCounterKey{}).([]*atomic.Int32)
	attempt := int(counters[t.ID].Add(1))
	workflows.Progress("units").Add(ctx, t.Work)
	if attempt <= t.FailAfter {
		return fmt.Errorf("leaf %d failed attempt %d", t.ID, attempt)
	}
	workflows.Progress("units").Done(ctx, t.Work)
	return nil
}

func TestPropertyRunJobDAGInvariants(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 7).Draw(rt, "numNodes")
		nodes := make([]propNode, n)
		counters := make([]*atomic.Int32, n)
		for i := range n {
			counters[i] = &atomic.Int32{}
			var deps []int
			for prev := range i {
				if rapid.Bool().Draw(rt, fmt.Sprintf("dep_%d_%d", i, prev)) {
					deps = append(deps, prev)
				}
			}
			nodes[i] = propNode{
				FailAfter:  rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("fail_%d", i)),
				MaxRetries: rapid.Int64Range(0, 2).Draw(rt, fmt.Sprintf("retries_%d", i)),
				Optional:   rapid.Bool().Draw(rt, fmt.Sprintf("opt_%d", i)),
				DependsOn:  deps,
				Work:       rapid.Uint64Range(1, 5).Draw(rt, fmt.Sprintf("work_%d", i)),
			}
		}

		tr := workflowtest.NewTestRunner(t)
		ctx := context.WithValue(t.Context(), propCounterKey{}, counters)
		jobRes := tr.RunJob(ctx, &propDAGTask{Nodes: nodes})

		// Invariant 1: Every root + leaf is accounted for in execution order.
		assert.Len(rt, jobRes.Tasks, n+1)

		hasMandatoryFailure := false
		var sumTotal, sumDone uint64
		for _, res := range jobRes.Tasks {
			switch res.State {
			case workflows.TaskComputed:
				require.NoError(rt, res.Err)
			case workflows.TaskFailed:
				hasMandatoryFailure = true
				require.Error(rt, res.Err)
			case workflows.TaskFailedOptional:
				require.Error(rt, res.Err)
			case workflows.TaskSkipped:
				require.NoError(rt, res.Err)
				assert.Equal(rt, 0, res.Attempts)
			case workflows.TaskQueued, workflows.TaskRunning:
				rt.Fatalf("unexpected non-terminal state: %v", res.State)
			}
			if leaf, ok := res.Task.(*propLeafTask); ok {
				assert.LessOrEqual(rt, int64(res.Attempts), leaf.MaxRetries+1)
			}
			for _, p := range res.Progress {
				if p.Label == "units" {
					sumTotal += p.Total
					sumDone += p.Done
				}
			}
		}

		// Invariant 2: Job state matches mandatory task failure status.
		if hasMandatoryFailure {
			assert.Equal(rt, job.Failed, jobRes.State)
			require.Error(rt, jobRes.Err)
		} else {
			assert.Equal(rt, job.Completed, jobRes.State)
			require.NoError(rt, jobRes.Err)
		}

		// Invariant 3: Aggregated job progress equals the sum of per-task progress.
		if sumTotal > 0 {
			require.Len(rt, jobRes.Progress, 1)
			assert.Equal(rt, sumTotal, jobRes.Progress[0].Total)
			assert.Equal(rt, sumDone, jobRes.Progress[0].Done)
		}
	})
}
