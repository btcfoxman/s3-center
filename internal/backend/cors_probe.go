package backend

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// CheckBrowserReads checks exact-origin read policies through the same presigned
// data path as clients. It only issues HEAD, OPTIONS and a one-byte ranged GET.
func (b *S3Backend) CheckBrowserReads(ctx context.Context, rules []types.CORSRule) bool {
	if len(rules) == 0 {
		return false
	}
	for _, r := range rules {
		if len(r.AllowedOrigins) == 0 || len(r.AllowedMethods) == 0 {
			return false
		}
		for _, o := range r.AllowedOrigins {
			if strings.Contains(o, "*") {
				return false
			}
		}
		for _, m := range r.AllowedMethods {
			if m != "GET" && m != "HEAD" {
				return false
			}
		}
		for _, h := range r.AllowedHeaders {
			if !strings.EqualFold(h, "Range") {
				return false
			}
		}
	}
	objects, err := b.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), MaxKeys: aws.Int32(16)})
	if err != nil {
		return false
	}
	var key string
	for _, o := range objects.Contents {
		if aws.ToInt64(o.Size) > 0 {
			key = aws.ToString(o.Key)
			break
		}
	}
	if key == "" {
		return false
	}
	client := http.Client{Transport: b.client.Options().HTTPClient.(*http.Client).Transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, r := range rules {
		for _, method := range r.AllowedMethods {
			sign := b.PresignGetObject
			if method == "HEAD" {
				sign = b.PresignHeadObject
			}
			signed, err := sign(ctx, key, time.Minute)
			if err != nil {
				return false
			}
			for _, origin := range r.AllowedOrigins {
				if !probeBrowserRead(ctx, &client, signed, origin, r) {
					return false
				}
			}
		}
	}
	return true
}

func hasCORSHeader(value string, needle string) bool {
	return slices.ContainsFunc(strings.Split(value, ","), func(item string) bool { return strings.EqualFold(strings.TrimSpace(item), needle) })
}
func probeBrowserRead(ctx context.Context, client *http.Client, signed *PresignedRequest, origin string, rule types.CORSRule) bool {
	pre, err := http.NewRequestWithContext(ctx, http.MethodOptions, signed.URL, nil)
	if err != nil {
		return false
	}
	pre.Header.Set("Origin", origin)
	pre.Header.Set("Access-Control-Request-Method", signed.Method)
	if len(rule.AllowedHeaders) > 0 {
		pre.Header.Set("Access-Control-Request-Headers", strings.Join(rule.AllowedHeaders, ", "))
	}
	resp, err := client.Do(pre)
	if err != nil {
		return false
	}
	resp.Body.Close()
	matchesOrigin := func(h http.Header) bool { return h.Get("Access-Control-Allow-Origin") == origin }
	if resp.StatusCode/100 != 2 || !matchesOrigin(resp.Header) || !hasCORSHeader(resp.Header.Get("Access-Control-Allow-Methods"), signed.Method) {
		return false
	}
	for _, h := range rule.AllowedHeaders {
		if !hasCORSHeader(resp.Header.Get("Access-Control-Allow-Headers"), h) {
			return false
		}
	}
	req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, nil)
	if err != nil {
		return false
	}
	for h, values := range signed.Headers {
		for _, v := range values {
			req.Header.Add(h, v)
		}
	}
	req.Header.Set("Origin", origin)
	if signed.Method == "GET" {
		req.Header.Set("Range", "bytes=0-0")
	}
	resp, err = client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 || !matchesOrigin(resp.Header) {
		return false
	}
	if signed.Method == "GET" && (resp.StatusCode != 206 || !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-0/")) {
		return false
	}
	for _, h := range rule.ExposeHeaders {
		if !hasCORSHeader(resp.Header.Get("Access-Control-Expose-Headers"), h) {
			return false
		}
	}
	return true
}
