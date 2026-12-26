// -------------------------------------------------------------------------------
// Backend - S3-Compatible Storage Client
//
// Author: Alex Freidah
//
// Storage backend implementation using AWS SDK v2. Connects to any S3-compatible
// endpoint (OCI, AWS, B2, MinIO) via custom endpoint configuration. The same code
// works for all providers since they all speak the S3 protocol.
// -------------------------------------------------------------------------------

package backend

//go:generate mockgen -destination=mock_generated_test.go -package=backend github.com/afreidah/s3-orchestrator/internal/backend ObjectBackend

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithymiddleware "github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/observe"
	"github.com/afreidah/s3-orchestrator/internal/observe/telemetry"
	"github.com/afreidah/s3-orchestrator/internal/util/materialize"
)

// -------------------------------------------------------------------------
// INTERFACE
// -------------------------------------------------------------------------

// spanPrefix is prepended to every OpenTelemetry span name produced by
// this package so traces clearly attribute the call to the backend
// layer ("Backend GetObject") versus the manager layer ("Manager
// GetObject") in the same trace.
const spanPrefix = "Backend "

// GetObjectResult holds the response from a GetObject call.
type GetObjectResult struct {
	Body         io.ReadCloser
	Size         int64
	ContentType  string
	ETag         string
	ContentRange string
	LastModified time.Time
	Metadata     map[string]string
}

// HeadObjectResult holds the response from a HeadObject call.
type HeadObjectResult struct {
	Size         int64
	ContentType  string
	ETag         string
	LastModified time.Time
	Metadata     map[string]string
}

// PresignedRequest describes one narrowly-scoped request a client sends
// directly to an upstream backend. Object bytes never traverse the
// orchestrator when this capability is used.
type PresignedRequest struct {
	URL       string      `json:"url"`
	Method    string      `json:"method"`
	Headers   http.Header `json:"headers"`
	ExpiresAt time.Time   `json:"expires_at"`
}

// PresignedPut is retained as an alias for the original direct-upload API.
type PresignedPut = PresignedRequest

// DirectUploadBackend is an optional capability implemented by S3-compatible
// backends that can mint a narrowly-scoped PutObject URL.
type DirectUploadBackend interface {
	PresignPutObject(ctx context.Context, key, contentType, uploadID string, expires time.Duration) (*PresignedPut, error)
}

// DirectObjectBackend is the optional index-mode capability used to authorize
// reads and metadata requests against the physical upstream object. DELETE is
// deliberately not exposed here: index removal and quota release must remain
// one controlled operation rather than trusting a client to finalize a
// presigned delete.
type DirectObjectBackend interface {
	PresignGetObject(ctx context.Context, key string, expires time.Duration) (*PresignedRequest, error)
	PresignHeadObject(ctx context.Context, key string, expires time.Duration) (*PresignedRequest, error)
}

// CompletedPart is the client-supplied ETag manifest for one native upstream
// multipart upload.
type CompletedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
}

// DirectMultipartBackend keeps part bodies entirely between the client and
// upstream S3 while the orchestrator owns selection, reservation and commit.
type DirectMultipartBackend interface {
	CreateMultipartObject(ctx context.Context, key, contentType, sessionID string) (string, error)
	PresignUploadPart(ctx context.Context, key, upstreamUploadID string, partNumber int, expires time.Duration) (*PresignedRequest, error)
	CompleteMultipartObject(ctx context.Context, key, upstreamUploadID string, parts []CompletedPart) (string, error)
	AbortMultipartObject(ctx context.Context, key, upstreamUploadID string) error
}

// ObjectBackend defines the interface for object storage operations.
type ObjectBackend interface {
	PutObject(ctx context.Context, key string, body io.Reader, size int64, contentType string, metadata map[string]string) (etag string, err error)
	GetObject(ctx context.Context, key string, rangeHeader string) (*GetObjectResult, error)
	HeadObject(ctx context.Context, key string) (*HeadObjectResult, error)
	DeleteObject(ctx context.Context, key string) error
}

// -------------------------------------------------------------------------
// S3 BACKEND IMPLEMENTATION
// -------------------------------------------------------------------------

// S3Backend implements ObjectBackend using AWS SDK v2.
func ProviderOf(b ObjectBackend) string {
	if w, ok := b.(interface{ Unwrap() ObjectBackend }); ok {
		b = w.Unwrap()
	}
	if v, ok := b.(interface{ ProviderName() string }); ok {
		return v.ProviderName()
	}
	return ""
}
func (b *S3Backend) ProviderName() string { return b.provider }

type S3Backend struct {
	provider        string
	client          *s3.Client
	bucket          string
	name            string
	endpoint        string
	unsignedPayload bool
}

// newBackendTransport creates a tuned HTTP transport for a single S3 backend.
// Each backend gets its own transport so connection pools are isolated and
// sized for the proxy's concurrent workload (rebalancer, replicator, parallel
// PUTs/GETs). IdleConnTimeout bounds DNS staleness: idle connections are
// recycled within 90 s, forcing a fresh DNS resolution on the next dial.
func newBackendTransport(proxyURL string) *http.Transport {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		MaxConnsPerHost:       200,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if proxyURL != "" {
		// BackendConfig validation guarantees an absolute URL with a supported
		// http(s)/socks5 scheme. ProxyURL preserves optional proxy credentials
		// while keeping this transport isolated from every other account.
		parsed, _ := url.Parse(proxyURL)
		transport.Proxy = http.ProxyURL(parsed)
	}
	return transport
}

// NewS3Backend creates a new S3-compatible backend client. Uses BaseEndpoint
// to direct requests to the configured provider instead of AWS. Each backend
// gets a dedicated HTTP transport with tuned connection pool settings.
// ctx is used for the default-chain credential probe (IMDS, SSO, STS); the
// resulting provider continues to refresh in the background after Init.
func NewS3Backend(ctx context.Context, cfg *config.BackendConfig) (*S3Backend, error) {
	creds, err := resolveCredentials(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve credentials for backend %q: %w", cfg.Name, err)
	}
	// --- Create S3 client with custom endpoint and transport ---
	opts := s3.Options{
		Region:       cfg.Region,
		Credentials:  creds,
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: cfg.ForcePathStyle,
		HTTPClient:   &http.Client{Transport: newBackendTransport(cfg.ProxyURL)},
	}
	if cfg.DisableChecksum {
		opts.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		opts.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}
	if cfg.StripSDKHeaders {
		opts.APIOptions = append(opts.APIOptions, stripSDKHeadersMiddleware)
	}
	client := s3.New(opts)

	// Default to unsigned payload (streaming) to avoid buffering entire
	// objects in memory for SigV4 payload hashing. When the user has not
	// set the option explicitly, auto-disable over plain HTTP since AWS S3
	// rejects the UNSIGNED-PAYLOAD sentinel without TLS. An explicit
	// unsigned_payload: true in config is always respected (MinIO and most
	// S3-compatible backends accept it over HTTP).
	unsignedPayload := true
	if cfg.UnsignedPayload != nil {
		unsignedPayload = *cfg.UnsignedPayload
	} else if !strings.HasPrefix(cfg.Endpoint, "https") {
		unsignedPayload = false
	}

	return &S3Backend{provider: cfg.Provider,
		client:          client,
		bucket:          cfg.Bucket,
		name:            cfg.Name,
		endpoint:        cfg.Endpoint,
		unsignedPayload: unsignedPayload,
	}, nil
}

// CheckBucket performs a real authenticated request against the configured
// bucket. It is used by the managed-backend onboarding flow before a
// definition is persisted or admitted into live routing.
func (b *S3Backend) CheckBucket(ctx context.Context) error {
	_, err := b.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(b.bucket)})
	if err != nil {
		return fmt.Errorf("check bucket access failed: %w", err)
	}
	return nil
}

// -------------------------------------------------------------------------
// CRUD OPERATIONS
// -------------------------------------------------------------------------

// preparePutBody resolves the body and request options for a single PutObject
// call, plus a cleanup the caller must defer (always safe to call). In
// unsigned-payload mode (default) it tags the request so the SDK skips the
// SigV4 payload hash and streams a non-seekable body directly; integrity is
// protected by TLS. In signed-payload mode the SDK needs a seekable body to
// hash, so a non-seekable stream is materialized (memory below
// materialize.MemThreshold, self-unlinking tempfile above) rather than buffered
// whole on the heap, which would OOM the proxy on a large upload.
func (b *S3Backend) preparePutBody(body io.Reader, size int64) (io.Reader, []func(*s3.Options), func(), error) {
	// noop is the cleanup for the paths that materialize nothing (unsigned
	// mode and already-seekable bodies), returned so every caller can defer
	// unconditionally; only the tempfile path has an fd to release.
	noop := func() {
		// Nothing to release on the non-materialized paths.
	}
	if b.unsignedPayload {
		return body, []func(*s3.Options){withUnsignedPayload}, noop, nil
	}
	if _, ok := body.(io.ReadSeeker); ok {
		return body, nil, noop, nil
	}
	mb, err := materialize.New(body, size, nil)
	if err != nil {
		return nil, nil, noop, fmt.Errorf("materialize signed-payload body: %w", err)
	}
	seekable, err := mb.Reader()
	if err != nil {
		mb.Cleanup()
		return nil, nil, noop, fmt.Errorf("read materialized body: %w", err)
	}
	return seekable, nil, mb.Cleanup, nil
}

// PutObject uploads an object to the backend.
func (b *S3Backend) PutObject(ctx context.Context, key string, body io.Reader, size int64, contentType string, metadata map[string]string) (string, error) {
	const operation = "PutObject"
	return observe.Run(ctx,
		observe.Client(spanPrefix+operation,
			telemetry.BackendAttributes(operation, b.name, b.endpoint, b.bucket, key),
			b.recordOperation),
		func(ctx context.Context) (string, error) {
			putBody, opts, cleanup, err := b.preparePutBody(body, size)
			if err != nil {
				return "", err
			}
			defer cleanup()

			input := &s3.PutObjectInput{
				Bucket:        aws.String(b.bucket),
				Key:           aws.String(key),
				Body:          putBody,
				ContentLength: aws.Int64(size),
			}
			if contentType != "" {
				input.ContentType = aws.String(contentType)
			}
			if len(metadata) > 0 {
				input.Metadata = metadata
			}

			result, err := b.client.PutObject(ctx, input, opts...)
			if err != nil {
				return "", fmt.Errorf("put object failed: %w", err)
			}
			etag := ""
			if result.ETag != nil {
				etag = *result.ETag
			}
			return etag, nil
		})
}

// PresignPutObject authorizes exactly one immutable physical key. The session
// marker is signed and Content-Type is returned as a required client header so
// completion can verify the upload belongs to the reservation being committed.
func (b *S3Backend) PresignPutObject(ctx context.Context, key, contentType, uploadID string, expires time.Duration) (*PresignedPut, error) {
	input := &s3.PutObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), Metadata: map[string]string{"upload-id": uploadID}}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}
	result, err := s3.NewPresignClient(b.client).PresignPutObject(ctx, input, func(o *s3.PresignOptions) { o.Expires = expires })
	if err != nil {
		return nil, fmt.Errorf("presign put object: %w", err)
	}
	headers := browserRequiredHeaders(result.SignedHeader)
	// The AWS presigner does not consistently include Content-Type in
	// SignedHeader for S3-compatible providers. It is still a required request
	// header: completion HEADs the object and rejects a different value.
	if contentType != "" {
		headers.Set("Content-Type", contentType)
	}
	return &PresignedPut{URL: result.URL, Method: result.Method, Headers: headers, ExpiresAt: time.Now().Add(expires).UTC()}, nil
}

// browserRequiredHeaders removes Host from SDK-presigner output. Browsers are
// forbidden from setting Host themselves and curl/SDK clients derive the same
// value from the presigned URL, so exposing it is both unnecessary and harmful.
func browserRequiredHeaders(signed http.Header) http.Header {
	headers := signed.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Del("Host")
	return headers
}

// PresignGetObject returns a time-limited URL for reading the physical object
// directly from the configured S3-compatible backend.
func (b *S3Backend) PresignGetObject(ctx context.Context, key string, expires time.Duration) (*PresignedRequest, error) {
	result, err := s3.NewPresignClient(b.client).PresignGetObject(ctx,
		&s3.GetObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key)},
		func(o *s3.PresignOptions) { o.Expires = expires })
	if err != nil {
		return nil, fmt.Errorf("presign get object: %w", err)
	}
	return &PresignedRequest{URL: result.URL, Method: result.Method, Headers: browserRequiredHeaders(result.SignedHeader), ExpiresAt: time.Now().Add(expires).UTC()}, nil
}

// PresignHeadObject returns a time-limited URL for reading physical object
// metadata without transferring its body through the orchestrator.
func (b *S3Backend) PresignHeadObject(ctx context.Context, key string, expires time.Duration) (*PresignedRequest, error) {
	result, err := s3.NewPresignClient(b.client).PresignHeadObject(ctx,
		&s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key)},
		func(o *s3.PresignOptions) { o.Expires = expires })
	if err != nil {
		return nil, fmt.Errorf("presign head object: %w", err)
	}
	return &PresignedRequest{URL: result.URL, Method: result.Method, Headers: browserRequiredHeaders(result.SignedHeader), ExpiresAt: time.Now().Add(expires).UTC()}, nil
}

// CreateMultipartObject starts a native upstream multipart upload. The session
// marker survives assembly and lets the control plane verify the final object
// before committing its logical index entry.
func (b *S3Backend) CreateMultipartObject(ctx context.Context, key, contentType, sessionID string) (string, error) {
	input := &s3.CreateMultipartUploadInput{
		Bucket: aws.String(b.bucket), Key: aws.String(key), Metadata: map[string]string{"upload-id": sessionID},
	}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}
	result, err := b.client.CreateMultipartUpload(ctx, input)
	if err != nil {
		return "", fmt.Errorf("create multipart object: %w", err)
	}
	if result.UploadId == nil || *result.UploadId == "" {
		return "", fmt.Errorf("create multipart object: upstream returned no upload id")
	}
	return *result.UploadId, nil
}

// PresignUploadPart authorizes exactly one part number against an existing
// upstream multipart upload.
func (b *S3Backend) PresignUploadPart(ctx context.Context, key, upstreamUploadID string, partNumber int, expires time.Duration) (*PresignedRequest, error) {
	if partNumber < 1 || partNumber > 10000 {
		return nil, fmt.Errorf("part number must be between 1 and 10000")
	}
	result, err := s3.NewPresignClient(b.client).PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(b.bucket), Key: aws.String(key), UploadId: aws.String(upstreamUploadID),
		PartNumber: aws.Int32(int32(partNumber)), //nolint:gosec // The range check above is narrower than int32.
	}, func(o *s3.PresignOptions) { o.Expires = expires })
	if err != nil {
		return nil, fmt.Errorf("presign upload part: %w", err)
	}
	return &PresignedRequest{URL: result.URL, Method: result.Method, Headers: browserRequiredHeaders(result.SignedHeader), ExpiresAt: time.Now().Add(expires).UTC()}, nil
}

// CompleteMultipartObject asks the upstream provider to assemble already
// uploaded parts; no part bytes pass through the orchestrator.
func (b *S3Backend) CompleteMultipartObject(ctx context.Context, key, upstreamUploadID string, parts []CompletedPart) (string, error) {
	completed := make([]s3types.CompletedPart, len(parts))
	for i := range parts {
		if parts[i].PartNumber < 1 || parts[i].PartNumber > 10000 {
			return "", fmt.Errorf("part number must be between 1 and 10000")
		}
		completed[i] = s3types.CompletedPart{
			ETag:       aws.String(parts[i].ETag),
			PartNumber: aws.Int32(int32(parts[i].PartNumber)), //nolint:gosec // Validated against the S3 1..10000 range.
		}
	}
	result, err := b.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(b.bucket), Key: aws.String(key), UploadId: aws.String(upstreamUploadID),
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: completed},
	})
	if err != nil {
		return "", fmt.Errorf("complete multipart object: %w", err)
	}
	if result.ETag == nil {
		return "", nil
	}
	return *result.ETag, nil
}

// AbortMultipartObject releases an unfinished native upstream upload.
func (b *S3Backend) AbortMultipartObject(ctx context.Context, key, upstreamUploadID string) error {
	_, err := b.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String(b.bucket), Key: aws.String(key), UploadId: aws.String(upstreamUploadID),
	})
	if err != nil {
		return fmt.Errorf("abort multipart object: %w", err)
	}
	return nil
}

// GetObject retrieves an object from the backend. When rangeHeader is non-empty
// (e.g. "bytes=0-99"), it is passed through to S3 and the response includes a
// contentRange value (e.g. "bytes 0-99/1000") for 206 Partial Content responses.
func (b *S3Backend) GetObject(ctx context.Context, key string, rangeHeader string) (*GetObjectResult, error) {
	const operation = "GetObject"
	return observe.Run(ctx,
		observe.Client(spanPrefix+operation,
			telemetry.BackendAttributes(operation, b.name, b.endpoint, b.bucket, key),
			b.recordOperation),
		func(ctx context.Context) (*GetObjectResult, error) {
			input := &s3.GetObjectInput{
				Bucket: aws.String(b.bucket),
				Key:    aws.String(key),
			}
			if rangeHeader != "" {
				input.Range = aws.String(rangeHeader)
			}
			result, err := b.client.GetObject(ctx, input)
			if err != nil {
				return nil, fmt.Errorf("get object failed: %w", err)
			}
			return mapGetObjectResult(result), nil
		})
}

// objectAttrs holds the object-metadata fields shared by the GetObject and
// HeadObject SDK responses after nil-pointer unwrapping.
type objectAttrs struct {
	Size         int64
	ContentType  string
	ETag         string
	LastModified time.Time
	Metadata     map[string]string
}

// objectAttrsFromSDK unwraps the nil-able metadata fields common to the
// GetObject and HeadObject SDK outputs, defaulting ContentType to
// application/octet-stream when the backend omits it.
func objectAttrsFromSDK(contentLength *int64, contentType, etag *string, lastModified *time.Time, metadata map[string]string) objectAttrs {
	attrs := objectAttrs{ContentType: "application/octet-stream"}
	if contentLength != nil {
		attrs.Size = *contentLength
	}
	if contentType != nil {
		attrs.ContentType = *contentType
	}
	if etag != nil {
		attrs.ETag = *etag
	}
	if lastModified != nil {
		attrs.LastModified = *lastModified
	}
	if len(metadata) > 0 {
		attrs.Metadata = metadata
	}
	return attrs
}

// mapGetObjectResult normalises an SDK GetObjectOutput into the
// package-local GetObjectResult.
func mapGetObjectResult(result *s3.GetObjectOutput) *GetObjectResult {
	a := objectAttrsFromSDK(result.ContentLength, result.ContentType, result.ETag, result.LastModified, result.Metadata)
	out := &GetObjectResult{
		Body:         result.Body,
		Size:         a.Size,
		ContentType:  a.ContentType,
		ETag:         a.ETag,
		LastModified: a.LastModified,
		Metadata:     a.Metadata,
	}
	if result.ContentRange != nil {
		out.ContentRange = *result.ContentRange
	}
	return out
}

// HeadObject retrieves object metadata without the body.
func (b *S3Backend) HeadObject(ctx context.Context, key string) (*HeadObjectResult, error) {
	const operation = "HeadObject"
	return observe.Run(ctx,
		observe.Client(spanPrefix+operation,
			telemetry.BackendAttributes(operation, b.name, b.endpoint, b.bucket, key),
			b.recordOperation),
		func(ctx context.Context) (*HeadObjectResult, error) {
			result, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
				Bucket: aws.String(b.bucket),
				Key:    aws.String(key),
			})
			if err != nil {
				return nil, fmt.Errorf("head object failed: %w", err)
			}

			a := objectAttrsFromSDK(result.ContentLength, result.ContentType, result.ETag, result.LastModified, result.Metadata)
			return &HeadObjectResult{
				Size:         a.Size,
				ContentType:  a.ContentType,
				ETag:         a.ETag,
				LastModified: a.LastModified,
				Metadata:     a.Metadata,
			}, nil
		})
}

// DeleteObject removes an object from the backend.
func (b *S3Backend) DeleteObject(ctx context.Context, key string) error {
	const operation = "DeleteObject"
	return observe.RunErr(ctx,
		observe.Client(spanPrefix+operation,
			telemetry.BackendAttributes(operation, b.name, b.endpoint, b.bucket, key),
			b.recordOperation),
		func(ctx context.Context) error {
			_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: aws.String(b.bucket),
				Key:    aws.String(key),
			})
			if err != nil {
				return fmt.Errorf("delete object failed: %w", err)
			}
			return nil
		})
}

// CopyObject performs a server-side copy from srcKey to dstKey within
// the same backend bucket. Used by the proxy's same-backend copy fast
// path to avoid materializing the object through the orchestrator.
//
// When contentType or metadata is provided the SDK sends
// MetadataDirective=REPLACE so the destination uses the supplied
// values; otherwise the directive defaults to COPY and S3 preserves
// the source's content type and user metadata. The CopySource string
// is URL-encoded because S3 requires escaping for keys containing
// slashes or other reserved characters.
func (b *S3Backend) CopyObject(ctx context.Context, srcKey, dstKey, contentType string, metadata map[string]string) (string, error) {
	const operation = "CopyObject"
	return observe.Run(ctx,
		observe.Client(spanPrefix+operation,
			telemetry.BackendAttributes(operation, b.name, b.endpoint, b.bucket, dstKey),
			b.recordOperation),
		func(ctx context.Context) (string, error) {
			input := &s3.CopyObjectInput{
				Bucket:     aws.String(b.bucket),
				Key:        aws.String(dstKey),
				CopySource: aws.String(url.PathEscape(b.bucket + "/" + srcKey)),
			}
			if contentType != "" {
				input.ContentType = aws.String(contentType)
				input.MetadataDirective = "REPLACE"
			}
			if len(metadata) > 0 {
				input.Metadata = metadata
				input.MetadataDirective = "REPLACE"
			}
			result, err := b.client.CopyObject(ctx, input)
			if err != nil {
				return "", fmt.Errorf("copy object failed: %w", err)
			}
			etag := ""
			if result.CopyObjectResult != nil && result.CopyObjectResult.ETag != nil {
				etag = *result.CopyObjectResult.ETag
			}
			return etag, nil
		})
}

// -------------------------------------------------------------------------
// LISTING
// -------------------------------------------------------------------------

// ListedObject holds metadata for a single object returned by S3 ListObjects.
type ListedObject struct {
	Key       string
	SizeBytes int64
}

// ListObjects iterates all objects in the backend bucket with the given
// prefix, calling fn for each page of results. Uses ListObjectsV2
// pagination internally; per-page metric emission happens inside
// nextListPage, so the outer span has no recorder.
func (b *S3Backend) ListObjects(ctx context.Context, prefix string, fn func([]ListedObject) error) error {
	const operation = "ListObjectsV2"
	return observe.RunErr(ctx,
		observe.Client(spanPrefix+operation,
			telemetry.BackendAttributes(operation, b.name, b.endpoint, b.bucket, prefix),
			nil),
		func(ctx context.Context) error {
			paginator := s3.NewListObjectsV2Paginator(b.client, listObjectsInput(b.bucket, prefix))
			for paginator.HasMorePages() {
				page, err := b.nextListPage(ctx, paginator, operation)
				if err != nil {
					return err
				}
				objects := convertListPage(page)
				if len(objects) == 0 {
					continue
				}
				if err := fn(objects); err != nil {
					return err
				}
			}
			return nil
		})
}

// listObjectsInput builds the ListObjectsV2 input for the given bucket and
// optional prefix.
func listObjectsInput(bucket, prefix string) *s3.ListObjectsV2Input {
	input := &s3.ListObjectsV2Input{Bucket: aws.String(bucket)}
	if prefix != "" {
		input.Prefix = aws.String(prefix)
	}
	return input
}

// nextListPage fetches the next paginator page and records its operation
// metrics. Wraps the SDK error with context.
func (b *S3Backend) nextListPage(ctx context.Context, paginator *s3.ListObjectsV2Paginator, operation string) (*s3.ListObjectsV2Output, error) {
	start := time.Now()
	page, err := paginator.NextPage(ctx)
	b.recordOperation(operation, start, err)
	if err != nil {
		return nil, fmt.Errorf("list objects failed: %w", err)
	}
	return page, nil
}

// convertListPage maps SDK pointer-nullable Content objects to the flat
// ListedObject shape callers expect.
func convertListPage(page *s3.ListObjectsV2Output) []ListedObject {
	objects := make([]ListedObject, len(page.Contents))
	for i, obj := range page.Contents {
		key := ""
		if obj.Key != nil {
			key = *obj.Key
		}
		size := int64(0)
		if obj.Size != nil {
			size = *obj.Size
		}
		objects[i] = ListedObject{Key: key, SizeBytes: size}
	}
	return objects
}

// -------------------------------------------------------------------------
// METRICS HELPER
// -------------------------------------------------------------------------

// stripSDKHeadersMiddleware removes AWS SDK v2-specific headers and query
// parameters before request signing. GCS (and potentially other S3-compatible
// backends) fail signature verification when these non-standard headers are
// included in the signed header set.
func stripSDKHeadersMiddleware(stack *smithymiddleware.Stack) error {
	return stack.Finalize.Insert(smithymiddleware.FinalizeMiddlewareFunc(
		"StripSDKHeaders",
		func(ctx context.Context, in smithymiddleware.FinalizeInput, next smithymiddleware.FinalizeHandler) (smithymiddleware.FinalizeOutput, smithymiddleware.Metadata, error) {
			req, ok := in.Request.(*smithyhttp.Request)
			if ok {
				q := req.URL.Query()
				q.Del("x-id")
				req.URL.RawQuery = q.Encode()

				req.Header.Del("Amz-Sdk-Invocation-Id")
				req.Header.Del("Amz-Sdk-Request")
				req.Header.Del("Accept-Encoding")
			}
			return next.HandleFinalize(ctx, in)
		},
	), "Signing", smithymiddleware.Before)
}

// withUnsignedPayload is an S3 per-request option that replaces the payload
// SHA-256 computation with the UNSIGNED-PAYLOAD sentinel. This allows the SDK
// to accept a non-seekable io.Reader body without buffering the entire object
// into memory. Body integrity is still protected by TLS at the transport layer.
func withUnsignedPayload(o *s3.Options) {
	o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
}

// resolveCredentials selects the credentials provider for cfg based on
// CredentialSource. "static" uses the configured access/secret keys;
// "default_chain" delegates to the AWS SDK default chain (env, EC2 IMDS,
// SSO, ~/.aws, STS). The config validator has already rejected an
// unknown source by the time this runs, so the default arm is reached
// only via direct test wiring.
func resolveCredentials(ctx context.Context, cfg *config.BackendConfig) (aws.CredentialsProvider, error) {
	switch cfg.CredentialSource {
	case "", config.CredentialSourceStatic:
		return credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""), nil
	case config.CredentialSourceDefaultChain:
		loaded, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
		if err != nil {
			return nil, fmt.Errorf("load default credential chain: %w", err)
		}
		return loaded.Credentials, nil
	default:
		return nil, fmt.Errorf("unsupported credential_source %q", cfg.CredentialSource)
	}
}

// recordOperation updates Prometheus metrics for a backend operation.
func (b *S3Backend) recordOperation(operation string, start time.Time, err error) {
	status := "success"
	if err != nil {
		status = "error"
	}

	telemetry.BackendRequestsTotal.WithLabelValues(operation, b.name, status).Inc()
	telemetry.BackendDuration.WithLabelValues(operation, b.name).Observe(time.Since(start).Seconds())
}
