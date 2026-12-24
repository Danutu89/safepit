package store

import (
	"context"
	"database/sql"
	"errors"
)

// GetSetting returns the value saved under key, or ErrNotFound.
func (s *SQL) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.queryRow(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

// SetSettingIfAbsent inserts key only when absent and reports whether this
// call created it.
func (s *SQL) SetSettingIfAbsent(ctx context.Context, key, value string) (bool, error) {
	res, err := s.exec(ctx, "INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO NOTHING", key, value)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// SetSetting inserts or overwrites key.
func (s *SQL) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.exec(ctx, "INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// SwapSetting replaces value only if it is still oldValue.
func (s *SQL) SwapSetting(ctx context.Context, key, oldValue, newValue string) (bool, error) {
	res, err := s.exec(ctx, "UPDATE settings SET value = ? WHERE key = ? AND value = ?", newValue, key, oldValue)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

var _ SettingsStore = (*SQL)(nil)
