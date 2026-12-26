package backend

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	cos "github.com/tencentyun/cos-go-sdk-v5"
)

type Storage interface {
	ObjectBackend
	CheckBucket(context.Context) error
}

type cloudBackend struct {
	// CORS writes follow a read under the bucket CORS lock. Keep the vendor-specific
	// Vary setting, which is absent from the portable S3 rule representation.
	ossVary                            atomic.Pointer[bool]
	cosVary                            atomic.Pointer[string]
	provider, bucket, identity, ak, sk string
	client                             *http.Client
	ali, aliControl                    *oss.Client
	tc, tcControl                      *cos.Client
}

func NewStorage(ctx context.Context, c *config.BackendConfig) (Storage, error) {
	if c.Provider != config.OSS && c.Provider != config.COS {
		return NewS3Backend(ctx, c)
	}
	if e := config.NormalizeAndValidateBackend(c); e != nil {
		return nil, e
	}
	b := &cloudBackend{provider: c.Provider, bucket: c.Bucket, identity: c.Endpoint + "/" + c.Bucket, ak: c.AccessKeyID, sk: c.SecretAccessKey}
	tr := newBackendTransport(c.ProxyURL)
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	b.client = &http.Client{Transport: tr, CheckRedirect: noRedirect}
	if c.Provider == config.OSS {
		makeClient := func(domain string) *oss.Client {
			cfg := oss.LoadDefaultConfig().WithRegion(c.Region).WithCredentialsProvider(credentials.NewStaticCredentialsProvider(b.ak, b.sk)).WithHttpClient(b.client)
			if domain != "" {
				cfg.WithEndpoint(domain).WithUseCName(true)
			}
			return oss.NewClient(cfg)
		}
		b.ali = makeClient(c.CustomDomain)
		b.aliControl = makeClient("")
	} else {
		makeClient := func(domain string) *cos.Client {
			if domain == "" {
				domain = "https://" + c.Bucket + ".cos." + c.Region + ".myqcloud.com"
			}
			u, _ := url.Parse(domain)
			return cos.NewClient(&cos.BaseURL{BucketURL: u}, &http.Client{Transport: &cos.AuthorizationTransport{SecretID: b.ak, SecretKey: b.sk, Transport: tr}, CheckRedirect: noRedirect})
		}
		b.tc = makeClient(c.CustomDomain)
		b.tcControl = makeClient("")
	}
	return b, nil
}

func (b *cloudBackend) ProviderName() string { return b.provider }

func (b *cloudBackend) CORSBucket() string { return b.bucket }

func (b *cloudBackend) CORSIdentity() string { return b.identity }

type cloudError struct {
	status int
	code   string
}

func (e cloudError) Error() string {
	return fmt.Sprintf("cloud storage HTTP %d (%s)", e.status, e.code)
}

func (e cloudError) HTTPStatusCode() int { return e.status }

func cloudErr(err error) error {
	if err == nil {
		return nil
	}
	var a *oss.ServiceError
	var c *cos.ErrorResponse
	if errors.As(err, &a) {
		return cloudError{a.StatusCode, a.Code}
	}
	if errors.As(err, &c) && c.Response != nil {
		return cloudError{c.Response.StatusCode, c.Code}
	}
	return errors.New("cloud storage request failed")
}

func (b *cloudBackend) CheckBucket(ctx context.Context) error {
	if b.ali != nil {
		_, e := b.aliControl.GetBucketInfo(ctx, &oss.GetBucketInfoRequest{Bucket: &b.bucket})
		return cloudErr(e)
	}
	_, e := b.tcControl.Bucket.Head(ctx)
	return cloudErr(e)
}

func (b *cloudBackend) sign(ctx context.Context, method, key, ct, upload string, part int, meta map[string]string, ttl time.Duration) (*PresignedRequest, error) {
	h := http.Header{}
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	out := &PresignedRequest{Method: method, Headers: h, ExpiresAt: time.Now().UTC().Add(ttl)}
	if b.ali != nil {
		var req any
		switch {
		case method == "GET":
			req = &oss.GetObjectRequest{Bucket: &b.bucket, Key: &key}
		case method == "HEAD":
			req = &oss.HeadObjectRequest{Bucket: &b.bucket, Key: &key}
		case part > 0:
			req = &oss.UploadPartRequest{Bucket: &b.bucket, Key: &key, PartNumber: int32(part), UploadId: &upload}
		default:
			put := &oss.PutObjectRequest{Bucket: &b.bucket, Key: &key, Metadata: meta}
			if ct != "" {
				put.ContentType = &ct
			}
			req = put
		}
		r, e := b.ali.Presign(ctx, req, oss.PresignExpires(ttl))
		if e != nil {
			return nil, cloudErr(e)
		}
		out.URL = r.URL
		for k, v := range r.SignedHeaders {
			if !strings.EqualFold(k, "host") {
				h.Set(k, v)
			}
		}
	} else {
		q := url.Values{}
		if part > 0 {
			q.Set("partNumber", strconv.Itoa(part))
			q.Set("uploadId", upload)
		}
		for k, v := range meta {
			h.Set("x-cos-meta-"+k, v)
		}
		u, e := b.tc.Object.GetPresignedURL(ctx, method, key, b.ak, b.sk, ttl, &cos.PresignedURLOptions{Header: &h, Query: &q}, true)
		if e != nil {
			return nil, cloudErr(e)
		}
		out.URL = u.String()
	}
	return out, nil
}

func (b *cloudBackend) PresignGetObject(ctx context.Context, k string, t time.Duration) (*PresignedRequest, error) {
	return b.sign(ctx, "GET", k, "", "", 0, nil, t)
}

func (b *cloudBackend) PresignHeadObject(ctx context.Context, k string, t time.Duration) (*PresignedRequest, error) {
	return b.sign(ctx, "HEAD", k, "", "", 0, nil, t)
}

func (b *cloudBackend) PresignPutObject(ctx context.Context, k, ct, id string, t time.Duration) (*PresignedRequest, error) {
	return b.sign(ctx, "PUT", k, ct, "", 0, map[string]string{"upload-id": id}, t)
}

func (b *cloudBackend) PresignUploadPart(ctx context.Context, k, id string, n int, t time.Duration) (*PresignedRequest, error) {
	return b.sign(ctx, "PUT", k, "", id, n, nil, t)
}

func (b *cloudBackend) do(ctx context.Context, method, k, ct, rng, origin string, body io.Reader, size int64, meta map[string]string) (*http.Response, error) {
	p, e := b.sign(ctx, method, k, ct, "", 0, meta, 5*time.Minute)
	if e != nil {
		return nil, e
	}
	req, e := http.NewRequestWithContext(ctx, method, p.URL, body)
	if e != nil {
		return nil, cloudErr(e)
	}
	req.Header = p.Headers
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	req.ContentLength = size
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	r, e := b.client.Do(req)
	if e != nil {
		return nil, cloudErr(e)
	}
	if r.StatusCode/100 != 2 {
		defer r.Body.Close()
		code := http.StatusText(r.StatusCode)
		if origin != "" && b.ali != nil {
			// Do not expose the raw response, which can echo signed URLs.
			var reply struct{ Code string }
			if xml.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&reply) == nil {
				switch reply.Code {
				case "PublicEndpointForbidden", "AccessDenied", "SignatureDoesNotMatch", "InvalidAccessKeyId", "RequestTimeTooSkewed", "NoSuchBucket":
					code = reply.Code
				}
			}
		}
		return nil, cloudError{r.StatusCode, code}
	}
	return r, nil
}

func (b *cloudBackend) PutObject(ctx context.Context, k string, body io.Reader, size int64, ct string, meta map[string]string) (string, error) {
	r, e := b.do(ctx, "PUT", k, ct, "", "", body, size, meta)
	if e != nil {
		return "", e
	}
	r.Body.Close()
	return r.Header.Get("ETag"), nil
}

func (b *cloudBackend) get(ctx context.Context, method, k, rng string) (*GetObjectResult, error) {
	r, e := b.do(ctx, method, k, "", rng, "", nil, 0, nil)
	if e != nil {
		return nil, e
	}
	h := r.Header
	lm, _ := http.ParseTime(h.Get("Last-Modified"))
	meta := map[string]string{}
	for name := range h {
		for _, prefix := range []string{"x-oss-meta-", "x-cos-meta-"} {
			if key, ok := strings.CutPrefix(strings.ToLower(name), prefix); ok {
				meta[key] = h.Get(name)
			}
		}
	}
	return &GetObjectResult{Body: r.Body, Size: r.ContentLength, ContentRange: h.Get("Content-Range"), ContentType: h.Get("Content-Type"), ETag: h.Get("ETag"), LastModified: lm, Metadata: meta}, nil
}

func (b *cloudBackend) GetObject(ctx context.Context, k, rng string) (*GetObjectResult, error) {
	return b.get(ctx, "GET", k, rng)
}

func (b *cloudBackend) HeadObject(ctx context.Context, k string) (*HeadObjectResult, error) {
	r, e := b.get(ctx, "HEAD", k, "")
	if e != nil {
		return nil, e
	}
	r.Body.Close()
	return &HeadObjectResult{Size: r.Size, ContentType: r.ContentType, ETag: r.ETag, LastModified: r.LastModified, Metadata: r.Metadata}, nil
}

func (b *cloudBackend) DeleteObject(ctx context.Context, k string) error {
	if b.ali != nil {
		_, e := b.ali.DeleteObject(ctx, &oss.DeleteObjectRequest{Bucket: &b.bucket, Key: &k})
		return cloudErr(e)
	}
	_, e := b.tc.Object.Delete(ctx, k)
	return cloudErr(e)
}

func (b *cloudBackend) CreateMultipartObject(ctx context.Context, k, ct, id string) (string, error) {
	if b.ali != nil {
		q := &oss.InitiateMultipartUploadRequest{Bucket: &b.bucket, Key: &k, Metadata: map[string]string{"upload-id": id}}
		if ct != "" {
			q.ContentType = &ct
		}
		v, e := b.ali.InitiateMultipartUpload(ctx, q)
		if e != nil {
			return "", cloudErr(e)
		}
		return oss.ToString(v.UploadId), nil
	}
	h := http.Header{}
	h.Set("x-cos-meta-upload-id", id)
	v, _, e := b.tc.Object.InitiateMultipartUpload(ctx, k, &cos.InitiateMultipartUploadOptions{ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{ContentType: ct, XCosMetaXXX: &h}})
	if e != nil {
		return "", cloudErr(e)
	}
	return v.UploadID, nil
}

func (b *cloudBackend) CompleteMultipartObject(ctx context.Context, k, id string, parts []CompletedPart) (string, error) {
	if b.ali != nil {
		body := &oss.CompleteMultipartUpload{}
		for _, p := range parts {
			body.Parts = append(body.Parts, oss.UploadPart{PartNumber: int32(p.PartNumber), ETag: &p.ETag})
		}
		v, e := b.ali.CompleteMultipartUpload(ctx, &oss.CompleteMultipartUploadRequest{Bucket: &b.bucket, Key: &k, UploadId: &id, CompleteMultipartUpload: body})
		if e != nil {
			return "", cloudErr(e)
		}
		return oss.ToString(v.ETag), nil
	}
	q := &cos.CompleteMultipartUploadOptions{}
	for _, p := range parts {
		q.Parts = append(q.Parts, cos.Object{PartNumber: p.PartNumber, ETag: p.ETag})
	}
	v, _, e := b.tc.Object.CompleteMultipartUpload(ctx, k, id, q)
	if e != nil {
		return "", cloudErr(e)
	}
	return v.ETag, nil
}

func (b *cloudBackend) AbortMultipartObject(ctx context.Context, k, id string) error {
	if b.ali != nil {
		_, e := b.ali.AbortMultipartUpload(ctx, &oss.AbortMultipartUploadRequest{Bucket: &b.bucket, Key: &k, UploadId: &id})
		return cloudErr(e)
	}
	_, e := b.tc.Object.AbortMultipartUpload(ctx, k, id)
	return cloudErr(e)
}

func corsCloudError(e error) error {
	err := cloudErr(e)
	if ce, ok := err.(cloudError); ok && ce.status == 403 {
		return ErrCORSAccess
	}
	return err
}

func missingCORS(err error) bool {
	e, ok := cloudErr(err).(cloudError)
	return ok && e.status == 404 && (strings.EqualFold(e.code, "NoSuchCORSConfiguration") || strings.EqualFold(e.code, "NoSuchCors"))
}

func (b *cloudBackend) ReadCORS(ctx context.Context, _ string) ([]types.CORSRule, error) {
	out := []types.CORSRule{}
	if b.ali != nil {
		v, e := b.aliControl.GetBucketCors(ctx, &oss.GetBucketCorsRequest{Bucket: &b.bucket})
		if e != nil {
			if missingCORS(e) {
				b.ossVary.Store(nil)
				return out, nil
			}
			return nil, corsCloudError(e)
		}
		if v.CORSConfiguration != nil {
			b.ossVary.Store(v.CORSConfiguration.ResponseVary)
			for _, r := range v.CORSConfiguration.CORSRules {
				age := int32(oss.ToInt64(r.MaxAgeSeconds))
				out = append(out, types.CORSRule{AllowedOrigins: r.AllowedOrigins, AllowedMethods: r.AllowedMethods, AllowedHeaders: r.AllowedHeaders, ExposeHeaders: r.ExposeHeaders, MaxAgeSeconds: &age})
			}
		}
	} else {
		v, _, e := b.tcControl.Bucket.GetCORS(ctx)
		if e != nil {
			if missingCORS(e) {
				b.cosVary.Store(nil)
				return out, nil
			}
			return nil, corsCloudError(e)
		}
		b.cosVary.Store(&v.ResponseVary)
		for _, r := range v.Rules {
			age := int32(r.MaxAgeSeconds)
			x := types.CORSRule{AllowedOrigins: r.AllowedOrigins, AllowedMethods: r.AllowedMethods, AllowedHeaders: r.AllowedHeaders, ExposeHeaders: r.ExposeHeaders, MaxAgeSeconds: &age}
			if r.ID != "" {
				x.ID = &r.ID
			}
			out = append(out, x)
		}
	}
	return out, nil
}

func (b *cloudBackend) WriteCORS(ctx context.Context, _ string, rules []types.CORSRule) error {
	if b.ali != nil {
		if len(rules) == 0 {
			_, e := b.aliControl.DeleteBucketCors(ctx, &oss.DeleteBucketCorsRequest{Bucket: &b.bucket})
			return corsCloudError(e)
		}
		if len(rules) > 20 {
			return errors.New("OSS CORS 规则超过 20 条")
		}
		cfg := &oss.CORSConfiguration{ResponseVary: b.ossVary.Load()}
		for _, r := range rules {
			age := int64(ageValue(r.MaxAgeSeconds))
			cfg.CORSRules = append(cfg.CORSRules, oss.CORSRule{AllowedOrigins: r.AllowedOrigins, AllowedMethods: r.AllowedMethods, AllowedHeaders: r.AllowedHeaders, ExposeHeaders: r.ExposeHeaders, MaxAgeSeconds: &age})
		}
		_, e := b.aliControl.PutBucketCors(ctx, &oss.PutBucketCorsRequest{Bucket: &b.bucket, CORSConfiguration: cfg})
		return corsCloudError(e)
	}
	if len(rules) == 0 {
		_, e := b.tcControl.Bucket.DeleteCORS(ctx)
		return corsCloudError(e)
	}
	q := &cos.BucketPutCORSOptions{}
	if vary := b.cosVary.Load(); vary != nil {
		q.ResponseVary = *vary
	}
	for _, r := range rules {
		q.Rules = append(q.Rules, cos.BucketCORSRule{ID: oss.ToString(r.ID), AllowedOrigins: r.AllowedOrigins, AllowedMethods: r.AllowedMethods, AllowedHeaders: r.AllowedHeaders, ExposeHeaders: r.ExposeHeaders, MaxAgeSeconds: int(ageValue(r.MaxAgeSeconds))})
	}
	_, e := b.tcControl.Bucket.PutCORS(ctx, q)
	return corsCloudError(e)
}

func ageValue(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

// VerifyNativeOSS tests the same presigned requests issued to browsers. A
// successful control-plane GetBucketInfo alone doesn't imply public data access.
func (b *cloudBackend) VerifyNativeOSS(ctx context.Context, origin string) (err error) {
	if b.ali == nil || origin == "" {
		return errors.New("expected OSS and a browser origin")
	}
	marker := rand.Text()
	key := "__objects/s3c-endpoint-check-" + marker
	put, e := b.do(ctx, "PUT", key, "application/octet-stream", "", origin, strings.NewReader(marker), int64(len(marker)), map[string]string{"upload-id": marker})
	if e != nil {
		return fmt.Errorf("OSS PUT: %w", e)
	}
	put.Body.Close()
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if e := b.DeleteObject(clean, key); e != nil {
			err = errors.Join(err, fmt.Errorf("OSS probe cleanup %s: %w", key, e))
		}
	}()
	corsOK := func(h http.Header) bool {
		allow := h.Get("Access-Control-Allow-Origin")
		return allow == origin || allow == "*"
	}
	exposed := false
	for _, v := range strings.Split(strings.Join(put.Header.Values("Access-Control-Expose-Headers"), ","), ",") {
		if strings.EqualFold(strings.TrimSpace(v), "etag") || strings.TrimSpace(v) == "*" {
			exposed = true
		}
	}
	if !corsOK(put.Header) || put.Header.Get("ETag") == "" || !exposed {
		return errors.New("OSS PUT CORS or exposed ETag missing")
	}
	head, e := b.do(ctx, "HEAD", key, "", "", origin, nil, 0, nil)
	if e != nil {
		return fmt.Errorf("OSS HEAD: %w", e)
	}
	head.Body.Close()
	if !corsOK(head.Header) || head.Header.Get("x-oss-meta-upload-id") != marker {
		return errors.New("OSS HEAD origin or upload marker mismatch")
	}
	get, e := b.do(ctx, "GET", key, "", "bytes=0-0", origin, nil, 0, nil)
	if e != nil {
		return fmt.Errorf("OSS GET: %w", e)
	}
	defer get.Body.Close()
	data, e := io.ReadAll(io.LimitReader(get.Body, 2))
	if e != nil || get.StatusCode != http.StatusPartialContent || string(data) != marker[:1] || !corsOK(get.Header) {
		return errors.New("OSS GET range or origin mismatch")
	}
	return nil
}
