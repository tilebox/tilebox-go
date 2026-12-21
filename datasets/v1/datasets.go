// Package datasets provides a client for interacting with Tilebox Datasets.
//
// Documentation: https://docs.tilebox.com/datasets
package datasets

import (
	"context"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"github.com/tilebox/tilebox-go/datasets/v1/field"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Dataset represents a Tilebox Dataset.
//
// Documentation: https://docs.tilebox.com/datasets/concepts/datasets
type Dataset struct {
	// ID is the unique identifier of the dataset.
	ID uuid.UUID
	// Type is the type of the dataset.
	Type *datasetsv1.AnnotatedType
	// Name is the name of the dataset.
	Name string
	// Summary is a short description of the dataset.
	Summary string
	// Description is the dataset's larger markdown documentation.
	Description string
	// Slug is the unique slug of the dataset.
	Slug string
	// Presentation contains optional gallery metadata, including the dataset details action.
	Presentation *datasetsv1.DatasetPresentation
}

func (d Dataset) String() string {
	kind := ""
	switch d.Type.GetKind() {
	case datasetsv1.DatasetKind_DATASET_KIND_TEMPORAL:
		kind = "Temporal"
	case datasetsv1.DatasetKind_DATASET_KIND_SPATIOTEMPORAL:
		kind = "SpatioTemporal"
	case datasetsv1.DatasetKind_DATASET_KIND_UNSPECIFIED:
	}

	return fmt.Sprintf("%s [%s Dataset]: %s", d.Name, kind, d.Summary)
}

type datasetOptions struct {
	summary      *string
	description  *string
	presentation *datasetsv1.DatasetPresentation
}

// DatasetOption configures dataset create and update requests.
type DatasetOption func(*datasetOptions)

// WithPresentation replaces the entire catalog presentation. On update, omit this
// option to preserve it, or pass an empty presentation to clear it.
func WithPresentation(presentation *datasetsv1.DatasetPresentation) DatasetOption {
	return func(options *datasetOptions) { options.presentation = presentation }
}

// WithSummary sets the dataset's short summary. On update, omit this option to preserve the existing summary.
func WithSummary(summary string) DatasetOption {
	return func(options *datasetOptions) {
		options.summary = &summary
	}
}

// WithDescription sets the dataset's Markdown documentation. On update, omit this option to preserve the existing description.
func WithDescription(description string) DatasetOption {
	return func(options *datasetOptions) {
		options.description = &description
	}
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func applyDatasetOptions(options ...DatasetOption) datasetOptions {
	var applied datasetOptions
	for _, option := range options {
		option(&applied)
	}
	return applied
}

type DatasetClient interface {
	// Create registers a new dataset with the fixed fields required by kind plus any custom fields.
	//
	// Parameters:
	//   - kind: Schema kind (KindTemporal or KindSpatiotemporal), which automatically adds time, id, ingestion_time, and geometry for spatiotemporal datasets.
	//   - codeName: Machine-readable identifier used to form the dataset slug.
	//   - name: Human-readable display name.
	//   - fields: Custom schema fields appended after the fixed fields.
	//
	// Documentation: https://docs.tilebox.com/datasets/concepts/datasets#creating-a-dataset
	Create(ctx context.Context, kind DatasetKind, codeName string, name string, fields []Field, options ...DatasetOption) (*Dataset, error)

	// Update replaces the name, codeName, and schema of an existing dataset.
	// Adding new fields is always allowed; removing fields or changing field types requires an empty dataset.
	//
	// Parameters:
	//   - id: UUID of the dataset to update.
	//   - kind: Schema kind (KindTemporal or KindSpatiotemporal).
	//   - codeName: Machine-readable identifier used to form the dataset slug.
	//   - name: Human-readable display name.
	//   - fields: Complete list of custom schema fields appended after the fixed fields.
	Update(ctx context.Context, id uuid.UUID, kind DatasetKind, codeName string, name string, fields []Field, options ...DatasetOption) (*Dataset, error)

	// CreateOrUpdate updates an existing dataset matching codeName, or creates one if none exists.
	// Adding new fields is always allowed; removing fields or changing field types requires an empty dataset.
	//
	// Parameters:
	//   - kind: Schema kind (KindTemporal or KindSpatiotemporal).
	//   - codeName: Machine-readable dataset code name used to look up an existing dataset and form its slug.
	//   - name: Human-readable display name.
	//   - fields: Complete list of custom schema fields appended after the fixed fields.
	//
	// Documentation: https://docs.tilebox.com/datasets/concepts/datasets#creating-a-dataset
	CreateOrUpdate(ctx context.Context, kind DatasetKind, codeName string, name string, fields []Field, options ...DatasetOption) (*Dataset, error)

	// Get returns the dataset identified by slug.
	//
	// Parameters:
	//   - slug: Full dataset slug, such as "open_data.copernicus.sentinel1_sar".
	Get(ctx context.Context, slug string) (*Dataset, error)

	// List returns every dataset accessible to the authenticated credential.
	List(ctx context.Context) ([]*Dataset, error)
}

var _ DatasetClient = &datasetClient{}

type datasetClient struct {
	service DatasetService
}

var timeField = datasetsv1.Field_builder{
	Descriptor: &descriptorpb.FieldDescriptorProto{
		Name:     new("time"),
		Label:    new(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
		Type:     new(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE),
		TypeName: new(".google.protobuf.Timestamp"),
	},
	Annotation: datasetsv1.FieldAnnotation_builder{
		Description:       "The timestamp associated with each data point.",
		ExampleValue:      "2022-10-17T14:35:28Z",
		SourceJsonPointer: new("/properties/datetime"),
		JsonSchemaRef:     new("https://schemas.stacspec.org/v1.1.0/item-spec/json-schema/datetime.json#/properties/datetime"),
	}.Build(),
}.Build()

var idField = datasetsv1.Field_builder{
	Descriptor: &descriptorpb.FieldDescriptorProto{
		Name:     new("id"),
		Label:    new(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
		Type:     new(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE),
		TypeName: new(".datasets.v1.UUID"),
	},
	Annotation: datasetsv1.FieldAnnotation_builder{
		Description:       "A universally unique identifier (UUID) that uniquely identifies each data point, automatically generated by Tilebox.",
		ExampleValue:      "4e8a2836-72f8-4ac2-a9e9-cbe3492ef60c",
		SourceJsonPointer: new("/properties/tilebox:id"),
	}.Build(),
}.Build()

var ingestionTimeField = datasetsv1.Field_builder{
	Descriptor: &descriptorpb.FieldDescriptorProto{
		Name:     new("ingestion_time"),
		Label:    new(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
		Type:     new(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE),
		TypeName: new(".google.protobuf.Timestamp"),
	},
	Annotation: datasetsv1.FieldAnnotation_builder{
		Description:       "The time the data point was ingested into the Tilebox API, automatically generated by Tilebox.",
		ExampleValue:      "2022-10-17T14:35:28Z",
		SourceJsonPointer: new("/properties/tilebox:ingestion_time"),
	}.Build(),
}.Build()

var geometryField = datasetsv1.Field_builder{
	Descriptor: &descriptorpb.FieldDescriptorProto{
		Name:     new("geometry"),
		Label:    new(descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL),
		Type:     new(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE),
		TypeName: new(".datasets.v1.Geometry"),
	},
	Annotation: datasetsv1.FieldAnnotation_builder{
		Description:       "The geometry associated with each data point.",
		ExampleValue:      "POLYGON ((112.345 -36.789, ...))",
		SourceJsonPointer: new("/geometry"),
		JsonSchemaRef:     new("https://geojson.org/schema/Geometry.json"),
	}.Build(),
}.Build()

var requiredFieldsPerDatasetKind = map[DatasetKind][]*datasetsv1.Field{
	KindTemporal:       {timeField, idField, ingestionTimeField},
	KindSpatiotemporal: {timeField, idField, ingestionTimeField, geometryField},
}

// DatasetKind is the kind of dataset.
type DatasetKind int32

// DatasetKind values.
const (
	_                  DatasetKind = iota
	KindTemporal                   // A dataset that contains a timestamp field.
	KindSpatiotemporal             // A dataset that contains a timestamp field and a geometry field.
)

// A Field interface returns a field descriptor.
// The usage is as follows:
//
//	[]datasets.Field{
//	    field.Int64("field_name"),
//	}
type Field interface {
	Descriptor() *field.Descriptor
}

func datasetType(kind DatasetKind, fields []Field) (*datasetsv1.DatasetType, error) {
	// make sure our dataset type contains all the fixed fields for the given kind
	requiredFields, ok := requiredFieldsPerDatasetKind[kind]
	if !ok {
		return nil, fmt.Errorf("unknown dataset kind: %d", kind)
	}

	datasetFields := make([]*datasetsv1.Field, 0, len(requiredFields)+len(fields))
	datasetFields = append(datasetFields, requiredFields...)
	for _, f := range fields {
		datasetFields = append(datasetFields, f.Descriptor().ToProto())
	}

	return datasetsv1.DatasetType_builder{
		Kind:   datasetsv1.DatasetKind(kind),
		Fields: datasetFields,
	}.Build(), nil
}

// Create creates a new dataset with the given name, codeName, schema kind, and custom fields.
func (d datasetClient) Create(ctx context.Context, kind DatasetKind, codeName string, name string, fields []Field, options ...DatasetOption) (*Dataset, error) {
	datasetType, err := datasetType(kind, fields)
	if err != nil {
		return nil, err
	}

	response, err := d.service.CreateDataset(ctx, codeName, name, datasetType, applyDatasetOptions(options...))
	if err != nil {
		return nil, fmt.Errorf("failed to create dataset: %w", err)
	}
	return protoToDataset(response), nil
}

// Update updates an existing dataset with the given id, name, codeName, schema kind, and custom fields.
func (d datasetClient) Update(ctx context.Context, id uuid.UUID, kind DatasetKind, codeName string, name string, fields []Field, options ...DatasetOption) (*Dataset, error) {
	datasetType, err := datasetType(kind, fields)
	if err != nil {
		return nil, err
	}

	response, err := d.service.UpdateDataset(ctx, id, codeName, name, datasetType, applyDatasetOptions(options...))
	if err != nil {
		return nil, fmt.Errorf("failed to update dataset: %w", err)
	}
	return protoToDataset(response), nil
}

// CreateOrUpdate creates a new dataset with the given name and codeName, or updates the schema of an existing dataset by adding new fields.
// If the dataset is empty, the schema can also be altered in a backwards incompatible way, by removing fields or changing their type.
// Otherwise, any attempt to such an update operation will result in an error.
func (d datasetClient) CreateOrUpdate(ctx context.Context, kind DatasetKind, codeName string, name string, fields []Field, options ...DatasetOption) (*Dataset, error) {
	datasetType, err := datasetType(kind, fields)
	if err != nil {
		return nil, err
	}
	datasetOptions := applyDatasetOptions(options...)

	// check whether the dataset already exists, in which case we update it
	existingDataset, err := d.service.GetDataset(ctx, codeName)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			response, err := d.service.CreateDataset(ctx, codeName, name, datasetType, datasetOptions)
			if err != nil {
				return nil, fmt.Errorf("failed to create dataset: %w", err)
			}
			return protoToDataset(response), nil
		}
		return nil, fmt.Errorf("failed to create dataset: failed to check for existing dataset: %w", err)
	}

	// we found an existing dataset, so let's update it
	response, err := d.service.UpdateDataset(ctx, existingDataset.GetId().AsUUID(), codeName, name, datasetType, datasetOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to update dataset: %w", err)
	}

	return protoToDataset(response), nil
}

func (d datasetClient) Get(ctx context.Context, slug string) (*Dataset, error) {
	response, err := d.service.GetDataset(ctx, slug)
	if err != nil {
		return nil, err
	}

	return protoToDataset(response), nil
}

func (d datasetClient) List(ctx context.Context) ([]*Dataset, error) {
	response, err := d.service.ListDatasets(ctx)
	if err != nil {
		return nil, err
	}

	datasets := make([]*Dataset, len(response.GetDatasets()))
	for i, datasetMessage := range response.GetDatasets() {
		datasets[i] = protoToDataset(datasetMessage)
	}

	return datasets, nil
}

func protoToDataset(d *datasetsv1.Dataset) *Dataset {
	return &Dataset{
		ID:           d.GetId().AsUUID(),
		Type:         d.GetType(),
		Name:         d.GetName(),
		Summary:      d.GetSummary(),
		Description:  d.GetDescription(),
		Slug:         d.GetSlug(),
		Presentation: d.GetPresentation(),
	}
}
