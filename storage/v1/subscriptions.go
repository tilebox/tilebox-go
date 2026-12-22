package storage

import (
	"time"

	"github.com/google/uuid"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"github.com/tilebox/tilebox-go/query"
)

// StorageSubscriptionType identifies the notification delivery provider.
type StorageSubscriptionType string

const (
	StorageSubscriptionTypeUnspecified    StorageSubscriptionType = "unspecified"
	StorageSubscriptionTypeAWSSNS         StorageSubscriptionType = "aws_sns"
	StorageSubscriptionTypeGooglePubSub   StorageSubscriptionType = "google_pubsub"
	StorageSubscriptionTypeAzureEventGrid StorageSubscriptionType = "azure_event_grid"
	StorageSubscriptionTypeTileboxCLI     StorageSubscriptionType = "tilebox_cli"
	StorageSubscriptionTypeTileboxHosted  StorageSubscriptionType = "tilebox_hosted"
)

// StorageSubscriptionConfig selects one notification provider for Create.
// Use *AWSSNSStorageSubscription, *GooglePubSubSubscriptionConfig,
// *AzureEventGridSubscriptionConfig, or *TileboxCLISubscriptionConfig.
type StorageSubscriptionConfig interface{ subscriptionConfig() }

// GooglePubSubSubscriptionConfig identifies the push subscription and its service account.
type GooglePubSubSubscriptionConfig struct {
	Subscription        string
	ServiceAccountEmail string
}

// AzureEventGridSubscriptionConfig requests server-generated Event Grid delivery credentials.
type AzureEventGridSubscriptionConfig struct{}

// TileboxCLISubscriptionConfig selects notifications from the Tilebox CLI.
type TileboxCLISubscriptionConfig struct{}

func (*AWSSNSStorageSubscription) subscriptionConfig()        {}
func (*GooglePubSubSubscriptionConfig) subscriptionConfig()   {}
func (*AzureEventGridSubscriptionConfig) subscriptionConfig() {}
func (*TileboxCLISubscriptionConfig) subscriptionConfig()     {}

// StorageSubscription receives object notifications for a storage location.
// To change delivery configuration, create a replacement and delete the old subscription.
type StorageSubscription struct {
	ID                  uuid.UUID
	StorageLocationSlug string
	Type                StorageSubscriptionType
	// Endpoint is the notification delivery URL: HTTPS for the hosted API,
	// HTTP for standalone on-orbit, or a relative path for a Unix-socket listener.
	Endpoint       string
	CreatedAt      time.Time
	AWSSNS         *AWSSNSStorageSubscription
	GooglePubSub   *GooglePubSubStorageSubscription
	AzureEventGrid *AzureEventGridStorageSubscription
}

// AWSSNSStorageSubscription identifies the SNS topic and its payload format.
type AWSSNSStorageSubscription struct {
	TopicARN string
	// MessageFormat is s3 (the default), earthsearch_stac, or usgs_landsat_c2.
	MessageFormat string
}

// GooglePubSubStorageSubscription identifies an authenticated, wrapped JSON push subscription.
type GooglePubSubStorageSubscription struct {
	// Subscription is the full projects/{project}/subscriptions/{subscription} resource name.
	Subscription string
	// ServiceAccountEmail is the expected authenticated identity; no service account key is accepted.
	ServiceAccountEmail string
	// Audience is returned by the server and must be configured as the push OIDC audience.
	Audience string
}

// AzureEventGridStorageSubscription contains server-generated delivery setup values.
// Use Event Grid schema with Microsoft.Storage.BlobCreated and the container subject prefix.
type AzureEventGridStorageSubscription struct {
	WebhookSecretHeader string
	// WebhookSecret is returned only on creation. Configure it as a secret delivery header.
	WebhookSecret string
}

// StorageEventType identifies an object event.
type StorageEventType string

const (
	StorageEventTypeUnspecified StorageEventType = "unspecified"
	StorageEventTypeCreated     StorageEventType = "created"
)

// StorageSubscriptionEvent is a received object notification and the jobs it triggered.
type StorageSubscriptionEvent struct {
	ID                    uuid.UUID
	StorageSubscriptionID uuid.UUID
	ObjectKey             string
	Type                  StorageEventType
	// EventTime is the provider event time, or nil when unavailable.
	EventTime     *time.Time
	ReceivedAt    time.Time
	TriggeredJobs []*TriggeredJob
}

// TriggeredJob identifies a job submitted by an automation for a matching object path.
type TriggeredJob struct {
	JobID        uuid.UUID
	AutomationID uuid.UUID
	GlobPattern  string
}

// StorageSubscriptionEventPage is one page of events in descending receipt order.
type StorageSubscriptionEventPage struct {
	Events     []*StorageSubscriptionEvent
	NextCursor *query.Cursor
}

func subscriptionRequest(slug string, config StorageSubscriptionConfig) *workflowsv1.CreateStorageSubscriptionRequest {
	request := workflowsv1.CreateStorageSubscriptionRequest_builder{StorageLocationSlug: slug}
	switch c := config.(type) {
	case *AWSSNSStorageSubscription:
		if c == nil {
			return nil
		}
		request.Type = workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_AWS_SNS
		request.AwsSns = workflowsv1.AWSSNSStorageSubscription_builder{
			TopicArn: c.TopicARN, MessageFormat: c.MessageFormat,
		}.Build()
	case *GooglePubSubSubscriptionConfig:
		if c == nil {
			return nil
		}
		request.Type = workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_GOOGLE_PUBSUB
		request.GooglePubsub = workflowsv1.GooglePubSubStorageSubscription_builder{
			Subscription: c.Subscription, ServiceAccountEmail: c.ServiceAccountEmail,
		}.Build()
	case *AzureEventGridSubscriptionConfig:
		if c == nil {
			return nil
		}
		request.Type = workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_AZURE_EVENT_GRID
		request.AzureEventGrid = &workflowsv1.AzureEventGridStorageSubscription{}
	case *TileboxCLISubscriptionConfig:
		if c == nil {
			return nil
		}
		request.Type = workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_TILEBOX_CLI
	default:
		return nil
	}
	return request.Build()
}

func protoToStorageSubscription(subscription *workflowsv1.StorageSubscription) *StorageSubscription {
	if subscription == nil {
		return nil
	}
	result := &StorageSubscription{
		ID: subscription.GetId().AsUUID(), StorageLocationSlug: subscription.GetStorageLocationSlug(),
		Type: protoToStorageSubscriptionType(subscription.GetType()), Endpoint: subscription.GetEndpoint(),
	}
	if createdAt := subscription.GetCreatedAt(); createdAt != nil {
		result.CreatedAt = createdAt.AsTime()
	}
	if sns := subscription.GetAwsSns(); sns != nil {
		result.AWSSNS = &AWSSNSStorageSubscription{TopicARN: sns.GetTopicArn(), MessageFormat: sns.GetMessageFormat()}
	}
	if pubsub := subscription.GetGooglePubsub(); pubsub != nil {
		result.GooglePubSub = &GooglePubSubStorageSubscription{
			Subscription: pubsub.GetSubscription(), ServiceAccountEmail: pubsub.GetServiceAccountEmail(), Audience: pubsub.GetAudience(),
		}
	}
	if eventGrid := subscription.GetAzureEventGrid(); eventGrid != nil {
		result.AzureEventGrid = &AzureEventGridStorageSubscription{
			WebhookSecretHeader: eventGrid.GetWebhookSecretHeader(), WebhookSecret: eventGrid.GetWebhookSecret(),
		}
	}
	return result
}

func protoToStorageSubscriptionEvent(event *workflowsv1.StorageSubscriptionEvent) *StorageSubscriptionEvent {
	if event == nil {
		return nil
	}
	result := &StorageSubscriptionEvent{
		ID: event.GetId().AsUUID(), StorageSubscriptionID: event.GetStorageSubscriptionId().AsUUID(),
		ObjectKey: event.GetObjectKey(), Type: protoToStorageEventType(event.GetType()),
		TriggeredJobs: make([]*TriggeredJob, len(event.GetTriggeredJobs())),
	}
	if eventTime := event.GetEventTime(); eventTime != nil {
		timestamp := eventTime.AsTime()
		result.EventTime = &timestamp
	}
	if receivedAt := event.GetReceivedAt(); receivedAt != nil {
		result.ReceivedAt = receivedAt.AsTime()
	}
	for i, job := range event.GetTriggeredJobs() {
		result.TriggeredJobs[i] = &TriggeredJob{
			JobID: job.GetJobId().AsUUID(), AutomationID: job.GetAutomationId().AsUUID(), GlobPattern: job.GetGlobPattern(),
		}
	}
	return result
}

func protoToStorageSubscriptionType(subscriptionType workflowsv1.StorageSubscriptionType) StorageSubscriptionType {
	switch subscriptionType {
	case workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_UNSPECIFIED:
		return StorageSubscriptionTypeUnspecified
	case workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_AWS_SNS:
		return StorageSubscriptionTypeAWSSNS
	case workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_GOOGLE_PUBSUB:
		return StorageSubscriptionTypeGooglePubSub
	case workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_AZURE_EVENT_GRID:
		return StorageSubscriptionTypeAzureEventGrid
	case workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_TILEBOX_CLI:
		return StorageSubscriptionTypeTileboxCLI
	case workflowsv1.StorageSubscriptionType_STORAGE_SUBSCRIPTION_TYPE_TILEBOX_HOSTED:
		return StorageSubscriptionTypeTileboxHosted
	default:
		return StorageSubscriptionTypeUnspecified
	}
}

func protoToStorageEventType(eventType workflowsv1.StorageEventType) StorageEventType {
	switch eventType {
	case workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_UNSPECIFIED:
		return StorageEventTypeUnspecified
	case workflowsv1.StorageEventType_STORAGE_EVENT_TYPE_CREATED:
		return StorageEventTypeCreated
	default:
		return StorageEventTypeUnspecified
	}
}
