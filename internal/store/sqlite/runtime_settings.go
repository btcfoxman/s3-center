package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func (s *Store) GetRuntimeSetting(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx,
		`SELECT setting_value FROM runtime_settings WHERE setting_key=?`, strings.TrimSpace(key),
	).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get runtime setting: %w", err)
	}
	return value, true, nil
}

// CompareAndSwapRuntimeSetting creates an absent setting or replaces the exact observed value.
func (s *Store) CompareAndSwapRuntimeSetting(ctx context.Context, key, previous, value string) (bool, error) {
	var result sql.Result
	var err error
	if previous == "" {
		result, err = s.db.ExecContext(ctx, `INSERT INTO runtime_settings(setting_key,setting_value) VALUES (?,?) ON CONFLICT(setting_key) DO NOTHING`, key, value)
	} else {
		result, err = s.db.ExecContext(ctx, `UPDATE runtime_settings SET setting_value=?,updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE setting_key=? AND setting_value=?`, value, key, previous)
	}
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Store) SetRuntimeSetting(ctx context.Context, key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("runtime setting key is required")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runtime_settings (setting_key, setting_value)
		VALUES (?, ?)
		ON CONFLICT(setting_key) DO UPDATE SET
			setting_value=excluded.setting_value,
			updated_at=strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`, key, value)
	if err != nil {
		return fmt.Errorf("set runtime setting: %w", err)
	}
	return nil
}
