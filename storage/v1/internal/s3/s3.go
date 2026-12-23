// Package s3 registers the built-in S3-compatible bucket driver for storage/v1.
// It serves Tilebox-hosted buckets, AWS S3, Cloudflare R2, Tigris, and custom S3 endpoints.
package s3

import (
	"context"
	"errors"
	"net/http"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/tilebox/tilebox-go/storage/v1/internal/driver"
	"gocloud.dev/blob"
	"gocloud.dev/blob/s3blob"
)

var dnsRegion = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func init() { //nolint:gochecknoinits // Driver registration follows database/sql.
	driver.Register(driver.ProviderS3, func(ctx context.Context, seed *driver.Session, getSession driver.SessionGetter) (*blob.Bucket, error) {
		if seed == nil || seed.S3 == nil {
			return nil, errors.New("missing S3 session")
		}
		return openS3(ctx, *seed.S3, getSession)
	})
}

func openS3(ctx context.Context, conn driver.S3Connection, session driver.SessionGetter) (*blob.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var config aws.Config
	switch conn.CredentialMode {
	case driver.CredentialClientManaged:
		var err error
		config, err = awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(conn.Region))
		if err != nil {
			return nil, err
		}
	case driver.CredentialAnonymous:
		config.Credentials = aws.AnonymousCredentials{}
	case driver.CredentialTileboxManaged:
		if session == nil {
			return nil, errors.New("missing S3 session getter")
		}
		// No SDK credential cache: the session cache owns expiry and refresh.
		config.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			s, err := session(ctx)
			if err != nil {
				return aws.Credentials{}, err
			}
			if s == nil || s.S3 == nil {
				return aws.Credentials{}, errors.New("missing S3 session")
			}
			creds := aws.Credentials{AccessKeyID: s.S3.AccessKeyID, SecretAccessKey: s.S3.SecretAccessKey, SessionToken: s.S3.SessionToken}
			if s.ExpiresAt != nil {
				creds.CanExpire, creds.Expires = true, *s.ExpiresAt
			}
			return creds, nil
		})
	case driver.CredentialUnspecified:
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
		o.HTTPClient = driver.StorageHTTPClient(transport)
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		if conn.RequesterPays {
			o.APIOptions = append(o.APIOptions, smithyhttp.SetHeaderValue("X-Amz-Request-Payer", "requester"))
		}
	})
	return s3blob.OpenBucket(ctx, client, conn.Bucket, &s3blob.Options{RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired})
}
