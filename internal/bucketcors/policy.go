// Package bucketcors applies shared CORS rules to actual storage buckets.
package bucketcors

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func provider(t Target) string {
	if p, ok := t.(interface{ ProviderName() string }); ok {
		return p.ProviderName()
	}
	return ""
}
func (s *Service) ForProvider(key string) *Service { v := *s; v.provider = key; return &v }
func (s *Service) key() string {
	if s.provider != "" {
		return policyKey + "." + s.provider
	}
	return policyKey
}
func (s *Service) Effective(ctx context.Context, t Target) (Policy, error) {
	p, e := s.ForProvider("").Policy(ctx)
	if e != nil || provider(t) == "" {
		return p, e
	}
	return s.withProvider(ctx, p, provider(t))
}

func (s *Service) withProvider(ctx context.Context, base Policy, vendor string) (Policy, error) {
	if vendor == "" {
		return base, nil
	}
	p := base
	local, e := s.ForProvider(vendor).Policy(ctx)
	if e != nil {
		return p, e
	}
	// Shared rules created by R2-only releases may name just the S3 upload marker.
	// Adapt the equivalent vendor header without changing stored or bucket-local rules.
	if vendor == "aliyun_oss" || vendor == "tencent_cos" {
		marker := "x-oss-meta-upload-id"
		if vendor == "tencent_cos" {
			marker = "x-cos-meta-upload-id"
		}
		p.Rules = slices.Clone(base.Rules)
		for i, rule := range p.Rules {
			has := func(name string) bool {
				return slices.ContainsFunc(rule.AllowedHeaders, func(h string) bool { return strings.EqualFold(h, name) })
			}
			if slices.Contains(rule.AllowedMethods, "PUT") && has("x-amz-meta-upload-id") && !has("*") && !has(marker) {
				p.Rules[i].AllowedHeaders = append(slices.Clone(rule.AllowedHeaders), marker)
			}
		}
	}
	if len(local.Rules)+len(local.Retired) > 0 {
		p.Rules = slices.Concat(p.Rules, local.Rules)
		p.Retired = slices.Concat(p.Retired, local.Retired)
		p.Revision += "." + local.Revision
	}
	return p, nil
}

// OSS has no rule IDs. Recover only exact matches of rules we actually wrote.
func (s *Service) RestoreIDs(ctx context.Context, t Target, rules []types.CORSRule) error {
	if provider(t) != "aliyun_oss" {
		return nil
	}
	raw, ok, e := s.Store.GetRuntimeSetting(ctx, "bucket_cors.owned."+targetKey(t))
	if e != nil || !ok {
		return e
	}
	var prior []types.CORSRule
	if e = json.Unmarshal([]byte(raw), &prior); e != nil {
		return e
	}
	for _, r := range prior {
		if r.ID == nil {
			continue
		}
		for i, v := range rules {
			if v.ID == nil && sameRule(r, v) {
				rules[i].ID = r.ID
				break
			}
		}
	}
	return nil
}
func (s *Service) RememberIDs(ctx context.Context, t Target, rules []types.CORSRule) error {
	if provider(t) != "aliyun_oss" {
		return nil
	}
	raw, _ := json.Marshal(rules)
	return s.Store.SetRuntimeSetting(ctx, "bucket_cors.owned."+targetKey(t), string(raw))
}

const policyKey = "bucket_cors.shared_policy.v1"

var ErrConflict = errors.New("共享规则已更改或正在同步，请重试")
var ErrNotReady = errors.New("没有已验证共享 CORS 规则的可写存储桶")

type Target interface {
	CORSIdentity() string
	CORSBucket() string
	ReadCORS(context.Context, string) ([]types.CORSRule, error)
	WriteCORS(context.Context, string, []types.CORSRule) error
}

func TargetOf(be backend.ObjectBackend) (Target, bool) {
	if w, ok := be.(interface{ Unwrap() backend.ObjectBackend }); ok {
		be = w.Unwrap()
	}
	t, ok := be.(Target)
	return t, ok
}

type Fleet interface {
	BackendOrder() []string
	GetBackend(string) (backend.ObjectBackend, error)
}
type Store interface {
	core.RuntimeSettingsStore
	core.AdvisoryLocker
	CompareAndSwapRuntimeSetting(context.Context, string, string, string) (bool, error)
}
type Service struct {
	provider string
	Store    Store
	Fleet    Fleet
}
type Policy struct {
	Rules    []types.CORSRule `json:"rules"`
	Retired  []string         `json:"retired,omitempty"`
	Revision string           `json:"revision,omitempty"`
}

func (s *Service) load(ctx context.Context) (Policy, string, error) {
	raw, _, err := s.Store.GetRuntimeSetting(ctx, s.key())
	p := Policy{Rules: []types.CORSRule{}}
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &p)
		for _, rule := range p.Rules {
			if rule.ID == nil || *rule.ID == "" {
				return Policy{}, raw, errors.New("已保存的共享规则缺少 ID")
			}
		}
	}
	p.Revision = fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	return p, raw, err
}
func (s *Service) Policy(ctx context.Context) (Policy, error) {
	p, _, err := s.load(ctx)
	return p, err
}
func (s *Service) Change(ctx context.Context, action string, index *int, rule types.CORSRule, revision string) error {
	return s.locked(ctx, func(ctx context.Context) error { return s.changeLocked(ctx, action, index, rule, revision) })
}
func (s *Service) locked(ctx context.Context, fn func(context.Context) error) error {
	acquired, err := s.Store.WithAdvisoryLock(ctx, core.LockBucketCORS, fn)
	if err == nil && !acquired {
		return ErrConflict
	}
	return err
}
func (s *Service) changeLocked(ctx context.Context, action string, index *int, rule types.CORSRule, revision string) error {
	p, raw, err := s.load(ctx)
	if err != nil {
		return err
	}
	if revision != p.Revision {
		return ErrConflict
	}
	switch action {
	case "create":
		if len(p.Rules) >= 100 {
			return errors.New("共享规则最多 100 条")
		}
		id := "s3center-" + rand.Text()
		rule.ID = &id
		p.Rules = append(p.Rules, rule)
	case "update", "delete":
		if index == nil || *index < 0 || *index >= len(p.Rules) {
			return ErrConflict
		}
		id := p.Rules[*index].ID
		if action == "delete" {
			p.Retired = append(p.Retired, *id)
			p.Rules = slices.Delete(p.Rules, *index, *index+1)
		} else {
			rule.ID = id
			p.Rules[*index] = rule
		}
	default:
		return errors.New("未知共享规则操作")
	}
	p.Revision = ""
	encoded, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ok, err := s.Store.CompareAndSwapRuntimeSetting(ctx, s.key(), raw, string(encoded))
	if err == nil && !ok {
		return ErrConflict
	}
	return err
}

func sorted(values []string, fold bool) []string {
	out := slices.Clone(values)
	if fold {
		for i, v := range out {
			out[i] = strings.ToLower(v)
		}
	}
	slices.Sort(out)
	return out
}
func sameRule(a, b types.CORSRule) bool {
	age := func(v *int32) int32 {
		if v == nil {
			return 0
		}
		return *v
	}
	return age(a.MaxAgeSeconds) == age(b.MaxAgeSeconds) &&
		slices.Equal(sorted(a.AllowedOrigins, false), sorted(b.AllowedOrigins, false)) &&
		slices.Equal(sorted(a.AllowedMethods, false), sorted(b.AllowedMethods, false)) &&
		slices.Equal(sorted(a.AllowedHeaders, true), sorted(b.AllowedHeaders, true)) &&
		slices.Equal(sorted(a.ExposeHeaders, true), sorted(b.ExposeHeaders, true))
}
func equalRules(a, b []types.CORSRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i, r := range a {
		other := b[i]
		if (r.ID == nil) != (other.ID == nil) || (r.ID != nil && *r.ID != *other.ID) || !sameRule(r, other) {
			return false
		}
	}
	return true
}

// Merge retains bucket-local rules and their order. An equivalent local rule
// stays local, including after the shared rule is retired.
func Merge(current []types.CORSRule, p Policy) []types.CORSRule {
	owned := make(map[string]bool)
	for _, r := range p.Rules {
		owned[*r.ID] = true
	}
	for _, id := range p.Retired {
		owned[id] = true
	}
	local := make([]types.CORSRule, 0, len(current))
	for _, r := range current {
		if r.ID == nil || !owned[*r.ID] {
			local = append(local, r)
		}
	}
	result := make([]types.CORSRule, 0, len(local)+len(p.Rules))
	for _, desired := range p.Rules {
		// A provider rule and a global copy can apply to the same bucket.
		matches := func(r types.CORSRule) bool { return sameRule(r, desired) }
		if !slices.ContainsFunc(local, matches) && !slices.ContainsFunc(result, matches) {
			result = append(result, desired)
		}
	}
	return append(result, local...)
}

type Status struct {
	Name       string `json:"name,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	State      string `json:"state"`
	Revision   string `json:"revision,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`
}

func targetKey(t Target) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(t.CORSIdentity()))) }
func (s *Service) status(ctx context.Context, t Target, p Policy) Status {
	result := Status{State: "pending"}
	raw, ok, err := s.Store.GetRuntimeSetting(ctx, "bucket_cors.sync."+targetKey(t))
	if err == nil && ok {
		var prior Status
		if json.Unmarshal([]byte(raw), &prior) == nil && prior.Revision == p.Revision {
			return prior
		}
	}
	return result
}
func (s *Service) Targets(ctx context.Context, p Policy) []Status {
	list := []Status{}
	for _, name := range s.Fleet.BackendOrder() {
		be, err := s.Fleet.GetBackend(name)
		if err != nil {
			continue
		}
		t, ok := TargetOf(be)
		if !ok {
			continue
		}
		if s.provider != "" && provider(t) != s.provider {
			continue
		}
		effective, e := s.Effective(ctx, t)
		if e != nil {
			continue
		}
		st := s.status(ctx, t, effective)
		st.Name, st.Bucket = name, t.CORSBucket()
		list = append(list, st)
	}
	return list
}

// Eligible applies only to new direct-upload placement. Existing reads and
// idempotent upload sessions continue using their original backend.
func (s *Service) Eligible(ctx context.Context, candidates []string) ([]string, error) {

	base, err := s.ForProvider("").Policy(ctx)
	if err != nil {
		return nil, err
	}
	byProvider := map[string]Policy{"": base}
	eligible := make([]string, 0, len(candidates))
	for _, name := range candidates {
		be, err := s.Fleet.GetBackend(name)
		if err != nil {
			continue
		}
		t, ok := TargetOf(be)
		if !ok {
			if len(base.Rules) == 0 {
				eligible = append(eligible, name)
			}
			continue
		}
		vendor := provider(t)
		p, found := byProvider[vendor]
		if !found {
			p, err = s.withProvider(ctx, base, vendor)
			if err != nil {
				return nil, err
			}
			byProvider[vendor] = p
		}
		if len(p.Rules) == 0 {
			eligible = append(eligible, name)
			continue
		}
		state := s.status(ctx, t, p).State
		if state == "verified" || state == "browser_verified" {
			eligible = append(eligible, name)
			continue
		}
		// A provider snapshot may predate sharing an already-existing local rule.
		// It can cover initial placement while reconciliation is in progress.
		if state == "pending" {
			raw, found, err := s.Store.GetRuntimeSetting(ctx, "bucket_cors."+targetKey(t))
			var prior struct {
				Rules    []types.CORSRule `json:"rules"`
				Observed string           `json:"observed_at"`
			}
			if err == nil && found && json.Unmarshal([]byte(raw), &prior) == nil && prior.Observed != "" && equalRules(prior.Rules, Merge(prior.Rules, p)) {
				eligible = append(eligible, name)
			}
		}
	}
	return eligible, nil
}

// Sync performs read/merge/write/read under the same lock as per-bucket edits.
// A failed verification leaves the target eligible for retry.
func (s *Service) Sync(ctx context.Context, t Target, token string, force bool) error {
	return s.locked(ctx, func(ctx context.Context) error { return s.syncLocked(ctx, t, token, force) })
}
func (s *Service) syncLocked(ctx context.Context, t Target, token string, force bool) error {
	p, err := s.Effective(ctx, t)
	if err != nil {
		return err
	}
	if len(p.Rules)+len(p.Retired) == 0 {
		return nil
	}
	previous := s.status(ctx, t, p)
	if !force && (previous.State == "verified" || previous.State == "browser_verified") {
		return nil
	}
	var actual []types.CORSRule
	var observed string
	err = func() error {
		var readErr error
		actual, readErr = t.ReadCORS(ctx, token)
		if readErr != nil {
			return readErr
		}
		if e := s.RestoreIDs(ctx, t, actual); e != nil {
			return e
		}
		merged := Merge(actual, p)
		if !equalRules(actual, merged) {
			if len(merged) > 100 {
				return errors.New("合并后超过存储桶的 100 条规则上限")
			}
			if writeErr := t.WriteCORS(ctx, token, merged); writeErr != nil {
				return writeErr
			}
			if e := s.RememberIDs(ctx, t, merged); e != nil {
				return e
			}
			actual, readErr = t.ReadCORS(ctx, token)
			if e := s.RestoreIDs(ctx, t, actual); e != nil {
				return e
			}
			if readErr != nil {
				return readErr
			}
			if !equalRules(actual, merged) {
				return errors.New("存储桶回读的 CORS 规则与预期不同")
			}
		}
		observed = time.Now().UTC().Format(time.RFC3339Nano)
		return nil
	}()
	st := Status{State: "verified", Revision: p.Revision, ObservedAt: observed}
	if errors.Is(err, backend.ErrCORSAccess) {
		st.State = "authorization_required"
		if token == "" && len(p.Retired) == 0 {
			if reader, ok := t.(interface {
				CheckBrowserReads(context.Context, []types.CORSRule) bool
			}); ok && reader.CheckBrowserReads(ctx, p.Rules) {
				st.State = "browser_verified"
				st.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
				err = nil
			}
		}
	} else if err != nil {
		st.State = "failed"
	}
	// Missing credentials for a later read cannot revoke evidence from an
	// authorized read of this same generation.
	if errors.Is(err, backend.ErrCORSAccess) && previous.State == "verified" {
		return err
	}
	if err == nil && st.State == "verified" {
		if actual == nil {
			actual = []types.CORSRule{}
		}
		data, _ := json.Marshal(map[string]any{"rules": actual, "observed_at": observed, "source": "snapshot"})
		if e := s.Store.SetRuntimeSetting(ctx, "bucket_cors."+targetKey(t), string(data)); e != nil {
			return e
		}
	}
	data, _ := json.Marshal(st)
	if e := s.Store.SetRuntimeSetting(ctx, "bucket_cors.sync."+targetKey(t), string(data)); e != nil {
		return errors.Join(err, e)
	}
	return err
}
func (s *Service) SyncFleet(ctx context.Context, force bool) {

	for _, name := range s.Fleet.BackendOrder() {
		if ctx.Err() != nil {
			return
		}
		be, err := s.Fleet.GetBackend(name)
		if err != nil {
			continue
		}
		if t, ok := TargetOf(be); ok && (s.provider == "" || provider(t) == s.provider) {
			attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
			_ = s.Sync(attempt, t, "", force)
			cancel()
		}
	}
}
func (s *Service) Run(ctx context.Context) error {
	timer := time.NewTicker(5 * time.Minute)
	defer timer.Stop()
	for {
		s.SyncFleet(ctx, false)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}
