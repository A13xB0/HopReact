package weather

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// ClimateYears is how many past years the outlook replays.
const ClimateYears = 10

// archiveLag is how far behind today Open-Meteo's archive runs.
const archiveLag = 7 * 24 * time.Hour

// climatePad is how much more than asked for is fetched per year, so the
// outlook's window can move on for weeks before it needs another fetch.
const climatePad = 45 * 24 * time.Hour

// FetchArchive gets past hourly weather for a grid square from Open-Meteo's
// historical archive.
func (c *Client) FetchArchive(ctx context.Context, cell Cell, from, to time.Time) ([]Hour, error) {
	q := url.Values{}
	q.Set("latitude", fmt.Sprintf("%.1f", cell.Lat))
	q.Set("longitude", fmt.Sprintf("%.1f", cell.Lon))
	q.Set("hourly", "temperature_2m,cloud_cover,shortwave_radiation")
	q.Set("start_date", from.UTC().Format("2006-01-02"))
	q.Set("end_date", to.UTC().Format("2006-01-02"))
	q.Set("timezone", "GMT")
	q.Set("timeformat", "unixtime")
	u := strings.TrimRight(c.BaseURL, "/") + "/v1/archive?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "HopReact (battery analysis)")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("weather archive: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("weather archive: status %d", resp.StatusCode)
	}
	var raw struct {
		Hourly struct {
			Time  []int64    `json:"time"`
			Temp  []*float64 `json:"temperature_2m"`
			Cloud []*float64 `json:"cloud_cover"`
			Sun   []*float64 `json:"shortwave_radiation"`
		} `json:"hourly"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("weather archive: decoding: %w", err)
	}
	h := raw.Hourly
	if len(h.Temp) != len(h.Time) || len(h.Cloud) != len(h.Time) || len(h.Sun) != len(h.Time) {
		return nil, errors.New("weather archive: hourly series differ in length")
	}
	out := make([]Hour, 0, len(h.Time))
	for i, t := range h.Time {
		if h.Temp[i] == nil || h.Cloud[i] == nil || h.Sun[i] == nil {
			continue
		}
		// Stamped like the forecast: sunshine is the mean of the hour before.
		out = append(out, Hour{At: time.Unix(t, 0).UTC(), TempC: *h.Temp[i], CloudPct: *h.Cloud[i], SunWm2: *h.Sun[i]})
	}
	return out, nil
}

// ClimateCache stores past years' weather per grid square.
type ClimateCache interface {
	ClimateHours(ctx context.Context, cell string, from, to time.Time) ([]Hour, error)
	// ClimateCovered says which stretch of a square's archive is stored.
	ClimateCovered(ctx context.Context, cell string, year int) (from, to time.Time, ok bool, err error)
	SaveClimate(ctx context.Context, cell string, year int, hours []Hour, from, to time.Time) error
}

// Climate gives the weather of past years over a coming window, so a
// battery can be run through what the same weeks have been like before.
type Climate struct {
	Client     *Client
	Cache      ClimateCache
	Now        func() time.Time
	RetryAfter time.Duration

	mu     sync.Mutex
	cells  map[string]*sync.Mutex
	failed map[string]time.Time
}

// PastYear is one past year's weather, moved forward onto the coming dates.
type PastYear struct {
	Year  int // the year the window started in
	Hours []Hour
}

// Years returns up to ClimateYears past years of hourly weather for the
// window from..to at a position, each shifted onto that window's dates.
func (c *Climate) Years(ctx context.Context, lat, lon float64, from, to time.Time) ([]PastYear, error) {
	cell := CellFor(lat, lon)
	key := cell.Key()
	lock := c.cellLock(key)
	lock.Lock()
	defer lock.Unlock()

	now := c.now()
	type job struct {
		k, year        int
		pf, pt, ff, ft time.Time
		hours          []Hour
		err            error
	}
	var jobs, ready []*job
	for k := 1; k <= ClimateYears; k++ {
		pf, pt := from.AddDate(-k, 0, 0), to.AddDate(-k, 0, 0)
		if pt.After(now.Add(-archiveLag)) {
			continue
		}
		j := &job{k: k, year: pf.Year(), pf: pf, pt: pt}
		ready = append(ready, j)
		cf, ct, ok, err := c.Cache.ClimateCovered(ctx, key, j.year)
		if err != nil {
			return nil, err
		}
		if ok && !pf.Before(cf) && !pt.After(ct) {
			continue
		}
		j.ff, j.ft = pf, minTime(pt.Add(climatePad), now.Add(-archiveLag))
		if ok && !j.ff.After(ct) && !j.ft.Before(cf) {
			// The stored stretch grows rather than being replaced.
			j.ff, j.ft = minTime(j.ff, cf), maxTime(j.ft, ct)
		}
		jobs = append(jobs, j)
	}
	var firstErr error
	if len(jobs) > 0 {
		if t, bad := c.failedAt(key); bad && now.Sub(t) < c.retryAfter() {
			firstErr = ErrUnavailable
		} else {
			// A few at a time: polite to the archive, and ten one after
			// another took nearly 20 seconds.
			var wg sync.WaitGroup
			sem := make(chan struct{}, 4)
			for _, j := range jobs {
				wg.Add(1)
				go func(j *job) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					j.hours, j.err = c.Client.FetchArchive(ctx, cell, j.ff, j.ft)
				}(j)
			}
			wg.Wait()
			for _, j := range jobs {
				if j.err != nil {
					// A caller giving up isn't the archive failing.
					if ctx.Err() == nil {
						c.markFailed(key, now)
					}
					if firstErr == nil {
						firstErr = j.err
					}
					continue
				}
				if err := c.Cache.SaveClimate(ctx, key, j.year, j.hours, j.ff, j.ft); err != nil {
					return nil, err
				}
			}
		}
	}
	fetched := map[*job]bool{}
	for _, j := range jobs {
		fetched[j] = j.err == nil && j.hours != nil
	}
	var out []PastYear
	for _, j := range ready {
		if needed, ok := fetched[j]; ok && !needed {
			continue // its fetch failed or was skipped
		}
		pf, pt, year, k := j.pf, j.pt, j.year, j.k
		hours, err := c.Cache.ClimateHours(ctx, key, pf, pt)
		if err != nil {
			return nil, err
		}
		out = append(out, PastYear{Year: year, Hours: shift(hours, k)})
	}
	if len(out) == 0 {
		if firstErr == nil {
			firstErr = ErrUnavailable
		}
		return nil, firstErr
	}
	return out, nil
}

// shift moves past hours forward k years, dropping any that collide (29
// February moves onto 1 March).
func shift(hours []Hour, k int) []Hour {
	out := make([]Hour, 0, len(hours))
	seen := map[int64]bool{}
	for _, h := range hours {
		h.At = h.At.AddDate(k, 0, 0)
		if seen[h.At.Unix()] {
			continue
		}
		seen[h.At.Unix()] = true
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func (c *Climate) cellLock(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cells == nil {
		c.cells = map[string]*sync.Mutex{}
	}
	if c.cells[key] == nil {
		c.cells[key] = &sync.Mutex{}
	}
	return c.cells[key]
}

func (c *Climate) failedAt(key string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.failed[key]
	return t, ok
}

func (c *Climate) markFailed(key string, t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed == nil {
		c.failed = map[string]time.Time{}
	}
	c.failed[key] = t
}

func (c *Climate) now() time.Time {
	if c.Now == nil {
		return time.Now().UTC()
	}
	return c.Now().UTC()
}

func (c *Climate) retryAfter() time.Duration {
	if c.RetryAfter <= 0 {
		return 10 * time.Minute
	}
	return c.RetryAfter
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
