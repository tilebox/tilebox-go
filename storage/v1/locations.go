package storage

import (
	"context"
	"errors"

	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
)

// Location identifies a bucket, container, or directory whose objects can trigger automations.
type Location struct {
	ID        uuid.UUID
	Slug      string
	Name      string
	Reference LocationReference
	// DefaultPrefix is the starting folder for browsing. An empty string means the root.
	// It does not limit access or change object keys.
	DefaultPrefix string
}

// LocationReference identifies one provider. Assign a concrete reference such as
// *AWSS3BucketReference or *LocalReference; the SDK derives the wire type.
type LocationReference interface{ locationReference() }

func (*AWSS3BucketReference) locationReference()        {}
func (*GCSBucketReference) locationReference()          {}
func (*AzureBlobReference) locationReference()          {}
func (*LocalReference) locationReference()              {}
func (*S3CompatibleBucketReference) locationReference() {}
func (*R2BucketReference) locationReference()           {}
func (*TigrisBucketReference) locationReference()       {}

// AWSS3BucketReference identifies an S3 bucket and its region.
type AWSS3BucketReference struct {
	Bucket string
	Region string
	Access AWSS3StorageAccess
	// RequesterPays acknowledges AWS Requester Pays charges. Requires signed requests.
	RequesterPays bool
}

// GCSBucketReference identifies a GCS bucket and its owning project.
type GCSBucketReference struct {
	Bucket    string
	ProjectID string
	// Location is an optional region, dual-region, or multi-region.
	Location string
	Access   GCSStorageAccess
}

// AzureBlobReference identifies a container in an Azure storage account.
type AzureBlobReference struct {
	// StorageAccountResourceID is the full ARM resource ID, not a URL or connection string.
	StorageAccountResourceID string
	Container                string
	// Region is the optional primary region of the storage account.
	Region string
	Access AzureBlobStorageAccess
}

// S3CompatibleBucketReference identifies a bucket at a custom S3-compatible origin.
type S3CompatibleBucketReference struct {
	Bucket   string
	Endpoint string
	// Region defaults to "auto" when omitted.
	Region         string
	ForcePathStyle bool
	Access         S3CompatibleStorageAccess
}

// R2BucketReference identifies a Cloudflare R2 bucket by its S3 endpoint and name.
type R2BucketReference struct {
	Bucket   string
	Endpoint string
	Access   R2StorageAccess
}

// TigrisBucketReference identifies a Tigris bucket.
type TigrisBucketReference struct {
	Bucket string
	Access TigrisStorageAccess
}

// LocalReference identifies a local directory monitored by the Tilebox CLI.
type LocalReference struct {
	Path string
}

// LocationSpec describes a location to register or test without saving.
type LocationSpec struct {
	Name string
	// Slug defaults to a server-generated slug when omitted.
	Slug      *string
	Reference LocationReference
	// DefaultPrefix sets the starting folder for browsing. Empty starts at the root.
	DefaultPrefix string
}

func (s LocationSpec) toProto() *workflowsv1.CreateStorageLocationRequest {
	ref := referenceToProto(s.Reference)
	if ref != nil && s.DefaultPrefix != "" {
		ref.SetDefaultPrefix(s.DefaultPrefix)
	}
	return workflowsv1.CreateStorageLocationRequest_builder{
		Name: s.Name, Reference: ref, Slug: s.Slug,
	}.Build()
}

// Create registers an existing bucket, container, or directory; it does not create cloud resources.
func (c *Client) Create(ctx context.Context, spec LocationSpec) (*Location, error) {
	response, err := c.service.CreateStorageLocation(ctx, spec.toProto())
	if err != nil {
		return nil, err
	}
	return LocationFromProto(response), nil
}

// Get returns a storage location by slug.
func (c *Client) Get(ctx context.Context, slug string) (*Location, error) {
	return c.get(ctx, workflowsv1.GetStorageLocationRequest_builder{Slug: &slug}.Build())
}

// GetByID returns a storage location by UUID, such as the location ID from a storage-triggered job's input.
func (c *Client) GetByID(ctx context.Context, id uuid.UUID) (*Location, error) {
	return c.get(ctx, workflowsv1.GetStorageLocationRequest_builder{Id: tileboxv1.NewUUID(id)}.Build())
}

// List returns all registered storage locations.
func (c *Client) List(ctx context.Context) ([]*Location, error) {
	response, err := c.service.ListStorageLocations(ctx)
	if err != nil {
		return nil, err
	}
	locations := make([]*Location, len(response.GetLocations()))
	for i, location := range response.GetLocations() {
		locations[i] = LocationFromProto(location)
	}
	return locations, nil
}

// UpdateLocationParams leaves omitted fields unchanged.
type UpdateLocationParams struct {
	Name *string
	// DefaultPrefix requires Reference when set. Nil keeps the saved folder; an empty string clears it.
	DefaultPrefix *string
	// Supply the complete reference to change access. Omitting access on a supplied
	// reference removes stored credentials; already issued credentials may remain valid.
	Reference LocationReference
}

// Update changes a storage location's display name, browsing prefix, or access settings.
// Provider coordinates are immutable. Setting params.DefaultPrefix requires supplying a complete params.Reference.
func (c *Client) Update(ctx context.Context, slug string, params UpdateLocationParams) (*Location, error) {
	ref := referenceToProto(params.Reference)
	if params.DefaultPrefix != nil {
		if ref == nil {
			return nil, errors.New("updating DefaultPrefix requires a complete Reference")
		}
		ref.SetDefaultPrefix(*params.DefaultPrefix)
	}
	response, err := c.service.UpdateStorageLocation(ctx, workflowsv1.UpdateStorageLocationRequest_builder{
		Slug: slug, Name: params.Name, Reference: ref,
	}.Build())
	if err != nil {
		return nil, err
	}
	return LocationFromProto(response), nil
}

// Delete removes the location and its subscriptions without deleting cloud resources.
func (c *Client) Delete(ctx context.Context, slug string) error {
	return c.service.DeleteStorageLocation(ctx, slug)
}

func (c *Client) get(ctx context.Context, req *workflowsv1.GetStorageLocationRequest) (*Location, error) {
	response, err := c.service.GetStorageLocation(ctx, req)
	if err != nil {
		return nil, err
	}
	return LocationFromProto(response), nil
}

// LocationFromProto converts an API response to a Location, preserving nil.
func LocationFromProto(location *workflowsv1.StorageLocation) *Location {
	if location == nil {
		return nil
	}
	return &Location{
		ID: location.GetId().AsUUID(), Slug: location.GetSlug(), Name: location.GetName(),
		Reference:     protoToStorageLocationReference(location.GetReference()),
		DefaultPrefix: location.GetReference().GetDefaultPrefix(),
	}
}

func protoToStorageLocationReference(reference *workflowsv1.StorageLocationReference) LocationReference {
	if bucket := reference.GetAwsS3Bucket(); bucket != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_AWS_S3 {
		return &AWSS3BucketReference{Bucket: bucket.GetBucket(), Region: bucket.GetRegion(), Access: protoToAWSS3StorageAccess(bucket.GetAccess()), RequesterPays: bucket.GetRequesterPays()}
	}
	if bucket := reference.GetGcsBucket(); bucket != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_GCS {
		return &GCSBucketReference{Bucket: bucket.GetBucket(), ProjectID: bucket.GetProjectId(), Location: bucket.GetLocation(), Access: protoToGCSStorageAccess(bucket.GetAccess())}
	}
	if blob := reference.GetAzureBlob(); blob != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_AZURE_BLOB {
		return &AzureBlobReference{StorageAccountResourceID: blob.GetStorageAccountResourceId(), Container: blob.GetContainer(), Region: blob.GetRegion(), Access: protoToAzureBlobStorageAccess(blob.GetAccess())}
	}
	if b := reference.GetS3CompatibleBucket(); b != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_S3_COMPATIBLE {
		return &S3CompatibleBucketReference{Bucket: b.GetBucket(), Endpoint: b.GetEndpoint(), Region: b.GetRegion(), ForcePathStyle: b.GetForcePathStyle(), Access: protoToS3CompatibleStorageAccess(b.GetAccess())}
	}
	if b := reference.GetR2Bucket(); b != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_CLOUDFLARE_R2 {
		return &R2BucketReference{Bucket: b.GetBucket(), Endpoint: b.GetEndpoint(), Access: protoToR2StorageAccess(b.GetAccess())}
	}
	if b := reference.GetTigrisBucket(); b != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_TIGRIS {
		return &TigrisBucketReference{Bucket: b.GetBucket(), Access: protoToTigrisStorageAccess(b.GetAccess())}
	}
	if local := reference.GetLocal(); local != nil && reference.GetType() == workflowsv1.StorageType_STORAGE_TYPE_LOCAL {
		return &LocalReference{Path: local.GetPath()}
	}
	return nil
}

func referenceToProto(ref LocationReference) *workflowsv1.StorageLocationReference {
	var result workflowsv1.StorageLocationReference_builder
	switch b := ref.(type) {
	case *AWSS3BucketReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_AWS_S3
		result.AwsS3Bucket = workflowsv1.AWSS3BucketReference_builder{Bucket: b.Bucket, Region: b.Region, RequesterPays: b.RequesterPays, Access: awsS3AccessToProto(b.Access)}.Build()
	case *GCSBucketReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_GCS
		result.GcsBucket = workflowsv1.GCSBucketReference_builder{Bucket: b.Bucket, ProjectId: b.ProjectID, Location: b.Location, Access: gcsAccessToProto(b.Access)}.Build()
	case *AzureBlobReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_AZURE_BLOB
		result.AzureBlob = workflowsv1.AzureBlobReference_builder{StorageAccountResourceId: b.StorageAccountResourceID, Container: b.Container, Region: b.Region, Access: azureBlobAccessToProto(b.Access)}.Build()
	case *S3CompatibleBucketReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_S3_COMPATIBLE
		result.S3CompatibleBucket = workflowsv1.S3CompatibleBucketReference_builder{Bucket: b.Bucket, Endpoint: b.Endpoint, Region: b.Region, ForcePathStyle: b.ForcePathStyle, Access: s3CompatibleAccessToProto(b.Access)}.Build()
	case *R2BucketReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_CLOUDFLARE_R2
		result.R2Bucket = workflowsv1.R2BucketReference_builder{Bucket: b.Bucket, Endpoint: b.Endpoint, Access: r2AccessToProto(b.Access)}.Build()
	case *TigrisBucketReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_TIGRIS
		result.TigrisBucket = workflowsv1.TigrisBucketReference_builder{Bucket: b.Bucket, Access: tigrisAccessToProto(b.Access)}.Build()
	case *LocalReference:
		if b == nil {
			return nil
		}
		result.Type = workflowsv1.StorageType_STORAGE_TYPE_LOCAL
		result.Local = workflowsv1.LocalReference_builder{Path: b.Path}.Build()
	default:
		return nil
	}
	return result.Build()
}
