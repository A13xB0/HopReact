package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"hopreact/internal/weather"
)

// ClimateHours returns a grid square's stored past hours between from and to.
func (s *Store) ClimateHours(ctx context.Context, cell string, from, to time.Time) ([]weather.Hour, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT at, temp_c, cloud_pct, sun_wm2 FROM climate_hours
		WHERE cell = ? AND at >= ? AND at <= ? ORDER BY at`, cell, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []weather.Hour
	for rows.Next() {
		var h weather.Hour
		var at int64
		if err := rows.Scan(&at, &h.TempC, &h.CloudPct, &h.SunWm2); err != nil {
			return nil, err
		}
		h.At = time.Unix(at, 0).UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

// ClimateCovered says which stretch of a year's archive is stored.
func (s *Store) ClimateCovered(ctx context.Context, cell string, year int) (time.Time, time.Time, bool, error) {
	var from, to int64
	err := s.read.QueryRowContext(ctx,
		`SELECT from_at, to_at FROM climate_coverage WHERE cell = ? AND year = ?`, cell, year).Scan(&from, &to)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	return time.Unix(from, 0).UTC(), time.Unix(to, 0).UTC(), true, nil
}

// SaveClimate stores past hours and records the stretch now covered.
func (s *Store) SaveClimate(ctx context.Context, cell string, year int, hours []weather.Hour, from, to time.Time) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR REPLACE INTO climate_hours (cell, at, temp_c, cloud_pct, sun_wm2) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, h := range hours {
		if _, err := stmt.ExecContext(ctx, cell, h.At.Unix(), h.TempC, h.CloudPct, h.SunWm2); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO climate_coverage (cell, year, from_at, to_at) VALUES (?,?,?,?)
		ON CONFLICT(cell, year) DO UPDATE SET from_at = excluded.from_at, to_at = excluded.to_at`,
		cell, year, from.Unix(), to.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}
