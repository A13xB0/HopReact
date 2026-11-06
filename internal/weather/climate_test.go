package weather

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type memClimate struct {
	h   map[string]map[int64]Hour
	cov map[string][2]time.Time
}

func (m *memClimate) ClimateHours(_ context.Context, cell string, from, to time.Time) ([]Hour, error) {
	var out []Hour
	for _, h := range m.h[cell] {
		if !h.At.Before(from) && !h.At.After(to) {
			out = append(out, h)
		}
	}
	return out, nil
}

func (m *memClimate) ClimateCovered(_ context.Context, cell string, year int) (time.Time, time.Time, bool, error) {
	c, ok := m.cov[fmt.Sprint(cell, year)]
	return c[0], c[1], ok, nil
}

func (m *memClimate) SaveClimate(_ context.Context, cell string, year int, hours []Hour, from, to time.Time) error {
	if m.h[cell] == nil {
		m.h[cell] = map[int64]Hour{}
	}
	for _, h := range hours {
		m.h[cell][h.At.Unix()] = h
	}
	m.cov[fmt.Sprint(cell, year)] = [2]time.Time{from, to}
	return nil
}

func archiveServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		from, _ := time.Parse("2006-01-02", r.URL.Query().Get("start_date"))
		to, _ := time.Parse("2006-01-02", r.URL.Query().Get("end_date"))
		var ts []int64
		var temp, cloud, sun []float64
		for tm := from; tm.Before(to.Add(24 * time.Hour)); tm = tm.Add(time.Hour) {
			ts = append(ts, tm.Unix())
			temp = append(temp, float64(tm.Year()-2000)) // tells the years apart
			cloud = append(cloud, 50)
			sun = append(sun, 100)
		}
		json.NewEncoder(w).Encode(map[string]any{"hourly": map[string]any{
			"time": ts, "temperature_2m": temp, "cloud_cover": cloud, "shortwave_radiation": sun}})
	}))
}

func TestClimateYears(t *testing.T) {
	var calls atomic.Int32
	srv := archiveServer(t, &calls)
	defer srv.Close()
	now := time.Date(2026, 11, 6, 20, 0, 0, 0, time.UTC)
	c := &Climate{Client: &Client{BaseURL: srv.URL}, Cache: &memClimate{map[string]map[int64]Hour{}, map[string][2]time.Time{}},
		Now: func() time.Time { return now }}
	from, to := now, now.Add(92*24*time.Hour)
	years, err := c.Years(context.Background(), 56.21, -3.31, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(years) != ClimateYears || calls.Load() != ClimateYears {
		t.Fatalf("%d years from %d fetches", len(years), calls.Load())
	}
	for _, y := range years {
		first, last := y.Hours[0], y.Hours[len(y.Hours)-1]
		if first.At.Before(from) || last.At.After(to) || to.Sub(last.At) > 2*time.Hour {
			t.Fatalf("year %d covers %s to %s, want it moved onto %s to %s", y.Year, first.At, last.At, from, to)
		}
		if int(first.TempC)+2000 != y.Year {
			t.Fatalf("year %d carries %d's weather", y.Year, int(first.TempC)+2000)
		}
	}
	// A week later the window has moved on, but the padding covers it.
	now = now.Add(7 * 24 * time.Hour)
	if _, err := c.Years(context.Background(), 56.21, -3.31, now, now.Add(92*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != ClimateYears {
		t.Fatalf("%d fetches; a week on should still come from the cache", calls.Load())
	}
}
