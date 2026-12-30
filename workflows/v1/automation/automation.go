// Package automation defines typed task embeds, trigger events, creation options,
// and one-off submission helpers for Tilebox Workflows cron and storage-event automations.
package automation

import (
	"time"

	"github.com/google/uuid"
	storage "github.com/tilebox/tilebox-go/storage/v1"
)

// StorageEventType identifies the kind of object event that triggered a StorageEventTask.
// Valid values are StorageEventCreated ("created") and StorageEventUnspecified ("unspecified").
type StorageEventType = storage.StorageEventType

const (
	// StorageEventUnspecified indicates an unknown or unset storage event type.
	StorageEventUnspecified = storage.StorageEventTypeUnspecified
	// StorageEventCreated indicates a new or overwritten object was created in the storage location.
	StorageEventCreated = storage.StorageEventTypeCreated
)

// TriggeredStorageEvent describes the storage object event that triggered a StorageEventTask.
type TriggeredStorageEvent struct {
	// StorageLocationID is the UUID of the storage location where the event occurred.
	StorageLocationID uuid.UUID
	// Type is the kind of storage event (such as StorageEventCreated).
	Type StorageEventType
	// ObjectKey is the object key relative to the storage location root.
	ObjectKey string
}

// TriggeredCronEvent describes the schedule fire that triggered a CronTask.
type TriggeredCronEvent struct {
	// Time is the scheduled UTC timestamp when the cron trigger fired.
	Time time.Time
}

// StorageTrigger pairs a storage location slug with a glob pattern for Automations.CreateStorageEvent.
type StorageTrigger struct {
	// LocationSlug is the slug of the storage location to watch (such as "incoming-imagery").
	LocationSlug string
	// GlobPattern matches object keys relative to the storage location root (such as "**.{tif,tiff}").
	GlobPattern string
}

// StorageEventTask is embedded by value in task structs triggered by storage-event automations.
// When executed by a TaskRunner, Trigger is populated from the incoming automation event.
// Trigger is excluded from JSON serialization; for protobuf tasks (embedding a proto.Message),
// proto.Marshal also ignores this embedded struct and serializes only the protobuf fields.
//
// In unit tests, set Trigger directly on the task struct before calling Execute(ctx).
// To submit a one-off run via Jobs.Submit, wrap the task pointer with OnceStorageEvent.
type StorageEventTask struct {
	// Trigger holds the storage event (location UUID, event type, and object key) that fired this task.
	Trigger TriggeredStorageEvent `json:"-"`
}

// CronTask is embedded by value in task structs triggered by cron automations.
// When executed by a TaskRunner, Trigger is populated from the incoming automation event.
// Trigger is excluded from JSON serialization; for protobuf tasks (embedding a proto.Message),
// proto.Marshal also ignores this embedded struct and serializes only the protobuf fields.
//
// In unit tests, set Trigger directly on the task struct before calling Execute(ctx).
// To submit a one-off run via Jobs.Submit, wrap the task pointer with OnceCron.
type CronTask struct {
	// Trigger holds the scheduled UTC timestamp when the cron automation fired.
	Trigger TriggeredCronEvent `json:"-"`
}

// StorageEvent is satisfied by any task pointer whose struct embeds StorageEventTask.
type StorageEvent interface {
	isStorageEventTask()
}

// Cron is satisfied by any task pointer whose struct embeds CronTask.
type Cron interface {
	isCronTask()
}

func (*StorageEventTask) isStorageEventTask() {}
func (*CronTask) isCronTask()                 {}

// TriggeredTask wraps a CronTask or StorageEventTask with a synthetic one-off trigger
// for submission via Jobs.Submit or SubmitSubtask. Construct one with OnceCron or OnceStorageEvent.
type TriggeredTask struct {
	// Task is the underlying CronTask or StorageEventTask pointer.
	Task any
	// CronTime holds the scheduled fire timestamp for OnceCron submissions; nil for storage-event submissions.
	CronTime *time.Time
	// StorageURI holds the "tbx://<slug>/<path>" object URI for OnceStorageEvent submissions; nil for cron submissions.
	StorageURI *string
}

// OnceCron wraps a CronTask pointer with a one-off trigger timestamp for submission via Jobs.Submit.
// If triggerTime is zero, time.Now().UTC() is used when the task is submitted.
// The original task is not modified, so it can be reused across multiple submissions.
//
// Parameters:
//   - task: Pointer to a task struct embedding CronTask.
//   - triggerTime: Scheduled timestamp to populate on Trigger.Time (converted to UTC); pass time.Time{} for now.
func OnceCron(task Cron, triggerTime time.Time) TriggeredTask {
	return TriggeredTask{
		Task:     task,
		CronTime: &triggerTime,
	}
}

// OnceStorageEvent wraps a StorageEventTask pointer with a synthetic storage event for submission via Jobs.Submit.
// uri must be a "tbx://<slug>/<path>" object URI; Jobs.Submit resolves the storage location slug to its UUID
// automatically (caching lookups per unique slug within a single submission).
// The original task is not modified, so it can be reused across multiple submissions.
//
// Parameters:
//   - task: Pointer to a task struct embedding StorageEventTask.
//   - uri: Tilebox storage object URI (such as "tbx://incoming-imagery/2026/scene.tif").
func OnceStorageEvent(task StorageEvent, uri string) TriggeredTask {
	return TriggeredTask{
		Task:       task,
		StorageURI: &uri,
	}
}
