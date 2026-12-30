package workflowtest

import (
	"context"
	"errors"
	"io"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
)

var errReadOnlyBucket = errors.New("bucket was opened with storage.WithReadAccess()")

// newBorrowedBucket returns a *blob.Bucket backed by b whose Close is a no-op so
// tasks calling defer b.Close() do not tear down shared in-memory test buckets.
// When readOnly is true, write, copy, and delete operations fail with gcerrors.PermissionDenied.
func newBorrowedBucket(b *blob.Bucket, readOnly bool) *blob.Bucket {
	return blob.NewBucket(&borrowedBucketDriver{bucket: b, readOnly: readOnly})
}

type borrowedBucketDriver struct {
	bucket   *blob.Bucket
	readOnly bool
}

var _ driver.Bucket = (*borrowedBucketDriver)(nil)

func (d *borrowedBucketDriver) ErrorCode(err error) gcerrors.ErrorCode {
	if errors.Is(err, errReadOnlyBucket) {
		return gcerrors.PermissionDenied
	}
	return gcerrors.Code(err)
}

func (d *borrowedBucketDriver) As(i any) bool {
	return d.bucket.As(i)
}

func (d *borrowedBucketDriver) ErrorAs(err error, i any) bool {
	return d.bucket.ErrorAs(err, i)
}

func (d *borrowedBucketDriver) Attributes(ctx context.Context, key string) (*driver.Attributes, error) {
	attrs, err := d.bucket.Attributes(ctx, key)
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

func (d *borrowedBucketDriver) ListPaged(ctx context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	pageToken := opts.PageToken
	if len(pageToken) == 0 {
		pageToken = blob.FirstPageToken
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = defaultListPageSize
	}
	objects, nextToken, err := d.bucket.ListPage(ctx, pageToken, pageSize, &blob.ListOptions{
		Prefix:     opts.Prefix,
		Delimiter:  opts.Delimiter,
		BeforeList: opts.BeforeList,
	})
	if errors.Is(err, io.EOF) {
		return &driver.ListPage{}, nil
	}
	if err != nil {
		return nil, err
	}
	driverObjects := make([]*driver.ListObject, len(objects))
	for i, obj := range objects {
		driverObjects[i] = &driver.ListObject{
			Key:     obj.Key,
			ModTime: obj.ModTime,
			Size:    obj.Size,
			MD5:     obj.MD5,
			IsDir:   obj.IsDir,
		}
	}
	return &driver.ListPage{
		Objects:       driverObjects,
		NextPageToken: nextToken,
	}, nil
}

func (d *borrowedBucketDriver) NewRangeReader(ctx context.Context, key string, offset, length int64, opts *driver.ReaderOptions) (driver.Reader, error) {
	r, err := d.bucket.NewRangeReader(ctx, key, offset, length, &blob.ReaderOptions{
		BufferSize:     opts.BufferSize,
		MaxConcurrency: opts.MaxConcurrency,
		BeforeRead:     opts.BeforeRead,
	})
	if err != nil {
		return nil, err
	}
	return &borrowedBucketReader{reader: r}, nil
}

func (d *borrowedBucketDriver) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	if d.readOnly {
		return nil, errReadOnlyBucket
	}
	return d.bucket.NewWriter(ctx, key, &blob.WriterOptions{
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
		BeforeWrite:                 opts.BeforeWrite,
	})
}

func (d *borrowedBucketDriver) Copy(ctx context.Context, dstKey, srcKey string, opts *driver.CopyOptions) error {
	if d.readOnly {
		return errReadOnlyBucket
	}
	return d.bucket.Copy(ctx, dstKey, srcKey, &blob.CopyOptions{BeforeCopy: opts.BeforeCopy})
}

func (d *borrowedBucketDriver) Delete(ctx context.Context, key string, _ *driver.DeleteOptions) error {
	if d.readOnly {
		return errReadOnlyBucket
	}
	return d.bucket.Delete(ctx, key)
}

func (d *borrowedBucketDriver) SignedURL(ctx context.Context, key string, opts *driver.SignedURLOptions) (string, error) {
	return d.bucket.SignedURL(ctx, key, &blob.SignedURLOptions{
		Expiry:                   opts.Expiry,
		Method:                   opts.Method,
		ContentType:              opts.ContentType,
		EnforceAbsentContentType: opts.EnforceAbsentContentType,
		BeforeSign:               opts.BeforeSign,
	})
}

func (d *borrowedBucketDriver) Close() error {
	return nil
}

type borrowedBucketReader struct {
	reader *blob.Reader
}

var _ driver.Downloader = (*borrowedBucketReader)(nil)

func (r *borrowedBucketReader) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r *borrowedBucketReader) Download(w io.Writer) error {
	_, err := r.reader.WriteTo(w)
	return err
}

func (r *borrowedBucketReader) Close() error {
	return r.reader.Close()
}

func (r *borrowedBucketReader) Attributes() *driver.ReaderAttributes {
	return &driver.ReaderAttributes{
		ContentType: r.reader.ContentType(),
		ModTime:     r.reader.ModTime(),
		Size:        r.reader.Size(),
	}
}

func (r *borrowedBucketReader) As(i any) bool {
	return r.reader.As(i)
}
