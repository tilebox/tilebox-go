package workflows

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	workflowoptions "github.com/tilebox/tilebox-go/workflows/v1/workflow"
)

// Workflow represents a logical grouping for a set of tasks.
type Workflow struct {
	// ID is the immutable execution scope, shared by all releases of this workflow.
	ID uuid.UUID
	// Reference is the remote selector: a local reference or namespace-qualified reference.
	Reference string
	// ProjectSlug is the portable project name, not a unique remote selector.
	ProjectSlug string
	// LegacyTaskAliases reports whether unscoped task addresses are also exposed.
	// Nil means the server did not return the policy.
	LegacyTaskAliases *bool
	// Name is the human-readable name of the workflow.
	Name string
	// Summary is a short text summary of the workflow.
	Summary string
	// Description is the longer Markdown description, or empty if absent.
	Description string
	// Releases are the immutable releases published for this workflow.
	Releases []*WorkflowRelease
	// Presentation is gallery metadata for public workflows, or nil if absent.
	Presentation *WorkflowPresentation
}

// WorkflowPresentation contains display metadata for the public workflow gallery.
type WorkflowPresentation struct {
	ImageURL      string
	ImageAlt      string
	ImageryTypes  []string
	UseCases      []string
	DatasetLabels []string
}

// WorkflowPage is one page of owned or public workflows.
type WorkflowPage struct {
	Workflows  []*Workflow
	NextCursor *workflowoptions.Cursor
}

// WorkflowRelease represents an immutable release of a workflow.
type WorkflowRelease struct {
	// ID is the unique identifier of the workflow release.
	ID uuid.UUID
	// Artifact is the artifact associated with this release.
	Artifact *Artifact
	// Content describes the files and task implementations included in this release.
	Content *ReleaseContent
	// Clusters are the clusters where this release is deployed.
	Clusters []*Cluster
	// CreatedAt is the time the workflow release was created.
	CreatedAt time.Time
}

// Artifact represents the artifact associated with a workflow release.
type Artifact struct {
	// ID is the unique identifier of the artifact.
	ID uuid.UUID
	// Digest is the SHA-256 digest of the artifact.
	Digest string
}

// ReleaseContent represents the content included in a workflow release artifact.
type ReleaseContent struct {
	// Fingerprint is the SHA-256 fingerprint of the release content.
	Fingerprint string
	// Tasks are unbound local task definitions. Deployment supplies their workflow scope.
	Tasks []TaskIdentifier
	// Files are the files and directories included in the release artifact.
	Files []*Path
	// RunnerObjectPath is the Python module/object path to the runner instance.
	RunnerObjectPath string
	// CommandOverride is an optional custom command for starting a worker runtime.
	CommandOverride []string
	// BuildConfig preserves the release's build rules. Nil means no build metadata was supplied.
	BuildConfig *BuildConfig
}

// BuildConfig contains build rules relative to the release's build root.
type BuildConfig struct {
	// Include contains file patterns to include in the artifact.
	Include []string
	// Exclude contains file patterns to exclude from the artifact.
	Exclude []string
	// UseGitignore controls Git ignore rules. Nil means the default, true.
	// Builders must preserve applicable ignore files or normalize the rules to remove that dependency.
	UseGitignore *bool
}

// Path represents a file or directory path in release content.
type Path struct {
	// Path is the relative path.
	Path string
	// Directory reports whether this path is a directory.
	Directory bool
	// Children are nested paths when this path is a directory.
	Children []*Path
}

// WorkflowReleaseDeployment is the result of deploying or undeploying a workflow release.
type WorkflowReleaseDeployment struct {
	// Release is the workflow release that was deployed or undeployed.
	// For undeployment, it is present only when exactly one release was removed,
	// and may contain only its ID.
	Release *WorkflowRelease
	// Clusters are the clusters affected by the deployment operation.
	Clusters []*Cluster
}

type workflowOptions struct {
	projectSlug       string
	summary           string
	description       *string
	legacyTaskAliases *bool
}

// WorkflowOption configures workflow create requests.
type WorkflowOption func(*workflowOptions)

// WithProjectSlug sets the portable project slug independently of the display name.
// Empty derives the slug from the name. Reference collisions add a suffix only to the remote reference.
func WithProjectSlug(slug string) WorkflowOption {
	return func(options *workflowOptions) {
		options.projectSlug = slug
	}
}

// WithSummary sets the workflow's short text summary.
func WithSummary(summary string) WorkflowOption {
	return func(options *workflowOptions) {
		options.summary = summary
	}
}

// WithDescription sets the workflow's optional Markdown description.
// Without this option the description is omitted; an empty string is sent explicitly.
func WithDescription(description string) WorkflowOption {
	return func(options *workflowOptions) {
		options.description = &description
	}
}

// WithLegacyTaskAliases controls whether a new workflow also exposes unscoped task addresses.
// Without this option the field is omitted and the server defaults to true.
// Pass false to create a scoped-only workflow.
func WithLegacyTaskAliases(enabled bool) WorkflowOption {
	return func(options *workflowOptions) {
		options.legacyTaskAliases = &enabled
	}
}

func applyWorkflowOptions(options ...WorkflowOption) workflowOptions {
	var applied workflowOptions
	for _, option := range options {
		option(&applied)
	}
	return applied
}

type WorkflowClient interface {
	// Create registers a new workflow in the authenticated organization.
	//
	// Parameters:
	//   - name: Human-readable display name; also used to derive the default project slug unless WithProjectSlug is set.
	Create(ctx context.Context, name string, options ...WorkflowOption) (*Workflow, error)

	// List lazily iterates over workflows owned by the authenticated organization, fetching pages as needed.
	List(ctx context.Context, options ...workflowoptions.ListOption) iter.Seq2[*Workflow, error]

	// ListPage returns one page of workflows owned by the authenticated organization.
	ListPage(ctx context.Context, options ...workflowoptions.ListOption) (*WorkflowPage, error)

	// ListPublic lazily iterates over public workflow summaries, fetching pages as needed.
	// Public summaries do not include releases or privately shared workflows.
	ListPublic(ctx context.Context, options ...workflowoptions.ListOption) iter.Seq2[*Workflow, error]

	// ListPublicPage returns one page of public workflow summaries. Public summaries do not include releases.
	ListPublicPage(ctx context.Context, options ...workflowoptions.ListOption) (*WorkflowPage, error)

	// Get returns a workflow by its local or namespace-qualified reference.
	Get(ctx context.Context, reference string) (*Workflow, error)

	// Update modifies an owned workflow's name, summary, or description; omitted options remain unchanged.
	// Sharing does not grant mutation permission.
	Update(ctx context.Context, reference string, options ...workflowoptions.UpdateOption) (*Workflow, error)

	// Delete deletes an owned workflow by its reference. Sharing does not grant mutation permission.
	Delete(ctx context.Context, reference string) error

	// PublishRelease publishes an immutable release for an owned workflow from an uploaded artifact.
	//
	// Parameters:
	//   - workflowReference: Local reference of the owned workflow.
	//   - artifactID: UUID of the uploaded release artifact.
	//   - content: Non-nil release metadata describing tasks, files, and runtime configuration.
	PublishRelease(ctx context.Context, workflowReference string, artifactID uuid.UUID, content *ReleaseContent) (*WorkflowRelease, error)

	// UnpublishRelease removes a published release from an owned workflow.
	//
	// Parameters:
	//   - workflowReference: Local reference of the owned workflow.
	//   - releaseID: UUID of the release to unpublish.
	UnpublishRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID) error

	// DeployRelease deploys an owned or shared workflow release to owned clusters.
	//
	// Parameters:
	//   - workflowReference: Local reference for an owned workflow, or namespace-qualified reference for a shared workflow.
	//   - releaseID: UUID of the release to deploy, or uuid.Nil to deploy the latest release.
	//   - clusterSlugs: Target owned cluster slugs.
	DeployRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID, clusterSlugs []string) (*WorkflowReleaseDeployment, error)

	// UndeployRelease removes workflow release deployments from owned clusters.
	// By default, all releases on the selected clusters are removed; pass workflow.WithReleaseID to remove only one release.
	//
	// Parameters:
	//   - workflowReference: Local reference for an owned workflow, or namespace-qualified reference for a shared workflow.
	//   - clusterSlugs: Owned cluster slugs from which to remove deployments.
	UndeployRelease(ctx context.Context, workflowReference string, clusterSlugs []string, options ...workflowoptions.UndeployOption) (*WorkflowReleaseDeployment, error)
}

var _ WorkflowClient = &workflowClient{}

type workflowClient struct {
	service WorkflowService
}

func (c workflowClient) Create(ctx context.Context, name string, options ...WorkflowOption) (*Workflow, error) {
	appliedOptions := applyWorkflowOptions(options...)
	response, err := c.service.CreateWorkflow(ctx, name, appliedOptions.projectSlug, appliedOptions.summary, appliedOptions.description, appliedOptions.legacyTaskAliases)
	if err != nil {
		return nil, err
	}

	return protoToWorkflow(response), nil
}

func (c workflowClient) List(ctx context.Context, options ...workflowoptions.ListOption) iter.Seq2[*Workflow, error] {
	return c.iterateWorkflows(ctx, c.ListPage, options...)
}

func (c workflowClient) ListPage(ctx context.Context, options ...workflowoptions.ListOption) (*WorkflowPage, error) {
	applied := workflowoptions.NewListOptions(options...)
	response, err := c.service.ListWorkflows(ctx, paginationFromOptions(applied.Limit, applied.Cursor))
	if err != nil {
		return nil, err
	}
	return protoToWorkflowPage(response.GetWorkflows(), response.GetNextPage()), nil
}

func (c workflowClient) ListPublic(ctx context.Context, options ...workflowoptions.ListOption) iter.Seq2[*Workflow, error] {
	return c.iterateWorkflows(ctx, c.ListPublicPage, options...)
}

func (c workflowClient) ListPublicPage(ctx context.Context, options ...workflowoptions.ListOption) (*WorkflowPage, error) {
	applied := workflowoptions.NewListOptions(options...)
	response, err := c.service.ListPublicWorkflows(ctx, paginationFromOptions(applied.Limit, applied.Cursor))
	if err != nil {
		return nil, err
	}
	return protoToWorkflowPage(response.GetWorkflows(), response.GetNextPage()), nil
}

func (c workflowClient) Get(ctx context.Context, reference string) (*Workflow, error) {
	response, err := c.service.GetWorkflow(ctx, reference)
	if err != nil {
		return nil, err
	}

	return protoToWorkflow(response), nil
}

func (c workflowClient) Update(ctx context.Context, reference string, options ...workflowoptions.UpdateOption) (*Workflow, error) {
	appliedOptions := workflowoptions.NewUpdateOptions(options...)
	response, err := c.service.UpdateWorkflow(ctx, reference, appliedOptions.Name, appliedOptions.Summary, appliedOptions.Description)
	if err != nil {
		return nil, err
	}

	return protoToWorkflow(response), nil
}

func (c workflowClient) Delete(ctx context.Context, reference string) error {
	return c.service.DeleteWorkflow(ctx, reference)
}

func (c workflowClient) PublishRelease(ctx context.Context, workflowReference string, artifactID uuid.UUID, content *ReleaseContent) (*WorkflowRelease, error) {
	response, err := c.service.PublishWorkflowRelease(ctx, workflowReference, artifactID, content)
	if err != nil {
		return nil, err
	}

	return protoToWorkflowRelease(response), nil
}

func (c workflowClient) UnpublishRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID) error {
	return c.service.UnpublishWorkflowRelease(ctx, workflowReference, releaseID)
}

func (c workflowClient) DeployRelease(ctx context.Context, workflowReference string, releaseID uuid.UUID, clusterSlugs []string) (*WorkflowReleaseDeployment, error) {
	response, err := c.service.DeployWorkflowRelease(ctx, workflowReference, releaseID, clusterSlugs)
	if err != nil {
		return nil, err
	}

	return protoToWorkflowReleaseDeployment(response.GetRelease(), response.GetClusters()), nil
}

func (c workflowClient) UndeployRelease(ctx context.Context, workflowReference string, clusterSlugs []string, options ...workflowoptions.UndeployOption) (*WorkflowReleaseDeployment, error) {
	applied := workflowoptions.NewUndeployOptions(options...)
	response, err := c.service.UndeployWorkflowRelease(ctx, workflowReference, applied.ReleaseID, clusterSlugs)
	if err != nil {
		return nil, err
	}

	return protoToWorkflowReleaseDeployment(response.GetRelease(), response.GetClusters()), nil
}

func (c workflowClient) iterateWorkflows(ctx context.Context, listPage func(context.Context, ...workflowoptions.ListOption) (*WorkflowPage, error), options ...workflowoptions.ListOption) iter.Seq2[*Workflow, error] {
	applied := workflowoptions.NewListOptions(options...)
	return func(yield func(*Workflow, error) bool) {
		cursor := applied.Cursor
		remaining := applied.Limit
		for {
			// Rely on the backend to cap the remaining total to its maximum page size;
			// non-positive limits are omitted from the request, using the backend default.
			page, err := listPage(ctx, workflowoptions.WithCursor(cursor), workflowoptions.WithLimit(remaining))
			if err != nil {
				yield(nil, err)
				return
			}
			for _, workflow := range page.Workflows {
				if !yield(workflow, nil) {
					return
				}
				if applied.Limit > 0 {
					remaining--
					if remaining == 0 {
						return
					}
				}
			}
			cursor = page.NextCursor
			if cursor == nil {
				return
			}
		}
	}
}

func protoToWorkflowPage(protoWorkflows []*workflowsv1.Workflow, nextPage *tileboxv1.Pagination) *WorkflowPage {
	workflows := make([]*Workflow, len(protoWorkflows))
	for i, workflow := range protoWorkflows {
		workflows[i] = protoToWorkflow(workflow)
	}
	return &WorkflowPage{Workflows: workflows, NextCursor: cursorFromPagination(nextPage)}
}

func protoToWorkflow(workflow *workflowsv1.Workflow) *Workflow {
	if workflow == nil {
		return nil
	}

	releases := make([]*WorkflowRelease, len(workflow.GetReleases()))
	for i, release := range workflow.GetReleases() {
		releases[i] = protoToWorkflowRelease(release)
	}

	var legacyTaskAliases *bool
	if workflow.HasLegacyTaskAliases() {
		legacyTaskAliases = new(workflow.GetLegacyTaskAliases())
	}
	return &Workflow{
		ID:                protoIDToUUID(workflow.GetId()),
		Reference:         workflow.GetReference(),
		ProjectSlug:       workflow.GetProjectSlug(),
		LegacyTaskAliases: legacyTaskAliases,
		Name:              workflow.GetName(),
		Summary:           workflow.GetSummary(),
		Description:       workflow.GetDescription(),
		Releases:          releases,
		Presentation:      protoToWorkflowPresentation(workflow.GetPresentation()),
	}
}

func protoToWorkflowPresentation(presentation *workflowsv1.WorkflowPresentation) *WorkflowPresentation {
	if presentation == nil {
		return nil
	}
	return &WorkflowPresentation{
		ImageURL:      presentation.GetImageUrl(),
		ImageAlt:      presentation.GetImageAlt(),
		ImageryTypes:  presentation.GetImageryType(),
		UseCases:      presentation.GetUseCase(),
		DatasetLabels: presentation.GetDatasetLabel(),
	}
}

func protoToWorkflowRelease(release *workflowsv1.WorkflowRelease) *WorkflowRelease {
	if release == nil {
		return nil
	}

	var createdAt time.Time
	if release.GetCreatedAt() != nil {
		createdAt = release.GetCreatedAt().AsTime()
	}

	return &WorkflowRelease{
		ID:        protoIDToUUID(release.GetId()),
		Artifact:  protoToArtifact(release.GetArtifact()),
		Content:   protoToReleaseContent(release.GetContent()),
		Clusters:  protoToClusters(release.GetClusters()),
		CreatedAt: createdAt,
	}
}

func protoToClusters(clusters []*workflowsv1.Cluster) []*Cluster {
	converted := make([]*Cluster, len(clusters))
	for i, cluster := range clusters {
		converted[i] = protoToCluster(cluster)
	}
	return converted
}

func protoToArtifact(artifact *workflowsv1.Artifact) *Artifact {
	if artifact == nil {
		return nil
	}
	return &Artifact{
		ID:     protoIDToUUID(artifact.GetId()),
		Digest: artifact.GetDigest(),
	}
}

func protoToReleaseContent(content *workflowsv1.ReleaseContent) *ReleaseContent {
	if content == nil {
		return nil
	}

	tasks := make([]TaskIdentifier, len(content.GetTasks()))
	for i, task := range content.GetTasks() {
		tasks[i] = protoToTaskIdentifier(task)
	}

	return &ReleaseContent{
		Fingerprint:      content.GetFingerprint(),
		Tasks:            tasks,
		Files:            protoToPaths(content.GetFiles()),
		RunnerObjectPath: content.GetRunnerObjectPath(),
		CommandOverride:  content.GetCommandOverride(),
		BuildConfig:      protoToBuildConfig(content.GetBuildConfig()),
	}
}

func protoToBuildConfig(config *workflowsv1.BuildConfig) *BuildConfig {
	if config == nil {
		return nil
	}
	var useGitignore *bool
	if config.HasUseGitignore() {
		useGitignore = new(config.GetUseGitignore())
	}
	return &BuildConfig{
		Include: config.GetInclude(), Exclude: config.GetExclude(), UseGitignore: useGitignore,
	}
}

func protoToPaths(paths []*workflowsv1.Path) []*Path {
	converted := make([]*Path, len(paths))
	for i, path := range paths {
		converted[i] = protoToPath(path)
	}
	return converted
}

func protoToPath(path *workflowsv1.Path) *Path {
	if path == nil {
		return nil
	}

	children := make([]*Path, len(path.GetChildren()))
	for i, child := range path.GetChildren() {
		children[i] = protoToPath(child)
	}

	return &Path{
		Path:      path.GetPath(),
		Directory: path.GetDirectory(),
		Children:  children,
	}
}

func protoToWorkflowReleaseDeployment(release *workflowsv1.WorkflowRelease, clusters []*workflowsv1.Cluster) *WorkflowReleaseDeployment {
	return &WorkflowReleaseDeployment{
		Release:  protoToWorkflowRelease(release),
		Clusters: protoToClusters(clusters),
	}
}

func protoToTaskIdentifier(identifier *workflowsv1.UnboundTaskIdentifier) TaskIdentifier {
	if identifier == nil {
		return nil
	}
	return NewTaskIdentifier(identifier.GetName(), identifier.GetVersion())
}

func taskIdentifiersToProto(tasks []TaskIdentifier) ([]*workflowsv1.UnboundTaskIdentifier, error) {
	protoTasks := make([]*workflowsv1.UnboundTaskIdentifier, len(tasks))
	for i, task := range tasks {
		if task == nil {
			return nil, fmt.Errorf("task identifier at index %d is nil", i)
		}
		if err := ValidateIdentifier(task); err != nil {
			return nil, err
		}
		protoTasks[i] = workflowsv1.UnboundTaskIdentifier_builder{
			Name:    task.Name(),
			Version: task.Version(),
		}.Build()
	}
	return protoTasks, nil
}

func releaseContentToProto(content *ReleaseContent) (*workflowsv1.ReleaseContent, error) {
	if content == nil {
		return nil, errors.New("release content is nil")
	}

	tasks, err := taskIdentifiersToProto(content.Tasks)
	if err != nil {
		return nil, err
	}

	var buildConfig *workflowsv1.BuildConfig
	if config := content.BuildConfig; config != nil {
		buildConfig = workflowsv1.BuildConfig_builder{
			Include: config.Include, Exclude: config.Exclude, UseGitignore: config.UseGitignore,
		}.Build()
	}

	return workflowsv1.ReleaseContent_builder{
		Fingerprint:      content.Fingerprint,
		Tasks:            tasks,
		Files:            pathsToProto(content.Files),
		RunnerObjectPath: content.RunnerObjectPath,
		CommandOverride:  content.CommandOverride,
		BuildConfig:      buildConfig,
	}.Build(), nil
}

func pathsToProto(paths []*Path) []*workflowsv1.Path {
	converted := make([]*workflowsv1.Path, len(paths))
	for i, path := range paths {
		converted[i] = pathToProto(path)
	}
	return converted
}

func pathToProto(path *Path) *workflowsv1.Path {
	if path == nil {
		return nil
	}

	children := make([]*workflowsv1.Path, len(path.Children))
	for i, child := range path.Children {
		children[i] = pathToProto(child)
	}

	return workflowsv1.Path_builder{
		Path:      path.Path,
		Directory: path.Directory,
		Children:  children,
	}.Build()
}
