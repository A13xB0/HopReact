package batteryanalysis

import (
	"fmt"
	"math"
	"sort"
	"time"

	"hopreact/internal/alert"
	"hopreact/internal/batteryview"
	"hopreact/internal/weather"
)

// OutlookDays is how far ahead the outlook runs.
const OutlookDays = 90

// Outlook is where the battery could be over the coming months: the
// repeater run hour by hour through the weather forecast for as far as it
// goes, then through each of several past years' weather for the same
// weeks, each with a cautious, a middling and a generous view of its panel.
// The spread of those runs is the honest answer to "when will it run out".
type Outlook struct {
	Start   time.Time
	StartMV int
	Until   time.Time
	Runs    int
	Years   int
	// FitDays is how many days of this repeater's history the outlook
	// learned from. More days, narrower answers.
	FitDays int
	Levels  []LevelOutlook
	// Band is each day's likely dawn low: the middle run and the range
	// holding four runs in five.
	Band []OutlookDay
}

// LevelOutlook is when the runs reach one level.
type LevelOutlook struct {
	Name string // "low", "critical" or "shut off"
	MV   int
	// Reached counts the runs that got there within the outlook.
	Reached int
	// Early, Mid and Late are the 10th, 50th and 90th percentile dates,
	// counting a run that never got there as later than any. Zero means
	// "not within the outlook".
	Early, Mid, Late time.Time
}

// OutlookDay is one day of the band.
type OutlookDay struct {
	Day                  time.Time
	LowMV, MidMV, HighMV float64
}

// Outlook runs the battery forward. forecast is the weather forecast,
// years each past year's weather moved onto the coming dates. Nil without a
// fit, or with no past years to run through.
func (r Result) Outlook(forecast []weather.Hour, years []weather.PastYear, lv alert.BatteryLevels, loc *time.Location) *Outlook {
	if r.Fit == nil || r.Unmodelled() || r.LatestAt.IsZero() || r.age > maxStartAge || len(years) == 0 {
		return nil
	}
	if loc == nil {
		loc = time.UTC
	}
	start := r.LatestAt
	until := start.Add(OutlookDays * 24 * time.Hour)
	// The forecast is better than any past year while it lasts.
	var fc []weather.Hour
	fcEnd := start
	for _, h := range forecast {
		if h.At.After(start) && !h.At.After(until) {
			fc = append(fc, h)
			if h.At.After(fcEnd) {
				fcEnd = h.At
			}
		}
	}
	slopes := []float64{r.Fit.SlopePctPerKWh}
	if s := r.Fit.SlopeSpread; s > 0 {
		// Never so cautious that the panel gives nothing at all.
		slopes = append(slopes, math.Max(r.Fit.SlopePctPerKWh*0.25, r.Fit.SlopePctPerKWh-s), r.Fit.SlopePctPerKWh+s)
	}
	levels := []LevelOutlook{
		{Name: "low", MV: lv.LowMV}, {Name: "critical", MV: lv.CriticalMV}, {Name: "shut off", MV: batteryview.ShutOffMV},
	}
	reached := make([][]time.Time, len(levels))
	nDays := OutlookDays + 1
	daily := make([][]float64, nDays) // each day's dawn low, per run
	day0 := midnight(start, loc)

	top := SoC(float64(r.CeilingMV))
	for _, y := range years {
		hours := append([]weather.Hour(nil), fc...)
		for _, h := range y.Hours {
			if h.At.After(fcEnd) && !h.At.After(until) {
				hours = append(hours, h)
			}
		}
		sort.Slice(hours, func(i, j int) bool { return hours[i].At.Before(hours[j].At) })
		if len(hours) == 0 || until.Sub(hours[len(hours)-1].At) > 48*time.Hour {
			continue // this year's weather doesn't reach far enough
		}
		for _, m := range slopes {
			f := r.Fit.withSlope(m)
			pct := SoC(float64(r.LatestMV))
			hit := make([]time.Time, len(levels))
			low := make([]float64, nDays)
			for i := range low {
				low[i] = math.Inf(1)
			}
			last := start
			for _, h := range hours {
				gap := h.At.Sub(last).Hours()
				last = h.At
				usable := h.SunWm2 / 1000 * math.Min(gap, 1)
				if r.cold.frozen(h) {
					usable = 0
				}
				pct = math.Max(0, math.Min(top, pct+f.InterceptPct/24*gap+f.SlopePctPerKWh*usable))
				mv := VoltsFor(pct)
				for i, l := range levels {
					if hit[i].IsZero() && l.MV > 0 && mv < float64(l.MV) {
						hit[i] = h.At
					}
				}
				if d := int(midnight(h.At, loc).Sub(day0).Hours()/24 + 0.5); d >= 0 && d < nDays {
					low[d] = math.Min(low[d], mv)
				}
			}
			for i := range levels {
				reached[i] = append(reached[i], hit[i])
			}
			for d, v := range low {
				if !math.IsInf(v, 1) {
					daily[d] = append(daily[d], v)
				}
			}
		}
	}
	runs := len(reached[0])
	if runs == 0 {
		return nil
	}
	o := &Outlook{Start: start, StartMV: r.LatestMV, Until: until, Runs: runs, Years: runs / len(slopes), FitDays: r.Fit.Days}
	for i, l := range levels {
		if l.MV <= 0 || r.LatestMV < l.MV {
			continue // already below it, or no such level
		}
		l.Early, l.Mid, l.Late = percentileDates(reached[i], 0.1), percentileDates(reached[i], 0.5), percentileDates(reached[i], 0.9)
		for _, t := range reached[i] {
			if !t.IsZero() {
				l.Reached++
			}
		}
		o.Levels = append(o.Levels, l)
	}
	for d, v := range daily {
		if len(v) == 0 {
			continue
		}
		o.Band = append(o.Band, OutlookDay{Day: day0.AddDate(0, 0, d),
			LowMV: quantile(v, 0.1), MidMV: quantile(v, 0.5), HighMV: quantile(v, 0.9)})
	}
	return o
}

func midnight(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
}

// percentileDates is the q-th percentile of dates, with zero (never) as the
// latest of all. Zero back means the percentile falls on "never".
func percentileDates(ts []time.Time, q float64) time.Time {
	s := append([]time.Time(nil), ts...)
	sort.Slice(s, func(i, j int) bool {
		switch {
		case s[i].IsZero():
			return false
		case s[j].IsZero():
			return true
		}
		return s[i].Before(s[j])
	})
	i := int(math.Round(q * float64(len(s)-1)))
	return s[i]
}

// Text is one level's outlook as a sentence.
func (l LevelOutlook) Text(runs int, loc *time.Location) string {
	name := "shut off"
	if l.Name != "shut off" {
		name = fmt.Sprintf("go %s (%s)", l.Name, batteryview.Volts(l.MV))
	}
	d := func(t time.Time) string { return t.In(locOr(loc)).Format("2 Jan") }
	switch {
	case l.Reached == 0:
		return fmt.Sprintf("Shouldn't %s in the next 3 months: it didn't in any of %d runs.", name, runs)
	case l.Mid.IsZero():
		return fmt.Sprintf("Unlikely to %s in the next 3 months: it did in %d of %d runs, the earliest around %s.", name, l.Reached, runs, d(l.Early))
	case l.Late.IsZero():
		return fmt.Sprintf("Likely to %s around %s, from %s or later than 3 months.", name, d(l.Mid), d(l.Early))
	case l.Early.Equal(l.Late) || d(l.Early) == d(l.Late):
		return fmt.Sprintf("Likely to %s around %s.", name, d(l.Mid))
	}
	return fmt.Sprintf("Likely to %s around %s, most likely between %s and %s.", name, d(l.Mid), d(l.Early), d(l.Late))
}

// Confidence says how far to trust the outlook, from how much history it
// learned from.
func (o *Outlook) Confidence() string {
	switch {
	case o.FitDays >= 21:
		return "Good: learned from " + fmt.Sprint(o.FitDays) + " days of this repeater"
	case o.FitDays >= 10:
		return "Fair: learned from " + fmt.Sprint(o.FitDays) + " days of this repeater, and gets sharper as more come in"
	}
	return "Rough: learned from only " + fmt.Sprint(o.FitDays) + " days of this repeater, and gets sharper as more come in"
}
