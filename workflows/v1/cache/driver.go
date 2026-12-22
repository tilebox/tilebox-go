package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
)

const defaultListPageSize = 1000

type driverArgError struct {
	err error
}

func (e driverArgError) Error() string {
	return e.err.Error()
}

func (e driverArgError) Unwrap() error {
	return e.err
}

// openPrefixedRawBucket returns a *blob.Bucket strictly scoped to prefix without taking ownership of
// or closing the underlying shared bucket when the returned bucket is closed.
func openPrefixedRawBucket(b *blob.Bucket, prefix string) *blob.Bucket {
	return blob.NewBucket(&scopedRawBucketDriver{bucket: b, prefix: prefix})
}

// scopedRawBucketDriver adapts a shared *blob.Bucket into a prefixed driver.Bucket that enforces
// key/prefix confinement, blocks raw provider escape hatches (As and Before* hooks), and keeps
// Close as a no-op so the runner's shared bucket stays open.
type scopedRawBucketDriver struct {
	bucket *blob.Bucket
	prefix string
}

var _ driver.Bucket = (*scopedRawBucketDriver)(nil)

func (d *scopedRawBucketDriver) ErrorCode(err error) gcerrors.ErrorCode {
	if _, ok := errors.AsType[driverArgError](err); ok {
		return gcerrors.InvalidArgument
	}
	return gcerrors.Code(err)
}

func (d *scopedRawBucketDriver) As(any) bool {
	// Never expose the underlying unprefixed cloud client or credentials.
	return false
}

func (d *scopedRawBucketDriver) ErrorAs(err error, i any) bool {
	return d.bucket.ErrorAs(err, i)
}

func (d *scopedRawBucketDriver) Attributes(ctx context.Context, key string) (*driver.Attributes, error) {
	fullKey, err := d.scopedKey(key)
	if err != nil {
		return nil, err
	}
	attrs, err := d.bucket.Attributes(ctx, fullKey)
	if err != nil {
		return nil, err
	}
	return &driver.Attributes{
		CacheControl:       attrs.CacheControl,
		ContentDisposition: attrs.ContentDisposition,
		ContentEncoding:    attrs.ContentEncoding,
		ContentLanguage:    attrs.ContentLanguage,
		ContentType:        attrs.ContentType,
		Metadata:           attrs.Metadata,
		CreateTime:         attrs.CreateTime,
		ModTime:            attrs.ModTime,
		Size:               attrs.Size,
		MD5:                attrs.MD5,
		ETag:               attrs.ETag,
	}, nil
}

func (d *scopedRawBucketDriver) ListPaged(ctx context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	if opts.BeforeList != nil {
		return nil, driverArgError{err: errors.New("BeforeList is not supported on job-scoped cache buckets")}
	}
	if err := validateListPrefix(opts.Prefix); err != nil {
		return nil, driverArgError{err: err}
	}
	pageToken := opts.PageToken
	if len(pageToken) == 0 {
		pageToken = blob.FirstPageToken
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = defaultListPageSize
	}
	objects, nextToken, err := d.bucket.ListPage(ctx, pageToken, pageSize, &blob.ListOptions{
		Prefix:    d.prefix + opts.Prefix,
		Delimiter: opts.Delimiter,
	})
	if errors.Is(err, io.EOF) {
		return &driver.ListPage{}, nil
	}
	if err != nil {
		return nil, err
	}
	driverObjects := make([]*driver.ListObject, 0, len(objects))
	for _, obj := range objects {
		relKey, ok := strings.CutPrefix(obj.Key, d.prefix)
		if !ok {
			continue
		}
		driverObjects = append(driverObjects, &driver.ListObject{
			Key:     relKey,
			ModTime: obj.ModTime,
			Size:    obj.Size,
			MD5:     obj.MD5,
			IsDir:   obj.IsDir,
		})
	}
	return &driver.ListPage{
		Objects:       driverObjects,
		NextPageToken: nextToken,
	}, nil
}

func (d *scopedRawBucketDriver) NewRangeReader(ctx context.Context, key string, offset, length int64, opts *driver.ReaderOptions) (driver.Reader, error) {
	if opts.BeforeRead != nil {
		return nil, driverArgError{err: errors.New("BeforeRead is not supported on job-scoped cache buckets")}
	}
	fullKey, err := d.scopedKey(key)
	if err != nil {
		return nil, err
	}
	r, err := d.bucket.NewRangeReader(ctx, fullKey, offset, length, &blob.ReaderOptions{
		BufferSize:     opts.BufferSize,
		MaxConcurrency: opts.MaxConcurrency,
	})
	if err != nil {
		return nil, err
	}
	return &borrowedReader{reader: r}, nil
}

func (d *scopedRawBucketDriver) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	if opts.BeforeWrite != nil {
		return nil, driverArgError{err: errors.New("BeforeWrite is not supported on job-scoped cache buckets")}
	}
	fullKey, err := d.scopedKey(key)
	if err != nil {
		return nil, err
	}
	return d.bucket.NewWriter(ctx, fullKey, &blob.WriterOptions{
		BufferSize:                  opts.BufferSize,
		MaxConcurrency:              opts.MaxConcurrency,
		CacheControl:                opts.CacheControl,
		ContentDisposition:          opts.ContentDisposition,
		ContentEncoding:             opts.ContentEncoding,
		ContentLanguage:             opts.ContentLanguage,
		ContentType:                 contentType,
		DisableContentTypeDetection: opts.DisableContentTypeDetection,
		ContentMD5:                  opts.ContentMD5,
		Metadata:                    opts.Metadata,
		IfNotExist:                  opts.IfNotExist,
	})
}

func (d *scopedRawBucketDriver) Copy(ctx context.Context, dstKey, srcKey string, opts *driver.CopyOptions) error {
	if opts.BeforeCopy != nil {
		return driverArgError{err: errors.New("BeforeCopy is not supported on job-scoped cache buckets")}
	}
	fullDst, err := d.scopedKey(dstKey)
	if err != nil {
		return fmt.Errorf("copy destination: %w", err)
	}
	fullSrc, err := d.scopedKey(srcKey)
	if err != nil {
		return fmt.Errorf("copy source: %w", err)
	}
	return d.bucket.Copy(ctx, fullDst, fullSrc, nil)
}

func (d *scopedRawBucketDriver) Delete(ctx context.Context, key string, opts *driver.DeleteOptions) error {
	if opts != nil && opts.BeforeDelete != nil {
		return driverArgError{err: errors.New("BeforeDelete is not supported on job-scoped cache buckets")}
	}
	fullKey, err := d.scopedKey(key)
	if err != nil {
		return err
	}
	return d.bucket.Delete(ctx, fullKey)
}

func (d *scopedRawBucketDriver) SignedURL(ctx context.Context, key string, opts *driver.SignedURLOptions) (string, error) {
	if opts.BeforeSign != nil {
		return "", driverArgError{err: errors.New("BeforeSign is not supported on job-scoped cache buckets")}
	}
	fullKey, err := d.scopedKey(key)
	if err != nil {
		return "", err
	}
	return d.bucket.SignedURL(ctx, fullKey, &blob.SignedURLOptions{
		Expiry:                   opts.Expiry,
		Method:                   opts.Method,
		ContentType:              opts.ContentType,
		EnforceAbsentContentType: opts.EnforceAbsentContentType,
	})
}

func (d *scopedRawBucketDriver) Close() error {
	// Intentionally do not close d.bucket: it is shared across tasks and owned by the runner.
	return nil
}

func (d *scopedRawBucketDriver) scopedKey(key string) (string, error) {
	if err := validateRelativePath(key, "raw object key"); err != nil {
		return "", driverArgError{err: err}
	}
	return d.prefix + key, nil
}

type borrowedReader struct {
	reader *blob.Reader
}

var _ driver.Downloader = (*borrowedReader)(nil)

func (r *borrowedReader) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r *borrowedReader) Download(w io.Writer) error {
	_, err := r.reader.WriteTo(w)
	return err
}

func (r *borrowedReader) Close() error {
	return r.reader.Close()
}

func (r *borrowedReader) Attributes() *driver.ReaderAttributes {
	return &driver.ReaderAttributes{
		ContentType: r.reader.ContentType(),
		ModTime:     r.reader.ModTime(),
		Size:        r.reader.Size(),
	}
}

func (r *borrowedReader) As(any) bool {
	return false
}
