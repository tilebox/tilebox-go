package bucket

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/httptransport"
	gcs "cloud.google.com/go/storage"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	storage "github.com/tilebox/tilebox-go/storage/v1"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"
	"gocloud.dev/blob/gcsblob"
	"gocloud.dev/blob/s3blob"
	"gocloud.dev/gcp"
	"google.golang.org/api/option"
)

type currentSession func(context.Context) (*storage.AccessSession, error)

var dnsRegion = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func storageHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func openS3(ctx context.Context, conn storage.StorageS3Connection, session currentSession) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var config aws.Config
	switch conn.CredentialMode {
	case storage.CredentialClientManaged:
		var err error
		config, err = awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(conn.Region))
		if err != nil {
			return nil, err
		}
	case storage.CredentialAnonymous:
		config.Credentials = aws.AnonymousCredentials{}
	case storage.CredentialTileboxManaged:
		// No SDK credential cache: the session cache owns expiry and refresh.
		config.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			s, err := session(ctx)
			if err != nil {
				return aws.Credentials{}, err
			}
			creds := aws.Credentials{AccessKeyID: s.S3.AccessKeyID, SecretAccessKey: s.S3.SecretAccessKey, SessionToken: s.S3.SessionToken}
			if s.ExpiresAt != nil {
				creds.CanExpire, creds.Expires = true, *s.ExpiresAt
			}
			return creds, nil
		})
	case storage.CredentialUnspecified:
		fallthrough
	default:
		return nil, errors.New("invalid S3 credential mode")
	}
	config.Region = conn.Region
	client := s3.NewFromConfig(config, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(conn.Endpoint)
		if !dnsRegion.MatchString(conn.Region) {
			// S3 validates its routing region as a DNS label even with an explicit endpoint.
			// Custom providers can use a non-DNS region in their signing scope.
			o.Region = "us-east-1"
			s3.WithSigV4SigningRegion(conn.Region)(o)
		}
		o.UsePathStyle = conn.ForcePathStyle
		transport := http.DefaultTransport
		if bc, ok := config.HTTPClient.(*awshttp.BuildableClient); ok {
			if custom := bc.GetTransport(); custom != nil {
				transport = custom
			}
		}
		o.HTTPClient = storageHTTPClient(transport)
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		if conn.RequesterPays {
			o.APIOptions = append(o.APIOptions, smithyhttp.SetHeaderValue("X-Amz-Request-Payer", "requester"))
		}
	})
	return s3blob.OpenBucket(ctx, client, conn.Bucket, &s3blob.Options{RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired})
}

// Check the destination before obtaining credentials, including on requests to
// server-supplied resumable upload URLs. Never mutate the SDK's retry template.
type originTransport struct {
	origin    *url.URL
	base      http.RoundTripper
	authorize func(*http.Request) error
	hideSAS   bool
}

func (t originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	unsigned := req
	err := req.Context().Err()
	if err == nil && (req.URL.Scheme != t.origin.Scheme || req.URL.Host != t.origin.Host || req.URL.User != nil || (req.Host != "" && req.Host != t.origin.Host)) {
		err = errors.New("unexpected storage request origin")
	}
	if err == nil && t.authorize != nil {
		req = req.Clone(req.Context())
		err = t.authorize(req)
	}
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Request = unsigned
	if t.hideSAS && resp.StatusCode >= http.StatusMultipleChoices {
		// Azure's ResponseError prints the entire error body. Proxies can
		// echo the signed request URL there, or in Location on redirects.
		_ = resp.Body.Close()
		resp.Body, resp.ContentLength = http.NoBody, 0
		resp.Status = http.StatusText(resp.StatusCode)
		resp.Header.Del("Location")
		sig := req.URL.Query().Get("sig")
		if sig != "" {
			escapedLower := strings.ToLower(url.QueryEscape(sig))
			for key, values := range resp.Header {
				for _, value := range values {
					if strings.Contains(value, sig) || strings.Contains(strings.ToLower(value), escapedLower) {
						delete(resp.Header, key)
						break
					}
				}
			}
		}
	}
	return resp, nil
}

func openGCSWithTransport(ctx context.Context, conn storage.StorageGCSConnection, session currentSession, base http.RoundTripper) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	origin := &url.URL{Scheme: "https", Host: "storage.googleapis.com"}
	transport := originTransport{origin: origin, base: base}
	switch conn.CredentialMode {
	case storage.CredentialClientManaged:
		adc, err := httptransport.NewClient(&httptransport.Options{BaseRoundTripper: base, Endpoint: origin.String(), DetectOpts: &credentials.DetectOptions{Scopes: []string{gcs.ScopeReadWrite}, DisableAsyncRefresh: true}})
		if err != nil {
			return nil, err
		}
		transport.base = adc.Transport
	case storage.CredentialAnonymous:
	case storage.CredentialTileboxManaged:
		transport.authorize = func(req *http.Request) error {
			s, err := session(req.Context())
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+s.GCS.AccessToken)
			return nil
		}
	case storage.CredentialUnspecified:
		fallthrough
	default:
		return nil, errors.New("invalid GCS credential mode")
	}
	// Use the shared transport and disable background metric exporters: the
	// HTTP gcsblob driver doesn't close its underlying storage client.
	client := storageHTTPClient(transport)
	return gcsblob.OpenBucket(ctx, &gcp.HTTPClient{Client: *client}, conn.Bucket, &gcsblob.Options{ClientOptions: []option.ClientOption{
		option.WithoutAuthentication(), option.WithHTTPClient(client), option.WithEndpoint(origin.String() + "/storage/v1/"), gcs.WithJSONReads(), gcs.WithDisabledClientMetrics(),
	}})
}

func openAzure(ctx context.Context, conn storage.StorageAzureConnection, session currentSession) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	origin, err := url.Parse(conn.Endpoint)
	if err != nil {
		return nil, errors.New("invalid Azure endpoint")
	}
	containerURL := origin.JoinPath(conn.Container).String() //nolint:gosec // Container is validated by bucketName in targetOf (no path separators).
	transport := originTransport{origin: origin, base: http.DefaultTransport}
	var opts container.ClientOptions
	var client *container.Client
	switch conn.CredentialMode {
	case storage.CredentialClientManaged:
		cred, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return nil, err
		}
		opts.Transport = storageHTTPClient(transport)
		client, err = container.NewClient(containerURL, cred, &opts)
		if err != nil {
			return nil, err
		}
	case storage.CredentialAnonymous, storage.CredentialTileboxManaged:
		if conn.CredentialMode == storage.CredentialTileboxManaged {
			transport.hideSAS = true
			transport.authorize = func(req *http.Request) error {
				s, err := session(req.Context())
				if err != nil {
					return err
				}
				return authorizeAzureSAS(req, origin, s.Azure.SASToken)
			}
		}
		opts.Transport = storageHTTPClient(transport)
		client, err = container.NewClientWithNoCredential(containerURL, &opts)
		if err != nil {
			return nil, err
		}
	case storage.CredentialUnspecified:
		fallthrough
	default:
		return nil, errors.New("invalid Azure credential mode")
	}
	return azureblob.OpenBucket(ctx, client, nil)
}

func authorizeAzureSAS(req *http.Request, origin *url.URL, sasToken string) error {
	// The Azure SDK writes lowercase header map keys directly, so
	// Header.Get can miss the same-container copy source.
	for key, values := range req.Header {
		if !strings.EqualFold(key, "X-Ms-Copy-Source") {
			continue
		}
		if len(values) != 1 {
			return errors.New("invalid Azure copy source")
		}
		u, err := url.Parse(values[0])
		if err != nil || u.Scheme != origin.Scheme || u.Host != origin.Host || u.User != nil {
			return errors.New("unexpected Azure copy source")
		}
		appendSAS(u, sasToken)
		values[0] = u.String()
	}
	appendSAS(req.URL, sasToken)
	return nil
}

func appendSAS(u *url.URL, token string) {
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += token
}
