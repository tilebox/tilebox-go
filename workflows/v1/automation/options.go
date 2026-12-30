package automation

import "github.com/google/uuid"

// CreateOptions contains the configuration for Automations.CreateCron and Automations.CreateStorageEvent.
type CreateOptions struct {
	// ClusterSlug selects the cluster where triggered tasks run. Empty uses the default cluster.
	ClusterSlug string
	// WorkflowID scopes the automation's task prototype to a workflow. Nil leaves it unscoped.
	// Mutually exclusive with WorkflowReference.
	WorkflowID *uuid.UUID
	// WorkflowReference scopes the automation's task prototype to the workflow identified by reference,
	// resolved before creating the automation. Nil leaves it unscoped. Mutually exclusive with WorkflowID.
	WorkflowReference *string
	// MaxRetries is the maximum number of automatic retries for triggered tasks.
	MaxRetries int64
	// Display overrides the task display label. Empty defaults to the task identifier's display name.
	Display string
	// Disabled creates the automation in a paused state when true.
	Disabled bool
}

// CreateOption configures Automations.CreateCron or Automations.CreateStorageEvent.
type CreateOption func(*CreateOptions)

// WithClusterSlug selects the cluster where tasks triggered by this automation will run.
// Defaults to the default cluster.
func WithClusterSlug(clusterSlug string) CreateOption {
	return func(cfg *CreateOptions) {
		cfg.ClusterSlug = clusterSlug
	}
}

// WithWorkflow scopes the automation's task prototype to the workflow identified by reference,
// resolving it via Workflows.Get before creating the automation.
// The reference may be a local slug (such as "my-workflow") or a namespace-qualified reference
// (such as "tilebox:my-workflow"). It must be non-empty and cannot be combined with WithWorkflowID.
// Omitting both WithWorkflow and WithWorkflowID leaves the prototype unscoped.
func WithWorkflow(reference string) CreateOption {
	return func(cfg *CreateOptions) {
		cfg.WorkflowReference = &reference
	}
}

// WithWorkflowID scopes the automation's task prototype to the given workflow.
// Resolve a workflow reference with Workflows.Get and use its ID, or use WithWorkflow to resolve it automatically.
// The ID must be nonzero and cannot be combined with WithWorkflow.
// Omitting both WithWorkflow and WithWorkflowID leaves the prototype unscoped.
func WithWorkflowID(workflowID uuid.UUID) CreateOption {
	return func(cfg *CreateOptions) {
		cfg.WorkflowID = &workflowID
	}
}

// WithMaxRetries sets the maximum number of automatic retries for tasks triggered by this automation. Defaults to 0.
func WithMaxRetries(maxRetries int64) CreateOption {
	return func(cfg *CreateOptions) {
		cfg.MaxRetries = maxRetries
	}
}

// WithDisplay overrides the display label for tasks triggered by this automation.
// Defaults to the task identifier's display name.
func WithDisplay(display string) CreateOption {
	return func(cfg *CreateOptions) {
		cfg.Display = display
	}
}

// WithDisabled creates the automation in a paused state.
func WithDisabled() CreateOption {
	return func(cfg *CreateOptions) {
		cfg.Disabled = true
	}
}
