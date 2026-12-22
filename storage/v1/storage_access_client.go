package storage

import (
	"context"
	"time"

	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"google.golang.org/protobuf/proto"
)

// AccessTestOptions selects the operations to test.
type AccessTestOptions struct {
	// ObjectKey skips listing and tests a specific object instead.
	ObjectKey *string
	// VerifyWrite creates and deletes a temporary object. Failed cleanup may leave it behind.
	VerifyWrite bool
}

// AccessTestResult reports each check: nil means skipped, true passed, and false failed.
type AccessTestResult struct {
	List, Read, Write, Delete, CORS *bool
}

// ObjectURLOptions configures a presigned read URL for an object.
type ObjectURLOptions struct {
	// Download requests Content-Disposition: attachment when supported by the provider so browsers download the object.
	Download bool
}

// ObjectURL contains a short-lived read-only HTTPS GET URL for an object.
type ObjectURL struct {
	URL string
	// ExpiresAt is the expiration time of a signed URL, or nil for unsigned anonymous URLs.
	ExpiresAt *time.Time
}

// UploadObject describes an object to upload via a presigned HTTPS PUT URL.
type UploadObject struct {
	// ObjectKey is the bucket-relative key without empty, "." or ".." components.
	ObjectKey string
	// ContentLength is the exact byte size of the object to upload (0 to 5 GiB).
	ContentLength int64
	// ContentType is an optional MIME content type to sign into the upload request.
	ContentType string
}

// UploadURL contains a presigned HTTPS PUT target and the HTTP headers the client must send.
type UploadURL struct {
	ObjectKey string
	URL       string
	ExpiresAt *time.Time
	Headers   map[string]string
}

// DeleteObjectsResult reports how many objects were deleted in a single request.
type DeleteObjectsResult struct {
	DeletedCount int64
	// HasMore is true when more objects still match the prefix; repeat the request to continue deleting.
	HasMore bool
}

// ListObjectsOptions selects a page of objects by prefix. Use delimiter "/" to group nested keys.
type ListObjectsOptions struct {
	Prefix, Delimiter string
	// PageSize bounds the combined number of objects and common prefixes. Zero uses the service default.
	PageSize  int32
	PageToken string
}

// Object is an object relative to the root of the storage location. Size is in bytes.
type Object struct {
	Key          string
	Size         int64
	LastModified *time.Time
}

// ObjectPage includes matching objects and grouped prefixes.
type ObjectPage struct {
	Objects        []Object
	CommonPrefixes []string
	// NextPageToken is empty when finished. Even an empty page can have a continuation token.
	NextPageToken string
}

// AccessPermission selects the operations requested for a session.
// AccessUnspecified requests read-write when the location allows delegated writes, otherwise read.
// Static keys, client-managed credentials, anonymous access and local paths retain their existing permissions.
type AccessPermission int32

const (
	AccessUnspecified = AccessPermission(workflowsv1.StorageAccessPermission_STORAGE_ACCESS_PERMISSION_UNSPECIFIED)
	AccessRead        = AccessPermission(workflowsv1.StorageAccessPermission_STORAGE_ACCESS_PERMISSION_READ)
	AccessReadWrite   = AccessPermission(workflowsv1.StorageAccessPermission_STORAGE_ACCESS_PERMISSION_READ_WRITE)
)

// CredentialMode selects unsigned requests, caller credentials, or credentials from Tilebox.
type CredentialMode int32

const (
	CredentialUnspecified    = CredentialMode(workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_UNSPECIFIED)
	CredentialAnonymous      = CredentialMode(workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_ANONYMOUS)
	CredentialClientManaged  = CredentialMode(workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_CLIENT_MANAGED)
	CredentialTileboxManaged = CredentialMode(workflowsv1.StorageCredentialMode_STORAGE_CREDENTIAL_MODE_TILEBOX_MANAGED)
)

// AccessSession contains connection settings for one provider. Do not log session credentials.
type AccessSession struct {
	// StorageLocationID identifies the location for renewal with the original permission.
	StorageLocationID uuid.UUID
	// ExpiresAt is set only for temporary credentials returned by Tilebox.
	ExpiresAt *time.Time
	S3        *StorageS3Connection
	GCS       *StorageGCSConnection
	Azure     *StorageAzureConnection
	Local     *StorageLocalConnection
}

// StorageS3Connection contains S3-compatible endpoint settings and credentials.
type StorageS3Connection struct {
	CredentialMode                             CredentialMode
	Endpoint, Bucket, Region                   string
	ForcePathStyle                             bool
	RequesterPays                              bool
	AccessKeyID, SecretAccessKey, SessionToken string
}

// StorageGCSConnection authenticates access to a GCS bucket.
type StorageGCSConnection struct {
	CredentialMode      CredentialMode
	Bucket, AccessToken string
}

// StorageAzureConnection authenticates access to a blob container. SASToken has no leading '?'.
type StorageAzureConnection struct {
	CredentialMode                             CredentialMode
	Endpoint, AccountName, Container, SASToken string
}

// StorageLocalConnection names a directory as seen by the runner, without checking its permissions.
type StorageLocalConnection struct{ Path string }

// TestAccess tests a saved location without changing its configuration.
// The server requires a public HTTPS endpoint on port 443; it cannot test local or client-managed access.
func (c *Client) TestAccess(ctx context.Context, slug string, options AccessTestOptions) (*AccessTestResult, error) {
	return c.testAccess(ctx, workflowsv1.TestStorageAccessRequest_builder{Slug: &slug, ObjectKey: options.ObjectKey, VerifyWrite: options.VerifyWrite}.Build())
}

// TestAccessDraft tests a complete create specification without saving the location.
// It requires creation access and has the same endpoint restrictions as TestAccess.
func (c *Client) TestAccessDraft(ctx context.Context, draft LocationSpec, options AccessTestOptions) (*AccessTestResult, error) {
	return c.testAccess(ctx, workflowsv1.TestStorageAccessRequest_builder{
		CreateRequest: draft.toProto(),
		ObjectKey:     options.ObjectKey, VerifyWrite: options.VerifyWrite,
	}.Build())
}

func (c *Client) testAccess(ctx context.Context, request *workflowsv1.TestStorageAccessRequest) (*AccessTestResult, error) {
	response, err := c.service.TestStorageAccess(ctx, request)
	if err != nil {
		return nil, err
	}
	return &AccessTestResult{
		List: proto.ValueOrNil(response.HasList(), response.GetList), Read: proto.ValueOrNil(response.HasRead(), response.GetRead),
		Write: proto.ValueOrNil(response.HasWrite(), response.GetWrite), Delete: proto.ValueOrNil(response.HasDelete(), response.GetDelete),
		CORS: proto.ValueOrNil(response.HasCors(), response.GetCors),
	}, nil
}

// ListObjects returns one page of objects and common prefixes from a storage location.
// Keep slug, prefix, and delimiter unchanged between pages.
// Anonymous access supports listing. Local locations, client-managed access, and unconfigured
// access return FailedPrecondition.
func (c *Client) ListObjects(ctx context.Context, slug string, options ListObjectsOptions) (*ObjectPage, error) {
	response, err := c.service.ListStorageObjects(ctx, workflowsv1.ListStorageObjectsRequest_builder{
		Slug: slug, Prefix: options.Prefix, Delimiter: options.Delimiter, PageSize: options.PageSize, PageToken: options.PageToken,
	}.Build())
	if err != nil {
		return nil, err
	}
	page := &ObjectPage{Objects: make([]Object, len(response.GetObjects())), CommonPrefixes: response.GetCommonPrefixes(), NextPageToken: response.GetNextPageToken()}
	for i, object := range response.GetObjects() {
		page.Objects[i] = Object{Key: object.GetKey(), Size: object.GetSize()}
		if modified := object.GetLastModified(); modified != nil {
			page.Objects[i].LastModified = new(modified.AsTime())
		}
	}
	return page, nil
}

// CreateAccessSession returns connection settings for a location identified by slug.
// The cloud connection's CredentialMode specifies how to authenticate. Unconfigured cloud access returns FailedPrecondition.
// A local session returns the runner-local path without checking existence or permissions.
func (c *Client) CreateAccessSession(ctx context.Context, slug string, access AccessPermission) (*AccessSession, error) {
	return c.createAccessSession(ctx, workflowsv1.CreateStorageAccessSessionRequest_builder{Slug: &slug, Access: workflowsv1.StorageAccessPermission(access)}.Build())
}

// CreateAccessSessionByID returns connection settings for a location identified by UUID, such as the ID in a storage-triggered job.
// It behaves identically to CreateAccessSession.
func (c *Client) CreateAccessSessionByID(ctx context.Context, id uuid.UUID, access AccessPermission) (*AccessSession, error) {
	return c.createAccessSession(ctx, workflowsv1.CreateStorageAccessSessionRequest_builder{Id: tileboxv1.NewUUID(id), Access: workflowsv1.StorageAccessPermission(access)}.Build())
}

func (c *Client) createAccessSession(ctx context.Context, request *workflowsv1.CreateStorageAccessSessionRequest) (*AccessSession, error) {
	response, err := c.service.CreateStorageAccessSession(ctx, request)
	if err != nil {
		return nil, err
	}
	session := &AccessSession{StorageLocationID: response.GetStorageLocationId().AsUUID()}
	if expires := response.GetExpiresAt(); expires != nil {
		session.ExpiresAt = new(expires.AsTime())
	}
	if conn := response.GetS3(); conn != nil {
		session.S3 = &StorageS3Connection{CredentialMode: CredentialMode(conn.GetCredentialMode()), Endpoint: conn.GetEndpoint(), Bucket: conn.GetBucket(), Region: conn.GetRegion(), ForcePathStyle: conn.GetForcePathStyle(), RequesterPays: conn.GetRequesterPays(), AccessKeyID: conn.GetAccessKeyId(), SecretAccessKey: conn.GetSecretAccessKey(), SessionToken: conn.GetSessionToken()}
	}
	if conn := response.GetGcs(); conn != nil {
		session.GCS = &StorageGCSConnection{CredentialMode: CredentialMode(conn.GetCredentialMode()), Bucket: conn.GetBucket(), AccessToken: conn.GetAccessToken()}
	}
	if conn := response.GetAzure(); conn != nil {
		session.Azure = &StorageAzureConnection{CredentialMode: CredentialMode(conn.GetCredentialMode()), Endpoint: conn.GetEndpoint(), AccountName: conn.GetAccountName(), Container: conn.GetContainer(), SASToken: conn.GetSasToken()}
	}
	if conn := response.GetLocal(); conn != nil {
		session.Local = &StorageLocalConnection{Path: conn.GetPath()}
	}
	return session, nil
}

// CreateObjectURL returns a short-lived read-only HTTPS GET URL for an object in a location identified by slug.
// Returns FailedPrecondition for absent or client-managed access, or local locations.
func (c *Client) CreateObjectURL(ctx context.Context, slug, objectKey string, options ObjectURLOptions) (*ObjectURL, error) {
	return c.createObjectURL(ctx, workflowsv1.CreateStorageObjectURLRequest_builder{
		Slug: &slug, ObjectKey: objectKey, Download: options.Download,
	}.Build())
}

// CreateObjectURLByID returns a short-lived read-only HTTPS GET URL for an object in a location identified by UUID.
// It behaves identically to CreateObjectURL.
func (c *Client) CreateObjectURLByID(ctx context.Context, id uuid.UUID, objectKey string, options ObjectURLOptions) (*ObjectURL, error) {
	return c.createObjectURL(ctx, workflowsv1.CreateStorageObjectURLRequest_builder{
		Id: tileboxv1.NewUUID(id), ObjectKey: objectKey, Download: options.Download,
	}.Build())
}

// CreateObjectURLByURI returns a short-lived read-only HTTPS GET URL for an object addressed by a "tbx://<slug>/<path>" URI.
// It validates and percent-decodes the URI with ParseTBXURI before calling CreateObjectURL.
func (c *Client) CreateObjectURLByURI(ctx context.Context, uri string, options ObjectURLOptions) (*ObjectURL, error) {
	slug, objectKey, err := ParseTBXURI(uri)
	if err != nil {
		return nil, err
	}
	return c.CreateObjectURL(ctx, slug, objectKey, options)
}

func (c *Client) createObjectURL(ctx context.Context, request *workflowsv1.CreateStorageObjectURLRequest) (*ObjectURL, error) {
	response, err := c.service.CreateStorageObjectURL(ctx, request)
	if err != nil {
		return nil, err
	}
	result := &ObjectURL{URL: response.GetUrl()}
	if expires := response.GetExpiresAt(); expires != nil {
		result.ExpiresAt = new(expires.AsTime())
	}
	return result, nil
}

// CreateUploadURLs returns short-lived presigned HTTPS PUT URLs for uploading a batch of 1 to 200 objects (up to 5 GiB each).
// Requires manage permission on the location and write-capable credentials.
func (c *Client) CreateUploadURLs(ctx context.Context, slug string, objects []UploadObject) ([]UploadURL, error) {
	wireObjects := make([]*workflowsv1.StorageUploadObject, len(objects))
	for i, obj := range objects {
		contentLength := obj.ContentLength
		wireObjects[i] = workflowsv1.StorageUploadObject_builder{
			ObjectKey:     obj.ObjectKey,
			ContentLength: &contentLength,
			ContentType:   obj.ContentType,
		}.Build()
	}
	response, err := c.service.CreateStorageUploadURLs(ctx, workflowsv1.CreateStorageUploadURLsRequest_builder{
		Slug:    slug,
		Objects: wireObjects,
	}.Build())
	if err != nil {
		return nil, err
	}
	uploads := make([]UploadURL, len(response.GetUploads()))
	for i, u := range response.GetUploads() {
		upload := UploadURL{
			ObjectKey: u.GetObjectKey(),
			URL:       u.GetUrl(),
			Headers:   u.GetHeaders(),
		}
		if expires := u.GetExpiresAt(); expires != nil {
			upload.ExpiresAt = new(expires.AsTime())
		}
		uploads[i] = upload
	}
	return uploads, nil
}

// DeleteObjects deletes 1 to 1000 exact bucket-relative object keys in a location.
// Requires manage permission on the location and write-capable credentials.
func (c *Client) DeleteObjects(ctx context.Context, slug string, objectKeys []string) (*DeleteObjectsResult, error) {
	return c.deleteObjects(ctx, workflowsv1.DeleteStorageObjectsRequest_builder{
		Slug:       slug,
		ObjectKeys: objectKeys,
	}.Build())
}

// DeleteObjectsByPrefix deletes objects under a non-empty folder prefix ending in "/".
// Zero maxObjects uses the server default (1000); maximum is 10000. Repeat while DeleteObjectsResult.HasMore is true to delete all matching objects.
func (c *Client) DeleteObjectsByPrefix(ctx context.Context, slug, prefix string, maxObjects int32) (*DeleteObjectsResult, error) {
	return c.deleteObjects(ctx, workflowsv1.DeleteStorageObjectsRequest_builder{
		Slug:       slug,
		Prefix:     &prefix,
		MaxObjects: maxObjects,
	}.Build())
}

func (c *Client) deleteObjects(ctx context.Context, request *workflowsv1.DeleteStorageObjectsRequest) (*DeleteObjectsResult, error) {
	response, err := c.service.DeleteStorageObjects(ctx, request)
	if err != nil {
		return nil, err
	}
	return &DeleteObjectsResult{
		DeletedCount: response.GetDeletedCount(),
		HasMore:      response.GetHasMore(),
	}, nil
}
