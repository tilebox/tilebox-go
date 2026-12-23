package datasets

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	"github.com/tilebox/tilebox-go/query"
)

// Collection represents a Tilebox Dataset collection.
//
// Documentation: https://docs.tilebox.com/datasets/concepts/collections
type Collection struct {
	// ID is the unique identifier of the collection.
	ID uuid.UUID
	// Name is the name of the collection.
	Name string
	// Availability is the time interval for which data is available.
	Availability *query.TimeInterval
	// Count is the number of datapoints in the collection.
	Count uint64
}

func (c Collection) String() string {
	availability := "<availability unknown>"
	if c.Availability != nil {
		availability = c.Availability.String()
	}

	count := ""
	if c.Count > 0 {
		count = fmt.Sprintf(" (%d data points)", c.Count)
	}

	return fmt.Sprintf("Collection %s: %s%s", c.Name, availability, count)
}

// CreateCollection creates a collection in the target dataset.
//
// Parameters:
//   - datasetID: UUID of the target dataset.
//   - name: Unique collection name within the dataset.
func (c *Client) CreateCollection(ctx context.Context, datasetID uuid.UUID, name string) (*Collection, error) {
	response, err := c.collectionService.CreateCollection(ctx, datasetID, name)
	if err != nil {
		return nil, err
	}

	return protoToCollection(response), nil
}

// GetCollection returns the named collection in the target dataset.
//
// Parameters:
//   - datasetID: UUID of the target dataset.
//   - name: Collection name within the dataset.
func (c *Client) GetCollection(ctx context.Context, datasetID uuid.UUID, name string) (*Collection, error) {
	response, err := c.collectionService.GetCollectionByName(ctx, datasetID, name)
	if err != nil {
		return nil, err
	}

	return protoToCollection(response), nil
}

// GetOrCreateCollection returns the named collection in the target dataset, creating it when not found.
//
// Parameters:
//   - datasetID: UUID of the target dataset.
//   - name: Collection name within the dataset.
func (c *Client) GetOrCreateCollection(ctx context.Context, datasetID uuid.UUID, name string) (*Collection, error) {
	collection, err := c.GetCollection(ctx, datasetID, name)
	if err != nil {
		var connectErr *connect.Error
		if errors.As(err, &connectErr) && connectErr.Code() == connect.CodeNotFound {
			return c.CreateCollection(ctx, datasetID, name)
		}
	}

	return collection, err
}

// DeleteCollection removes a collection and its datapoints from the target dataset.
//
// Parameters:
//   - datasetID: UUID of the target dataset.
//   - collectionID: UUID of the collection to delete.
func (c *Client) DeleteCollection(ctx context.Context, datasetID uuid.UUID, collectionID uuid.UUID) error {
	return c.collectionService.DeleteCollection(ctx, datasetID, collectionID)
}

// ListCollections returns every collection in the target dataset.
//
// Parameters:
//   - datasetID: UUID of the target dataset.
func (c *Client) ListCollections(ctx context.Context, datasetID uuid.UUID) ([]*Collection, error) {
	response, err := c.collectionService.ListCollections(ctx, datasetID)
	if err != nil {
		return nil, err
	}

	collections := make([]*Collection, len(response.GetData()))
	for i, collectionMessage := range response.GetData() {
		collections[i] = protoToCollection(collectionMessage)
	}

	return collections, nil
}

func protoToCollection(c *datasetsv1.CollectionInfo) *Collection {
	return &Collection{
		ID:           c.GetCollection().GetId().AsUUID(),
		Name:         c.GetCollection().GetName(),
		Availability: query.ProtoToTimeInterval(c.GetAvailability()),
		Count:        c.GetCount(),
	}
}
