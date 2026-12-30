// Package workflows provides a client for interacting with Tilebox Workflows.
//
// Documentation: https://docs.tilebox.com/workflows
package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/workflows/v1/cluster"
)

// Cluster represents a Tilebox Workflows cluster.
//
// Documentation: https://docs.tilebox.com/workflows/concepts/clusters
type Cluster struct {
	// Slug is the unique identifier of the cluster within the namespace.
	Slug string
	// Name is the label name of the cluster.
	Name string
	// Description is the cluster description.
	Description string
	// Deletable is true when the cluster can be deleted.
	Deletable bool
	// DeployedWorkflows are the workflows currently deployed to this cluster. Each workflow contains the currently deployed release for that workflow.
	DeployedWorkflows []*Workflow
}

// ClusterRunnerEnvironment contains deployments and resolved runtime variables.
// It includes full secret values: never log or persist it. Deployments and values
// may reflect concurrent changes on the server. Each response replaces the entire
// managed environment, including when EnvironmentVariables is empty.
type ClusterRunnerEnvironment struct {
	Cluster              *Cluster
	EnvironmentVariables []RunnerEnvironmentVariable
}

// String returns a redacted summary of the cluster runner environment without variable values.
func (e *ClusterRunnerEnvironment) String() string {
	if e == nil {
		return "<nil>"
	}
	slug := ""
	if e.Cluster != nil {
		slug = e.Cluster.Slug
	}
	return fmt.Sprintf("ClusterRunnerEnvironment{Cluster:%q, Variables:%d}", slug, len(e.EnvironmentVariables))
}

// GoString returns a redacted Go-syntax summary without variable values.
func (e *ClusterRunnerEnvironment) GoString() string {
	return e.String()
}

// LogValue implements slog.LogValuer without exposing variable values.
func (e *ClusterRunnerEnvironment) LogValue() slog.Value {
	if e == nil {
		return slog.StringValue("<nil>")
	}
	slug := ""
	if e.Cluster != nil {
		slug = e.Cluster.Slug
	}
	return slog.GroupValue(
		slog.String("cluster", slug),
		slog.Int("variables", len(e.EnvironmentVariables)),
	)
}

// RunnerEnvironmentVariable is a literal runtime value, including revealed secrets.
type RunnerEnvironmentVariable struct {
	ID       uuid.UUID
	Name     string
	Value    string
	IsSecret bool
}

// String returns a redacted summary without exposing Value.
func (v RunnerEnvironmentVariable) String() string {
	return fmt.Sprintf("RunnerEnvironmentVariable{ID:%s, Name:%q, Value:[REDACTED], IsSecret:%t}", v.ID, v.Name, v.IsSecret)
}

// GoString returns a redacted Go-syntax summary without exposing Value.
func (v RunnerEnvironmentVariable) GoString() string {
	return v.String()
}

// LogValue implements slog.LogValuer without exposing Value.
func (v RunnerEnvironmentVariable) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", v.ID.String()),
		slog.String("name", v.Name),
		slog.Bool("is_secret", v.IsSecret),
	)
}

// protectedRunnerEnvVars lists runner-owned bootstrap and worker-session variables that
// managed cluster environments cannot override.
var protectedRunnerEnvVars = map[string]struct{}{
	"TILEBOX_API_KEY":        {},
	"TILEBOX_API_URL":        {},
	"TILEBOX_DEBUG":          {},
	"TILEBOX_LOG_FD":         {},
	"TILEBOX_LOG_LEVEL":      {},
	"TILEBOX_RUNTIME_DIR":    {},
	"TILEBOX_RUNTIME_ID":     {},
	"TILEBOX_RUNTIME_TOKEN":  {},
	"TILEBOX_WORKER_ADDRESS": {},
}

type activeEnvEntry struct {
	origName    string
	origValue   string
	origExisted bool
	value       string
	refs        int
}

var (
	clusterEnvMu     sync.Mutex
	activeClusterEnv = make(map[string]*activeEnvEntry)
)

// Apply writes the cluster's environment variables into the process environment and returns
// a restore function that reverts them (unsetting variables that were not set before).
//
// Protected TILEBOX_* bootstrap variables are skipped silently. Overlapping calls with matching
// values share a reference count so the environment reverts only when the last caller restores.
// Overlapping calls with conflicting values return an error without changing the environment.
// Calling restore more than once is a no-op, and a failed os.Setenv rolls back earlier writes
// from the same call.
//
// Process environment variables are global in Go. When running multiple TaskRunners with
// different cluster environments in one process (or tasks using cgo libraries that call getenv
// concurrently), pass runner.WithDisableClusterEnvironment and manage configuration directly.
//
// Returns: A non-nil restore function and any error from applying the variables.
func (e *ClusterRunnerEnvironment) Apply() (func() error, error) {
	restore, _, _, err := e.applyTracked()
	return restore, err
}

func normalizeEnvKey(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

func (e *ClusterRunnerEnvironment) applyTracked() (func() error, int, []string, error) {
	noop := func() error { return nil }
	if e == nil || len(e.EnvironmentVariables) == 0 {
		return noop, 0, nil, nil
	}

	type effectiveVar struct {
		key   string
		name  string
		value string
	}

	order := make([]string, 0, len(e.EnvironmentVariables))
	byKey := make(map[string]effectiveVar, len(e.EnvironmentVariables))
	var skipped []string

	for _, variable := range e.EnvironmentVariables {
		if _, protected := protectedRunnerEnvVars[strings.ToUpper(variable.Name)]; protected {
			skipped = append(skipped, variable.Name)
			continue
		}
		key := normalizeEnvKey(variable.Name)
		if _, exists := byKey[key]; !exists {
			order = append(order, key)
		}
		byKey[key] = effectiveVar{key: key, name: variable.Name, value: variable.Value}
	}
	if len(skipped) > 0 {
		slices.Sort(skipped)
		skipped = slices.Compact(skipped)
	}
	if len(order) == 0 {
		return noop, 0, skipped, nil
	}

	clusterEnvMu.Lock()
	defer clusterEnvMu.Unlock()

	for _, key := range order {
		ev := byKey[key]
		if existing, active := activeClusterEnv[key]; active && existing.value != ev.value {
			return noop, 0, skipped, fmt.Errorf(
				"cluster environment variable %q conflicts with an active cluster environment; pass runner.WithDisableClusterEnvironment() when running runners with different environments concurrently",
				ev.name,
			)
		}
	}

	acquired := make([]string, 0, len(order))
	for _, key := range order {
		ev := byKey[key]
		if existing, active := activeClusterEnv[key]; active {
			existing.refs++
			acquired = append(acquired, key)
			continue
		}
		prev, existed := os.LookupEnv(ev.name)
		if err := os.Setenv(ev.name, ev.value); err != nil {
			rollbackErr := releaseActiveEnvKeysLocked(acquired)
			return noop, 0, skipped, errors.Join(fmt.Errorf("failed to set environment variable %q: %w", ev.name, err), rollbackErr)
		}
		activeClusterEnv[key] = &activeEnvEntry{
			origName:    ev.name,
			origValue:   prev,
			origExisted: existed,
			value:       ev.value,
			refs:        1,
		}
		acquired = append(acquired, key)
	}

	var once sync.Once
	restore := func() error {
		var err error
		once.Do(func() {
			clusterEnvMu.Lock()
			defer clusterEnvMu.Unlock()
			err = releaseActiveEnvKeysLocked(acquired)
		})
		return err
	}
	return restore, len(acquired), skipped, nil
}

func releaseActiveEnvKeysLocked(keys []string) error {
	var errs []error
	for _, key := range slices.Backward(keys) {
		entry, ok := activeClusterEnv[key]
		if !ok {
			continue
		}
		entry.refs--
		if entry.refs > 0 {
			continue
		}
		delete(activeClusterEnv, key)
		if entry.origExisted {
			if err := os.Setenv(entry.origName, entry.origValue); err != nil {
				errs = append(errs, fmt.Errorf("failed to restore environment variable %q: %w", entry.origName, err))
			}
		} else {
			if err := os.Unsetenv(entry.origName); err != nil {
				errs = append(errs, fmt.Errorf("failed to unset environment variable %q: %w", entry.origName, err))
			}
		}
	}
	return errors.Join(errs...)
}

type ClusterClient interface {
	// Create creates a cluster with the given display name.
	//
	// Parameters:
	//   - name: Human-readable cluster display name.
	Create(ctx context.Context, name string, options ...cluster.CreateOption) (*Cluster, error)

	// Update modifies an existing cluster's display name or description; omitted options remain unchanged.
	//
	// Parameters:
	//   - slug: Cluster slug identifying the cluster to update.
	Update(ctx context.Context, slug string, options ...cluster.UpdateOption) (*Cluster, error)

	// Get returns a cluster by slug.
	//
	// Parameters:
	//   - slug: Cluster slug, or empty string to select the default cluster.
	Get(ctx context.Context, slug string) (*Cluster, error)

	// GetRunnerEnvironment returns deployed workflows and resolved runtime variables, including secret values.
	// Never log or persist the returned secret values.
	//
	// Parameters:
	//   - slug: Cluster slug, or empty string to select the default cluster.
	GetRunnerEnvironment(ctx context.Context, slug string) (*ClusterRunnerEnvironment, error)

	// Delete removes a deletable cluster identified by slug.
	Delete(ctx context.Context, slug string) error

	// List returns every cluster in the authenticated namespace.
	List(ctx context.Context) ([]*Cluster, error)
}

var _ ClusterClient = &clusterClient{}

type clusterClient struct {
	service WorkflowService
}

func (c clusterClient) Create(ctx context.Context, name string, options ...cluster.CreateOption) (*Cluster, error) {
	appliedOptions := cluster.NewCreateOptions(options...)
	response, err := c.service.CreateCluster(ctx, name, appliedOptions.Description, appliedOptions.Slug)
	if err != nil {
		return nil, err
	}

	return protoToCluster(response), nil
}

func (c clusterClient) Update(ctx context.Context, slug string, options ...cluster.UpdateOption) (*Cluster, error) {
	appliedOptions := cluster.NewUpdateOptions(options...)
	response, err := c.service.UpdateCluster(ctx, slug, appliedOptions.Name, appliedOptions.Description)
	if err != nil {
		return nil, err
	}

	return protoToCluster(response), nil
}

func (c clusterClient) Get(ctx context.Context, slug string) (*Cluster, error) {
	response, err := c.service.GetCluster(ctx, slug)
	if err != nil {
		return nil, err
	}

	return protoToCluster(response), nil
}

func (c clusterClient) Delete(ctx context.Context, slug string) error {
	return c.service.DeleteCluster(ctx, slug)
}

func (c clusterClient) GetRunnerEnvironment(ctx context.Context, slug string) (*ClusterRunnerEnvironment, error) {
	response, err := c.service.GetClusterRunnerEnvironment(ctx, slug)
	if err != nil {
		return nil, err
	}
	environment := &ClusterRunnerEnvironment{
		EnvironmentVariables: make([]RunnerEnvironmentVariable, len(response.GetEnvironmentVariables())),
	}
	if response.GetCluster() != nil {
		environment.Cluster = protoToCluster(response.GetCluster())
	}
	for i, variable := range response.GetEnvironmentVariables() {
		environment.EnvironmentVariables[i] = RunnerEnvironmentVariable{
			ID: variable.GetId().AsUUID(), Name: variable.GetName(),
			Value: variable.GetValue(), IsSecret: variable.GetIsSecret(),
		}
	}
	return environment, nil
}

func (c clusterClient) List(ctx context.Context) ([]*Cluster, error) {
	response, err := c.service.ListClusters(ctx)
	if err != nil {
		return nil, err
	}

	clusters := make([]*Cluster, len(response.GetClusters()))
	for i, c := range response.GetClusters() {
		clusters[i] = protoToCluster(c)
	}

	return clusters, nil
}

func protoToCluster(c *workflowsv1.Cluster) *Cluster {
	deployedWorkflows := make([]*Workflow, len(c.GetDeployedReleases()))
	for i, workflow := range c.GetDeployedReleases() {
		deployedWorkflows[i] = protoToWorkflow(workflow)
	}

	return &Cluster{
		Slug:              c.GetSlug(),
		Name:              c.GetDisplayName(),
		Description:       c.GetDescription(),
		Deletable:         c.GetDeletable(),
		DeployedWorkflows: deployedWorkflows,
	}
}
