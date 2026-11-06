package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"strconv"
	"time"

	"hopreact/internal/alert"
	"hopreact/internal/batteryanalysis"
	"hopreact/internal/batteryview"
	"hopreact/internal/corescope"
	"hopreact/internal/poller"
	"hopreact/internal/store"
	"hopreact/internal/sun"
	"hopreact/internal/weather"
)

// analyseRanges are the ranges the page offers, in days. The longest is
// limited by how long CoreScope keeps readings.
var analyseRanges = []int{3, 7, 14, 30}

const defaultAnalyseDays = 7

// analysisView is everything the Analyse battery page shows.
type analysisView struct {
	WatchID int64
	Name    string
	Days    int
	Ranges  []analyseRange

	HasPosition bool
	Position    string
	// Notices explain anything missing: no position, weather unavailable,
	// CoreScope not answering.
	Notices []string

	Verdict  batteryanalysis.Verdict
	Figures  []figure
	Chart    template.HTML
	ChartSm  template.HTML
	HoverRaw string // JSON for the hover readout
	HasTemps bool

	Ledger      []ledgerRow
	Facts       []batteryanalysis.Fact
	Forecast    template.HTML
	ForecastTxt string
	Weather     bool // weather lines drawn
	Mains       bool
	// CanForecast is set when there's forecast weather to draw, and
	// ShowForecast when the person ticked the box.
	CanForecast  bool
	ShowForecast bool
	Projected    bool // a voltage projection was drawn
	// NoForecast says why there's no battery forecast, when there isn't.
	NoForecast string
	// Frozen is set when some sunny hours were or will be too cold to
	// charge in, and ExpTemp when the expected temperature ahead is drawn.
	Frozen, ExpTemp bool
	// Outlook is the 3-month outlook, or OutlookNote why there isn't one.
	Outlook     *outlookView
	OutlookNote string
}

type outlookView struct {
	Lines      []string
	Confidence string
	Chart      template.HTML
	Years      int
	Runs       int
}

// outlookWait is how long a page waits for past years' weather. The fetch
// carries on after, so the next view has it.
const outlookWait = 6 * time.Second

// fitWindow is how much history the break-even always learns from, whatever
// range is shown: the longest range, so every view forecasts from as much
// data as there is.
const fitWindow = 30

// forecastAhead is how far the chart's forecast reaches.
const forecastAhead = 5 * 24 * time.Hour

// ToggleQuery is the link that turns the forecast on or off. A link rather
// than a form, so it works without the page script.
func (a *analysisView) ToggleQuery() string {
	if a.ShowForecast {
		return fmt.Sprintf("?days=%d", a.Days)
	}
	return fmt.Sprintf("?days=%d&forecast=1", a.Days)
}

// RangeQuery is the query for a range chip, keeping the forecast choice.
func (a *analysisView) RangeQuery(days int) string {
	q := fmt.Sprintf("?days=%d", days)
	if a.ShowForecast {
		q += "&forecast=1"
	}
	return q
}

type analyseRange struct {
	Days int
	On   bool
}

type figure struct {
	Value, Label string
}

type ledgerRow struct {
	Day, Rise, Set, Daylight, Cloud, Sun string
	SunBar                               int // px
	Gain, Overnight, Net                 string
	GainClass, OvernightClass, NetClass  string
	Suspect                              bool
	// Frozen counts sunny hours too cold to charge in.
	Frozen int
}

// handleAnalyse shows one watch's battery against daylight and weather.
func (s *Server) handleAnalyse(w http.ResponseWriter, r *http.Request) {
	u, ok := userFrom(r.Context())
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	view, err := s.Store.WatchViewByID(r.Context(), u.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.Log.Error("loading watch", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !s.Cfg.Battery.Enabled || view.Watch.TargetKind != string(corescope.KindNode) {
		http.NotFound(w, r)
		return
	}
	days := defaultAnalyseDays
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil {
		for _, ok := range analyseRanges {
			if d == ok {
				days = d
			}
		}
	}
	av, err := s.analysis(r.Context(), view, days, r.URL.Query().Get("forecast") == "1")
	if err != nil {
		s.Log.Error("analysing battery", "watch", id, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	d := s.page(r, "Battery analysis")
	d.Watch = &view
	d.Analysis = av
	s.render(w, "analyse.html", d)
}

func (s *Server) analysis(ctx context.Context, view store.WatchView, days int, forecast bool) (*analysisView, error) {
	key := view.Watch.TargetKey
	now := s.Store.Now().UTC()
	loc := s.Cfg.Battery.Location()
	from := now.Add(-time.Duration(days) * 24 * time.Hour)
	fetchDays := max(days, fitWindow)
	fitFrom := now.Add(-time.Duration(fetchDays) * 24 * time.Hour)

	av := &analysisView{WatchID: view.Watch.ID, Days: days, Name: "This repeater"}
	if view.Target != nil && view.Target.Name != "" {
		av.Name = view.Target.Name
	}
	for _, d := range analyseRanges {
		av.Ranges = append(av.Ranges, analyseRange{Days: d, On: d == days})
	}

	readings, err := s.Store.BatteryReadingsFor(ctx, []string{key})
	if err != nil {
		return nil, err
	}
	rule, _, err := s.Store.BatteryRuleFor(ctx, view.Watch.ID)
	if err != nil {
		return nil, err
	}
	levels := poller.BatteryLevelsFor(rule, s.Cfg.Battery, readings[key])

	samples := readings[key].Samples
	var temps []corescope.TempSample
	if s.Scope != nil {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		rep, err := s.Scope.Battery(cctx, key, fetchDays)
		cancel()
		switch {
		case err == nil:
			samples, temps = rep.Samples, rep.Temps
		case errors.Is(err, corescope.ErrNoBattery):
			samples = nil
		default:
			s.Log.Warn("battery analysis: CoreScope failed, using stored readings", "key", key, "err", err)
			av.Notices = append(av.Notices, "CoreScope didn't answer, so this shows the readings HopReact last stored, which cover at most 7 days.")
		}
	}
	av.HasTemps = len(temps) > 0

	var lat, lon float64
	if t := view.Target; t != nil && t.Lat != nil && t.Lon != nil && !(*t.Lat == 0 && *t.Lon == 0) &&
		math.Abs(*t.Lat) <= 90 && math.Abs(*t.Lon) <= 180 {
		av.HasPosition, lat, lon = true, *t.Lat, *t.Lon
		av.Position = fmt.Sprintf("%.3f, %.3f", lat, lon)
	} else {
		av.Notices = append(av.Notices, "This repeater doesn't share its position, so there's no daylight or weather to show. "+
			"Set one on the repeater with set lat and set lon.")
	}

	var hours []weather.Hour
	if av.HasPosition && s.Cfg.Battery.Weather && s.Weather != nil {
		res, err := s.Weather.Hours(ctx, lat, lon, fitFrom.Add(-36*time.Hour), now.Add(10*24*time.Hour))
		switch {
		case errors.Is(err, weather.ErrUnavailable):
			av.Notices = append(av.Notices, "Weather is unavailable right now. Sunrise, sunset and twilight still show. Try again later.")
		case err != nil:
			return nil, err
		default:
			hours = res.Hours
			if res.Stale {
				av.Notices = append(av.Notices, "The weather service didn't answer, so the weather shown may be out of date.")
			}
		}
	}
	av.Weather = len(hours) > 0

	in := batteryanalysis.Input{Samples: samples, From: from, Now: now, HasPosition: av.HasPosition,
		Lat: lat, Lon: lon, Weather: hours, Levels: levels, Loc: loc, FitFrom: fitFrom, Temps: temps}
	res := batteryanalysis.Analyse(in)
	av.Verdict = res.Verdict(loc)
	av.Mains = res.Unmodelled()
	av.Figures = figures(res, now, loc, lat, lon, av.HasPosition)
	if av.HasPosition {
		av.Facts = res.Facts(now, loc, lat, lon)
	}
	av.Ledger = ledgerRows(res.Days, now, loc)

	var shownTemps []corescope.TempSample
	for _, t := range temps {
		if !t.At.Before(from) && !t.At.After(now) {
			shownTemps = append(shownTemps, t)
		}
	}
	ch := chartInput{Samples: within(samples, from, now), Temps: shownTemps, Hours: hours, Spans: res.Spans,
		From: from, To: now, Levels: levels, Loc: loc}
	av.CanForecast = av.Weather && !res.Unmodelled()
	if av.CanForecast && forecast {
		av.ShowForecast = true
		ch.End = now.Add(forecastAhead)
		ch.Spans = sun.Spans(from, ch.End, lat, lon)
		ch.Proj = res.Project(hours, ch.End)
		av.Projected = len(ch.Proj) > 0
		if !av.Projected {
			ch.NoProj = true
		}
	}
	if av.CanForecast && len(res.Forecast) == 0 {
		av.NoForecast = res.NoForecastReason()
	}
	ch.Cold = res.ColdHours(hours, from, ch.axisEnd().Add(time.Hour))
	for _, x := range ch.Cold {
		av.Frozen = av.Frozen || x.Frozen
		av.ExpTemp = av.ExpTemp || (x.Estimated && x.At.After(now) && ch.End.After(now))
	}
	// The expected temperature ahead is only worth drawing when it comes from
	// the repeater's own readings; otherwise it's just the air line again.
	if !res.HasTempOffset {
		av.ExpTemp = false
		ch.NoExpTemp = true
	}
	av.Chart = analysisChart(ch, false)
	av.ChartSm = analysisChart(ch, true)
	av.HoverRaw = hoverJSON(ch)
	if len(res.Forecast) > 0 {
		av.Forecast = forecastChart(res.Forecast, loc)
		av.ForecastTxt = res.ForecastText(loc)
	}
	switch {
	case !av.CanForecast:
	case res.Fit == nil || s.Climate == nil:
		av.OutlookNote = res.NoForecastReason()
	default:
		years, ready := s.pastYears(lat, lon, now)
		switch {
		case !ready:
			av.OutlookNote = "Working out the 3-month outlook from past winters' weather. Refresh the page in a minute."
		case len(years) == 0:
			av.OutlookNote = "Past weather is unavailable right now, so there's no 3-month outlook. Try again later."
		default:
			if o := res.Outlook(hours, years, levels, loc); o != nil {
				ov := &outlookView{Confidence: o.Confidence(), Chart: outlookChart(o, levels, loc), Years: o.Years, Runs: o.Runs}
				for _, l := range o.Levels {
					ov.Lines = append(ov.Lines, l.Text(o.Runs, loc))
				}
				av.Outlook = ov
			} else {
				av.OutlookNote = res.NoForecastReason()
			}
		}
	}
	return av, nil
}

// pastYears fetches past years' weather for the outlook, waiting at most
// outlookWait. ready is false when it's still being fetched.
func (s *Server) pastYears(lat, lon float64, now time.Time) (years []weather.PastYear, ready bool) {
	type result struct{ years []weather.PastYear }
	done := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		y, err := s.Climate.Years(ctx, lat, lon, now, now.Add((batteryanalysis.OutlookDays+2)*24*time.Hour))
		if err != nil {
			s.Log.Warn("battery outlook: past weather unavailable", "err", err)
		}
		done <- result{y}
	}()
	select {
	case r := <-done:
		return r.years, true
	case <-time.After(outlookWait):
		return nil, false
	}
}

func within(s []alert.Sample, from, to time.Time) []alert.Sample {
	var out []alert.Sample
	for _, x := range s {
		if !x.At.Before(from) && !x.At.After(to) {
			out = append(out, x)
		}
	}
	return out
}

func figures(r batteryanalysis.Result, now time.Time, loc *time.Location, lat, lon float64, hasPos bool) []figure {
	var out []figure
	if r.LatestMV > 0 {
		out = append(out, figure{batteryview.Volts(r.LatestMV), "Now"})
	}
	if r.HasNet {
		out = append(out, figure{fmt.Sprintf("%+d mV", r.NetMV), "Over " + spanDays(r.NetSpan)})
	}
	if r.Fit != nil {
		v := fmt.Sprintf("%.2f kWh/m²", r.Fit.BreakEvenKWh)
		if r.Fit.BreakEvenKWh <= 0 {
			v = "Any day"
		}
		out = append(out, figure{v, "Sun to break even"})
	}
	if hasPos {
		if s, ok := batteryanalysis.Season(now, loc, lat, lon); ok {
			out = append(out, figure{hoursMinutes(s.Today), "Daylight today"})
			m := int(math.Round(math.Abs(s.Change.Minutes())))
			switch {
			case s.Change < 0:
				out = append(out, figure{fmt.Sprintf("%d min", m), "Shorter each day"})
			case s.Change > 0:
				out = append(out, figure{fmt.Sprintf("%d min", m), "Longer each day"})
			}
		}
	}
	return out
}

func spanDays(d time.Duration) string {
	if d < 36*time.Hour {
		return fmt.Sprintf("%d hours", int(math.Round(d.Hours())))
	}
	return fmt.Sprintf("%d days", int(math.Round(d.Hours()/24)))
}

func hoursMinutes(d time.Duration) string {
	m := int(math.Round(d.Minutes()))
	return fmt.Sprintf("%d h %02d m", m/60, m%60)
}

func ledgerRows(days []batteryanalysis.Day, now time.Time, loc *time.Location) []ledgerRow {
	maxSun := 0.0
	for _, d := range days {
		maxSun = math.Max(maxSun, d.SunKWh)
	}
	mv := func(has bool, v int) (string, string) {
		if !has {
			return "–", ""
		}
		if v >= 0 {
			return fmt.Sprintf("+%d mV", v), "pos"
		}
		return fmt.Sprintf("−%d mV", -v), "neg"
	}
	var out []ledgerRow
	for i := len(days) - 1; i >= 0; i-- { // newest first
		d := days[i]
		row := ledgerRow{
			Day:      d.Rise.In(loc).Format("Mon 2 Jan"),
			Rise:     d.Rise.In(loc).Format("15:04"),
			Set:      d.Set.In(loc).Format("15:04"),
			Daylight: hoursMinutes(d.Daylight()),
			Cloud:    "–", Sun: "–",
			Suspect: d.PanelSuspect, Frozen: d.FrozenHours,
		}
		if d.HasWeather {
			row.Cloud = fmt.Sprintf("%d%%", int(math.Round(d.CloudPct)))
			row.Sun = fmt.Sprintf("%.2f", d.SunKWh)
			if maxSun > 0 {
				row.SunBar = int(math.Round(d.SunKWh / maxSun * 48))
			}
		}
		row.Gain, row.GainClass = mv(d.HasGain, d.GainMV)
		row.Overnight, row.OvernightClass = mv(d.HasOvernight, d.OvernightMV)
		row.Net, row.NetClass = mv(d.HasNet, d.NetMV)
		if !d.HasNet && d.NextRise.Add(3*time.Hour).After(now) {
			row.Net = "tomorrow"
			if !d.HasOvernight {
				row.Overnight = "tonight"
			}
			if !d.HasGain && d.Set.Add(2*time.Hour).After(now) {
				row.Gain = "today"
			}
		}
		out = append(out, row)
	}
	return out
}

// hoverJSON is the data the page script uses for its readout, kept small:
// times in unix seconds, voltages in mV.
func hoverJSON(c chartInput) string {
	type span struct {
		S, E  int64
		Phase string
	}
	h := struct {
		T0, T1    int64
		L, R, W   float64
		Readings  [][2]int64
		Hours     [][4]float64
		Temps     [][2]float64
		Spans     []span
		TZOffsets [][2]int64
		Now       int64
		Proj      [][4]int64
		Cold      [][3]float64 // end of hour, °C, 1 when frozen
	}{T0: c.From.Unix(), T1: c.axisEnd().Unix(), L: chartLeft, R: chartRight, W: chartWide, Now: c.To.Unix()}
	for _, x := range c.Cold {
		f := 0.0
		if x.Frozen {
			f = 1
		}
		h.Cold = append(h.Cold, [3]float64{float64(x.At.Unix()), math.Round(x.TempC*10) / 10, f})
	}
	for _, p := range c.Proj {
		h.Proj = append(h.Proj, [4]int64{p.At.Unix(), int64(math.Round(p.MidMV)), int64(math.Round(p.LowMV)), int64(math.Round(p.HighMV))})
	}
	for _, x := range c.Samples {
		h.Readings = append(h.Readings, [2]int64{x.At.Unix(), int64(x.MV)})
	}
	for _, x := range c.Hours {
		if !x.At.Before(c.From) && !x.At.After(c.axisEnd().Add(time.Hour)) {
			h.Hours = append(h.Hours, [4]float64{float64(x.At.Unix()), math.Round(x.SunWm2), math.Round(x.CloudPct), math.Round(x.TempC*10) / 10})
		}
	}
	for _, x := range c.Temps {
		if !x.At.Before(c.From) && !x.At.After(c.To) {
			h.Temps = append(h.Temps, [2]float64{float64(x.At.Unix()), x.C})
		}
	}
	for _, x := range c.Spans {
		h.Spans = append(h.Spans, span{x.Start.Unix(), x.End.Unix(), x.Phase.Name()})
	}
	// The browser's own timezone may differ from the site's, so the page is
	// told the site's offset at each change instead.
	_, off := c.From.In(c.Loc).Zone()
	h.TZOffsets = append(h.TZOffsets, [2]int64{c.From.Unix(), int64(off)})
	for t := c.From; t.Before(c.axisEnd()); t = t.Add(time.Hour) {
		if _, o := t.In(c.Loc).Zone(); o != off {
			off = o
			h.TZOffsets = append(h.TZOffsets, [2]int64{t.Unix(), int64(o)})
		}
	}
	b, _ := json.Marshal(h)
	return string(b)
}
