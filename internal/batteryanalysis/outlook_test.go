package batteryanalysis

import (
	"math"
	"strings"
	"testing"
	"time"

	"hopreact/internal/sun"
	"hopreact/internal/weather"
)

// pastYears makes n years of weather over the outlook window, each a
// clear-sky day dimmed by cloud and set at an air temperature.
func pastYears(n int, cloud, airC float64) []weather.PastYear {
	var out []weather.PastYear
	for y := 0; y < n; y++ {
		var hs []weather.Hour
		for t := now.Truncate(time.Hour); t.Before(now.Add((OutlookDays + 2) * 24 * time.Hour)); t = t.Add(time.Hour) {
			el := sun.Elevation(t.Add(-30*time.Minute), lat, lon)
			w := 0.0
			if el > 0 {
				w = 900 * math.Pow(math.Sin(el*math.Pi/180), 1.15) * (1 - 0.75*cloud*cloud)
			}
			hs = append(hs, weather.Hour{At: t, SunWm2: w, CloudPct: cloud * 100, TempC: airC})
		}
		out = append(out, weather.PastYear{Year: 2016 + y, Hours: hs})
	}
	return out
}

// Clear winters last longer than grey ones. (Even a clear December day at
// 55°N gives less sun than this repeater needs, so both run down in the end.)
func TestOutlookBrightWintersLastLonger(t *testing.T) {
	s := simulate(3995, time.Time{})
	r := Analyse(input(s))
	bright := r.Outlook(s.hours, pastYears(10, 0.1, 8), levels, time.UTC)
	grey := r.Outlook(s.hours, pastYears(10, 0.8, 8), levels, time.UTC)
	if bright == nil || grey == nil || bright.Runs < 10 {
		t.Fatal("no outlook")
	}
	bl, gl := bright.Levels[0], grey.Levels[0]
	if gl.Mid.IsZero() || (!bl.Mid.IsZero() && !bl.Mid.After(gl.Mid)) {
		t.Fatalf("low: bright %v, grey %v", bl.Mid, gl.Mid)
	}
	if n := len(bright.Band); n < OutlookDays-1 {
		t.Fatalf("band has %d days", n)
	}
	for _, d := range bright.Band {
		if d.LowMV > d.MidMV || d.HighMV < d.MidMV {
			t.Fatalf("band out of order on %s", d.Day)
		}
	}
}

func TestOutlookText(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2026, 12, day, 6, 0, 0, 0, time.UTC) }
	for _, c := range []struct {
		l    LevelOutlook
		want string
	}{
		{LevelOutlook{Name: "shut off"}, "Shouldn't shut off in the next 3 months: it didn't in any of 30 runs."},
		{LevelOutlook{Name: "shut off", Reached: 4, Early: d(20)}, "Unlikely to shut off in the next 3 months: it did in 4 of 30 runs, the earliest around 20 Dec."},
		{LevelOutlook{Name: "low", MV: 3650, Reached: 20, Early: d(2), Mid: d(14)}, "Likely to go low (3.65 V) around 14 Dec, from 2 Dec or later than 3 months."},
		{LevelOutlook{Name: "shut off", Reached: 30, Early: d(2), Mid: d(14), Late: d(28)}, "Likely to shut off around 14 Dec, most likely between 2 Dec and 28 Dec."},
	} {
		if got := c.l.Text(30, time.UTC); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}

func TestOutlookDarkWintersShutOff(t *testing.T) {
	s := simulate(3995, time.Time{})
	r := Analyse(input(s))
	o := r.Outlook(s.hours, pastYears(10, 1.0, 8), levels, time.UTC)
	if o == nil {
		t.Fatal("no outlook")
	}
	var low, shut LevelOutlook
	for _, l := range o.Levels {
		switch l.Name {
		case "low":
			low = l
		case "shut off":
			shut = l
		}
	}
	if low.Reached != o.Runs || low.Mid.IsZero() || shut.Mid.IsZero() {
		t.Fatalf("overcast for 3 months should run it flat: low %+v shut %+v", low, shut)
	}
	if !low.Early.After(now) || low.Mid.Before(low.Early) || shut.Mid.Before(low.Mid) {
		t.Fatalf("dates out of order: low %+v shut %+v", low, shut)
	}
	if !strings.HasPrefix(shut.Text(o.Runs, time.UTC), "Likely to shut off around") {
		t.Fatalf("text %q", shut.Text(o.Runs, time.UTC))
	}
	// Frozen weeks are worse still: the same weather below freezing gives
	// no charge at all.
	frozen := r.Outlook(nil, pastYears(10, 0.6, -5), levels, time.UTC)
	warm := r.Outlook(nil, pastYears(10, 0.6, 5), levels, time.UTC)
	fs, ws := frozen.Levels[len(frozen.Levels)-1], warm.Levels[len(warm.Levels)-1]
	if fs.Mid.IsZero() || (!ws.Mid.IsZero() && !fs.Mid.Before(ws.Mid)) {
		t.Fatalf("frozen shut off %v should come before warm %v", fs.Mid, ws.Mid)
	}
}

func TestOutlookNeedsAFitAndYears(t *testing.T) {
	s := simulate(3995, time.Time{})
	in := input(s)
	in.Weather = nil
	if Analyse(in).Outlook(nil, pastYears(3, 0.5, 5), levels, time.UTC) != nil {
		t.Fatal("no fit, no outlook")
	}
	if Analyse(input(s)).Outlook(s.hours, nil, levels, time.UTC) != nil {
		t.Fatal("no past years, no outlook")
	}
}
