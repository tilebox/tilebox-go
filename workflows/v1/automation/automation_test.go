package automation

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	storage "github.com/tilebox/tilebox-go/storage/v1"
)

type (
	sampleStorageTask struct {
		StorageEventTask

		DatasetSlug string `json:"dataset_slug"`
	}

	sampleCronTask struct {
		CronTask

		DatasetSlug string `json:"dataset_slug"`
	}
)

func TestStorageEventTypeAlias(t *testing.T) {
	assert.Equal(t, storage.StorageEventTypeCreated, StorageEventCreated)
	assert.Equal(t, storage.StorageEventTypeUnspecified, StorageEventUnspecified)
}

func TestEmbeddedTriggerExcludedFromJSON(t *testing.T) {
	st := &sampleStorageTask{DatasetSlug: "s2"}
	st.Trigger = TriggeredStorageEvent{
		StorageLocationID: uuid.New(),
		Type:              StorageEventCreated,
		ObjectKey:         "2026/scene.tif",
	}
	raw, err := json.Marshal(st)
	require.NoError(t, err)
	assert.JSONEq(t, `{"dataset_slug":"s2"}`, string(raw))

	ct := &sampleCronTask{DatasetSlug: "landsat"}
	ct.Trigger = TriggeredCronEvent{Time: time.Now().UTC()}
	raw, err = json.Marshal(ct)
	require.NoError(t, err)
	assert.JSONEq(t, `{"dataset_slug":"landsat"}`, string(raw))
}

func TestOnceConstructors(t *testing.T) {
	triggerAt := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)
	cronTask := &sampleCronTask{DatasetSlug: "landsat"}
	gotCron := OnceCron(cronTask, triggerAt)
	assert.Same(t, cronTask, gotCron.Task)
	require.NotNil(t, gotCron.CronTime)
	assert.Equal(t, triggerAt, *gotCron.CronTime)
	assert.Nil(t, gotCron.StorageURI)
	assert.True(t, cronTask.Trigger.Time.IsZero(), "OnceCron must not mutate the task")

	storageTask := &sampleStorageTask{DatasetSlug: "s2"}
	gotStorage := OnceStorageEvent(storageTask, "tbx://incoming-imagery/2026/scene.tif")
	assert.Same(t, storageTask, gotStorage.Task)
	assert.Nil(t, gotStorage.CronTime)
	require.NotNil(t, gotStorage.StorageURI)
	assert.Equal(t, "tbx://incoming-imagery/2026/scene.tif", *gotStorage.StorageURI)
	assert.Empty(t, storageTask.Trigger.ObjectKey, "OnceStorageEvent must not mutate the task")
}

func TestCreateOptions(t *testing.T) {
	wfID := uuid.New()
	tests := []struct {
		name    string
		options []CreateOption
		want    CreateOptions
	}{
		{
			name:    "with cluster slug",
			options: []CreateOption{WithClusterSlug("ingestion")},
			want:    CreateOptions{ClusterSlug: "ingestion"},
		},
		{
			name:    "with workflow",
			options: []CreateOption{WithWorkflow("scene-qa")},
			want:    CreateOptions{WorkflowReference: new("scene-qa")},
		},
		{
			name:    "with workflow id",
			options: []CreateOption{WithWorkflowID(wfID)},
			want:    CreateOptions{WorkflowID: &wfID},
		},
		{
			name:    "with max retries",
			options: []CreateOption{WithMaxRetries(3)},
			want:    CreateOptions{MaxRetries: 3},
		},
		{
			name:    "with display",
			options: []CreateOption{WithDisplay("Daily check")},
			want:    CreateOptions{Display: "Daily check"},
		},
		{
			name:    "with disabled",
			options: []CreateOption{WithDisabled()},
			want:    CreateOptions{Disabled: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got CreateOptions
			for _, opt := range tt.options {
				opt(&got)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
