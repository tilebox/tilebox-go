package storage

import (
	"context"
	"fmt"

	"github.com/tilebox/tilebox-go/observability"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
)

func (s *storageLocationService) TestStorageAccess(ctx context.Context, request *workflowsv1.TestStorageAccessRequest) (*workflowsv1.TestStorageAccessResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/test_access", func(ctx context.Context) (*workflowsv1.TestStorageAccessResponse, error) {
		response, err := s.client.TestStorageAccess(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to test storage access: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) ListStorageObjects(ctx context.Context, request *workflowsv1.ListStorageObjectsRequest) (*workflowsv1.ListStorageObjectsResponse, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/list_objects", func(ctx context.Context) (*workflowsv1.ListStorageObjectsResponse, error) {
		response, err := s.client.ListStorageObjects(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to list storage objects: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) CreateStorageAccessSession(ctx context.Context, request *workflowsv1.CreateStorageAccessSessionRequest) (*workflowsv1.StorageAccessSession, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/create_access_session", func(ctx context.Context) (*workflowsv1.StorageAccessSession, error) {
		response, err := s.client.CreateStorageAccessSession(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to create storage access session: %w", err)
		}
		return response, nil
	})
}
