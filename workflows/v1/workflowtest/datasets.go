package workflowtest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	datasets "github.com/tilebox/tilebox-go/datasets/v1"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	"github.com/tilebox/tilebox-go/protogen/datasets/v1/datasetsv1connect"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var (
	testDatasetNamespace    = uuid.MustParse("3f6f0f86-45a2-4d39-9311-57bb4b4a07cf")
	testCollectionNamespace = uuid.MustParse("8b17b7aa-15b2-4e78-9d2c-8443d6738e9c")
)

func syntheticDatasetID(slug string) uuid.UUID {
	return uuid.NewSHA1(testDatasetNamespace, []byte(slug))
}

func syntheticCollectionID(datasetSlug, collectionName string) uuid.UUID {
	return uuid.NewSHA1(testCollectionNamespace, []byte(datasetSlug+"\x00"+collectionName))
}

// QueryFunc generates dynamic protobuf datapoint results for a seeded collection on Query calls.
type QueryFunc func(ctx context.Context, req *datasetsv1.QueryRequest) ([]proto.Message, error)

// CollectionOption configures fixtures seeded into a collection via Datasets.Add.
type CollectionOption func(*collectionSeed)

type collectionSeed struct {
	datapoints    []proto.Message
	datapointsSet bool
	byID          map[uuid.UUID]proto.Message
	queryFunc     QueryFunc
	err           error
}

// WithDatapoints seeds static protobuf datapoints returned by Query, QueryPage, and QueryInto.
// Datapoints carrying a scalar UUID "id" field are indexed automatically for GetDatapointInto.
// Calling WithDatapoints on an existing collection replaces its static datapoints and clears any prior QueryFunc.
func WithDatapoints(datapoints ...proto.Message) CollectionOption {
	return func(s *collectionSeed) {
		if s.err != nil {
			return
		}
		s.datapointsSet = true
		for i, dp := range datapoints {
			if dp == nil || !dp.ProtoReflect().IsValid() {
				s.err = fmt.Errorf("datapoint at index %d must not be nil", i)
				return
			}
			s.datapoints = append(s.datapoints, dp)
		}
	}
}

// WithDatapoint seeds an explicit datapoint lookup entry for GetDatapointInto.
func WithDatapoint(id uuid.UUID, datapoint proto.Message) CollectionOption {
	return func(s *collectionSeed) {
		if s.err != nil {
			return
		}
		if id == uuid.Nil {
			s.err = errors.New("datapoint ID must not be Nil")
			return
		}
		if datapoint == nil || !datapoint.ProtoReflect().IsValid() {
			s.err = fmt.Errorf("datapoint for ID %s must not be nil", id)
			return
		}
		if s.byID == nil {
			s.byID = make(map[uuid.UUID]proto.Message)
		}
		s.byID[id] = datapoint
	}
}

// WithQueryFunc sets a dynamic callback invoked whenever the collection is queried.
// When set, WithQueryFunc takes precedence over static datapoints from WithDatapoints for Query calls.
func WithQueryFunc(fn QueryFunc) CollectionOption {
	return func(s *collectionSeed) {
		if s.err != nil {
			return
		}
		if fn == nil {
			s.err = errors.New("query func must not be nil")
			return
		}
		s.queryFunc = fn
	}
}

// DatasetQuery records a Query, QueryPage, or QueryInto RPC call against a Datasets fake.
type DatasetQuery struct {
	// DatasetSlug is the slug of the queried dataset.
	DatasetSlug string
	// DatasetID is the UUID of the queried dataset.
	DatasetID uuid.UUID
	// CollectionIDs lists the resolved collection UUIDs scanned by the query.
	CollectionIDs []uuid.UUID
	// CollectionNames lists the resolved collection names scanned by the query.
	CollectionNames []string
	// Request is a defensive clone of the incoming protobuf QueryRequest.
	Request *datasetsv1.QueryRequest
}

// DatasetFind records a GetDatapointInto RPC call against a Datasets fake.
type DatasetFind struct {
	// DatasetSlug is the slug of the target dataset.
	DatasetSlug string
	// DatasetID is the UUID of the target dataset.
	DatasetID uuid.UUID
	// CollectionIDs lists the collection UUIDs passed in the lookup request, if any.
	CollectionIDs []uuid.UUID
	// DatapointID is the requested datapoint UUID.
	DatapointID uuid.UUID
	// SkipData reports whether the lookup requested system fields only.
	SkipData bool
}

// DatasetIngest records an Ingest RPC call against a Datasets fake.
type DatasetIngest struct {
	// DatasetSlug is the slug of the target dataset.
	DatasetSlug string
	// CollectionName is the name of the target collection.
	CollectionName string
	// CollectionID is the UUID of the target collection.
	CollectionID uuid.UUID
	// RawDatapoints holds the marshaled protobuf payload for each ingested datapoint.
	RawDatapoints [][]byte
	// AllowExisting reports whether duplicate datapoints were allowed.
	AllowExisting bool
}

// DatasetDelete records a DeleteDatapoints or DeleteDatapointIDs RPC call against a Datasets fake.
type DatasetDelete struct {
	// DatasetSlug is the slug of the target dataset.
	DatasetSlug string
	// CollectionName is the name of the target collection.
	CollectionName string
	// CollectionID is the UUID of the target collection.
	CollectionID uuid.UUID
	// DatapointIDs lists the datapoint UUIDs passed to the delete call.
	DatapointIDs []uuid.UUID
}

// IngestedAs unmarshals every raw protobuf datapoint recorded in ingest into typed messages of type PT.
func IngestedAs[T any, PT interface {
	*T
	proto.Message
}](ingest DatasetIngest) ([]PT, error) {
	out := make([]PT, len(ingest.RawDatapoints))
	for i, raw := range ingest.RawDatapoints {
		msg := PT(new(T))
		if err := proto.Unmarshal(raw, msg); err != nil {
			return nil, fmt.Errorf("unmarshal ingested datapoint %d: %w", i, err)
		}
		out[i] = msg
	}
	return out, nil
}

type storedDatapoint struct {
	id  uuid.UUID
	raw []byte
}

type fakeDataset struct {
	proto       *datasetsv1.Dataset
	collections map[string]*fakeCollection
}

type fakeCollection struct {
	id           uuid.UUID
	datasetID    uuid.UUID
	datasetSlug  string
	name         string
	datapoints   []storedDatapoint
	explicitByID map[uuid.UUID][]byte
	queryFunc    QueryFunc
}

func (c *fakeCollection) lookupByID(id uuid.UUID) ([]byte, bool) {
	if id == uuid.Nil {
		return nil, false
	}
	if raw, ok := c.explicitByID[id]; ok {
		return raw, true
	}
	for _, dp := range c.datapoints {
		if dp.id == id {
			return dp.raw, true
		}
	}
	return nil, false
}

func (c *fakeCollection) count() uint64 {
	seen := make(map[uuid.UUID]struct{}, len(c.explicitByID))
	for id := range c.explicitByID {
		seen[id] = struct{}{}
	}
	total := len(c.explicitByID)
	for _, dp := range c.datapoints {
		if dp.id != uuid.Nil {
			if _, exists := seen[dp.id]; exists {
				continue
			}
			seen[dp.id] = struct{}{}
		}
		total++
	}
	return uint64(total)
}

// Datasets is an in-memory fake backing a real *datasets.Client for tests.
// Seed collections with Add, run tasks against Client(), and inspect recorded calls via
// Queries, Finds, Ingested, and Deleted. Safe for concurrent use.
type Datasets struct {
	mu              sync.Mutex
	datasetsBySlug  map[string]*fakeDataset
	datasetsByID    map[uuid.UUID]*fakeDataset
	collectionsByID map[uuid.UUID]*fakeCollection
	queries         []DatasetQuery
	finds           []DatasetFind
	ingested        []DatasetIngest
	deleted         []DatasetDelete

	client *datasets.Client
}

// NewDatasets creates an empty in-memory Datasets fake and its wired *datasets.Client.
func NewDatasets() *Datasets {
	d := &Datasets{
		datasetsBySlug:  make(map[string]*fakeDataset),
		datasetsByID:    make(map[uuid.UUID]*fakeDataset),
		collectionsByID: make(map[uuid.UUID]*fakeCollection),
	}

	server := connect.NewServer()
	handler := &datasetsServiceHandler{store: d}
	datasetsv1connect.RegisterDatasetServiceHandler(server, handler)
	datasetsv1connect.RegisterCollectionServiceHandler(server, handler)
	datasetsv1connect.RegisterDataAccessServiceHandler(server, handler)
	datasetsv1connect.RegisterDataIngestionServiceHandler(server, handler)

	rpcClient := connect.NewClient(connectinprocess.New(server))
	d.client = datasets.NewClient(rpcClient, datasets.WithDisableTracing())
	return d
}

// Client returns the *datasets.Client backed by this Datasets fake.
func (d *Datasets) Client() *datasets.Client {
	return d.client
}

// Add creates or updates a dataset and collection fixture.
//
// Parameters:
//   - datasetSlug: Dataset slug looked up by workflows.Datasets(ctx).Get.
//   - collectionName: Collection name within the dataset (must not contain commas).
//
// Options:
//   - WithDatapoints: seeds static protobuf datapoints returned by Query and indexed by ID for GetDatapointInto.
//   - WithDatapoint: seeds an explicit datapoint lookup entry for GetDatapointInto.
//   - WithQueryFunc: sets a dynamic callback for Query calls on this collection.
//
// Returns: An error if the slug, collection name, or any seeded protobuf message is invalid.
func (d *Datasets) Add(datasetSlug, collectionName string, options ...CollectionOption) error {
	if strings.TrimSpace(datasetSlug) == "" {
		return errors.New("dataset slug must not be empty")
	}
	if strings.TrimSpace(collectionName) == "" {
		return errors.New("collection name must not be empty")
	}
	if strings.Contains(collectionName, ",") {
		return fmt.Errorf("collection name %q must not contain commas", collectionName)
	}

	var seed collectionSeed
	for _, opt := range options {
		if opt != nil {
			opt(&seed)
		}
	}
	if seed.err != nil {
		return seed.err
	}

	marshaledPoints := make([]storedDatapoint, 0, len(seed.datapoints))
	for i, dp := range seed.datapoints {
		raw, err := proto.Marshal(dp)
		if err != nil {
			return fmt.Errorf("marshal seeded datapoint %d: %w", i, err)
		}
		id, _ := extractDatapointID(dp)
		marshaledPoints = append(marshaledPoints, storedDatapoint{id: id, raw: raw})
	}
	explicitByID := make(map[uuid.UUID][]byte, len(seed.byID))
	for id, dp := range seed.byID {
		raw, err := proto.Marshal(dp)
		if err != nil {
			return fmt.Errorf("marshal seeded datapoint %s: %w", id, err)
		}
		explicitByID[id] = raw
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	ds := d.ensureDatasetLocked(datasetSlug, datasetSlug, nil)
	col, exists := ds.collections[collectionName]
	if !exists {
		col = &fakeCollection{
			id:           syntheticCollectionID(datasetSlug, collectionName),
			datasetID:    ds.proto.GetId().AsUUID(),
			datasetSlug:  datasetSlug,
			name:         collectionName,
			explicitByID: make(map[uuid.UUID][]byte),
		}
		ds.collections[collectionName] = col
		d.collectionsByID[col.id] = col
	}

	if seed.datapointsSet {
		col.datapoints = marshaledPoints
		if seed.queryFunc == nil {
			col.queryFunc = nil
		}
	}
	maps.Copy(col.explicitByID, explicitByID)
	if seed.queryFunc != nil {
		col.queryFunc = seed.queryFunc
	}
	return nil
}

// Queries returns a snapshot of all recorded Query, QueryPage, and QueryInto calls in invocation order.
func (d *Datasets) Queries() []DatasetQuery {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DatasetQuery, len(d.queries))
	for i, q := range d.queries {
		out[i] = DatasetQuery{
			DatasetSlug:     q.DatasetSlug,
			DatasetID:       q.DatasetID,
			CollectionIDs:   slices.Clone(q.CollectionIDs),
			CollectionNames: slices.Clone(q.CollectionNames),
			Request:         proto.CloneOf(q.Request),
		}
	}
	return out
}

// Finds returns a snapshot of all recorded GetDatapointInto calls in invocation order.
func (d *Datasets) Finds() []DatasetFind {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DatasetFind, len(d.finds))
	for i, f := range d.finds {
		out[i] = DatasetFind{
			DatasetSlug:   f.DatasetSlug,
			DatasetID:     f.DatasetID,
			CollectionIDs: slices.Clone(f.CollectionIDs),
			DatapointID:   f.DatapointID,
			SkipData:      f.SkipData,
		}
	}
	return out
}

// Ingested returns a snapshot of all recorded Ingest calls in invocation order.
func (d *Datasets) Ingested() []DatasetIngest {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DatasetIngest, len(d.ingested))
	for i, ing := range d.ingested {
		rawCopy := make([][]byte, len(ing.RawDatapoints))
		for j, b := range ing.RawDatapoints {
			rawCopy[j] = slices.Clone(b)
		}
		out[i] = DatasetIngest{
			DatasetSlug:    ing.DatasetSlug,
			CollectionName: ing.CollectionName,
			CollectionID:   ing.CollectionID,
			RawDatapoints:  rawCopy,
			AllowExisting:  ing.AllowExisting,
		}
	}
	return out
}

// Deleted returns a snapshot of all recorded DeleteDatapoints and DeleteDatapointIDs calls in invocation order.
func (d *Datasets) Deleted() []DatasetDelete {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DatasetDelete, len(d.deleted))
	for i, del := range d.deleted {
		out[i] = DatasetDelete{
			DatasetSlug:    del.DatasetSlug,
			CollectionName: del.CollectionName,
			CollectionID:   del.CollectionID,
			DatapointIDs:   slices.Clone(del.DatapointIDs),
		}
	}
	return out
}

func (d *Datasets) ensureDatasetLocked(slug, name string, dsType *datasetsv1.AnnotatedType) *fakeDataset {
	if existing, ok := d.datasetsBySlug[slug]; ok {
		return existing
	}
	id := syntheticDatasetID(slug)
	dsProto := datasetsv1.Dataset_builder{
		Id:   tileboxv1.NewUUID(id),
		Slug: slug,
		Name: name,
		Type: dsType,
	}.Build()
	ds := &fakeDataset{
		proto:       dsProto,
		collections: make(map[string]*fakeCollection),
	}
	d.datasetsBySlug[slug] = ds
	d.datasetsByID[id] = ds
	return ds
}

func extractDatapointID(msg proto.Message) (uuid.UUID, bool) {
	if msg == nil {
		return uuid.Nil, false
	}
	ref := msg.ProtoReflect()
	fd := ref.Descriptor().Fields().ByName("id")
	if fd == nil || fd.IsList() || fd.IsMap() || !ref.Has(fd) {
		return uuid.Nil, false
	}
	val := ref.Get(fd)
	switch fd.Kind() {
	case protoreflect.MessageKind:
		subMsg := val.Message()
		if idMsg, ok := subMsg.Interface().(*datasetsv1.UUID); ok {
			parsed, err := uuid.FromBytes(idMsg.GetUuid())
			return parsed, err == nil && parsed != uuid.Nil
		}
		if idMsg, ok := subMsg.Interface().(*tileboxv1.ID); ok {
			parsed := idMsg.AsUUID()
			return parsed, parsed != uuid.Nil
		}
		// Support dynamicpb.Message carrying a nested "uuid" bytes field.
		if uuidField := subMsg.Descriptor().Fields().ByName("uuid"); uuidField != nil && !uuidField.IsList() && !uuidField.IsMap() && uuidField.Kind() == protoreflect.BytesKind && subMsg.Has(uuidField) {
			parsed, err := uuid.FromBytes(subMsg.Get(uuidField).Bytes())
			return parsed, err == nil && parsed != uuid.Nil
		}
	case protoreflect.StringKind:
		parsed, err := uuid.Parse(val.String())
		return parsed, err == nil && parsed != uuid.Nil
	case protoreflect.BytesKind:
		parsed, err := uuid.FromBytes(val.Bytes())
		return parsed, err == nil && parsed != uuid.Nil
	case protoreflect.BoolKind, protoreflect.EnumKind, protoreflect.Int32Kind, protoreflect.Sint32Kind,
		protoreflect.Uint32Kind, protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Uint64Kind,
		protoreflect.Sfixed32Kind, protoreflect.Fixed32Kind, protoreflect.FloatKind,
		protoreflect.Sfixed64Kind, protoreflect.Fixed64Kind, protoreflect.DoubleKind, protoreflect.GroupKind:
		return uuid.Nil, false
	}
	return uuid.Nil, false
}
