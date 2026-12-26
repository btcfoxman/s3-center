package core

import (
	"context"
	"errors"
	"slices"
)

// Only control API requests carry a scope. An empty scope denies every backend.
type StorageScope struct {
	Owner          string
	LegacySessions bool // Only pre-pool, unbound policies retain access to untagged uploads.
	Backends       []string
}
type storageScopeKey struct{}

var ErrOutsidePool = errors.New("resource outside authorized storage pool")

func WithScope(ctx context.Context, s *StorageScope) context.Context {
	return context.WithValue(ctx, storageScopeKey{}, s)
}
func Scope(ctx context.Context) *StorageScope {
	s, _ := ctx.Value(storageScopeKey{}).(*StorageScope)
	return s
}
func (s *StorageScope) Allows(name string) bool { return s == nil || slices.Contains(s.Backends, name) }
