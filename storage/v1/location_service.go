package storage

import (
	"context"
	"fmt"

	"github.com/tilebox/tilebox-go/observability"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/protogen/workflows/v1/workflowsv1connect"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/emptypb"
)

type storageLocationService struct {
	client workflowsv1connect.StorageLocationServiceClient
	tracer trace.Tracer
}

func (s *storageLocationService) CreateStorageLocation(ctx context.Context, request *workflowsv1.CreateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/create", func(ctx context.Context) (*workflowsv1.StorageLocation, error) {
		response, err := s.client.CreateStorageLocation(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to create storage location: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) GetStorageLocation(ctx context.Context, request *workflowsv1.GetStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/get", func(ctx context.Context) (*workflowsv1.StorageLocation, error) {
		response, err := s.client.GetStorageLocation(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to get storage location: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) ListStorageLocations(ctx context.Context) (*workflowsv1.StorageLocations, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/list", func(ctx context.Context) (*workflowsv1.StorageLocations, error) {
		response, err := s.client.ListStorageLocations(ctx, &emptypb.Empty{})
		if err != nil {
			return nil, fmt.Errorf("failed to list storage locations: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) UpdateStorageLocation(ctx context.Context, request *workflowsv1.UpdateStorageLocationRequest) (*workflowsv1.StorageLocation, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/locations/update", func(ctx context.Context) (*workflowsv1.StorageLocation, error) {
		response, err := s.client.UpdateStorageLocation(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to update storage location: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) DeleteStorageLocation(ctx context.Context, slug string) error {
	return observability.WithSpan(ctx, s.tracer, "storage/locations/delete", func(ctx context.Context) error {
		_, err := s.client.DeleteStorageLocation(ctx, workflowsv1.DeleteStorageLocationRequest_builder{Slug: slug}.Build())
		if err != nil {
			return fmt.Errorf("failed to delete storage location: %w", err)
		}
		return nil
	})
}
