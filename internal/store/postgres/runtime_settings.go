package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/afreidah/s3-orchestrator/internal/store/postgres/sqlc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type corsConnectionKey struct{}

// CORS policy, provider readback and placement state share the lock holder's
// connection, including when the pool has only one connection.
func (s *Store) settingsConn(ctx context.Context) db.DBTX {
	if conn, ok := ctx.Value(corsConnectionKey{}).(*pgxpool.Conn); ok {
		return conn
	}
	return s.pool
}

func (s *Store) GetRuntimeSetting(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.settingsConn(ctx).QueryRow(ctx,
		`SELECT setting_value FROM runtime_settings WHERE setting_key=$1`, strings.TrimSpace(key),
	).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get runtime setting: %w", err)
	}
	return value, true, nil
}

// CompareAndSwapRuntimeSetting creates an absent setting or replaces the exact observed value.
func (s *Store) CompareAndSwapRuntimeSetting(ctx context.Context, key, previous, value string) (bool, error) {
	var tag pgconn.CommandTag
	var err error
	if previous == "" {
		tag, err = s.settingsConn(ctx).Exec(ctx, `INSERT INTO runtime_settings(setting_key,setting_value) VALUES ($1,$2) ON CONFLICT (setting_key) DO NOTHING`, key, value)
	} else {
		tag, err = s.settingsConn(ctx).Exec(ctx, `UPDATE runtime_settings SET setting_value=$3, updated_at=NOW() WHERE setting_key=$1 AND setting_value=$2`, key, previous, value)
	}
	return tag.RowsAffected() == 1, err
}

func (s *Store) SetRuntimeSetting(ctx context.Context, key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("runtime setting key is required")
	}
	_, err := s.settingsConn(ctx).Exec(ctx, `
		INSERT INTO runtime_settings (setting_key, setting_value)
		VALUES ($1, $2)
		ON CONFLICT (setting_key) DO UPDATE
		SET setting_value=EXCLUDED.setting_value, updated_at=NOW()`, key, value)
	if err != nil {
		return fmt.Errorf("set runtime setting: %w", err)
	}
	return nil
}
