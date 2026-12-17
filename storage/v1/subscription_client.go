package storage

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/google/uuid"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/query"
	"github.com/tilebox/tilebox-go/storage/v1/subscription"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SubscriptionClient manages notification subscriptions for storage locations.
type SubscriptionClient interface {
	// Create registers notification delivery for a storage location and returns provider setup values.
	// Configure the provider to send notifications to the returned endpoint afterwards.
	//
	// Parameters:
	//   - slug: Storage location slug.
	//   - config: Non-nil provider config (*AWSSNSStorageSubscription, *GooglePubSubSubscriptionConfig, *AzureEventGridSubscriptionConfig, or *TileboxCLISubscriptionConfig).
	Create(ctx context.Context, slug string, config StorageSubscriptionConfig) (*StorageSubscription, error)
	// Get returns a subscription by its ID.
	Get(ctx context.Context, subscriptionID uuid.UUID) (*StorageSubscription, error)
	// List returns subscriptions for a storage location.
	List(ctx context.Context, slug string) ([]*StorageSubscription, error)
	// Delete stops accepting notifications without deleting provider resources.
	Delete(ctx context.Context, subscriptionID uuid.UUID) error
	// ListEvents lazily iterates over a location's events, newest receipt first.
	ListEvents(ctx context.Context, slug string, options ...subscription.ListOption) iter.Seq2[*StorageSubscriptionEvent, error]
	// ListEventsPage returns one page of a location's events, newest receipt first.
	ListEventsPage(ctx context.Context, slug string, options ...subscription.ListOption) (*StorageSubscriptionEventPage, error)
	// NotifyObjectCreated sends a file-ready event to a TILEBOX_CLI subscription.
	// The call uses the shared RPC transport and retry policy.
	// Retries may create duplicate jobs; an error may mean delivery succeeded but its response was lost.
	// Use a context deadline to bound the call, including retries.
	//
	// Parameters:
	//   - subscriptionID: UUID of the TILEBOX_CLI subscription.
	//   - objectPath: Path relative to the location root, using slash separators without dot or parent components.
	//   - eventTime: Provider event timestamp, or zero to omit it.
	NotifyObjectCreated(ctx context.Context, subscriptionID uuid.UUID, objectPath string, eventTime time.Time) error
}

var _ SubscriptionClient = &subscriptionClient{}

type subscriptionClient struct {
	service subscriptionService
}

func (c subscriptionClient) NotifyObjectCreated(ctx context.Context, subscriptionID uuid.UUID, objectPath string, eventTime time.Time) error {
	request := workflowsv1.NotifyObjectCreatedRequest_builder{
		StorageSubscriptionId: tileboxv1.NewUUID(subscriptionID),
		ObjectPath:            objectPath,
	}.Build()
	if !eventTime.IsZero() {
		request.SetEventTime(timestamppb.New(eventTime))
	}
	return c.service.NotifyObjectCreated(ctx, request)
}

func (c subscriptionClient) Create(ctx context.Context, slug string, config StorageSubscriptionConfig) (*StorageSubscription, error) {
	request := subscriptionRequest(slug, config)
	if request == nil {
		return nil, errors.New("missing storage subscription provider")
	}
	response, err := c.service.CreateStorageSubscription(ctx, request)
	if err != nil {
		return nil, err
	}
	return protoToStorageSubscription(response), nil
}

func (c subscriptionClient) Get(ctx context.Context, subscriptionID uuid.UUID) (*StorageSubscription, error) {
	response, err := c.service.GetStorageSubscription(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	return protoToStorageSubscription(response), nil
}

func (c subscriptionClient) List(ctx context.Context, slug string) ([]*StorageSubscription, error) {
	response, err := c.service.ListStorageSubscriptions(ctx, slug)
	if err != nil {
		return nil, err
	}
	subscriptions := make([]*StorageSubscription, len(response.GetSubscriptions()))
	for i, subscription := range response.GetSubscriptions() {
		subscriptions[i] = protoToStorageSubscription(subscription)
	}
	return subscriptions, nil
}

func (c subscriptionClient) Delete(ctx context.Context, subscriptionID uuid.UUID) error {
	return c.service.DeleteStorageSubscription(ctx, subscriptionID)
}

func (c subscriptionClient) ListEvents(ctx context.Context, slug string, options ...subscription.ListOption) iter.Seq2[*StorageSubscriptionEvent, error] {
	applied := subscription.NewListOptions(options...)
	return func(yield func(*StorageSubscriptionEvent, error) bool) {
		cursor := applied.Cursor
		remaining := applied.Limit
		for {
			page, err := c.ListEventsPage(ctx, slug, subscription.WithCursor(cursor), subscription.WithLimit(remaining))
			if err != nil {
				yield(nil, err)
				return
			}
			for _, event := range page.Events {
				if !yield(event, nil) {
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

func (c subscriptionClient) ListEventsPage(ctx context.Context, slug string, options ...subscription.ListOption) (*StorageSubscriptionEventPage, error) {
	applied := subscription.NewListOptions(options...)
	// The API accepts at most 100 events per page, even when the iterator's total limit is larger.
	limit := min(applied.Limit, 100)
	var page *tileboxv1.Pagination
	if limit > 0 || applied.Cursor != nil {
		page = &tileboxv1.Pagination{}
		if limit > 0 {
			page.SetLimit(limit)
		}
		if applied.Cursor != nil {
			page.SetStartingAfter(tileboxv1.NewUUID(applied.Cursor.StartingAfter()))
		}
	}
	response, err := c.service.ListStorageSubscriptionEvents(ctx, slug, page)
	if err != nil {
		return nil, err
	}
	events := make([]*StorageSubscriptionEvent, len(response.GetEvents()))
	for i, event := range response.GetEvents() {
		events[i] = protoToStorageSubscriptionEvent(event)
	}
	var next *query.Cursor
	if after := response.GetNextPage().GetStartingAfter(); after != nil {
		next = query.NewCursor(after.AsUUID())
	}
	return &StorageSubscriptionEventPage{Events: events, NextCursor: next}, nil
}
