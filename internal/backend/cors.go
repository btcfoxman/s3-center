package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

var ErrCORSAccess = errors.New("存储凭据缺少桶 CORS 管理权限")
var r2Endpoint = regexp.MustCompile(`^([0-9a-f]{32})(?:\.(eu|fedramp|us))?\.r2\.cloudflarestorage\.com$`)

func (b *S3Backend) R2AccountID() string {
	if b.provider != "cloudflare_r2" {
		return ""
	}
	u, err := url.Parse(b.endpoint)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	m := r2Endpoint.FindStringSubmatch(strings.ToLower(u.Hostname()))
	if m == nil {
		return ""
	}
	return m[1]
}

func (b *S3Backend) CORSBucket() string   { return b.bucket }
func (b *S3Backend) CORSIdentity() string { return b.endpoint + "/" + b.bucket }

func (b *S3Backend) ReadCORS(ctx context.Context, cfToken string) ([]types.CORSRule, error) {
	if cfToken != "" {
		return b.cloudflareCORS(ctx, cfToken, http.MethodGet, nil)
	}
	out, err := b.client.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String(b.bucket)})
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "NoSuchCORSConfiguration" {
		return []types.CORSRule{}, nil
	}
	if err != nil {
		return nil, corsError(err)
	}
	return out.CORSRules, nil
}

func (b *S3Backend) WriteCORS(ctx context.Context, cfToken string, rules []types.CORSRule) error {
	if cfToken != "" {
		_, err := b.cloudflareCORS(ctx, cfToken, http.MethodPut, rules)
		return err
	}
	if len(rules) == 0 {
		_, err := b.client.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: aws.String(b.bucket)})
		return corsError(err)
	}
	_, err := b.client.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: aws.String(b.bucket), CORSConfiguration: &types.CORSConfiguration{CORSRules: rules}})
	return corsError(err)
}

func corsError(err error) error {
	var api smithy.APIError
	if errors.As(err, &api) {
		if api.ErrorCode() == "AccessDenied" || api.ErrorCode() == "Unauthorized" {
			return ErrCORSAccess
		}
		return fmt.Errorf("存储服务返回 %s", api.ErrorCode())
	}
	if err != nil {
		return errors.New("无法连接桶的 CORS 接口")
	}
	return nil
}

type cfAllowed struct {
	Origins []string `json:"origins"`
	Methods []string `json:"methods"`
	Headers []string `json:"headers,omitempty"`
}
type cfCORSRule struct {
	ID            *string   `json:"id,omitempty"`
	Allowed       cfAllowed `json:"allowed"`
	ExposeHeaders []string  `json:"exposeHeaders,omitempty"`
	MaxAgeSeconds *int32    `json:"maxAgeSeconds,omitempty"`
}
type cfCORSPolicy struct {
	Rules []cfCORSRule `json:"rules"`
}

// An operator may supply a short-lived Cloudflare token when the normal S3
// credential only grants object access. The token travels only to the fixed
// Cloudflare API origin using this backend's configured proxy.
func (b *S3Backend) cloudflareCORS(ctx context.Context, token, method string, rules []types.CORSRule) ([]types.CORSRule, error) {
	u, err := url.Parse(b.endpoint)
	if err != nil {
		return nil, ErrCORSAccess
	}
	match := r2Endpoint.FindStringSubmatch(strings.ToLower(u.Hostname()))
	if match == nil {
		return nil, errors.New("此后端需要具备 CORS 权限的 S3 凭据")
	}
	var body bytes.Buffer
	if method == http.MethodPut {
		payload := cfCORSPolicy{Rules: make([]cfCORSRule, 0, len(rules))}
		for _, r := range rules {
			payload.Rules = append(payload.Rules, cfCORSRule{r.ID, cfAllowed{r.AllowedOrigins, r.AllowedMethods, r.AllowedHeaders}, r.ExposeHeaders, r.MaxAgeSeconds})
		}
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			return nil, err
		}
	}
	endpoint := "https://api.cloudflare.com/client/v4/accounts/" + match[1] + "/r2/buckets/" + url.PathEscape(b.bucket) + "/cors"
	req, err := http.NewRequestWithContext(ctx, method, endpoint, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if match[2] != "" {
		req.Header.Set("cf-r2-jurisdiction", match[2])
	}
	transport := b.client.Options().HTTPClient.(*http.Client).Transport
	client := http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法连接 Cloudflare CORS 接口")
	}
	defer res.Body.Close()
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return nil, ErrCORSAccess
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var failure struct {
			Success *bool
			Errors  []struct {
				Code int
			}
		}
		if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&failure) == nil && failure.Success != nil && !*failure.Success && len(failure.Errors) > 0 {
			first := failure.Errors[0]
			// R2 uses 10059 for NoSuchCORSConfiguration and 10006 for NoSuchBucket.
			if method == http.MethodGet && res.StatusCode == http.StatusNotFound && len(failure.Errors) == 1 && first.Code == 10059 {
				return []types.CORSRule{}, nil
			}
			return nil, fmt.Errorf("Cloudflare CORS %s 请求失败（HTTP %d，Cloudflare 错误码 %d）", method, res.StatusCode, first.Code)
		}
		return nil, fmt.Errorf("Cloudflare CORS %s 请求失败（HTTP %d）", method, res.StatusCode)
	}
	if method == http.MethodPut && res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var data struct {
		Success bool         `json:"success"`
		Result  cfCORSPolicy `json:"result"`
	}
	if err := json.NewDecoder(res.Body).Decode(&data); err != nil || !data.Success {
		return nil, errors.New("Cloudflare 返回了无效的 CORS 响应")
	}
	if method == http.MethodGet && data.Result.Rules == nil {
		return nil, errors.New("Cloudflare 响应缺少规则列表")
	}
	result := make([]types.CORSRule, 0, len(data.Result.Rules))
	for _, r := range data.Result.Rules {
		result = append(result, types.CORSRule{ID: r.ID, AllowedOrigins: r.Allowed.Origins, AllowedMethods: r.Allowed.Methods, AllowedHeaders: r.Allowed.Headers, ExposeHeaders: r.ExposeHeaders, MaxAgeSeconds: r.MaxAgeSeconds})
	}
	return result, nil
}
