package workflowtest_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	examplesv1 "github.com/tilebox/tilebox-go/protogen/examples/v1"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	workflows "github.com/tilebox/tilebox-go/workflows/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/automation"
	"github.com/tilebox/tilebox-go/workflows/v1/job"
	"github.com/tilebox/tilebox-go/workflows/v1/workflowtest"
	"gocloud.dev/blob/memblob"
	"gocloud.dev/gcerrors"
	"google.golang.org/protobuf/proto"
)

func makeScene(id uuid.UUID, granule string) *examplesv1.Sentinel2Msi {
	return examplesv1.Sentinel2Msi_builder{
		Id:          datasetsv1.UUID_builder{Uuid: id[:]}.Build(),
		GranuleName: &granule,
	}.Build()
}

func TestStorageFakeRoundTripAndSemantics(t *testing.T) {
	t.Run("in-memory bucket lifecycle, prefix URI, ListObjects, DeleteObjects, CreateObjectURL", func(t *testing.T) {
		s, err := workflowtest.NewStorage()
		require.NoError(t, err)
		defer func() { _ = s.Close() }()

		// Exists and ListKeys on missing locations do not create stores or record opens.
		exists, err := s.Exists(t.Context(), "tbx://missing/file.txt")
		require.NoError(t, err)
		assert.False(t, exists)
		keys, err := s.ListKeys(t.Context(), "tbx://missing")
		require.NoError(t, err)
		assert.Empty(t, keys)
		assert.Empty(t, s.Opened())

		// Write via helper, then read/write via real *storage.Client with defer b.Close().
		require.NoError(t, s.WriteBytes(t.Context(), "tbx://default/inputs/a.txt", []byte("alpha")))
		b, err := s.Client().OpenURI(t.Context(), "tbx://default/inputs", storage.WithReadAccess())
		require.NoError(t, err)
		got, err := b.ReadAll(t.Context(), "a.txt")
		require.NoError(t, err)
		assert.Equal(t, []byte("alpha"), got)
		// Read-only buckets reject writes and deletes with PermissionDenied.
		writeErr := b.WriteAll(t.Context(), "nope.txt", []byte("x"), nil)
		require.Error(t, writeErr)
		assert.Equal(t, gcerrors.PermissionDenied, gcerrors.Code(writeErr))
		delErr := b.Delete(t.Context(), "a.txt")
		require.Error(t, delErr)
		assert.Equal(t, gcerrors.PermissionDenied, gcerrors.Code(delErr))
		require.NoError(t, b.Close())

		// Shared store stays open after task closes its borrowed handle.
		b2, err := s.Client().OpenBucket(t.Context(), "default", storage.WithWriteAccess())
		require.NoError(t, err)
		require.NoError(t, b2.WriteAll(t.Context(), "outputs/b.txt", []byte("beta"), nil))
		require.NoError(t, b2.WriteAll(t.Context(), "outputs/sub/c.txt", []byte("gamma"), nil))
		require.NoError(t, b2.Close())

		assert.Equal(t, []workflowtest.StorageOpen{
			{Location: "default", Permission: storage.AccessRead},
			{Location: "default", Permission: storage.AccessReadWrite},
		}, s.Opened())

		page, err := s.Client().ListObjects(t.Context(), "default", storage.ListObjectsOptions{Prefix: "outputs/", Delimiter: "/"})
		require.NoError(t, err)
		require.Len(t, page.Objects, 1)
		assert.Equal(t, "outputs/b.txt", page.Objects[0].Key)
		assert.Equal(t, []string{"outputs/sub/"}, page.CommonPrefixes)

		urlRes, err := s.Client().CreateObjectURLByURI(t.Context(), "tbx://default/outputs/b.txt", storage.ObjectURLOptions{})
		require.NoError(t, err)
		assert.Contains(t, urlRes.URL, "https://in-memory.tilebox.invalid/default/outputs/b.txt")
		assert.NotNil(t, urlRes.ExpiresAt)

		delRes, err := s.Client().DeleteObjectsByPrefix(t.Context(), "default", "outputs/", 10)
		require.NoError(t, err)
		assert.Equal(t, int64(2), delRes.DeletedCount)
		assert.False(t, delRes.HasMore)

		exists, err = s.Exists(t.Context(), "tbx://default/outputs/b.txt")
		require.NoError(t, err)
		assert.False(t, exists)

		loc, err := s.Client().Get(t.Context(), "default")
		require.NoError(t, err)
		byID, err := s.Client().GetByID(t.Context(), loc.ID)
		require.NoError(t, err)
		assert.Equal(t, "default", byID.Slug)

		// Unmapped OpenBucketByID preserves the requested UUID across GetByID, List, and reopen.
		customID := uuid.New()
		customW, err := s.Client().OpenBucketByID(t.Context(), customID, storage.WithWriteAccess())
		require.NoError(t, err)
		require.NoError(t, customW.WriteAll(t.Context(), "item.txt", []byte("by-id"), nil))
		require.NoError(t, customW.Close())

		customLoc, err := s.Client().GetByID(t.Context(), customID)
		require.NoError(t, err)
		assert.Equal(t, customID, customLoc.ID)
		listed, err := s.Client().List(t.Context())
		require.NoError(t, err)
		var foundCustom bool
		for _, item := range listed {
			if item.ID == customID {
				foundCustom = true
			}
		}
		assert.True(t, foundCustom)

		customR, err := s.Client().OpenBucketByID(t.Context(), customID, storage.WithReadAccess())
		require.NoError(t, err)
		gotByID, err := customR.ReadAll(t.Context(), "item.txt")
		require.NoError(t, err)
		assert.Equal(t, []byte("by-id"), gotByID)
		require.NoError(t, customR.Close())
	})

	t.Run("root dir, location dir, and caller-owned bucket", func(t *testing.T) {
		rootDir := t.TempDir()
		customDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(customDir, "seed.bin"), []byte("seeded"), 0o600))
		callerBucket := memblob.OpenBucket(nil)
		defer func() { _ = callerBucket.Close() }()

		s, err := workflowtest.NewStorage(
			workflowtest.WithRootDir(rootDir),
			workflowtest.WithLocationDir("fixtures", customDir),
			workflowtest.WithLocationBucket("external", callerBucket),
		)
		require.NoError(t, err)

		// Peek on non-existent root subdir does not create directory.
		exists, err := s.Exists(t.Context(), "tbx://uncreated/x.txt")
		require.NoError(t, err)
		assert.False(t, exists)
		_, statErr := os.Stat(filepath.Join(rootDir, "uncreated"))
		assert.True(t, os.IsNotExist(statErr))

		data, err := s.ReadBytes(t.Context(), "tbx://fixtures/seed.bin")
		require.NoError(t, err)
		assert.Equal(t, []byte("seeded"), data)

		require.NoError(t, s.WriteBytes(t.Context(), "tbx://external/k.txt", []byte("ext")))
		require.NoError(t, s.WriteBytes(t.Context(), "tbx://results/out.txt", []byte("on-disk")))

		onDisk, err := os.ReadFile(filepath.Join(rootDir, "results", "out.txt"))
		require.NoError(t, err)
		assert.Equal(t, []byte("on-disk"), onDisk)

		// Invalid prefix returns InvalidArgument even when the location has no objects.
		_, badPrefixErr := s.Client().DeleteObjectsByPrefix(t.Context(), "missing", "no-trailing-slash", 10)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(badPrefixErr))

		// Reject empty or control-character root directory and symlinks.
		_, err = workflowtest.NewStorage(workflowtest.WithRootDir("   "))
		require.Error(t, err)
		linkTarget := t.TempDir()
		require.NoError(t, os.Symlink(linkTarget, filepath.Join(rootDir, "linked")))
		sSym, err := workflowtest.NewStorage(workflowtest.WithRootDir(rootDir))
		require.NoError(t, err)
		defer func() { _ = sSym.Close() }()
		_, err = sSym.Exists(t.Context(), "tbx://linked/secret.txt")
		require.ErrorContains(t, err, "symlink")

		// Storage.Close does not close caller-supplied bucket.
		require.NoError(t, s.Close())
		extData, err := callerBucket.ReadAll(t.Context(), "k.txt")
		require.NoError(t, err)
		assert.Equal(t, []byte("ext"), extData)
	})
}

func TestDatasetsFakeRoundTripAndRecording(t *testing.T) {
	ds := workflowtest.NewDatasets()
	id1 := uuid.New()
	id2 := uuid.New()
	id3 := uuid.New()

	require.NoError(t, ds.Add("open_data.s2", "L2A",
		workflowtest.WithDatapoints(makeScene(id1, "G1"), makeScene(id2, "G2")),
	))
	require.NoError(t, ds.Add("open_data.s2", "L1C",
		workflowtest.WithDatapoint(id3, makeScene(id3, "G3")),
		workflowtest.WithQueryFunc(func(_ context.Context, _ *datasetsv1.QueryRequest) ([]proto.Message, error) {
			return []proto.Message{makeScene(id3, "G3-dynamic")}, nil
		}),
	))

	client := ds.Client()
	meta, err := client.Get(t.Context(), "open_data.s2")
	require.NoError(t, err)
	assert.Equal(t, "open_data.s2", meta.Slug)

	l2a, err := client.GetCollection(t.Context(), meta.ID, "L2A")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), l2a.Count)

	// Query single collection via QueryInto.
	var scenes []*examplesv1.Sentinel2Msi
	require.NoError(t, client.QueryInto(t.Context(), meta.ID, &scenes, datasets.WithCollections(l2a)))
	require.Len(t, scenes, 2)
	assert.Equal(t, "G1", scenes[0].GetGranuleName())
	assert.Equal(t, "G2", scenes[1].GetGranuleName())

	// Query across all collections (static + dynamic QueryFunc) with limit.
	var all []*examplesv1.Sentinel2Msi
	require.NoError(t, client.QueryInto(t.Context(), meta.ID, &all, datasets.WithLimit(2)))
	require.Len(t, all, 2)
	assert.Equal(t, "G3-dynamic", all[0].GetGranuleName()) // L1C sorts before L2A

	// Auto-extracted UUID lookup via GetDatapointInto.
	var found examplesv1.Sentinel2Msi
	require.NoError(t, client.GetDatapointInto(t.Context(), meta.ID, id2, &found))
	assert.Equal(t, "G2", found.GetGranuleName())

	// Explicit WithDatapoint lookup.
	var foundExplicit examplesv1.Sentinel2Msi
	require.NoError(t, client.GetDatapointInto(t.Context(), meta.ID, id3, &foundExplicit))
	assert.Equal(t, "G3", foundExplicit.GetGranuleName())

	// Lookup with uuid.Nil does not match datapoints without an id field.
	noIDGranule := "NO-ID"
	require.NoError(t, ds.Add("open_data.s2", "NOID",
		workflowtest.WithDatapoints(examplesv1.Sentinel2Msi_builder{GranuleName: &noIDGranule}.Build()),
	))
	err = client.GetDatapointInto(t.Context(), meta.ID, uuid.Nil, &found)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// Ingest and typed unmarshal helper.
	toIngest := []*examplesv1.Sentinel2Msi{makeScene(uuid.New(), "NEW")}
	ingestRes, err := client.Ingest(t.Context(), l2a.ID, &toIngest, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), ingestRes.NumCreated)

	require.Len(t, ds.Ingested(), 1)
	unmarshaled, err := workflowtest.IngestedAs[examplesv1.Sentinel2Msi](ds.Ingested()[0])
	require.NoError(t, err)
	require.Len(t, unmarshaled, 1)
	assert.Equal(t, "NEW", unmarshaled[0].GetGranuleName())

	// Delete removes datapoint from both lookup table and Query results, and updates Count.
	deleted, err := client.DeleteDatapointIDs(t.Context(), l2a.ID, []uuid.UUID{id2})
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
	err = client.GetDatapointInto(t.Context(), meta.ID, id2, &found)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	var afterDelete []*examplesv1.Sentinel2Msi
	require.NoError(t, client.QueryInto(t.Context(), meta.ID, &afterDelete, datasets.WithCollections(l2a)))
	require.Len(t, afterDelete, 1)
	assert.Equal(t, "G1", afterDelete[0].GetGranuleName())
	l2aAfter, err := client.GetCollection(t.Context(), meta.ID, "L2A")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), l2aAfter.Count)

	// Re-seeding replaces static datapoints cleanly and clears any prior QueryFunc.
	require.NoError(t, ds.Add("open_data.s2", "L1C", workflowtest.WithDatapoints(makeScene(id3, "G3-static"))))
	var replaced []*examplesv1.Sentinel2Msi
	l1c, err := client.GetCollection(t.Context(), meta.ID, "L1C")
	require.NoError(t, err)
	require.NoError(t, client.QueryInto(t.Context(), meta.ID, &replaced, datasets.WithCollections(l1c)))
	require.Len(t, replaced, 1)
	assert.Equal(t, "G3-static", replaced[0].GetGranuleName())

	// CreateOrUpdate + GetOrCreateCollection work for tasks creating new datasets.
	created, err := client.CreateOrUpdate(t.Context(), datasets.KindTemporal, "custom.metrics", "Metrics", nil)
	require.NoError(t, err)
	col, err := client.GetOrCreateCollection(t.Context(), created.ID, "daily")
	require.NoError(t, err)
	assert.Equal(t, "daily", col.Name)

	assert.Len(t, ds.Queries(), 4)
	assert.Len(t, ds.Finds(), 4)
	assert.Len(t, ds.Deleted(), 1)
}

type customMockJobs struct {
	workflows.JobClient

	called int
}

func (m *customMockJobs) Submit(_ context.Context, jobName string, _ []workflows.Task, _ ...job.SubmitOption) (*workflows.Job, error) {
	m.called++
	return &workflows.Job{ID: uuid.Must(uuid.NewV7()), Name: jobName, State: job.Submitted}, nil
}

type submitJobTask struct{}

func (t *submitJobTask) Execute(ctx context.Context) error {
	_, err := workflows.Jobs(ctx).Submit(ctx, "child-job", []workflows.Task{
		automation.OnceStorageEvent(&storageEventConsumer{OutputURI: "tbx://out"}, "tbx://raw/file.tif"),
	}, job.WithClusterSlug("workers"), job.WithMaxRetries(2), job.WithWorkflow("my-wf"))
	return err
}

func TestJobsFakeAndCustomJobClientOverride(t *testing.T) {
	t.Run("built-in Jobs fake records submissions and supports Get/Cancel/Retry/Query", func(t *testing.T) {
		tr := workflowtest.NewTestRunner(t)
		res := tr.RunTask(t.Context(), &submitJobTask{})
		require.NoError(t, res.Err)

		submitted := tr.Jobs().Submitted()
		require.Len(t, submitted, 1)
		assert.Equal(t, "child-job", submitted[0].Job.Name)
		assert.Equal(t, "workers", submitted[0].ClusterSlug)
		assert.Equal(t, int64(2), submitted[0].MaxRetries)
		assert.Equal(t, "my-wf", submitted[0].WorkflowReference)
		require.Len(t, submitted[0].Tasks, 1)
		consumer, ok := submitted[0].Tasks[0].(*storageEventConsumer)
		require.True(t, ok)
		assert.Equal(t, "file.tif", consumer.Trigger.ObjectKey)
		assert.NotEqual(t, uuid.Nil, consumer.Trigger.StorageLocationID)

		got, err := tr.Jobs().Get(t.Context(), submitted[0].Job.ID)
		require.NoError(t, err)
		assert.Equal(t, job.Submitted, got.State)

		require.NoError(t, tr.Jobs().Cancel(t.Context(), got.ID))
		got, err = tr.Jobs().Get(t.Context(), got.ID)
		require.NoError(t, err)
		assert.Equal(t, job.Canceled, got.State)

		retried, err := tr.Jobs().Retry(t.Context(), got.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(0), retried)

		page, err := tr.Jobs().QueryPage(t.Context(), job.WithJobStates(job.Canceled), job.WithJobName("child-job"), job.WithWorkflowReferences("my-wf"))
		require.NoError(t, err)
		require.Len(t, page.Jobs, 1)
		emptyPage, err := tr.Jobs().QueryPage(t.Context(), job.WithWorkflowReferences("other-wf"))
		require.NoError(t, err)
		assert.Empty(t, emptyPage.Jobs)

		// Empty workflow reference filter does not match unscoped jobs.
		_, err = tr.Jobs().Submit(t.Context(), "unscoped-job", []workflows.Task{&submitJobTask{}})
		require.NoError(t, err)
		emptyRefPage, err := tr.Jobs().QueryPage(t.Context(), job.WithWorkflowReferences(""))
		require.NoError(t, err)
		assert.Empty(t, emptyRefPage.Jobs)

		_, err = tr.Jobs().Get(t.Context(), uuid.New())
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	})

	t.Run("WithJobsClient supports custom mock implementations", func(t *testing.T) {
		mockJobs := &customMockJobs{}
		tr := workflowtest.NewTestRunner(t, workflowtest.WithJobsClient(mockJobs))
		assert.Nil(t, tr.Jobs())

		res := tr.RunTask(t.Context(), &submitJobTask{})
		require.NoError(t, res.Err)
		assert.Equal(t, 1, mockJobs.called)
	})
}
