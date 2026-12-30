package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/automation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxInboundObjectKeyBytes = 4096

// TaskIdentifier is the struct that defines the unique identifier of a task.
// It is used to uniquely identify a task and specify its version.
type TaskIdentifier interface {
	Name() string
	Version() string
	Display() string
}

type taskIdentifier struct {
	name    string
	version string
}

var _ TaskIdentifier = &taskIdentifier{}

// NewTaskIdentifier creates a TaskIdentifier with the given name and version.
//
// Parameters:
//   - name: Non-empty task name (at most 256 bytes).
//   - version: Semantic version string in "v<major>.<minor>" format (such as "v1.0").
func NewTaskIdentifier(name, version string) TaskIdentifier {
	return taskIdentifier{
		name:    name,
		version: version,
	}
}

// Name returns the name of the task.
func (t taskIdentifier) Name() string {
	return t.name
}

// Version returns the version of the task.
func (t taskIdentifier) Version() string {
	return t.version
}

// Display returns a human-readable string representation of the task identifier, to be used in graph visualizations.
// Can be overridden during task execution to provide a more descriptive name.
func (t taskIdentifier) Display() string {
	return t.name
}

func (t taskIdentifier) String() string {
	return fmt.Sprintf("%s@%s", t.name, t.version)
}

// Task represents a submittable task payload: any JSON-serializable struct or proto.Message.
// It may optionally implement ExplicitlyIdentifiableTask and ExecutableTask.
type Task any

// ExplicitlyIdentifiableTask provides an explicit name and version for a task instead of deriving them from its Go struct name and version "v0.0".
type ExplicitlyIdentifiableTask interface {
	// Identifier returns the task's name, version, and default display label.
	Identifier() TaskIdentifier
}

// ExecutableTask is implemented by tasks that can be registered with and executed by a TaskRunner.
type ExecutableTask interface {
	// Execute runs the task with a task execution context supporting SubmitSubtask, Progress, GetTaskInfo, TaskDisplay, SetTaskDisplay, GetCurrentCluster, Datasets, Storage, Jobs, cache.Default, and cache.Named.
	// Returning a non-nil error marks the task as failed and consumes a retry unless it wraps ErrTaskInterrupted.
	Execute(ctx context.Context) error
}

func identifierFromTask(task Task) TaskIdentifier {
	if identifiableTask, ok := task.(ExplicitlyIdentifiableTask); ok {
		return identifiableTask.Identifier()
	}
	return &taskIdentifier{
		name:    getStructName(task),
		version: "v0.0", // default version
	}
}

// ValidateIdentifier performs client-side validation on a task identifier.
func ValidateIdentifier(identifier TaskIdentifier) error {
	if identifier.Name() == "" {
		return errors.New("task name is empty")
	}
	if len(identifier.Name()) > 256 {
		return errors.New("task name is too long")
	}
	_, _, err := parseVersion(identifier.Version())
	if err != nil {
		return err
	}
	return nil
}

var versionPattern = regexp.MustCompile(`^v(\d+)\.(\d+)$`)

// parseVersion parses the major and minor version from a string in the format "vMajor.Minor" and returns them as int64.
// If the version string is not in the correct format, an error is returned. It uses a regular expression to parse the version.
func parseVersion(version string) (int64, int64, error) {
	match := versionPattern.FindStringSubmatch(version)
	if len(match) != 3 { // first the whole match, then the two submatches (major and minor version)
		return 0, 0, fmt.Errorf("invalid task version: %s. expected format v<major>.<minor>, e.g. v3.2", version)
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid major version: %s", match[1])
	}
	minor, err := strconv.Atoi(match[2])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid minor version: %s", match[2])
	}
	return int64(major), int64(minor), nil
}

// getStructName returns the struct name of a task. If the task is a pointer, the name of the pointed-to type is returned.
// This function is used to generate a default identifier name for a task if it doesn't provide an explicit identifier.
func getStructName(task any) string {
	t := reflect.TypeOf(task)
	if t.Kind() == reflect.Pointer {
		return t.Elem().Name()
	}
	return t.Name()
}

type (
	storageLocationGetter interface {
		Get(ctx context.Context, slug string) (*storage.Location, error)
	}

	automationKind uint8

	automationEmbed struct {
		kind       automationKind
		fieldIndex []int
	}

	preparedSubmission struct {
		identifier   TaskIdentifier
		args         []byte
		triggerKind  automationKind
		cronTime     time.Time
		locationSlug string
		objectKey    string
	}
)

const (
	automationKindNone automationKind = iota
	automationKindStorageEvent
	automationKindCron
)

var (
	protoMessageType          = reflect.TypeFor[proto.Message]()
	storageEventInterfaceType = reflect.TypeFor[automation.StorageEvent]()
	cronInterfaceType         = reflect.TypeFor[automation.Cron]()
	storageEventTaskType      = reflect.TypeFor[automation.StorageEventTask]()
	cronTaskType              = reflect.TypeFor[automation.CronTask]()
)

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	k := rv.Kind()
	if k == reflect.Pointer || k == reflect.Interface || k == reflect.Map || k == reflect.Slice || k == reflect.Func || k == reflect.Chan {
		return rv.IsNil()
	}
	return false
}

// findAutomationEmbed inspects task's struct type once and locates any embedded
// automation.StorageEventTask or automation.CronTask, rejecting double embeds and pointer embeds.
func findAutomationEmbed(task any) (automationEmbed, error) {
	if isNilValue(task) {
		return automationEmbed{}, nil
	}
	rt := reflect.TypeOf(task)
	if rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		return automationEmbed{}, nil
	}
	var found automationEmbed
	if err := walkAutomationEmbeds(rt, nil, &found); err != nil {
		return automationEmbed{}, err
	}
	return found, nil
}

func walkAutomationEmbeds(structType reflect.Type, prefix []int, found *automationEmbed) error {
	for field := range structType.Fields() {
		if !field.Anonymous {
			continue
		}
		ft := field.Type
		if ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Interface {
			kindName := "pointer"
			if ft.Kind() == reflect.Interface {
				kindName = "interface"
			}
			if ft.Implements(storageEventInterfaceType) {
				return fmt.Errorf("task must embed automation.StorageEventTask by value, not %s", kindName)
			}
			if ft.Implements(cronInterfaceType) {
				return fmt.Errorf("task must embed automation.CronTask by value, not %s", kindName)
			}
			continue
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		path := append(append([]int(nil), prefix...), field.Index...)
		switch ft {
		case storageEventTaskType:
			switch found.kind {
			case automationKindCron:
				return errors.New("task cannot embed both automation.StorageEventTask and automation.CronTask")
			case automationKindStorageEvent:
				return errors.New("task cannot embed automation.StorageEventTask more than once")
			case automationKindNone:
				found.kind = automationKindStorageEvent
				found.fieldIndex = path
			}
		case cronTaskType:
			switch found.kind {
			case automationKindStorageEvent:
				return errors.New("task cannot embed both automation.StorageEventTask and automation.CronTask")
			case automationKindCron:
				return errors.New("task cannot embed automation.CronTask more than once")
			case automationKindNone:
				found.kind = automationKindCron
				found.fieldIndex = path
			}
		default:
			if err := walkAutomationEmbeds(ft, path, found); err != nil {
				return err
			}
		}
	}
	return nil
}

func marshalTaskPayload(task Task) ([]byte, error) {
	if isNilValue(task) {
		return nil, errors.New("cannot marshal nil task")
	}
	if taskProto, isProtobuf := task.(proto.Message); isProtobuf {
		if !taskProto.ProtoReflect().IsValid() {
			return nil, errors.New("protobuf task has nil embedded proto message")
		}
		input, err := proto.Marshal(taskProto)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal protobuf task: %w", err)
		}
		return input, nil
	}
	if rt := reflect.TypeOf(task); rt.Kind() == reflect.Struct && reflect.PointerTo(rt).Implements(protoMessageType) {
		return nil, errors.New("protobuf task must be passed as a pointer")
	}
	input, err := json.Marshal(task)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal task: %w", err)
	}
	return input, nil
}

func unmarshalTaskPayload(taskStruct ExecutableTask, data []byte) error {
	if protoMsg, isProtobuf := taskStruct.(proto.Message); isProtobuf {
		if !protoMsg.ProtoReflect().IsValid() {
			return errors.New("protobuf task has nil embedded proto message")
		}
		if err := proto.Unmarshal(data, protoMsg); err != nil {
			return fmt.Errorf("failed to unmarshal protobuf task: %w", err)
		}
		return nil
	}
	if err := json.Unmarshal(data, taskStruct); err != nil {
		return fmt.Errorf("failed to unmarshal json task: %w", err)
	}
	return nil
}

func storageLocationResolver(ctx context.Context, client storageLocationGetter) func(slug string) (uuid.UUID, error) {
	if client == nil {
		return nil
	}
	cache := make(map[string]uuid.UUID)
	return func(slug string) (uuid.UUID, error) {
		if id, ok := cache[slug]; ok {
			return id, nil
		}
		loc, err := client.Get(ctx, slug)
		if err != nil {
			return uuid.Nil, fmt.Errorf("failed to resolve storage location %q: %w", slug, err)
		}
		if loc == nil || loc.ID == uuid.Nil {
			return uuid.Nil, fmt.Errorf("storage location %q has no valid ID", slug)
		}
		cache[slug] = loc.ID
		return loc.ID, nil
	}
}

// prepareSubmittedTask performs all local validation and payload marshaling for a submitted task
// without performing any network RPCs. Call finalize on the returned preparedSubmission to resolve
// any synthetic storage-event trigger URI and encode the final wire input.
func prepareSubmittedTask(task Task) (preparedSubmission, error) {
	if isNilValue(task) {
		return preparedSubmission{}, errors.New("cannot submit nil task")
	}

	var triggered *automation.TriggeredTask
	switch t := task.(type) {
	case automation.TriggeredTask:
		triggered = &t
	case *automation.TriggeredTask:
		triggered = t
	}

	var prepared preparedSubmission
	if triggered != nil {
		if isNilValue(triggered.Task) {
			return preparedSubmission{}, errors.New("triggered task is empty; construct one with automation.OnceCron or automation.OnceStorageEvent")
		}
		embed, err := findAutomationEmbed(triggered.Task)
		if err != nil {
			return preparedSubmission{}, err
		}
		switch {
		case triggered.CronTime != nil && triggered.StorageURI != nil:
			return preparedSubmission{}, errors.New("triggered task cannot specify both cron time and storage URI")
		case triggered.CronTime != nil:
			if embed.kind != automationKindCron {
				return preparedSubmission{}, errors.New("cron trigger requires a task embedding automation.CronTask")
			}
			prepared.triggerKind = automationKindCron
			prepared.cronTime = *triggered.CronTime
		case triggered.StorageURI != nil:
			if embed.kind != automationKindStorageEvent {
				return preparedSubmission{}, errors.New("storage event trigger requires a task embedding automation.StorageEventTask")
			}
			slug, objectKey, parseErr := storage.ParseTBXURI(*triggered.StorageURI)
			if parseErr != nil {
				return preparedSubmission{}, fmt.Errorf("invalid storage event trigger URI: %w", parseErr)
			}
			prepared.triggerKind = automationKindStorageEvent
			prepared.locationSlug = slug
			prepared.objectKey = objectKey
		default:
			return preparedSubmission{}, errors.New("triggered task is empty; construct one with automation.OnceCron or automation.OnceStorageEvent")
		}
		task = triggered.Task
	} else {
		embed, err := findAutomationEmbed(task)
		if err != nil {
			return preparedSubmission{}, err
		}
		switch embed.kind {
		case automationKindStorageEvent:
			return preparedSubmission{}, errors.New("storage event task cannot be submitted without a trigger; wrap it with automation.OnceStorageEvent")
		case automationKindCron:
			return preparedSubmission{}, errors.New("cron task cannot be submitted without a trigger; wrap it with automation.OnceCron")
		case automationKindNone:
		}
	}

	identifier := identifierFromTask(task)
	if err := ValidateIdentifier(identifier); err != nil {
		return preparedSubmission{}, fmt.Errorf("task has invalid task identifier: %w", err)
	}
	args, err := marshalTaskPayload(task)
	if err != nil {
		return preparedSubmission{}, err
	}
	prepared.identifier = identifier
	prepared.args = args
	return prepared, nil
}

func (p preparedSubmission) finalize(resolveLocation func(slug string) (uuid.UUID, error)) ([]byte, error) {
	if p.triggerKind == automationKindNone {
		return p.args, nil
	}

	var triggerBytes []byte
	var err error
	switch p.triggerKind {
	case automationKindCron:
		triggerTime := p.cronTime.UTC()
		if triggerTime.IsZero() {
			triggerTime = time.Now().UTC()
		}
		triggerBytes, err = proto.Marshal(workflowsv1.TriggeredCronEvent_builder{
			TriggerTime: timestamppb.New(triggerTime),
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to marshal cron trigger event: %w", err)
		}

	case automationKindStorageEvent:
		if resolveLocation == nil {
			return nil, errors.New("storage client is required to resolve storage event trigger URI")
		}
		locationID, resolveErr := resolveLocation(p.locationSlug)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if locationID == uuid.Nil {
			return nil, fmt.Errorf("storage location %q resolved to empty ID", p.locationSlug)
		}
		triggerBytes, err = proto.Marshal(workflowsv1.TriggeredStorageEvent_builder{
			StorageLocationId: tileboxv1.NewUUID(locationID),
			Type:              workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_CREATED,
			ObjectKey:         p.objectKey,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to marshal storage trigger event: %w", err)
		}

	case automationKindNone:
		return p.args, nil
	}

	envelope, err := proto.Marshal(workflowsv1.Automation_builder{
		TriggerEvent: triggerBytes,
		Args:         p.args,
	}.Build())
	if err != nil {
		return nil, fmt.Errorf("failed to marshal automation envelope: %w", err)
	}
	return envelope, nil
}

func unmarshalTaskInput(taskStruct ExecutableTask, embed automationEmbed, input []byte) error {
	if embed.kind == automationKindNone {
		return unmarshalTaskPayload(taskStruct, input)
	}

	var envelope workflowsv1.Automation
	if err := proto.Unmarshal(input, &envelope); err != nil {
		return fmt.Errorf("failed to unmarshal automation task envelope: %w", err)
	}
	if _, isProtobuf := taskStruct.(proto.Message); isProtobuf || len(envelope.GetArgs()) > 0 {
		if err := unmarshalTaskPayload(taskStruct, envelope.GetArgs()); err != nil {
			return err
		}
	}

	field := reflect.ValueOf(taskStruct).Elem().FieldByIndex(embed.fieldIndex)
	switch embed.kind {
	case automationKindStorageEvent:
		var eventProto workflowsv1.TriggeredStorageEvent
		if err := proto.Unmarshal(envelope.GetTriggerEvent(), &eventProto); err != nil {
			return fmt.Errorf("failed to unmarshal storage trigger event: %w", err)
		}
		locationID := eventProto.GetStorageLocationId().AsUUID()
		if locationID == uuid.Nil {
			return errors.New("storage trigger event has empty storage location ID")
		}
		objectKey := eventProto.GetObjectKey()
		if err := validateInboundObjectKey(objectKey); err != nil {
			return fmt.Errorf("invalid storage trigger event object key: %w", err)
		}
		field.FieldByName("Trigger").Set(reflect.ValueOf(automation.TriggeredStorageEvent{
			StorageLocationID: locationID,
			Type:              storageEventTypeFromProto(eventProto.GetType()),
			ObjectKey:         objectKey,
		}))

	case automationKindCron:
		var eventProto workflowsv1.TriggeredCronEvent
		if err := proto.Unmarshal(envelope.GetTriggerEvent(), &eventProto); err != nil {
			return fmt.Errorf("failed to unmarshal cron trigger event: %w", err)
		}
		var triggerTime time.Time
		if eventProto.HasTriggerTime() {
			triggerTime = eventProto.GetTriggerTime().AsTime().UTC()
		}
		field.FieldByName("Trigger").Set(reflect.ValueOf(automation.TriggeredCronEvent{
			Time: triggerTime,
		}))

	case automationKindNone:
	}
	return nil
}

func validateInboundObjectKey(key string) error {
	if key == "" {
		return errors.New("object key is empty")
	}
	if len(key) > maxInboundObjectKeyBytes {
		return fmt.Errorf("object key exceeds %d bytes", maxInboundObjectKeyBytes)
	}
	if strings.HasPrefix(key, "/") {
		return errors.New("object key must not start with '/'")
	}
	for i := range len(key) {
		b := key[i]
		if b < 0x20 || b == 0x7f {
			return errors.New("object key must not contain control characters")
		}
		if b == '\\' {
			return errors.New("object key must not contain backslashes")
		}
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "." || seg == ".." {
			return errors.New("object key must not contain '.' or '..' segments")
		}
	}
	return nil
}

func storageEventTypeFromProto(t workflowsv1.StorageEventType) automation.StorageEventType {
	switch t {
	case workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_CREATED:
		return automation.StorageEventCreated
	case workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_UNSPECIFIED:
		fallthrough
	default:
		return automation.StorageEventUnspecified
	}
}

func validateWorkflowScopeOptions(workflowID *uuid.UUID, workflowReference *string) error {
	if workflowID != nil && workflowReference != nil {
		return errors.New("cannot specify both workflow ID and workflow reference")
	}
	if workflowID != nil && *workflowID == uuid.Nil {
		return errors.New("workflow ID must be nonzero")
	}
	if workflowReference != nil && strings.TrimSpace(*workflowReference) == "" {
		return errors.New("workflow reference is required")
	}
	return nil
}

func resolveWorkflowScope(ctx context.Context, workflowService WorkflowService, workflowID *uuid.UUID, workflowReference *string) (*uuid.UUID, error) {
	if workflowReference == nil {
		return workflowID, nil
	}
	if workflowService == nil {
		return nil, errors.New("workflow service is required to resolve workflow reference")
	}
	resolved, err := workflowService.GetWorkflow(ctx, *workflowReference)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve workflow %q: %w", *workflowReference, err)
	}
	id := resolved.GetId().AsUUID()
	if id == uuid.Nil {
		return nil, fmt.Errorf("workflow %q has no valid ID", *workflowReference)
	}
	return &id, nil
}
