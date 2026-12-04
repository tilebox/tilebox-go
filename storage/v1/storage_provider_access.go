package storage

import (
	workflowsv1 "github.com/tilebox/tilebox-go/protogen/workflows/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

// AWSS3StorageAccess selects one access method for an AWS bucket.
// Use a pointer to [AnonymousAccess], [ClientManagedAccess], [AWSRoleStorageAccess], or [StaticS3CredentialsAccess].
type AWSS3StorageAccess interface{ isAWSS3Access() }

// GCSStorageAccess selects native GCS access or S3 interoperability with HMAC keys.
// Use a pointer to [AnonymousAccess], [ClientManagedAccess], [GCSServiceAccountStorageAccess], or [StaticS3CredentialsAccess].
type GCSStorageAccess interface{ isGCSAccess() }

// AzureBlobStorageAccess selects an access method for a container.
// Use a pointer to [AnonymousAccess], [ClientManagedAccess], or [AzureUserDelegationSASStorageAccess].
type AzureBlobStorageAccess interface{ isAzureBlobAccess() }

// R2StorageAccess selects an access method for a Cloudflare R2 bucket.
// Use a pointer to [ClientManagedAccess], [R2TemporaryCredentialsStorageAccess], or [StaticS3CredentialsAccess].
type R2StorageAccess interface{ isR2Access() }

// TigrisStorageAccess selects authenticated access for a Tigris bucket.
// Use a pointer to [ClientManagedAccess] or [StaticS3CredentialsAccess].
type TigrisStorageAccess interface{ isTigrisAccess() }

// S3CompatibleStorageAccess selects an access method for a custom S3 endpoint.
// Use a pointer to [AnonymousAccess], [ClientManagedAccess], or [StaticS3CredentialsAccess].
type S3CompatibleStorageAccess interface{ isS3CompatibleAccess() }

// AnonymousAccess sends unsigned requests to a public location.
type AnonymousAccess struct{}

// ClientManagedAccess uses credentials supplied by the client.
type ClientManagedAccess struct{}

func (*AnonymousAccess) isAWSS3Access()                         {}
func (*AnonymousAccess) isGCSAccess()                           {}
func (*AnonymousAccess) isAzureBlobAccess()                     {}
func (*AnonymousAccess) isS3CompatibleAccess()                  {}
func (*ClientManagedAccess) isAWSS3Access()                     {}
func (*ClientManagedAccess) isGCSAccess()                       {}
func (*ClientManagedAccess) isAzureBlobAccess()                 {}
func (*ClientManagedAccess) isR2Access()                        {}
func (*ClientManagedAccess) isTigrisAccess()                    {}
func (*ClientManagedAccess) isS3CompatibleAccess()              {}
func (*StaticS3CredentialsAccess) isAWSS3Access()               {}
func (*StaticS3CredentialsAccess) isGCSAccess()                 {}
func (*StaticS3CredentialsAccess) isR2Access()                  {}
func (*StaticS3CredentialsAccess) isTigrisAccess()              {}
func (*StaticS3CredentialsAccess) isS3CompatibleAccess()        {}
func (*AWSRoleStorageAccess) isAWSS3Access()                    {}
func (*GCSServiceAccountStorageAccess) isGCSAccess()            {}
func (*AzureUserDelegationSASStorageAccess) isAzureBlobAccess() {}
func (*R2TemporaryCredentialsStorageAccess) isR2Access()        {}

// AWSRoleStorageAccess grants access by assuming a role. Require external ID
// "tilebox:<org-uuid>:<bucket-name>" in the role's trust policy.
type AWSRoleStorageAccess struct {
	RoleARN    string
	AllowWrite bool
}

// GCSServiceAccountStorageAccess grants temporary access using a service account.
type GCSServiceAccountStorageAccess struct {
	// Supply the JSON key on setup. Nil keeps the saved key on update.
	ServiceAccountKeyJSON *string
	AllowWrite            bool
}

// AzureClientSecretCredentials authenticates a service principal. All three fields are required.
type AzureClientSecretCredentials struct {
	TenantID     string
	ClientID     string
	ClientSecret string
}

// AzureUserDelegationSASStorageAccess grants temporary access via a user delegation SAS.
type AzureUserDelegationSASStorageAccess struct {
	// Supply credentials on setup. Nil keeps the saved credentials on update.
	Credentials *AzureClientSecretCredentials
	AllowWrite  bool
}

// AccessKeyCredentials contains an S3-compatible key pair. Supply both fields on setup;
// on update a nil field retains its saved value. Location responses omit stored credentials.
type AccessKeyCredentials struct {
	AccessKeyID     *string
	SecretAccessKey *string
}

// StaticS3CredentialsAccess lets location readers obtain the original key pair through
// an access session. Even read-only sessions have all permissions the provider grants the key.
type StaticS3CredentialsAccess struct {
	Credentials *AccessKeyCredentials
}

// R2TemporaryCredentialsStorageAccess issues temporary credentials using a parent key pair.
type R2TemporaryCredentialsStorageAccess struct {
	Credentials *AccessKeyCredentials
	AllowWrite  bool
}

// Access messages use independent fields, not a protobuf oneof. An unknown
// field could be a newer access method, so don't select a credential beside it.
func hasSingleAccessMethod(m protoreflect.Message) bool {
	if !m.IsValid() || len(m.GetUnknown()) != 0 {
		return false
	}
	count := 0
	m.Range(func(protoreflect.FieldDescriptor, protoreflect.Value) bool {
		count++
		return count < 2
	})
	return count == 1
}

func (a *AccessKeyCredentials) toProto() *workflowsv1.AccessKeyCredentials {
	if a == nil {
		return nil
	}
	return workflowsv1.AccessKeyCredentials_builder{AccessKeyId: a.AccessKeyID, SecretAccessKey: a.SecretAccessKey}.Build()
}

func (a *StaticS3CredentialsAccess) toProto() *workflowsv1.StaticS3CredentialsAccess {
	if a == nil {
		return nil
	}
	return workflowsv1.StaticS3CredentialsAccess_builder{Credentials: a.Credentials.toProto()}.Build()
}

func awsS3AccessToProto(access AWSS3StorageAccess) *workflowsv1.AWSS3StorageAccess {
	var b workflowsv1.AWSS3StorageAccess_builder
	switch a := access.(type) {
	case *AnonymousAccess:
		if a == nil {
			return nil
		}
		b.Anonymous = &emptypb.Empty{}
	case *ClientManagedAccess:
		if a == nil {
			return nil
		}
		b.ClientManaged = &emptypb.Empty{}
	case *StaticS3CredentialsAccess:
		if a == nil {
			return nil
		}
		b.StaticS3 = a.toProto()
	case *AWSRoleStorageAccess:
		if a == nil {
			return nil
		}
		b.AwsRole = workflowsv1.AWSRoleStorageAccess_builder{RoleArn: a.RoleARN, AllowWrite: a.AllowWrite}.Build()
	default:
		return nil
	}
	return b.Build()
}

func protoToAWSS3StorageAccess(a *workflowsv1.AWSS3StorageAccess) AWSS3StorageAccess {
	if !hasSingleAccessMethod(a.ProtoReflect()) {
		return nil
	}
	if a.HasAnonymous() {
		return &AnonymousAccess{}
	}
	if a.HasClientManaged() {
		return &ClientManagedAccess{}
	}
	if a.HasStaticS3() {
		return &StaticS3CredentialsAccess{}
	}
	if role := a.GetAwsRole(); role != nil {
		return &AWSRoleStorageAccess{RoleARN: role.GetRoleArn(), AllowWrite: role.GetAllowWrite()}
	}
	return nil
}

func gcsAccessToProto(access GCSStorageAccess) *workflowsv1.GCSStorageAccess {
	var b workflowsv1.GCSStorageAccess_builder
	switch a := access.(type) {
	case *AnonymousAccess:
		if a == nil {
			return nil
		}
		b.Anonymous = &emptypb.Empty{}
	case *ClientManagedAccess:
		if a == nil {
			return nil
		}
		b.ClientManaged = &emptypb.Empty{}
	case *StaticS3CredentialsAccess:
		if a == nil {
			return nil
		}
		b.StaticS3 = a.toProto()
	case *GCSServiceAccountStorageAccess:
		if a == nil {
			return nil
		}
		b.GcsServiceAccount = workflowsv1.GCSServiceAccountStorageAccess_builder{ServiceAccountKeyJson: a.ServiceAccountKeyJSON, AllowWrite: a.AllowWrite}.Build()
	default:
		return nil
	}
	return b.Build()
}

func protoToGCSStorageAccess(a *workflowsv1.GCSStorageAccess) GCSStorageAccess {
	if !hasSingleAccessMethod(a.ProtoReflect()) {
		return nil
	}
	if a.HasAnonymous() {
		return &AnonymousAccess{}
	}
	if a.HasClientManaged() {
		return &ClientManagedAccess{}
	}
	if a.HasStaticS3() {
		return &StaticS3CredentialsAccess{}
	}
	if sa := a.GetGcsServiceAccount(); sa != nil {
		return &GCSServiceAccountStorageAccess{AllowWrite: sa.GetAllowWrite()}
	}
	return nil
}

func azureBlobAccessToProto(access AzureBlobStorageAccess) *workflowsv1.AzureBlobStorageAccess {
	var b workflowsv1.AzureBlobStorageAccess_builder
	switch a := access.(type) {
	case *AnonymousAccess:
		if a == nil {
			return nil
		}
		b.Anonymous = &emptypb.Empty{}
	case *ClientManagedAccess:
		if a == nil {
			return nil
		}
		b.ClientManaged = &emptypb.Empty{}
	case *AzureUserDelegationSASStorageAccess:
		if a == nil {
			return nil
		}
		s := workflowsv1.AzureUserDelegationSASStorageAccess_builder{AllowWrite: a.AllowWrite}
		if c := a.Credentials; c != nil {
			s.Credentials = workflowsv1.AzureClientSecretCredentials_builder{TenantId: c.TenantID, ClientId: c.ClientID, ClientSecret: c.ClientSecret}.Build()
		}
		b.AzureUserDelegationSas = s.Build()
	default:
		return nil
	}
	return b.Build()
}

func protoToAzureBlobStorageAccess(a *workflowsv1.AzureBlobStorageAccess) AzureBlobStorageAccess {
	if !hasSingleAccessMethod(a.ProtoReflect()) {
		return nil
	}
	if a.HasAnonymous() {
		return &AnonymousAccess{}
	}
	if a.HasClientManaged() {
		return &ClientManagedAccess{}
	}
	if sas := a.GetAzureUserDelegationSas(); sas != nil {
		return &AzureUserDelegationSASStorageAccess{AllowWrite: sas.GetAllowWrite()}
	}
	return nil
}

func r2AccessToProto(access R2StorageAccess) *workflowsv1.R2StorageAccess {
	var b workflowsv1.R2StorageAccess_builder
	switch a := access.(type) {
	case *ClientManagedAccess:
		if a == nil {
			return nil
		}
		b.ClientManaged = &emptypb.Empty{}
	case *StaticS3CredentialsAccess:
		if a == nil {
			return nil
		}
		b.StaticS3 = a.toProto()
	case *R2TemporaryCredentialsStorageAccess:
		if a == nil {
			return nil
		}
		b.R2TemporaryCredentials = workflowsv1.R2TemporaryCredentialsStorageAccess_builder{Credentials: a.Credentials.toProto(), AllowWrite: a.AllowWrite}.Build()
	default:
		return nil
	}
	return b.Build()
}

func protoToR2StorageAccess(a *workflowsv1.R2StorageAccess) R2StorageAccess {
	if !hasSingleAccessMethod(a.ProtoReflect()) {
		return nil
	}
	if a.HasClientManaged() {
		return &ClientManagedAccess{}
	}
	if a.HasStaticS3() {
		return &StaticS3CredentialsAccess{}
	}
	if temp := a.GetR2TemporaryCredentials(); temp != nil {
		return &R2TemporaryCredentialsStorageAccess{AllowWrite: temp.GetAllowWrite()}
	}
	return nil
}

func tigrisAccessToProto(access TigrisStorageAccess) *workflowsv1.TigrisStorageAccess {
	var b workflowsv1.TigrisStorageAccess_builder
	switch a := access.(type) {
	case *ClientManagedAccess:
		if a == nil {
			return nil
		}
		b.ClientManaged = &emptypb.Empty{}
	case *StaticS3CredentialsAccess:
		if a == nil {
			return nil
		}
		b.StaticS3 = a.toProto()
	default:
		return nil
	}
	return b.Build()
}

func protoToTigrisStorageAccess(a *workflowsv1.TigrisStorageAccess) TigrisStorageAccess {
	if !hasSingleAccessMethod(a.ProtoReflect()) {
		return nil
	}
	if a.HasClientManaged() {
		return &ClientManagedAccess{}
	}
	if a.HasStaticS3() {
		return &StaticS3CredentialsAccess{}
	}
	return nil
}

func s3CompatibleAccessToProto(access S3CompatibleStorageAccess) *workflowsv1.S3CompatibleStorageAccess {
	var b workflowsv1.S3CompatibleStorageAccess_builder
	switch a := access.(type) {
	case *AnonymousAccess:
		if a == nil {
			return nil
		}
		b.Anonymous = &emptypb.Empty{}
	case *ClientManagedAccess:
		if a == nil {
			return nil
		}
		b.ClientManaged = &emptypb.Empty{}
	case *StaticS3CredentialsAccess:
		if a == nil {
			return nil
		}
		b.StaticS3 = a.toProto()
	default:
		return nil
	}
	return b.Build()
}

func protoToS3CompatibleStorageAccess(a *workflowsv1.S3CompatibleStorageAccess) S3CompatibleStorageAccess {
	if !hasSingleAccessMethod(a.ProtoReflect()) {
		return nil
	}
	if a.HasAnonymous() {
		return &AnonymousAccess{}
	}
	if a.HasClientManaged() {
		return &ClientManagedAccess{}
	}
	if a.HasStaticS3() {
		return &StaticS3CredentialsAccess{}
	}
	return nil
}
