package cloudflareonboard

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/bucketcors"
)

var errAccessDenied = errors.New("cloudflare API rejected the request")

type pendingManagement struct {
	grant      bucketcors.R2Grant
	revision   string
	previousID string
	fresh      bool
}

// Only explicit authorization failures permit replacement. A transport error or
// an upstream outage must never rotate a working credential.
func (s *Service) prepareManagement(ctx context.Context, client *http.Client, bootstrap string, identity bootstrapIdentity, bucket Bucket) (pendingManagement, error) {
	account := identity.AccountID
	current, revision, err := s.grants.Load(ctx, account)
	if err != nil {
		return pendingManagement{}, err
	}
	pending := pendingManagement{grant: current, revision: revision, previousID: current.ID}
	if current.Token != "" {
		err = s.checkManagement(ctx, client, account, current.Token, bucket)
		if !errors.Is(err, errAccessDenied) {
			return pending, err
		}
	}
	id, err := s.permissionID(ctx, client, bootstrap, account, "Workers R2 Storage Write", "com.cloudflare.api.account")
	if err != nil {
		return pending, errors.New("未找到账号级 Workers R2 Storage Write，请检查引导令牌权限")
	}
	body := map[string]any{
		"name": "s3-center/settings/" + account,
		"policies": []any{map[string]any{
			"effect":            "allow",
			"resources":         map[string]string{"com.cloudflare.api.account." + account: "*"},
			"permission_groups": []any{map[string]string{"id": id}},
		}},
	}
	var envelope apiEnvelope[createdToken]
	path := "/accounts/" + url.PathEscape(account) + "/tokens"
	if err := s.doAPI(ctx, client, http.MethodPost, path, bootstrap, body, &envelope); err != nil {
		return pending, errors.New("创建 R2 管理令牌失败，请检查账号权限与令牌配额")
	}
	result := envelope.Result
	if result.ID == "" || result.ID == identity.ID || result.ID == current.ID {
		return pending, errors.New("Cloudflare 返回的 R2 管理令牌标识无效")
	}
	pending.fresh = true
	pending.grant = bucketcors.R2Grant{ID: result.ID, Token: result.Value}
	if result.Value == "" || result.Value == bootstrap {
		return pending, errors.New("Cloudflare 未返回独立的 R2 管理凭据")
	}
	activation, cancel := context.WithTimeout(ctx, s.activationTimeout)
	defer cancel()
	for {
		err = s.checkManagement(activation, client, account, result.Value, bucket)
		if !errors.Is(err, errAccessDenied) {
			return pending, err
		}
		select {
		case <-activation.Done():
			return pending, errors.New("R2 管理授权尚未生效，请稍后重试")
		case <-time.After(s.activationDelay):
		}
	}
}

func (s *Service) checkManagement(ctx context.Context, client *http.Client, account, token string, target Bucket) error {
	buckets, err := s.listBuckets(ctx, client, token, account)
	if errors.Is(err, errAccessDenied) {
		return errAccessDenied
	}
	if err != nil {
		return errors.New("暂时无法验证 R2 管理授权，请稍后重试")
	}
	for _, b := range buckets {
		if b.Name == target.Name && b.Jurisdiction == target.Jurisdiction {
			return nil
		}
	}
	return errors.New("R2 管理授权未找到所选桶，请重新检查账号和桶")
}

func (s *Service) cleanupManagement(ctx context.Context, client *http.Client, bootstrap, account, id string) bool {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.deleteAccountToken(cleanup, client, bootstrap, account, id) == nil
}
