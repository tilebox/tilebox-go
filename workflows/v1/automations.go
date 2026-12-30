package workflows

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/storage/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/automation"
)

// Automation represents an automation prototype that can submit tasks from storage or cron triggers.
type Automation struct {
	// ID is the unique identifier of the automation.
	ID uuid.UUID
	// Name is the human-readable name of the automation.
	Name string
	// Prototype is the task submission prototype that the automation submits.
	Prototype *AutomationTaskPrototype
	// StorageEventTriggers are triggers that submit the task for matching storage events.
	StorageEventTriggers []*StorageEventTrigger
	// CronTriggers are triggers that submit the task on a schedule.
	CronTriggers []*CronTrigger
	// Disabled reports whether the automation is paused.
	Disabled bool
}

// AutomationTaskPrototype is the single task submitted by an automation.
type AutomationTaskPrototype struct {
	// ClusterSlug is the cluster where the task should run.
	ClusterSlug string
	// Identifier identifies the task implementation.
	Identifier TaskIdentifier
	// WorkflowID scopes the task to a workflow. Nil means unscoped.
	// Update replaces scope as well: fetch the prototype first to preserve it.
	WorkflowID *uuid.UUID
	// Display is a human-readable task label.
	Display string
	// Dependencies are task dependency indexes.
	Dependencies []int64
	// MaxRetries is the maximum number of automatic retries for the task.
	MaxRetries int64
	// Input contains serialized custom task arguments, without the automation event wrapper.
	// The server adds the wrapper when a trigger fires.
	Input []byte
}

// StorageEventTrigger submits an automation task when a matching object is created in a storage location.
type StorageEventTrigger struct {
	// ID is the unique identifier of the trigger.
	ID uuid.UUID
	// StorageLocation is the storage location watched by this trigger.
	StorageLocation *storage.Location
	// GlobPattern matches objects/files in the storage location.
	GlobPattern string
}

// CronTrigger submits an automation task on a cron schedule.
type CronTrigger struct {
	// ID is the unique identifier of the trigger.
	ID uuid.UUID
	// Schedule is the cron schedule for the trigger.
	Schedule string
}

type AutomationClient interface {
	// Create creates an automation with one or more triggers of exactly one type: storage or cron.
	// Leave the automation and trigger IDs zero; the server generates them.
	// Storage locations must already exist; only their slugs are used.
	Create(ctx context.Context, automation *Automation) (*Automation, error)

	// CreateCron creates a cron automation that submits task on one or more cron schedules.
	// Task arguments are serialized automatically (protobuf for proto.Message tasks, JSON otherwise),
	// and the task identifier is derived from task (respecting ExplicitlyIdentifiableTask).
	//
	// Parameters:
	//   - name: Human-readable name for the automation.
	//   - task: Task prototype embedding automation.CronTask whose arguments are replayed on each trigger.
	//   - schedules: Non-empty slice of cron schedule expressions (such as "0 2 * * *" or "CRON_TZ=Europe/Vienna 0 9 * * 1-5").
	//
	// Options:
	//   - automation.WithClusterSlug: selects the target cluster; defaults to the default cluster.
	//   - automation.WithWorkflow: resolves a workflow reference and scopes the prototype to it; mutually exclusive with automation.WithWorkflowID.
	//   - automation.WithWorkflowID: scopes the prototype to a workflow by ID; mutually exclusive with automation.WithWorkflow.
	//   - automation.WithMaxRetries: sets the automatic retry limit for triggered tasks; defaults to 0.
	//   - automation.WithDisplay: overrides the task display label; defaults to the task identifier's display name.
	//   - automation.WithDisabled: creates the automation in a paused state.
	CreateCron(ctx context.Context, name string, task automation.Cron, schedules []string, options ...automation.CreateOption) (*Automation, error)

	// CreateStorageEvent creates a storage-event automation that submits task when matching objects
	// arrive in one or more storage locations.
	// Task arguments are serialized automatically (protobuf for proto.Message tasks, JSON otherwise),
	// and the task identifier is derived from task (respecting ExplicitlyIdentifiableTask).
	//
	// Parameters:
	//   - name: Human-readable name for the automation.
	//   - task: Task prototype embedding automation.StorageEventTask whose arguments are replayed on each event.
	//   - triggers: Non-empty slice of (storage location slug, glob pattern) triggers.
	//
	// Options:
	//   - automation.WithClusterSlug: selects the target cluster; defaults to the default cluster.
	//   - automation.WithWorkflow: resolves a workflow reference and scopes the prototype to it; mutually exclusive with automation.WithWorkflowID.
	//   - automation.WithWorkflowID: scopes the prototype to a workflow by ID; mutually exclusive with automation.WithWorkflow.
	//   - automation.WithMaxRetries: sets the automatic retry limit for triggered tasks; defaults to 0.
	//   - automation.WithDisplay: overrides the task display label; defaults to the task identifier's display name.
	//   - automation.WithDisabled: creates the automation in a paused state.
	CreateStorageEvent(ctx context.Context, name string, task automation.StorageEvent, triggers []automation.StorageTrigger, options ...automation.CreateOption) (*Automation, error)

	// Update replaces the complete automation identified by automation.ID, including all triggers.
	// Fetch with Get first to preserve fields that should not change.
	// Existing trigger IDs may be retained; zero trigger IDs are generated by the server.
	Update(ctx context.Context, automation *Automation) (*Automation, error)

	// Delete removes an automation and its triggers.
	//
	// Parameters:
	//   - automationID: UUID of the automation to delete.
	//   - cancelJobs: When true, also cancels running and queued jobs submitted by this automation.
	Delete(ctx context.Context, automationID uuid.UUID, cancelJobs bool) error

	// List returns all automations.
	List(ctx context.Context) ([]*Automation, error)

	// Get returns an automation by ID.
	Get(ctx context.Context, automationID uuid.UUID) (*Automation, error)
}

var _ AutomationClient = &automationClient{}

type automationClient struct {
	service         _automationService
	workflowService WorkflowService
}

func (c automationClient) Create(ctx context.Context, automation *Automation) (*Automation, error) {
	response, err := c.service.CreateAutomation(ctx, automation.toProto())
	if err != nil {
		return nil, err
	}
	return protoToAutomation(response), nil
}

func (c automationClient) CreateCron(ctx context.Context, name string, task automation.Cron, schedules []string, options ...automation.CreateOption) (*Automation, error) {
	if len(schedules) == 0 {
		return nil, errors.New("at least one cron schedule is required")
	}
	cronTriggers := make([]*CronTrigger, len(schedules))
	for i, schedule := range schedules {
		if strings.TrimSpace(schedule) == "" {
			return nil, errors.New("cron schedule must not be empty")
		}
		cronTriggers[i] = &CronTrigger{Schedule: schedule}
	}
	return c.createFromTask(ctx, name, task, cronTriggers, nil, options...)
}

func (c automationClient) CreateStorageEvent(ctx context.Context, name string, task automation.StorageEvent, triggers []automation.StorageTrigger, options ...automation.CreateOption) (*Automation, error) {
	if len(triggers) == 0 {
		return nil, errors.New("at least one storage event trigger is required")
	}
	storageTriggers := make([]*StorageEventTrigger, len(triggers))
	for i, trigger := range triggers {
		if strings.TrimSpace(trigger.LocationSlug) == "" {
			return nil, errors.New("storage trigger location slug is required")
		}
		if !storage.ValidLocationSlug(trigger.LocationSlug) {
			return nil, fmt.Errorf("invalid storage trigger location slug %q", trigger.LocationSlug)
		}
		if strings.TrimSpace(trigger.GlobPattern) == "" {
			return nil, errors.New("storage trigger glob pattern is required")
		}
		storageTriggers[i] = &StorageEventTrigger{
			StorageLocation: &storage.Location{Slug: trigger.LocationSlug},
			GlobPattern:     trigger.GlobPattern,
		}
	}
	return c.createFromTask(ctx, name, task, nil, storageTriggers, options...)
}

func (c automationClient) Update(ctx context.Context, automation *Automation) (*Automation, error) {
	response, err := c.service.UpdateAutomation(ctx, automation.toProto())
	if err != nil {
		return nil, err
	}
	return protoToAutomation(response), nil
}

func (c automationClient) Delete(ctx context.Context, automationID uuid.UUID, cancelJobs bool) error {
	return c.service.DeleteAutomation(ctx, automationID, cancelJobs)
}

func (c automationClient) List(ctx context.Context) ([]*Automation, error) {
	response, err := c.service.ListAutomations(ctx)
	if err != nil {
		return nil, err
	}

	automations := make([]*Automation, len(response.GetAutomations()))
	for i, automation := range response.GetAutomations() {
		automations[i] = protoToAutomation(automation)
	}

	return automations, nil
}

func (c automationClient) Get(ctx context.Context, automationID uuid.UUID) (*Automation, error) {
	response, err := c.service.GetAutomation(ctx, automationID)
	if err != nil {
		return nil, err
	}

	return protoToAutomation(response), nil
}

func (c automationClient) createFromTask(
	ctx context.Context,
	name string,
	task Task,
	cronTriggers []*CronTrigger,
	storageTriggers []*StorageEventTrigger,
	options ...automation.CreateOption,
) (*Automation, error) {
	var opts automation.CreateOptions
	for _, option := range options {
		option(&opts)
	}
	if err := validateWorkflowScopeOptions(opts.WorkflowID, opts.WorkflowReference); err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("automation name is required")
	}
	if opts.MaxRetries < 0 {
		return nil, errors.New("max retries must be non-negative")
	}
	if isNilValue(task) {
		return nil, errors.New("automation task is required")
	}
	embed, err := findAutomationEmbed(task)
	if err != nil {
		return nil, err
	}
	if len(cronTriggers) > 0 && embed.kind != automationKindCron {
		return nil, errors.New("cron automation requires a task embedding automation.CronTask")
	}
	if len(storageTriggers) > 0 && embed.kind != automationKindStorageEvent {
		return nil, errors.New("storage event automation requires a task embedding automation.StorageEventTask")
	}

	identifier := identifierFromTask(task)
	if err := ValidateIdentifier(identifier); err != nil {
		return nil, fmt.Errorf("automation task has invalid task identifier: %w", err)
	}
	input, err := marshalTaskPayload(task)
	if err != nil {
		return nil, err
	}

	workflowID, err := resolveWorkflowScope(ctx, c.workflowService, opts.WorkflowID, opts.WorkflowReference)
	if err != nil {
		return nil, err
	}

	display := opts.Display
	if display == "" {
		display = identifier.Display()
	}

	return c.Create(ctx, &Automation{
		Name: name,
		Prototype: &AutomationTaskPrototype{
			ClusterSlug: opts.ClusterSlug,
			Identifier:  identifier,
			WorkflowID:  workflowID,
			Display:     display,
			MaxRetries:  opts.MaxRetries,
			Input:       input,
		},
		CronTriggers:         cronTriggers,
		StorageEventTriggers: storageTriggers,
		Disabled:             opts.Disabled,
	})
}

func (a *Automation) toProto() *workflowsv1.AutomationPrototype {
	if a == nil {
		return nil
	}
	storageTriggers := make([]*workflowsv1.StorageEventTrigger, len(a.StorageEventTriggers))
	for i, trigger := range a.StorageEventTriggers {
		if trigger == nil {
			continue
		}
		var location *workflowsv1.StorageLocation
		if trigger.StorageLocation != nil {
			location = workflowsv1.StorageLocation_builder{Slug: trigger.StorageLocation.Slug}.Build()
		}
		storageTriggers[i] = workflowsv1.StorageEventTrigger_builder{
			Id: tileboxv1.NewUUID(trigger.ID), StorageLocation: location, GlobPattern: trigger.GlobPattern,
		}.Build()
	}
	cronTriggers := make([]*workflowsv1.CronTrigger, len(a.CronTriggers))
	for i, trigger := range a.CronTriggers {
		if trigger == nil {
			continue
		}
		cronTriggers[i] = workflowsv1.CronTrigger_builder{
			Id: tileboxv1.NewUUID(trigger.ID), Schedule: trigger.Schedule,
		}.Build()
	}
	return workflowsv1.AutomationPrototype_builder{
		Id: tileboxv1.NewUUID(a.ID), Name: a.Name, Prototype: a.Prototype.toProto(),
		StorageEventTriggers: storageTriggers, CronTriggers: cronTriggers, Disabled: a.Disabled,
	}.Build()
}

func (p *AutomationTaskPrototype) toProto() *workflowsv1.SingleTaskSubmission {
	if p == nil {
		return nil
	}
	var identifier *workflowsv1.TaskIdentifier
	if p.Identifier != nil {
		identifier = workflowsv1.TaskIdentifier_builder{Name: p.Identifier.Name(), Version: p.Identifier.Version()}.Build()
		if p.WorkflowID != nil {
			// Preserve an explicit zero ID so the server rejects it rather than unscoping the task.
			identifier.SetWorkflowId(tileboxv1.ID_builder{Uuid: p.WorkflowID[:]}.Build())
		}
	}
	return workflowsv1.SingleTaskSubmission_builder{
		ClusterSlug: p.ClusterSlug, Identifier: identifier, Display: p.Display,
		Dependencies: p.Dependencies, MaxRetries: p.MaxRetries, Input: p.Input,
	}.Build()
}

func protoToAutomation(automation *workflowsv1.AutomationPrototype) *Automation {
	if automation == nil {
		return nil
	}

	storageEventTriggers := make([]*StorageEventTrigger, len(automation.GetStorageEventTriggers()))
	for i, trigger := range automation.GetStorageEventTriggers() {
		storageEventTriggers[i] = protoToStorageEventTrigger(trigger)
	}

	cronTriggers := make([]*CronTrigger, len(automation.GetCronTriggers()))
	for i, trigger := range automation.GetCronTriggers() {
		cronTriggers[i] = protoToCronTrigger(trigger)
	}

	return &Automation{
		ID:                   protoIDToUUID(automation.GetId()),
		Name:                 automation.GetName(),
		Prototype:            protoToAutomationTaskPrototype(automation.GetPrototype()),
		StorageEventTriggers: storageEventTriggers,
		CronTriggers:         cronTriggers,
		Disabled:             automation.GetDisabled(),
	}
}

func protoToAutomationTaskPrototype(prototype *workflowsv1.SingleTaskSubmission) *AutomationTaskPrototype {
	if prototype == nil {
		return nil
	}

	var identifier TaskIdentifier
	if protoIdentifier := prototype.GetIdentifier(); protoIdentifier != nil {
		identifier = NewTaskIdentifier(protoIdentifier.GetName(), protoIdentifier.GetVersion())
	}

	return &AutomationTaskPrototype{
		ClusterSlug:  prototype.GetClusterSlug(),
		Identifier:   identifier,
		WorkflowID:   uuidPointerFromProto(prototype.GetIdentifier().GetWorkflowId()),
		Display:      prototype.GetDisplay(),
		Dependencies: prototype.GetDependencies(),
		MaxRetries:   prototype.GetMaxRetries(),
		Input:        prototype.GetInput(),
	}
}

func protoToStorageEventTrigger(trigger *workflowsv1.StorageEventTrigger) *StorageEventTrigger {
	if trigger == nil {
		return nil
	}
	return &StorageEventTrigger{
		ID:              protoIDToUUID(trigger.GetId()),
		StorageLocation: storage.LocationFromProto(trigger.GetStorageLocation()),
		GlobPattern:     trigger.GetGlobPattern(),
	}
}

func protoToCronTrigger(trigger *workflowsv1.CronTrigger) *CronTrigger {
	if trigger == nil {
		return nil
	}
	return &CronTrigger{
		ID:       protoIDToUUID(trigger.GetId()),
		Schedule: trigger.GetSchedule(),
	}
}

func protoIDToUUID(id *tileboxv1.ID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return id.AsUUID()
}
