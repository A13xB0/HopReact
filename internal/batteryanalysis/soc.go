package batteryanalysis

import "sort"

// A lithium-ion cell's voltage is not its charge. From full it falls
// steeply to about 3.95 V, then flattens: between 3.7 and 3.85 V a third of
// its charge goes for 150 mV, and below 3.65 V it drops off a cliff. A
// repeater draws about the same charge every night, so the model learns and
// projects in charge and only shows volts at the end. Otherwise a forecast
// from a nearly full battery would run far too fast through the flat middle
// and far too slow off the end.
//
// The curve is a typical resting voltage for an 18650 NMC cell at a light
// load, the cell nearly every solar MeshCore repeater uses.
var ocv = []struct {
	mv  float64
	pct float64
}{
	{3270, 0}, {3610, 5}, {3690, 10}, {3710, 15}, {3730, 20}, {3750, 25},
	{3770, 30}, {3790, 35}, {3800, 40}, {3820, 45}, {3840, 50}, {3850, 55},
	{3870, 60}, {3910, 65}, {3950, 70}, {3980, 75}, {4020, 80}, {4080, 85},
	{4110, 90}, {4150, 95}, {4200, 100},
}

// SoC is the charge, 0 to 100 %, for a voltage.
func SoC(mv float64) float64 {
	if mv <= ocv[0].mv {
		return 0
	}
	n := len(ocv)
	if mv >= ocv[n-1].mv {
		return 100
	}
	i := sort.Search(n, func(i int) bool { return ocv[i].mv >= mv })
	a, b := ocv[i-1], ocv[i]
	return a.pct + (mv-a.mv)/(b.mv-a.mv)*(b.pct-a.pct)
}

// VoltsFor is the voltage, in mV, for a charge.
func VoltsFor(pct float64) float64 {
	if pct <= 0 {
		return ocv[0].mv
	}
	n := len(ocv)
	if pct >= 100 {
		return ocv[n-1].mv
	}
	i := sort.Search(n, func(i int) bool { return ocv[i].pct >= pct })
	a, b := ocv[i-1], ocv[i]
	return a.mv + (pct-a.pct)/(b.pct-a.pct)*(b.mv-a.mv)
}
