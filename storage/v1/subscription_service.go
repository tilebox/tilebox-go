package storage

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/observability"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
)

type subscriptionService interface {
	CreateStorageSubscription(context.Context, *workflowsv1.CreateStorageSubscriptionRequest) (*workflowsv1.StorageSubscription, error)
	GetStorageSubscription(context.Context, uuid.UUID) (*workflowsv1.StorageSubscription, error)
	ListStorageSubscriptions(context.Context, string) (*workflowsv1.StorageSubscriptions, error)
	DeleteStorageSubscription(context.Context, uuid.UUID) error
	ListStorageSubscriptionEvents(context.Context, string, *tileboxv1.Pagination) (*workflowsv1.StorageSubscriptionEvents, error)
	NotifyObjectCreated(context.Context, *workflowsv1.NotifyObjectCreatedRequest) error
}

func (s *storageLocationService) NotifyObjectCreated(ctx context.Context, request *workflowsv1.NotifyObjectCreatedRequest) error {
	return observability.WithSpan(ctx, s.tracer, "storage/subscriptions/notify_object_created", func(ctx context.Context) error {
		_, err := s.client.NotifyObjectCreated(ctx, request)
		if err != nil {
			return fmt.Errorf("failed to notify object created (delivery may have succeeded): %w", err)
		}
		return nil
	})
}

func (s *storageLocationService) CreateStorageSubscription(ctx context.Context, request *workflowsv1.CreateStorageSubscriptionRequest) (*workflowsv1.StorageSubscription, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/subscriptions/create", func(ctx context.Context) (*workflowsv1.StorageSubscription, error) {
		response, err := s.client.CreateStorageSubscription(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to create storage subscription: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) GetStorageSubscription(ctx context.Context, subscriptionID uuid.UUID) (*workflowsv1.StorageSubscription, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/subscriptions/get", func(ctx context.Context) (*workflowsv1.StorageSubscription, error) {
		response, err := s.client.GetStorageSubscription(ctx, tileboxv1.NewUUID(subscriptionID))
		if err != nil {
			return nil, fmt.Errorf("failed to get storage subscription: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) ListStorageSubscriptions(ctx context.Context, slug string) (*workflowsv1.StorageSubscriptions, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/subscriptions/list", func(ctx context.Context) (*workflowsv1.StorageSubscriptions, error) {
		response, err := s.client.ListStorageSubscriptions(ctx, workflowsv1.ListStorageSubscriptionsRequest_builder{
			StorageLocationSlug: slug,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to list storage subscriptions: %w", err)
		}
		return response, nil
	})
}

func (s *storageLocationService) DeleteStorageSubscription(ctx context.Context, subscriptionID uuid.UUID) error {
	return observability.WithSpan(ctx, s.tracer, "storage/subscriptions/delete", func(ctx context.Context) error {
		_, err := s.client.DeleteStorageSubscription(ctx, tileboxv1.NewUUID(subscriptionID))
		if err != nil {
			return fmt.Errorf("failed to delete storage subscription: %w", err)
		}
		return nil
	})
}

func (s *storageLocationService) ListStorageSubscriptionEvents(ctx context.Context, slug string, page *tileboxv1.Pagination) (*workflowsv1.StorageSubscriptionEvents, error) {
	return observability.WithSpanResult(ctx, s.tracer, "storage/subscriptions/list_events", func(ctx context.Context) (*workflowsv1.StorageSubscriptionEvents, error) {
		response, err := s.client.ListStorageSubscriptionEvents(ctx, workflowsv1.ListStorageSubscriptionEventsRequest_builder{
			StorageLocationSlug: slug, Page: page,
		}.Build())
		if err != nil {
			return nil, fmt.Errorf("failed to list storage subscription events: %w", err)
		}
		return response, nil
	})
}
