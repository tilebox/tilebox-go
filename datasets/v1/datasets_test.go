package datasets

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tilebox/tilebox-go/client"
	"github.com/tilebox/tilebox-go/datasets/v1/field"
	"github.com/tilebox/tilebox-go/internal/grpc"
	datasetsv1 "github.com/tilebox/tilebox-go/protogen/datasets/v1"
	"github.com/tilebox/tilebox-go/protogen/datasets/v1/datasetsv1connect"
	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"
)

const recordingDirectory = "testdata/recordings"

type presentationService struct {
	datasetsv1connect.UnimplementedDatasetServiceHandler
}

func (presentationService) CreateDataset(_ context.Context, request *datasetsv1.CreateDatasetRequest) (*datasetsv1.Dataset, error) {
	return datasetsv1.Dataset_builder{Presentation: request.GetPresentation()}.Build(), nil
}

func (presentationService) UpdateDataset(_ context.Context, request *datasetsv1.UpdateDatasetRequest) (*datasetsv1.Dataset, error) {
	return datasetsv1.Dataset_builder{Presentation: request.GetPresentation()}.Build(), nil
}

func TestDatasetPresentation(t *testing.T) {
	server := connect.NewServer()
	datasetsv1connect.RegisterDatasetServiceHandler(server, presentationService{})
	datasets := NewClient(client.New(client.WithTransport(connectinprocess.New(server)))).Datasets
	presentation := datasetsv1.DatasetPresentation_builder{DetailsAction: datasetsv1.DatasetDetailsAction_builder{
		Title: "Notebook", Subtitle: "Explore this dataset", Url: "https://example.org/notebook", ButtonLabel: "Open",
	}.Build()}.Build()
	created, err := datasets.Create(t.Context(), KindTemporal, "data", "Data", nil, WithPresentation(presentation))
	require.NoError(t, err)
	require.True(t, proto.Equal(presentation, created.Presentation))
	for _, want := range []*datasetsv1.DatasetPresentation{nil, {}, presentation} {
		var options []DatasetOption
		if want != nil {
			options = append(options, WithPresentation(want))
		}
		updated, err := datasets.Update(t.Context(), uuid.New(), KindTemporal, "data", "Data", nil, options...)
		require.NoError(t, err)
		require.True(t, proto.Equal(want, updated.Presentation))
	}
}

func NewRecordClient(tb testing.TB, filename string) *Client {
	err := os.MkdirAll(recordingDirectory, os.ModePerm)
	if err != nil {
		tb.Fatalf("failed to create recording directory: %v", err)
	}

	file, err := os.Create(fmt.Sprintf("%s/%s.rpcs.bin", recordingDirectory, filename))
	if err != nil {
		tb.Fatalf("failed to create replay file: %v", err)
	}
	tb.Cleanup(func() {
		_ = file.Close()
	})

	httpClient := &http.Client{
		Transport: grpc.NewRecordRoundTripper(file),
	}

	apiKey := os.Getenv("TILEBOX_OPENDATA_ONLY_API_KEY")
	if apiKey == "" {
		tb.Fatalf("TILEBOX_OPENDATA_ONLY_API_KEY is not set")
	}

	return NewClient(client.New(
		client.WithURL("https://api.tilebox.com"),
		client.WithAPIKey(apiKey),
		client.WithHTTPClient(httpClient),
	))
}

func NewReplayClient(tb testing.TB, filename string) *Client {
	file, err := os.Open(fmt.Sprintf("%s/%s.rpcs.bin", recordingDirectory, filename))
	if err != nil {
		tb.Fatalf("failed to open replay file: %v", err)
	}
	tb.Cleanup(func() {
		_ = file.Close()
	})

	httpClient := &http.Client{
		Transport: grpc.NewReplayRoundTripper(file),
	}

	return NewClient(client.New(
		client.WithURL("https://api.tilebox.com"), // url/key doesn't matter
		client.WithAPIKey("key"),
		client.WithHTTPClient(httpClient),
	))
}

func TestDataset_String(t *testing.T) {
	genDataset := rapid.Custom(func(t *rapid.T) *Dataset {
		return &Dataset{
			ID: uuid.New(),
			Type: datasetsv1.AnnotatedType_builder{
				Kind: rapid.OneOf(
					rapid.Just(datasetsv1.DatasetKind_DATASET_KIND_TEMPORAL),
					rapid.Just(datasetsv1.DatasetKind_DATASET_KIND_SPATIOTEMPORAL),
				).Draw(t, "Kind"),
			}.Build(),
			Name:    rapid.String().Draw(t, "Name"),
			Summary: rapid.String().Draw(t, "Summary"),
		}
	})

	rapid.Check(t, func(t *rapid.T) {
		input := genDataset.Draw(t, "dataset")
		got := input.String()

		assert.Contains(t, got, input.Name)
		assert.NotContains(t, got, input.ID.String())
		assert.Contains(t, got, input.Summary)

		if input.Type.GetKind() == datasetsv1.DatasetKind_DATASET_KIND_TEMPORAL {
			assert.Contains(t, got, "Temporal")
		} else {
			assert.Contains(t, got, "SpatioTemporal")
		}
	})
}

func TestClient_Datasets_List(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "datasets")

	datasets, err := client.Datasets.List(ctx)
	require.NoError(t, err)

	dataset := datasets[0]
	assert.Equal(t, "ERS SAR Granules", dataset.Name)
	assert.Equal(t, "49f17988-9f1c-446e-be2a-f949875b8274", dataset.ID.String())
}

func TestClient_Datasets_Get(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "dataset")

	dataset, err := client.Datasets.Get(ctx, "open_data.asf.ers_sar")
	require.NoError(t, err)

	assert.Equal(t, "ERS SAR Granules", dataset.Name)
	assert.Equal(t, "49f17988-9f1c-446e-be2a-f949875b8274", dataset.ID.String())
}

func TestClient_Datasets_CreateOrUpdate(t *testing.T) {
	ctx := context.Background()
	client := NewReplayClient(t, "dataset_create_or_update")

	// create
	dataset, err := client.Datasets.CreateOrUpdate(ctx,
		KindSpatiotemporal,
		"test_dataset",
		"Test Dataset",
		[]Field{
			field.String("test_field").Description("Test field").ExampleValue("test value"),
		},
	)
	require.NoError(t, err)

	assert.Equal(t, "Test Dataset", dataset.Name)
	require.Len(t, dataset.Type.GetDescriptorSet().GetFile(), 1)
	require.Len(t, dataset.Type.GetDescriptorSet().GetFile()[0].GetMessageType(), 1)
	messageType := dataset.Type.GetDescriptorSet().GetFile()[0].GetMessageType()[0]
	assert.Equal(t, "TestDataset", messageType.GetName())
	require.Len(t, messageType.GetField(), 5)
	assert.Equal(t, "time", messageType.GetField()[0].GetName())
	assert.Equal(t, "id", messageType.GetField()[1].GetName())
	assert.Equal(t, "ingestion_time", messageType.GetField()[2].GetName())
	assert.Equal(t, "geometry", messageType.GetField()[3].GetName())
	assert.Equal(t, "test_field", messageType.GetField()[4].GetName())

	// update
	dataset, err = client.Datasets.CreateOrUpdate(ctx,
		KindSpatiotemporal,
		"test_dataset",
		"Updated Test Dataset",
		[]Field{
			field.String("test_field").Description("Test field").ExampleValue("test value"),
			field.Int64("updated_field").Description("Updated field").ExampleValue("12"),
		},
	)
	require.NoError(t, err)

	assert.Equal(t, "Updated Test Dataset", dataset.Name)
	require.Len(t, dataset.Type.GetDescriptorSet().GetFile(), 1)
	require.Len(t, dataset.Type.GetDescriptorSet().GetFile()[0].GetMessageType(), 1)
	messageType = dataset.Type.GetDescriptorSet().GetFile()[0].GetMessageType()[0]
	require.Len(t, messageType.GetField(), 6)
	assert.Equal(t, "time", messageType.GetField()[0].GetName())
	assert.Equal(t, "id", messageType.GetField()[1].GetName())
	assert.Equal(t, "ingestion_time", messageType.GetField()[2].GetName())
	assert.Equal(t, "geometry", messageType.GetField()[3].GetName())
	assert.Equal(t, "test_field", messageType.GetField()[4].GetName())
	assert.Equal(t, "updated_field", messageType.GetField()[5].GetName())
}
