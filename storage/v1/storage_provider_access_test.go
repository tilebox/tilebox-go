package storage

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestStorageProviderReferenceRoundTrip(t *testing.T) {
	const (
		anonymous = `"anonymous":{}`
		client    = `"clientManaged":{}`
		static    = `"staticS3":{}`
	)
	for _, tc := range []struct {
		reference                       LocationReference
		wireType, provider, coordinates string
		methods                         []string
	}{
		{&AWSS3BucketReference{}, "AWS_S3", "awsS3Bucket", `"bucket":"data","region":"us-east-1"`, []string{anonymous, client, static, `"awsRole":{"roleArn":"role","allowWrite":true}`}},
		{&AWSS3BucketReference{}, "AWS_S3", "awsS3Bucket", `"bucket":"data","region":"us-east-1","requesterPays":true`, []string{client, static}},
		{&GCSBucketReference{}, "GCS", "gcsBucket", `"bucket":"data","projectId":"project","location":"EU"`, []string{anonymous, client, static, `"gcsServiceAccount":{"allowWrite":true}`}},
		{&AzureBlobReference{}, "AZURE_BLOB", "azureBlob", `"storageAccountResourceId":"arm","container":"data","region":"westeurope"`, []string{anonymous, client, `"azureUserDelegationSas":{"allowWrite":true}`}},
		{&R2BucketReference{}, "CLOUDFLARE_R2", "r2Bucket", `"bucket":"data","endpoint":"https://r2.example"`, []string{client, static, `"r2TemporaryCredentials":{"allowWrite":true}`}},
		{&TigrisBucketReference{}, "TIGRIS", "tigrisBucket", `"bucket":"data"`, []string{client, static}},
		{&S3CompatibleBucketReference{}, "S3_COMPATIBLE", "s3CompatibleBucket", `"bucket":"data","endpoint":"https://s3.example","region":"auto","forcePathStyle":true`, []string{anonymous, client, static}},
		{&LocalReference{}, "LOCAL", "local", `"path":"/tmp/data"`, nil},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			check := func(access string) {
				t.Helper()
				wire := fmt.Sprintf(`{"type":"STORAGE_TYPE_%s","%s":{%s%s}}`, tc.wireType, tc.provider, tc.coordinates, access)
				var reference workflowsv1.StorageLocationReference
				require.NoError(t, protojson.Unmarshal([]byte(wire), &reference))
				native := protoToStorageLocationReference(&reference)
				require.IsType(t, tc.reference, native)
				require.True(t, proto.Equal(&reference, referenceToProto(native)), "round trip lost fields: %s", wire)
			}
			check("") // No access configured.
			for _, method := range tc.methods {
				check(`,"access":{` + method + `}`)
			}
		})
	}
}

func TestStorageCredentialsAreInputOnly(t *testing.T) {
	for _, tc := range []struct {
		reference       LocationReference
		request, public string
	}{
		{&AWSS3BucketReference{Access: &StaticS3CredentialsAccess{Credentials: &AccessKeyCredentials{SecretAccessKey: new("replacement")}}}, `{"type":"STORAGE_TYPE_AWS_S3","awsS3Bucket":{"access":{"staticS3":{"credentials":{"secretAccessKey":"replacement"}}}}}`, `{"type":"STORAGE_TYPE_AWS_S3","awsS3Bucket":{"access":{"staticS3":{}}}}`},
		{&GCSBucketReference{Access: &GCSServiceAccountStorageAccess{ServiceAccountKeyJSON: new("key"), AllowWrite: true}}, `{"type":"STORAGE_TYPE_GCS","gcsBucket":{"access":{"gcsServiceAccount":{"serviceAccountKeyJson":"key","allowWrite":true}}}}`, `{"type":"STORAGE_TYPE_GCS","gcsBucket":{"access":{"gcsServiceAccount":{"allowWrite":true}}}}`},
		{&AzureBlobReference{Access: &AzureUserDelegationSASStorageAccess{Credentials: &AzureClientSecretCredentials{TenantID: "tenant", ClientID: "client", ClientSecret: "secret"}}}, `{"type":"STORAGE_TYPE_AZURE_BLOB","azureBlob":{"access":{"azureUserDelegationSas":{"credentials":{"tenantId":"tenant","clientId":"client","clientSecret":"secret"}}}}}`, `{"type":"STORAGE_TYPE_AZURE_BLOB","azureBlob":{"access":{"azureUserDelegationSas":{}}}}`},
		{&R2BucketReference{Access: &R2TemporaryCredentialsStorageAccess{Credentials: &AccessKeyCredentials{AccessKeyID: new("id"), SecretAccessKey: new("key")}}}, `{"type":"STORAGE_TYPE_CLOUDFLARE_R2","r2Bucket":{"access":{"r2TemporaryCredentials":{"credentials":{"accessKeyId":"id","secretAccessKey":"key"}}}}}`, `{"type":"STORAGE_TYPE_CLOUDFLARE_R2","r2Bucket":{"access":{"r2TemporaryCredentials":{}}}}`},
	} {
		request := referenceToProto(tc.reference)
		require.JSONEq(t, tc.request, protojson.Format(request))
		// Even if a service echoes the request, a read followed by an update must not resend secrets.
		require.JSONEq(t, tc.public, protojson.Format(referenceToProto(protoToStorageLocationReference(request))))
	}
}

func TestInvalidAccessDoesNotSelectCredentials(t *testing.T) {
	for _, wire := range []string{`{}`, `{"clientManaged":{},"staticS3":{}}`} {
		var access workflowsv1.AWSS3StorageAccess
		require.NoError(t, protojson.Unmarshal([]byte(wire), &access))
		require.Nil(t, protoToAWSS3StorageAccess(&access))
	}
	for _, wire := range []string{`{}`, `{"staticS3":{}}`} {
		var access workflowsv1.AWSS3StorageAccess
		require.NoError(t, protojson.Unmarshal([]byte(wire), &access))
		access.ProtoReflect().SetUnknown([]byte{0x7a, 0}) // Unknown method (field 15).
		require.Nil(t, protoToAWSS3StorageAccess(&access))
	}
	require.Nil(t, protoToAWSS3StorageAccess(nil))
	require.Nil(t, awsS3AccessToProto((*StaticS3CredentialsAccess)(nil)))
}
