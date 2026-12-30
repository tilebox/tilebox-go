package workflowtest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	tileboxv1 "github.com/tilebox/tilebox-go/protogen/tilebox/v1"
	"google.golang.org/protobuf/proto"
)

type datasetsServiceHandler struct {
	store *Datasets
}

func (h *datasetsServiceHandler) CreateDataset(_ context.Context, req *datasetsv1.CreateDatasetRequest) (*datasetsv1.Dataset, error) {
	slug := req.GetCodeName()
	if strings.TrimSpace(slug) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "dataset code_name must not be empty")
	}
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	if _, exists := h.store.datasetsBySlug[slug]; exists {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Sprintf("dataset %q already exists", slug))
	}
	id := syntheticDatasetID(slug)
	dsProto := datasetsv1.Dataset_builder{
		Id:           tileboxv1.NewUUID(id),
		Slug:         slug,
		Name:         req.GetName(),
		Type:         annotatedTypeFromRequest(req.GetType()),
		Summary:      req.GetSummary(),
		Description:  req.GetDescription(),
		Presentation: proto.CloneOf(req.GetPresentation()),
	}.Build()
	ds := &fakeDataset{proto: dsProto, collections: make(map[string]*fakeCollection)}
	h.store.datasetsBySlug[slug] = ds
	h.store.datasetsByID[id] = ds
	return proto.CloneOf(dsProto), nil
}

func (h *datasetsServiceHandler) GetDataset(_ context.Context, req *datasetsv1.GetDatasetRequest) (*datasetsv1.Dataset, error) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsBySlug[req.GetSlug()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %q not found (seed it with Datasets.Add)", req.GetSlug()))
	}
	return proto.CloneOf(ds.proto), nil
}

func (h *datasetsServiceHandler) UpdateDataset(_ context.Context, req *datasetsv1.UpdateDatasetRequest) (*datasetsv1.Dataset, error) {
	id := req.GetId().AsUUID()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[id]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", id))
	}
	oldSlug := ds.proto.GetSlug()
	newSlug := oldSlug
	if req.HasCodeName() && req.GetCodeName() != "" {
		newSlug = req.GetCodeName()
	}
	if newSlug != oldSlug {
		if _, collision := h.store.datasetsBySlug[newSlug]; collision {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Sprintf("dataset %q already exists", newSlug))
		}
		delete(h.store.datasetsBySlug, oldSlug)
		h.store.datasetsBySlug[newSlug] = ds
		ds.proto.SetSlug(newSlug)
		for _, col := range ds.collections {
			col.datasetSlug = newSlug
		}
	}
	if req.HasName() {
		ds.proto.SetName(req.GetName())
	}
	if req.GetType() != nil {
		ds.proto.SetType(annotatedTypeFromRequest(req.GetType()))
	}
	if req.HasSummary() {
		ds.proto.SetSummary(req.GetSummary())
	}
	if req.HasDescription() {
		ds.proto.SetDescription(req.GetDescription())
	}
	if req.GetPresentation() != nil {
		ds.proto.SetPresentation(proto.CloneOf(req.GetPresentation()))
	}
	return proto.CloneOf(ds.proto), nil
}

func (h *datasetsServiceHandler) DeleteDataset(_ context.Context, req *datasetsv1.DeleteDatasetRequest) (*datasetsv1.DeleteDatasetResponse, error) {
	id := req.GetId().AsUUID()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[id]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", id))
	}
	delete(h.store.datasetsBySlug, ds.proto.GetSlug())
	delete(h.store.datasetsByID, id)
	for _, col := range ds.collections {
		delete(h.store.collectionsByID, col.id)
	}
	return &datasetsv1.DeleteDatasetResponse{}, nil
}

func (h *datasetsServiceHandler) ListDatasets(_ context.Context, _ *datasetsv1.ListDatasetsRequest) (*datasetsv1.ListDatasetsResponse, error) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	out := make([]*datasetsv1.Dataset, 0, len(h.store.datasetsBySlug))
	for _, ds := range h.store.datasetsBySlug {
		out = append(out, proto.CloneOf(ds.proto))
	}
	slices.SortFunc(out, func(a, b *datasetsv1.Dataset) int {
		return cmp.Compare(a.GetSlug(), b.GetSlug())
	})
	return datasetsv1.ListDatasetsResponse_builder{Datasets: out}.Build(), nil
}

func (h *datasetsServiceHandler) CreateCollection(_ context.Context, req *datasetsv1.CreateCollectionRequest) (*datasetsv1.CollectionInfo, error) {
	name := req.GetName()
	if strings.TrimSpace(name) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "collection name must not be empty")
	}
	if strings.Contains(name, ",") {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("collection name %q must not contain commas", name))
	}
	dsID := req.GetDatasetId().AsUUID()

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[dsID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", dsID))
	}
	if _, exists := ds.collections[name]; exists {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Sprintf("collection %q already exists in dataset %q", name, ds.proto.GetSlug()))
	}
	col := &fakeCollection{
		id:           syntheticCollectionID(ds.proto.GetSlug(), name),
		datasetID:    dsID,
		datasetSlug:  ds.proto.GetSlug(),
		name:         name,
		explicitByID: make(map[uuid.UUID][]byte),
	}
	ds.collections[name] = col
	h.store.collectionsByID[col.id] = col
	return collectionToInfoProto(col), nil
}

func (h *datasetsServiceHandler) GetCollectionByName(_ context.Context, req *datasetsv1.GetCollectionByNameRequest) (*datasetsv1.CollectionInfo, error) {
	dsID := req.GetDatasetId().AsUUID()
	name := req.GetCollectionName()

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[dsID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", dsID))
	}
	col, ok := ds.collections[name]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("collection %q not found in dataset %q", name, ds.proto.GetSlug()))
	}
	return collectionToInfoProto(col), nil
}

func (h *datasetsServiceHandler) DeleteCollection(_ context.Context, req *datasetsv1.DeleteCollectionRequest) (*datasetsv1.DeleteCollectionResponse, error) {
	dsID := req.GetDatasetId().AsUUID()
	colID := req.GetCollectionId().AsUUID()

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[dsID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", dsID))
	}
	col, ok := h.store.collectionsByID[colID]
	if !ok || col.datasetID != dsID {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("collection %s not found in dataset %q", colID, ds.proto.GetSlug()))
	}
	delete(ds.collections, col.name)
	delete(h.store.collectionsByID, colID)
	return &datasetsv1.DeleteCollectionResponse{}, nil
}

func (h *datasetsServiceHandler) ListCollections(_ context.Context, req *datasetsv1.ListCollectionsRequest) (*datasetsv1.ListCollectionsResponse, error) {
	dsID := req.GetDatasetId().AsUUID()

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[dsID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", dsID))
	}
	cols := sortedCollections(ds)
	out := make([]*datasetsv1.CollectionInfo, len(cols))
	for i, col := range cols {
		out[i] = collectionToInfoProto(col)
	}
	return datasetsv1.ListCollectionsResponse_builder{Data: out}.Build(), nil
}

func (h *datasetsServiceHandler) QueryByID(_ context.Context, req *datasetsv1.QueryByIDRequest) (*datasetsv1.Any, error) {
	dsID := req.GetDatasetId().AsUUID()
	dpID := req.GetId().AsUUID()
	reqColIDs := protoUUIDs(req.GetCollectionIds())

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	ds, ok := h.store.datasetsByID[dsID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", dsID))
	}
	cols, err := h.resolveTargetCollectionsLocked(ds, reqColIDs)
	if err != nil {
		return nil, err
	}
	h.store.finds = append(h.store.finds, DatasetFind{
		DatasetSlug:   ds.proto.GetSlug(),
		DatasetID:     dsID,
		CollectionIDs: slices.Clone(reqColIDs),
		DatapointID:   dpID,
		SkipData:      req.GetSkipData(),
	})
	for _, col := range cols {
		if raw, found := col.lookupByID(dpID); found {
			return datasetsv1.Any_builder{Value: slices.Clone(raw)}.Build(), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("datapoint %s not found in dataset %q", dpID, ds.proto.GetSlug()))
}

type collectionQuerySnapshot struct {
	datapoints [][]byte
	queryFunc  QueryFunc
}

func (h *datasetsServiceHandler) Query(ctx context.Context, req *datasetsv1.QueryRequest) (*datasetsv1.QueryResultPage, error) {
	snapshots, err := h.snapshotQuery(req)
	if err != nil {
		return nil, err
	}
	results, err := evaluateQuerySnapshots(ctx, req, snapshots)
	if err != nil {
		return nil, err
	}
	if limit := int(req.GetPage().GetLimit()); limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return datasetsv1.QueryResultPage_builder{
		Data: datasetsv1.RepeatedAny_builder{Value: results}.Build(),
	}.Build(), nil
}

func (h *datasetsServiceHandler) Ingest(_ context.Context, req *datasetsv1.IngestRequest) (*datasetsv1.IngestResponse, error) {
	colID := req.GetCollectionId().AsUUID()
	values := req.GetValues()

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	col, ok := h.store.collectionsByID[colID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("collection %s not found", colID))
	}

	rawCopy := make([][]byte, len(values))
	ids := make([]*tileboxv1.ID, len(values))
	for i, v := range values {
		rawCopy[i] = slices.Clone(v)
		ids[i] = tileboxv1.NewUUID(uuid.New())
	}
	h.store.ingested = append(h.store.ingested, DatasetIngest{
		DatasetSlug:    col.datasetSlug,
		CollectionName: col.name,
		CollectionID:   col.id,
		RawDatapoints:  rawCopy,
		AllowExisting:  req.GetAllowExisting(),
	})

	return datasetsv1.IngestResponse_builder{
		NumCreated:   int64(len(values)),
		NumExisting:  0,
		DatapointIds: ids,
	}.Build(), nil
}

func (h *datasetsServiceHandler) Delete(_ context.Context, req *datasetsv1.DeleteRequest) (*datasetsv1.DeleteResponse, error) {
	colID := req.GetCollectionId().AsUUID()
	dpIDs := protoUUIDs(req.GetDatapointIds())

	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	col, ok := h.store.collectionsByID[colID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("collection %s not found", colID))
	}

	toDelete := make(map[uuid.UUID]struct{}, len(dpIDs))
	for _, id := range dpIDs {
		toDelete[id] = struct{}{}
	}

	deletedIDs := make(map[uuid.UUID]struct{})
	for id := range toDelete {
		if _, found := col.explicitByID[id]; found {
			delete(col.explicitByID, id)
			deletedIDs[id] = struct{}{}
		}
	}
	if len(col.datapoints) > 0 {
		remaining := col.datapoints[:0]
		for _, dp := range col.datapoints {
			if _, remove := toDelete[dp.id]; remove && dp.id != uuid.Nil {
				deletedIDs[dp.id] = struct{}{}
				continue
			}
			remaining = append(remaining, dp)
		}
		col.datapoints = remaining
	}

	h.store.deleted = append(h.store.deleted, DatasetDelete{
		DatasetSlug:    col.datasetSlug,
		CollectionName: col.name,
		CollectionID:   col.id,
		DatapointIDs:   slices.Clone(dpIDs),
	})

	return datasetsv1.DeleteResponse_builder{NumDeleted: int64(len(deletedIDs))}.Build(), nil
}

func (h *datasetsServiceHandler) snapshotQuery(req *datasetsv1.QueryRequest) ([]collectionQuerySnapshot, error) {
	dsID := req.GetDatasetId().AsUUID()
	reqColIDs := protoUUIDs(req.GetCollectionIds())

	h.store.mu.Lock()
	defer h.store.mu.Unlock()

	ds, ok := h.store.datasetsByID[dsID]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("dataset %s not found", dsID))
	}
	cols, err := h.resolveTargetCollectionsLocked(ds, reqColIDs)
	if err != nil {
		return nil, err
	}

	colIDs := make([]uuid.UUID, len(cols))
	colNames := make([]string, len(cols))
	snapshots := make([]collectionQuerySnapshot, len(cols))
	for i, col := range cols {
		colIDs[i] = col.id
		colNames[i] = col.name
		pts := make([][]byte, len(col.datapoints))
		for j, dp := range col.datapoints {
			pts[j] = slices.Clone(dp.raw)
		}
		snapshots[i] = collectionQuerySnapshot{
			datapoints: pts,
			queryFunc:  col.queryFunc,
		}
	}
	h.store.queries = append(h.store.queries, DatasetQuery{
		DatasetSlug:     ds.proto.GetSlug(),
		DatasetID:       dsID,
		CollectionIDs:   colIDs,
		CollectionNames: colNames,
		Request:         proto.CloneOf(req),
	})
	return snapshots, nil
}

func (h *datasetsServiceHandler) resolveTargetCollectionsLocked(ds *fakeDataset, reqColIDs []uuid.UUID) ([]*fakeCollection, error) {
	if len(reqColIDs) == 0 {
		return sortedCollections(ds), nil
	}
	cols := make([]*fakeCollection, 0, len(reqColIDs))
	for _, id := range reqColIDs {
		col, ok := h.store.collectionsByID[id]
		if !ok || col.datasetID != ds.proto.GetId().AsUUID() {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("collection %s not found in dataset %q", id, ds.proto.GetSlug()))
		}
		cols = append(cols, col)
	}
	return cols, nil
}

func evaluateQuerySnapshots(ctx context.Context, req *datasetsv1.QueryRequest, snapshots []collectionQuerySnapshot) ([][]byte, error) {
	var results [][]byte
	for _, snap := range snapshots {
		if snap.queryFunc != nil {
			msgs, err := snap.queryFunc(ctx, proto.CloneOf(req))
			if err != nil {
				return nil, err
			}
			for i, msg := range msgs {
				if msg == nil || !msg.ProtoReflect().IsValid() {
					return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("query func returned nil datapoint at index %d", i))
				}
				raw, marshalErr := proto.Marshal(msg)
				if marshalErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("marshal query func datapoint %d: %v", i, marshalErr))
				}
				results = append(results, raw)
			}
			continue
		}
		results = append(results, snap.datapoints...)
	}
	return results, nil
}

func annotatedTypeFromRequest(dt *datasetsv1.DatasetType) *datasetsv1.AnnotatedType {
	if dt == nil {
		return nil
	}
	return datasetsv1.AnnotatedType_builder{
		Kind: dt.GetKind(),
	}.Build()
}

func collectionToInfoProto(col *fakeCollection) *datasetsv1.CollectionInfo {
	count := col.count()
	return datasetsv1.CollectionInfo_builder{
		Collection: datasetsv1.Collection_builder{
			Id:   tileboxv1.NewUUID(col.id),
			Name: col.name,
		}.Build(),
		Count: &count,
	}.Build()
}

func sortedCollections(ds *fakeDataset) []*fakeCollection {
	cols := make([]*fakeCollection, 0, len(ds.collections))
	for _, col := range ds.collections {
		cols = append(cols, col)
	}
	slices.SortFunc(cols, func(a, b *fakeCollection) int {
		return cmp.Compare(a.name, b.name)
	})
	return cols
}

func protoUUIDs(ids []*tileboxv1.ID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]uuid.UUID, len(ids))
	for i, id := range ids {
		out[i] = id.AsUUID()
	}
	return out
}
