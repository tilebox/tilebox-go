package datasets

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"

	"github.com/google/uuid"
	"github.com/paulmach/orb"
	"github.com/samber/lo"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	"github.com/tilebox/tilebox-go/query"
	"google.golang.org/protobuf/proto"
)

type DatapointClient interface {
	// GetInto fetches a single datapoint by ID and unmarshals it into datapoint.
	//
	// Parameters:
	//   - datasetID: UUID of the target dataset.
	//   - datapointID: UUID of the datapoint to fetch.
	//   - datapoint: Destination protobuf message matching the dataset schema.
	//
	// Options:
	//   - WithCollections / WithCollectionIDs: restricts lookup to the given collections; defaults to all collections in the dataset.
	//   - WithSkipData: omits custom payload fields and returns only required system fields.
	//
	// Other QueryOption values are not supported by GetInto and return an error.
	//
	// Example usage:
	//
	//	var datapoint v1.Sentinel1Sar
	//	err = client.Datapoints.GetInto(ctx, datasetID, datapointID, &datapoint)
	GetInto(ctx context.Context, datasetID uuid.UUID, datapointID uuid.UUID, datapoint proto.Message, options ...QueryOption) error

	// Query streams raw protobuf-encoded datapoints from a dataset across pages lazily.
	// Use As or CollectAs to unmarshal yielded byte slices into a typed proto.Message.
	//
	// Parameters:
	//   - datasetID: UUID of the target dataset.
	//
	// Options:
	//   - WithCollections / WithCollectionIDs: restricts the query to the given collections; defaults to all collections in the dataset.
	//   - WithTemporalExtent: filters by time or datapoint ID interval; defaults to collection availability.
	//   - WithSpatialExtent / WithSpatialExtentFilter: filters by geographic geometry.
	//   - WithFilters: filters by queryable dataset field expressions.
	//   - WithSkipData: omits custom payload fields and returns only required system fields.
	//   - WithCursor: resumes after a cursor returned by a previous page.
	//   - WithLimit: caps the total number of yielded datapoints; defaults to unlimited.
	//
	// Example usage:
	//
	//	for datapointBytes, err := range client.Datapoints.Query(ctx, datasetID, WithCollectionIDs(collectionID), WithTemporalExtent(timeInterval), WithSpatialExtent(geometry)) {
	//	  if err != nil {
	//	    // handle error
	//	  }
	//	  datapoint := &v1.Sentinel1Sar{}
	//	  err = proto.Unmarshal(datapointBytes, datapoint)
	//	  if err != nil {
	//	    // handle unmarshal error
	//	  }
	//	  // do something with the datapoint
	//	}
	//
	// Documentation: https://docs.tilebox.com/datasets/query/querying-data
	Query(ctx context.Context, datasetID uuid.UUID, options ...QueryOption) iter.Seq2[[]byte, error]

	// QueryPage returns a single page of raw protobuf-encoded datapoints from a dataset.
	//
	// Parameters:
	//   - datasetID: UUID of the target dataset.
	//
	// Options:
	//   - WithCollections / WithCollectionIDs: restricts the query to the given collections; defaults to all collections in the dataset.
	//   - WithTemporalExtent: filters by time or datapoint ID interval; defaults to collection availability.
	//   - WithSpatialExtent / WithSpatialExtentFilter: filters by geographic geometry.
	//   - WithFilters: filters by queryable dataset field expressions.
	//   - WithSkipData: omits custom payload fields and returns only required system fields.
	//   - WithCursor: resumes after a cursor returned by a previous page.
	//   - WithLimit: caps the number of datapoints in this page; defaults to the server default.
	QueryPage(ctx context.Context, datasetID uuid.UUID, options ...QueryOption) (*DatapointPage, error)

	// QueryInto fetches all matching datapoints across pages and unmarshals them into datapoints.
	// Accepts the same QueryOption values as Query.
	//
	// Parameters:
	//   - datasetID: UUID of the target dataset.
	//   - datapoints: Non-nil pointer to a slice of proto.Message pointers (for example, *[]*v1.Sentinel1Sar) populated with the results.
	//
	// Example usage:
	//
	//	var datapoints []*v1.Sentinel1Sar
	//	err := client.Datapoints.QueryInto(ctx, datasetID, &datapoints, WithTemporalExtent(timeInterval))
	QueryInto(ctx context.Context, datasetID uuid.UUID, datapoints any, options ...QueryOption) error

	// Ingest writes datapoints into a collection in chunks of up to 8,192 items.
	//
	// Parameters:
	//   - collectionID: UUID of the target collection.
	//   - datapoints: Non-nil pointer to a slice of proto.Message pointers (for example, *[]*v1.Sentinel1Sar).
	//   - allowExisting: When true, already-ingested datapoints are ignored and counted in IngestResponse.NumExisting for idempotent retries. When false, duplicates return an error.
	//
	// Returns: Counts of created and existing datapoints plus datapoint IDs in input order.
	Ingest(ctx context.Context, collectionID uuid.UUID, datapoints any, allowExisting bool) (*IngestResponse, error)

	// Delete removes datapoints from a collection using each message's id field, in chunks of up to 8,192 items.
	//
	// Parameters:
	//   - collectionID: UUID of the target collection.
	//   - datapoints: Non-nil pointer to a slice of proto.Message pointers carrying a UUID id field.
	//
	// Returns: The total number of deleted datapoints.
	Delete(ctx context.Context, collectionID uuid.UUID, datapoints any) (int64, error)

	// DeleteIDs removes datapoints with the given IDs from a collection in chunks of up to 8,192 items.
	//
	// Parameters:
	//   - collectionID: UUID of the target collection.
	//   - datapointIDs: UUIDs of the datapoints to delete.
	//
	// Returns: The total number of deleted datapoints.
	DeleteIDs(ctx context.Context, collectionID uuid.UUID, datapointIDs []uuid.UUID) (int64, error)
}

// DatapointPage is a single page of datapoints returned by a manual page query.
type DatapointPage struct {
	// Datapoints is the raw protobuf-encoded datapoint data in this page.
	Datapoints [][]byte
	// NextCursor can be used to request the next page. Nil means there are no more pages.
	NextCursor *Cursor
}

// Cursor identifies where to continue a paginated datapoint query.
type Cursor = query.Cursor

// NewCursor creates a cursor that starts after the datapoint with the given ID.
func NewCursor(startingAfter uuid.UUID) *Cursor {
	return query.NewCursor(startingAfter)
}

// ParseCursor parses a cursor string returned by Cursor.String.
func ParseCursor(value string) (*Cursor, error) {
	return query.ParseCursor(value)
}

var _ DatapointClient = &datapointClient{}

type datapointClient struct {
	dataIngestionService DataIngestionService
	dataAccessService    DataAccessService
}

// queryOptions contains the configuration for a Query request.
type queryOptions struct {
	temporalExtent query.TemporalExtent
	spatialExtent  query.SpatialExtent
	filters        []query.Expression
	skipData       bool
	collectionIDs  []uuid.UUID
	cursor         *Cursor
	limit          int64
}

// QueryOption configures a datapoint query or lookup. Individual operations document which options they support.
type QueryOption func(*queryOptions)

// WithTemporalExtent specifies the time or datapoint ID interval to query.
// If omitted, the backend queries the selected collections' available time range.
// A query.TimeInterval may also omit either bound by leaving it zero.
// Omitted time bounds require backend support for open-bounded time intervals.
// Datapoint ID intervals still require both bounds.
func WithTemporalExtent(temporalExtent query.TemporalExtent) QueryOption {
	return func(cfg *queryOptions) {
		cfg.temporalExtent = temporalExtent
	}
}

// WithSpatialExtent restricts results to datapoints matching geometry using the default spatial intersection mode and coordinate system.
// Without a spatial filter, queries match globally.
func WithSpatialExtent(geometry orb.Geometry) QueryOption {
	return WithSpatialExtentFilter(&query.SpatialFilter{Geometry: geometry})
}

// WithSpatialExtentFilter restricts results using a spatial extent with an explicit intersection mode and coordinate system.
func WithSpatialExtentFilter(spatialExtent query.SpatialExtent) QueryOption {
	return func(cfg *queryOptions) {
		cfg.spatialExtent = spatialExtent
	}
}

// WithFilters filters datapoints using expressions over fields marked queryable in the dataset schema.
// Multiple filters are combined with each other and with temporal and spatial filters using logical AND.
func WithFilters(filters ...query.Expression) QueryOption {
	return func(cfg *queryOptions) {
		cfg.filters = append(cfg.filters, filters...)
	}
}

// WithCollections restricts the query to the given collections. Multiple calls append; omitting collections queries every collection in the dataset.
func WithCollections(collections ...*Collection) QueryOption {
	return WithCollectionIDs(lo.Map(collections, func(c *Collection, _ int) uuid.UUID {
		return c.ID
	})...)
}

// WithCollectionIDs restricts the query to the given collection UUIDs. Multiple calls append; omitting collections queries every collection in the dataset.
func WithCollectionIDs(collectionIDs ...uuid.UUID) QueryOption {
	return func(cfg *queryOptions) {
		cfg.collectionIDs = append(cfg.collectionIDs, collectionIDs...)
	}
}

// WithSkipData omits custom payload fields from each datapoint, returning only required system fields (time, id, ingestion_time, and geometry for spatiotemporal datasets).
func WithSkipData() QueryOption {
	return func(cfg *queryOptions) {
		cfg.skipData = true
	}
}

// WithCursor starts the query after a cursor returned by a previous page.
func WithCursor(cursor *Cursor) QueryOption {
	return func(cfg *queryOptions) {
		cfg.cursor = cursor
	}
}

// WithLimit caps the number of datapoints returned.
// For auto-paginated queries (Query, QueryInto), the limit applies to the total yielded datapoints.
// For QueryPage, it caps the single page. Non-positive values are ignored.
func WithLimit(limit int64) QueryOption {
	return func(cfg *queryOptions) {
		if limit > 0 {
			cfg.limit = limit
		}
	}
}

func (d datapointClient) GetInto(ctx context.Context, datasetID uuid.UUID, datapointID uuid.UUID, datapoint proto.Message, options ...QueryOption) error {
	cfg := &queryOptions{
		skipData: false,
	}
	for _, option := range options {
		option(cfg)
	}
	if cfg.temporalExtent != nil || cfg.spatialExtent != nil || len(cfg.filters) > 0 || cfg.cursor != nil || cfg.limit != 0 {
		return errors.New("query option is not supported by GetInto")
	}

	rawDatapoint, err := d.dataAccessService.QueryByID(ctx, datasetID, cfg.collectionIDs, datapointID, cfg.skipData)
	if err != nil {
		return err
	}

	err = proto.Unmarshal(rawDatapoint.GetValue(), datapoint)
	if err != nil {
		return fmt.Errorf("failed to unmarshal datapoint: %w", err)
	}

	return nil
}

func (d datapointClient) Query(ctx context.Context, datasetID uuid.UUID, options ...QueryOption) iter.Seq2[[]byte, error] {
	cfg := &queryOptions{
		skipData: false,
	}
	for _, option := range options {
		option(cfg)
	}

	return func(yield func([]byte, error) bool) {
		cursor := cfg.cursor
		remaining := cfg.limit

		for {
			pageOpts := *cfg
			pageOpts.cursor = cursor
			if cfg.limit > 0 {
				if remaining == 0 {
					break
				}
				pageOpts.limit = remaining
			}

			datapointsPage, err := d.queryPage(ctx, datasetID, &pageOpts)
			if err != nil {
				yield(nil, err)
				return
			}

			for _, data := range datapointsPage.Datapoints {
				if cfg.limit > 0 && remaining == 0 {
					return
				}

				if !yield(data, nil) {
					return
				}
				if cfg.limit > 0 {
					remaining--
				}
			}

			cursor = datapointsPage.NextCursor
			if cursor == nil || (cfg.limit > 0 && remaining == 0) {
				break
			}
		}
	}
}

func (d datapointClient) QueryPage(ctx context.Context, datasetID uuid.UUID, options ...QueryOption) (*DatapointPage, error) {
	cfg := &queryOptions{
		skipData: false,
	}
	for _, option := range options {
		option(cfg)
	}
	return d.queryPage(ctx, datasetID, cfg)
}

func paginationFromOptions(limit int64, cursor *Cursor) *tileboxv1.Pagination {
	if limit <= 0 && cursor == nil {
		return nil
	}

	var startingAfter *tileboxv1.ID
	if cursor != nil {
		startingAfter = tileboxv1.NewUUID(cursor.StartingAfter())
	}

	if limit <= 0 {
		return tileboxv1.Pagination_builder{
			StartingAfter: startingAfter,
		}.Build()
	}

	return tileboxv1.Pagination_builder{
		Limit:         &limit,
		StartingAfter: startingAfter,
	}.Build()
}

func cursorFromPagination(page *tileboxv1.Pagination) *Cursor {
	if page == nil || page.GetStartingAfter() == nil {
		return nil
	}
	return NewCursor(page.GetStartingAfter().AsUUID())
}

func (d datapointClient) QueryInto(ctx context.Context, datasetID uuid.UUID, datapoints any, options ...QueryOption) error {
	err := validateDatapoints(datapoints)
	if err != nil {
		return err // already a nice validation error
	}

	slice := reflect.Indirect(reflect.ValueOf(datapoints))
	datapointType := slice.Type().Elem().Elem()

	rawDatapoints, err := Collect(d.Query(ctx, datasetID, options...))
	if err != nil {
		return err
	}

	slice.Set(reflect.MakeSlice(slice.Type(), len(rawDatapoints), len(rawDatapoints)))

	for i, rawDatapoint := range rawDatapoints {
		datapoint := reflect.New(datapointType)

		err = proto.Unmarshal(rawDatapoint, datapoint.Interface().(proto.Message))
		if err != nil {
			return fmt.Errorf("failed to unmarshal datapoint: %w", err)
		}

		slice.Index(i).Set(datapoint)
	}
	return nil
}

const (
	ingestChunkSize = 8192
	deleteChunkSize = 8192
)

// IngestResponse contains the response from the Ingest method.
type IngestResponse struct {
	// NumCreated is the number of datapoints that were created.
	NumCreated int64
	// NumExisting is the number of datapoints that were ignored because they already existed.
	NumExisting int64
	// DatapointIDs is the list of all the datapoints IDs in the same order as the datapoints in the request.
	DatapointIDs []uuid.UUID
}

func (d datapointClient) Ingest(ctx context.Context, collectionID uuid.UUID, datapoints any, allowExisting bool) (*IngestResponse, error) {
	err := validateDatapoints(datapoints)
	if err != nil {
		return nil, fmt.Errorf("failed to validate datapoints: %w", err)
	}

	slice := reflect.Indirect(reflect.ValueOf(datapoints))

	marshaledDatapoints := make([][]byte, slice.Len())
	for i := range slice.Len() {
		datapoint := slice.Index(i).Interface().(proto.Message)
		marshal, err := proto.Marshal(datapoint)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal datapoint: %w", err)
		}

		marshaledDatapoints[i] = marshal
	}

	numCreated := int64(0)
	numExisting := int64(0)
	datapointIDs := make([]uuid.UUID, 0, len(marshaledDatapoints))

	for i := 0; i < len(marshaledDatapoints); i += ingestChunkSize {
		chunk := marshaledDatapoints[i:min(i+ingestChunkSize, len(marshaledDatapoints))]
		response, err := d.dataIngestionService.Ingest(ctx, collectionID, chunk, allowExisting)
		if err != nil {
			return nil, err
		}
		numCreated += response.GetNumCreated()
		numExisting += response.GetNumExisting()
		for _, id := range response.GetDatapointIds() {
			datapointIDs = append(datapointIDs, id.AsUUID())
		}
	}

	return &IngestResponse{
		NumCreated:   numCreated,
		NumExisting:  numExisting,
		DatapointIDs: datapointIDs,
	}, nil
}

func validateDatapoints(datapoints any) error {
	rv := reflect.ValueOf(datapoints)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("datapoints must be a pointer, got %v", reflect.TypeOf(datapoints))
	}
	slice := reflect.Indirect(rv)
	if slice.Kind() != reflect.Slice {
		return fmt.Errorf("datapoints must be a pointer to a slice, got %v", reflect.TypeOf(datapoints))
	}
	if slice.Type().Elem().Kind() != reflect.Pointer {
		return fmt.Errorf("datapoints must be a pointer to a slice of proto.Message, got %v", reflect.TypeOf(datapoints))
	}
	messageType := reflect.TypeFor[proto.Message]()
	if !slice.Type().Elem().Implements(messageType) {
		return fmt.Errorf("datapoints must be a pointer to a slice of proto.Message, got %v", reflect.TypeOf(datapoints))
	}
	return nil
}

func (d datapointClient) Delete(ctx context.Context, collectionID uuid.UUID, datapoints any) (int64, error) {
	err := validateDatapoints(datapoints)
	if err != nil {
		return 0, fmt.Errorf("failed to validate datapoints: %w", err)
	}

	slice := reflect.Indirect(reflect.ValueOf(datapoints))

	datapointIDs := make([]uuid.UUID, slice.Len())
	for i := range slice.Len() {
		datapoint := slice.Index(i).Interface().(proto.Message)
		idFieldDescriptor := datapoint.ProtoReflect().Descriptor().Fields().ByName("id")
		if idFieldDescriptor == nil {
			return 0, errors.New("failed to find id field in datapoint")
		}

		idField := datapoint.ProtoReflect().Get(idFieldDescriptor).Message().Interface().(*datasetsv1.UUID)
		id, err := uuid.FromBytes(idField.GetUuid())
		if err != nil {
			return 0, fmt.Errorf("failed to parse datapoint id: %w", err)
		}
		datapointIDs[i] = id
	}

	return d.DeleteIDs(ctx, collectionID, datapointIDs)
}

func (d datapointClient) DeleteIDs(ctx context.Context, collectionID uuid.UUID, datapointIDs []uuid.UUID) (int64, error) {
	numDeleted := int64(0)

	for i := 0; i < len(datapointIDs); i += deleteChunkSize {
		chunk := datapointIDs[i:min(i+deleteChunkSize, len(datapointIDs))]
		response, err := d.dataIngestionService.Delete(ctx, collectionID, chunk)
		if err != nil {
			return 0, err
		}
		numDeleted += response.GetNumDeleted()
	}

	return numDeleted, nil
}

func (d datapointClient) queryPage(ctx context.Context, datasetID uuid.UUID, cfg *queryOptions) (*DatapointPage, error) {
	var timeInterval *tileboxv1.TimeInterval
	var datapointInterval *tileboxv1.IDInterval
	if cfg.temporalExtent != nil {
		timeInterval = cfg.temporalExtent.ToProtoTimeInterval()
		datapointInterval = cfg.temporalExtent.ToProtoIDInterval()
		if timeInterval == nil && datapointInterval == nil {
			return nil, errors.New("invalid temporal extent")
		}
	}

	filters := datasetsv1.QueryFilters_builder{
		TimeInterval:      timeInterval,
		DatapointInterval: datapointInterval,
	}.Build()

	if cfg.spatialExtent != nil {
		spatialExtent, err := cfg.spatialExtent.ToProtoSpatialFilter()
		if err != nil {
			return nil, err
		}
		filters.SetSpatialExtent(spatialExtent)
	}

	if len(cfg.filters) > 0 {
		expressions := make([]*datasetsv1.FilterExpression, len(cfg.filters))
		for i, expression := range cfg.filters {
			converted, err := query.ToProtoExpression(expression)
			if err != nil {
				return nil, fmt.Errorf("invalid query expression %d: %w", i, err)
			}
			expressions[i] = converted
		}
		filters.SetExpressions(expressions)
	}

	datapointsMessage, err := d.dataAccessService.Query(ctx, datasetID, cfg.collectionIDs, filters, paginationFromOptions(cfg.limit, cfg.cursor), cfg.skipData)
	if err != nil {
		return nil, err
	}

	return &DatapointPage{
		Datapoints: datapointsMessage.GetData().GetValue(),
		NextCursor: cursorFromPagination(datapointsMessage.GetNextPage()),
	}, nil
}

// CollectAs unmarshals every raw protobuf datapoint in seq into a slice of T.
// T must be a pointer to a generated protobuf message struct.
//
// Returns: All unmarshaled datapoints, or nil and the first upstream or unmarshal error.
func CollectAs[T proto.Message](seq iter.Seq2[[]byte, error]) ([]T, error) {
	return Collect(As[T](seq))
}

// Collect drains a sequence into a slice.
//
// Returns: All yielded elements, or nil and the first non-nil error encountered during iteration.
func Collect[K any](seq iter.Seq2[K, error]) ([]K, error) {
	s := make([]K, 0)

	for k, err := range seq {
		if err != nil {
			return nil, err
		}
		s = append(s, k)
	}
	return s, nil
}

// As lazily unmarshals a sequence of raw protobuf datapoints into typed proto.Message values of type T.
// T must be a pointer to a generated protobuf message struct. Iteration stops on the first upstream or unmarshal error.
func As[T proto.Message](seq iter.Seq2[[]byte, error]) iter.Seq2[T, error] {
	var t T
	descriptor := reflect.New(reflect.TypeOf(t).Elem()).Interface().(T).ProtoReflect()

	return func(yield func(T, error) bool) {
		for rawDatapoint, err := range seq {
			if err != nil {
				yield(t, err)
				return
			}

			datapoint := descriptor.New().Interface().(T)
			err = proto.Unmarshal(rawDatapoint, datapoint)
			if err != nil {
				yield(t, fmt.Errorf("failed to unmarshal datapoint: %w", err))
				return
			}

			if !yield(datapoint, nil) {
				return
			}
		}
	}
}
