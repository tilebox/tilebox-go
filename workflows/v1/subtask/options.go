package subtask

import "fmt"

type FutureTask uint32

func (ft FutureTask) String() string {
	return fmt.Sprintf("FutureTask(%d)", ft)
}

// SubmitOptions contains the configuration for a SubmitSubtask request.
type SubmitOptions struct {
	Dependencies []FutureTask
	ClusterSlug  string
	MaxRetries   int64
	Optional     bool
}

// SubmitOption is an interface for configuring a SubmitSubtask request.
type SubmitOption func(*SubmitOptions)

// WithDependencies waits for the given subtasks from the same parent execution to complete before running this subtask.
// Multiple calls append.
func WithDependencies(dependencies ...FutureTask) SubmitOption {
	return func(cfg *SubmitOptions) {
		cfg.Dependencies = append(cfg.Dependencies, dependencies...)
	}
}

// WithClusterSlug selects the cluster where the subtask will run. Defaults to the current task runner's cluster.
func WithClusterSlug(clusterSlug string) SubmitOption {
	return func(cfg *SubmitOptions) {
		cfg.ClusterSlug = clusterSlug
	}
}

// WithMaxRetries sets the maximum number of automatic retries for the subtask. Defaults to 0.
func WithMaxRetries(maxRetries int64) SubmitOption {
	return func(cfg *SubmitOptions) {
		cfg.MaxRetries = maxRetries
	}
}

// WithOptional marks the subtask as optional so its failure transitions to TaskFailedOptional instead of failing the job.
func WithOptional() SubmitOption {
	return func(cfg *SubmitOptions) {
		cfg.Optional = true
	}
}
