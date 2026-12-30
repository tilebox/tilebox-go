package workflowtest

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type storageServiceHandler struct {
	workflowsv1connect.UnimplementedStorageLocationServiceHandler

	store *Storage
}

func (h *storageServiceHandler) ListStorageLocations(_ context.Context, _ *emptypb.Empty) (*workflowsv1.StorageLocations, error) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()

	bySlug := make(map[string]uuid.UUID, len(h.store.buckets)+len(h.store.idToKey))
	for slug, entry := range h.store.buckets {
		if entry.rawID != uuid.Nil {
			bySlug[slug] = entry.rawID
			continue
		}
		bySlug[slug] = syntheticLocationID(slug)
	}
	for id, slug := range h.store.idToKey {
		if _, exists := bySlug[slug]; !exists {
			bySlug[slug] = id
		}
	}

	locations := make([]*workflowsv1.StorageLocation, 0, len(bySlug))
	for slug, id := range bySlug {
		locations = append(locations, h.locationProto(slug, id))
	}
	slices.SortFunc(locations, func(a, b *workflowsv1.StorageLocation) int {
		return cmp.Compare(a.GetSlug(), b.GetSlug())
	})
	return workflowsv1.StorageLocations_builder{Locations: locations}.Build(), nil
}

func (h *storageServiceHandler) GetStorageLocation(_ context.Context, req *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	if req.HasSlug() {
		slug := req.GetSlug()
		if !storage.ValidLocationSlug(slug) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid storage location slug %q", slug))
		}
		id := h.store.registerSlug(slug)
		return h.locationProto(slug, id), nil
	}
	if req.HasId() {
		id := req.GetId().AsUUID()
		h.store.mu.Lock()
		slug, ok := h.store.idToKey[id]
		h.store.mu.Unlock()
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("storage location %s not found", id))
		}
		return h.locationProto(slug, id), nil
	}
	return nil, connect.NewError(connect.CodeInvalidArgument, "storage location slug or ID is required")
}

func (h *storageServiceHandler) CreateStorageObjectURL(_ context.Context, req *workflowsv1.CreateStorageObjectURLRequest) (*workflowsv1.CreateStorageObjectURLResponse, error) {
	var slug string
	switch {
	case req.HasSlug():
		slug = req.GetSlug()
		if !storage.ValidLocationSlug(slug) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid storage location slug %q", slug))
		}
		h.store.registerSlug(slug)
	case req.HasId():
		id := req.GetId().AsUUID()
		h.store.mu.Lock()
		known, ok := h.store.idToKey[id]
		h.store.mu.Unlock()
		if ok {
			slug = known
		} else {
			slug = id.String()
		}
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "storage location slug or ID is required")
	}

	escapedKey := escapePathSegments(req.GetObjectKey())
	expires := time.Now().UTC().Add(15 * time.Minute)
	return workflowsv1.CreateStorageObjectURLResponse_builder{
		Url:       fmt.Sprintf("https://in-memory.tilebox.invalid/%s/%s", url.PathEscape(slug), escapedKey),
		ExpiresAt: timestamppb.New(expires),
	}.Build(), nil
}

func (h *storageServiceHandler) ListStorageObjects(ctx context.Context, req *workflowsv1.ListStorageObjectsRequest) (*workflowsv1.ListStorageObjectsResponse, error) {
	slug := req.GetSlug()
	if !storage.ValidLocationSlug(slug) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid storage location slug %q", slug))
	}
	var token []byte
	if rawToken := req.GetPageToken(); rawToken != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(rawToken)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid page token: %v", err))
		}
		token = decoded
	} else {
		token = blob.FirstPageToken
	}

	peeked, found, err := h.store.peekBucket(slug)
	if err != nil {
		return nil, err
	}
	if !found {
		return workflowsv1.ListStorageObjectsResponse_builder{}.Build(), nil
	}
	defer peeked.close()

	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultListPageSize
	}
	entries, nextToken, err := peeked.bucket.ListPage(ctx, token, pageSize, &blob.ListOptions{
		Prefix:    req.GetPrefix(),
		Delimiter: req.GetDelimiter(),
	})
	if errors.Is(err, io.EOF) {
		return workflowsv1.ListStorageObjectsResponse_builder{}.Build(), nil
	}
	if err != nil {
		return nil, err
	}

	var objects []*workflowsv1.StorageObject
	var prefixes []string
	for _, entry := range entries {
		if entry.IsDir {
			prefixes = append(prefixes, entry.Key)
			continue
		}
		obj := workflowsv1.StorageObject_builder{
			Key:  entry.Key,
			Size: entry.Size,
		}.Build()
		if !entry.ModTime.IsZero() {
			obj.SetLastModified(timestamppb.New(entry.ModTime))
		}
		objects = append(objects, obj)
	}
	var nextPageToken string
	if len(nextToken) > 0 {
		nextPageToken = base64.RawURLEncoding.EncodeToString(nextToken)
	}
	return workflowsv1.ListStorageObjectsResponse_builder{
		Objects:        objects,
		CommonPrefixes: prefixes,
		NextPageToken:  nextPageToken,
	}.Build(), nil
}

func (h *storageServiceHandler) DeleteStorageObjects(ctx context.Context, req *workflowsv1.DeleteStorageObjectsRequest) (*workflowsv1.DeleteStorageObjectsResponse, error) {
	slug := req.GetSlug()
	if !storage.ValidLocationSlug(slug) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid storage location slug %q", slug))
	}
	if req.HasPrefix() {
		prefix := req.GetPrefix()
		if prefix == "" || !strings.HasSuffix(prefix, "/") {
			return nil, connect.NewError(connect.CodeInvalidArgument, "prefix must be non-empty and end with '/'")
		}
	}

	peeked, found, err := h.store.peekBucket(slug)
	if err != nil {
		return nil, err
	}
	if !found {
		return workflowsv1.DeleteStorageObjectsResponse_builder{}.Build(), nil
	}
	defer peeked.close()

	if req.HasPrefix() {
		return h.deleteByPrefix(ctx, peeked.bucket, req.GetPrefix(), int(req.GetMaxObjects()))
	}

	var deleted int64
	for _, key := range req.GetObjectKeys() {
		if delErr := peeked.bucket.Delete(ctx, key); delErr != nil {
			if gcerrors.Code(delErr) == gcerrors.NotFound {
				continue
			}
			return nil, delErr
		}
		deleted++
	}
	return workflowsv1.DeleteStorageObjectsResponse_builder{
		DeletedCount: deleted,
	}.Build(), nil
}

func (h *storageServiceHandler) deleteByPrefix(ctx context.Context, b *blob.Bucket, prefix string, limit int) (*workflowsv1.DeleteStorageObjectsResponse, error) {
	if limit <= 0 {
		limit = defaultListPageSize
	}
	if limit > maxDeleteBatchSize {
		limit = maxDeleteBatchSize
	}
	var keys []string
	hasMore := false
	iter := b.List(&blob.ListOptions{Prefix: prefix})
	for {
		obj, err := iter.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if obj.IsDir {
			continue
		}
		if len(keys) >= limit {
			hasMore = true
			break
		}
		keys = append(keys, obj.Key)
	}
	var deleted int64
	for _, key := range keys {
		if delErr := b.Delete(ctx, key); delErr != nil {
			if gcerrors.Code(delErr) == gcerrors.NotFound {
				continue
			}
			return nil, delErr
		}
		deleted++
	}
	return workflowsv1.DeleteStorageObjectsResponse_builder{
		DeletedCount: deleted,
		HasMore:      hasMore,
	}.Build(), nil
}

func (h *storageServiceHandler) locationProto(slug string, id uuid.UUID) *workflowsv1.StorageLocation {
	return workflowsv1.StorageLocation_builder{
		Id:   tileboxv1.NewUUID(id),
		Slug: slug,
		Name: slug,
	}.Build()
}

func escapePathSegments(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
