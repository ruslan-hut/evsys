package power

// Dynamic site limit (P-146): what the grid connection has left, after PV, the
// battery and the load the balancer does not control, is shared between the
// sessions on the location's smart charging connectors.
//
// Everything in this file is a pure function of its arguments, the clock
// included, so the calculation can be tested against recorded cases without a
// charge point or gok-cs. The reference implementation is replay.py in the wb
// repository (projects/elp-energy/replay); waterfill and the budget formula
// follow it line for line.

import (
	"evsys/internal/config"
	"math"
	"time"
)

// Modes of a budget calculation, as written to the decision journal.
const (
	ModeNormal    = "normal"
	ModeSafe      = "safe"
	ModeCorrected = "corrected"
)

// SiteParams are the working parameters of one location. Values not in the
// configuration are the project's fixed rules (limits.md, «Проект»).
type SiteParams struct {
	GridLimitKw    float64
	MarginKw       float64
	SocFloor       float64 // percent
	HorizonH       float64
	CapacityKwh    float64
	MaxDischargeKw float64
	KwPerAmp       float64
	MinAmps        int
	MaxAmps        int
	Interval       time.Duration // recalculation period
	Poll           time.Duration // gok-cs poll period

	// StaleAfter is how old a gok-cs frame may be before the site is treated
	// as unknown and the safe mode applies.
	StaleAfter time.Duration
	// SafeOutsideKw is the least uncontrolled load assumed in safe mode.
	SafeOutsideKw float64
	// OutsideHold is how long a peak of the uncontrolled load is held: it is
	// taken at once when it rises and let go only after this long.
	OutsideHold time.Duration
	// DemandHeadroom is applied to the power of a session that draws less than
	// its limit allows, so the car keeps room to ramp up.
	DemandHeadroom float64
	// LimitBoundShare: a session drawing at least this share of its current
	// limit is held back by the limit, and its demand is unknown.
	LimitBoundShare float64
	// KwPerAmpBound is the power per ampere of limit a car actually takes when
	// the limit holds it, 0.60-0.67 on the R150C (P-145, P-146). It only tells
	// whether a session is held by its limit; the budget and the limits keep
	// KwPerAmp, the safe side. Measured against 0.693, a car drawing 0.62 kW/A
	// at its limit looked like its own choice and stayed there (P-198).
	KwPerAmpBound float64
	// TrialUpAfter: a session kept below its fair share this long while the
	// budget has room for more is given its share on trial, and not more often
	// than once per this period (P-198).
	TrialUpAfter time.Duration
	// TrialHold is how long a trial raise stands before the session's reading
	// decides again: the car needs time to ramp up and report it.
	TrialHold time.Duration
	// MeterMaxAge: an older session reading is not used.
	MeterMaxAge  time.Duration
	StepDownAmps int           // a lower limit is sent at once when it is lower by this much
	StepUpAmps   int           // a higher limit only when higher by this much
	UpEvery      time.Duration // and not more often than this per session

	// The "discharge not allowed" detector.
	GateImportKw  float64
	GateBatteryKw float64
	GateHold      time.Duration
	// GateChargeHold is how long the battery has to charge while the site
	// imports before that blocks the discharge. At a session start the battery
	// may still be charging from PV for a few seconds while the site imports
	// (P-166); the night charge from the grid lasts hours.
	GateChargeHold time.Duration
	// GateAlertDelay: a block is alerted only once it is this old; a block
	// released sooner stays in the log only.
	GateAlertDelay time.Duration
	// GateGap resets the detector's timers: frames missing for this long mean
	// a condition was not seen to hold continuously.
	GateGap time.Duration
}

// DefaultSiteParams are the working values from limits.md («Настройки»,
// decisions of 2026-12-02).
func DefaultSiteParams() SiteParams {
	return SiteParams{
		GridLimitKw:     99,
		MarginKw:        4,
		SocFloor:        8,
		HorizonH:        1,
		CapacityKwh:     430,
		MaxDischargeKw:  280,
		KwPerAmp:        0.693,
		MinAmps:         10,
		MaxAmps:         150,
		Interval:        30 * time.Second,
		Poll:            10 * time.Second,
		StaleAfter:      60 * time.Second,
		SafeOutsideKw:   5,
		OutsideHold:     5 * time.Minute,
		DemandHeadroom:  1.1,
		LimitBoundShare: 0.9,
		KwPerAmpBound:   0.62,
		TrialUpAfter:    5 * time.Minute,
		TrialHold:       2 * time.Minute,
		MeterMaxAge:     10 * time.Minute,
		StepDownAmps:    5,
		StepUpAmps:      10,
		UpEvery:         2 * time.Minute,
		GateImportKw:    3,
		GateBatteryKw:   1,
		GateHold:        60 * time.Second,
		GateChargeHold:  90 * time.Second,
		GateAlertDelay:  180 * time.Second,
		GateGap:         35 * time.Second,
	}
}

// SiteParamsFrom fills the configured values over the defaults; a zero field
// keeps the default.
func SiteParamsFrom(c config.SitePower) SiteParams {
	p := DefaultSiteParams()
	setF := func(dst *float64, v float64) {
		if v > 0 {
			*dst = v
		}
	}
	setF(&p.GridLimitKw, c.GridLimitKw)
	setF(&p.MarginKw, c.MarginKw)
	setF(&p.SocFloor, c.SocFloor)
	if c.HorizonMin > 0 {
		p.HorizonH = c.HorizonMin / 60
	}
	setF(&p.CapacityKwh, c.CapacityKwh)
	setF(&p.MaxDischargeKw, c.MaxDischargeKw)
	setF(&p.KwPerAmp, c.KwPerAmp)
	setF(&p.KwPerAmpBound, c.KwPerAmpBound)
	if c.TrialUpAfterS > 0 {
		p.TrialUpAfter = time.Duration(c.TrialUpAfterS) * time.Second
	}
	if c.MinAmps > 0 {
		p.MinAmps = c.MinAmps
	}
	if c.MaxAmps > 0 {
		p.MaxAmps = c.MaxAmps
	}
	if c.IntervalS > 0 {
		p.Interval = time.Duration(c.IntervalS) * time.Second
	}
	if c.PollS > 0 {
		p.Poll = time.Duration(c.PollS) * time.Second
	}
	if c.GateChargeHoldS > 0 {
		p.GateChargeHold = time.Duration(c.GateChargeHoldS) * time.Second
	}
	if c.GateAlertDelayS > 0 {
		p.GateAlertDelay = time.Duration(c.GateAlertDelayS) * time.Second
	}
	return p
}

// SiteReading is the gok-cs GET /api/site-power answer (contract: limits.md
// «Поток данных», P-149). Powers in W: battery_w is positive when discharging,
// grid_import_w positive when importing.
type SiteReading struct {
	Soc                 float64   `json:"soc"`
	DischargeableWh     float64   `json:"dischargeable_wh"`
	BatteryW            float64   `json:"battery_w"`
	PvW                 float64   `json:"pv_w"`
	GridImportW         float64   `json:"grid_import_w"`
	LoadW               float64   `json:"load_w"`
	MeasuredAt          time.Time `json:"measured_at"`
	Fresh               bool      `json:"fresh"`
	QuarterStart        time.Time `json:"quarter_start"`
	GridImportQuarterWh float64   `json:"grid_import_quarter_wh"`
	QuarterCoverage     float64   `json:"quarter_coverage"`
}

// usable reports whether a reading may be trusted at now: gok-cs answered
// recently, called the frame fresh, and the frame itself is not too old.
// receivedAt is when evsys got the answer.
func (r *SiteReading) usable(receivedAt, now time.Time, p SiteParams) bool {
	if r == nil || !r.Fresh {
		return false
	}
	if now.Sub(receivedAt) > p.StaleAfter {
		return false
	}
	return now.Sub(r.MeasuredAt) <= p.StaleAfter
}

// availableDischargeKw is the battery power the budget may count on: the
// energy above the floor spread over the horizon, at most the inverter's
// ceiling. Zero at and below the floor.
func availableDischargeKw(soc float64, p SiteParams) float64 {
	return math.Min(p.MaxDischargeKw, math.Max(0, (soc-p.SocFloor)/100*p.CapacityKwh)/p.HorizonH)
}

// outsideLoadKw is the site load the balancer does not control: PE00006,
// background load, and whatever else the meter sees that no session explains.
func outsideLoadKw(loadW, managedKw float64) float64 {
	return math.Max(0, loadW/1000-managedKw)
}

// BudgetInput is everything a budget calculation depends on.
type BudgetInput struct {
	Reading *SiteReading
	// Usable is false when there is no fresh reading: the safe mode applies.
	Usable bool
	// DischargeBlocked is the "discharge not allowed" flag.
	DischargeBlocked bool
	// OutsideKw is the uncontrolled load, already smoothed; in safe mode the
	// last known value.
	OutsideKw float64
}

// Budget is the power the managed sessions may take together, and what it was
// made of.
type Budget struct {
	Mode         string
	Kw           float64
	PvKw         float64
	DischargeKw  float64
	OutsideKw    float64
	GridChargeKw float64 // battery charge from the grid, taken off (P-162)
	// GridChargeHeld: the discharge is not counted on this frame because the
	// battery charges from the grid (P-166), whatever the flag says.
	GridChargeHeld bool
	CorrectionKw   float64
}

// gridChargeKw is the battery's charge the PV does not cover, so the grid
// does: the logger charges it at night under the TOU schedule (P-147), and
// that power is not in load_w. Charge from PV surplus is not counted: in
// self-consumption the logger gives that surplus to the load first.
func gridChargeKw(r *SiteReading) float64 {
	return math.Max(0, (-r.BatteryW-r.PvW)/1000)
}

// computeBudget: target + PV + available discharge − uncontrolled load −
// grid charge of the battery, target = grid limit − margin; no discharge while
// the flag is set or the battery charges from the grid; less a correction
// when the import of the current 15-minute window is heading over the grid
// limit.
func computeBudget(in BudgetInput, p SiteParams) Budget {
	target := p.GridLimitKw - p.MarginKw
	if !in.Usable || in.Reading == nil {
		outside := math.Max(in.OutsideKw, p.SafeOutsideKw)
		return Budget{Mode: ModeSafe, Kw: target - outside, OutsideKw: outside}
	}
	r := in.Reading
	b := Budget{Mode: ModeNormal, PvKw: math.Max(0, r.PvW/1000), OutsideKw: in.OutsideKw,
		GridChargeKw: gridChargeKw(r)}
	// A battery charging from the grid is not going to discharge on this
	// frame. The flag needs GateChargeHold to see a charge (a session start
	// while charging from PV is not one); this takes the night TOU charge out
	// from the first frame. PV charge leaves the grid charge at ~0.
	b.GridChargeHeld = b.GridChargeKw > p.GateImportKw
	if !in.DischargeBlocked && !b.GridChargeHeld {
		b.DischargeKw = availableDischargeKw(r.Soc, p)
	}
	b.Kw = target + b.PvKw + b.DischargeKw - b.OutsideKw - b.GridChargeKw
	if cut := quarterCorrectionKw(r, p); cut > 0 {
		b.CorrectionKw = cut
		b.Kw -= cut
		b.Mode = ModeCorrected
	}
	return b
}

// quarterCorrectionKw is how much the import has to drop for the rest of the
// current 15-minute window so that the window's energy stays within the grid
// limit, as the utility's maximeter measures it. Zero when it already does or
// the window is unknown.
func quarterCorrectionKw(r *SiteReading, p SiteParams) float64 {
	if r.QuarterStart.IsZero() {
		return 0
	}
	end := r.QuarterStart.Add(15 * time.Minute)
	remaining := end.Sub(r.MeasuredAt)
	if remaining <= 0 || remaining > 15*time.Minute {
		return 0
	}
	// the last minute of a window would ask for an unbounded cut; spread it
	// over at least one minute
	remH := math.Max(remaining.Hours(), 1.0/60)
	limitWh := p.GridLimitKw * 1000 * 0.25
	projectedWh := r.GridImportQuarterWh + math.Max(0, r.GridImportW)*remaining.Hours()
	if projectedWh <= limitWh {
		return 0
	}
	return (projectedWh - limitWh) / remH / 1000
}

// waterfill shares budget (kW) between sessions: each gets min(demand, share),
// at least lo and at most hi; what a session does not take is shared among the
// rest. A budget that does not cover lo for everyone gives everyone lo (owner's
// decision 2026-12-02: the overrun is accepted and alerted, no session is
// refused). A port of replay.py waterfill.
func waterfill(demands []float64, budget, lo, hi float64) []float64 {
	n := len(demands)
	alloc := make([]float64, n)
	if n == 0 {
		return alloc
	}
	if budget <= lo*float64(n) {
		for i := range alloc {
			alloc[i] = lo
		}
		return alloc
	}
	left := make([]int, n)
	for i := range left {
		left[i] = i
	}
	rest := budget
	for len(left) > 0 {
		share := rest / float64(len(left))
		var sat, unsat []int
		for _, i := range left {
			if math.Min(demands[i], hi) <= share {
				sat = append(sat, i)
			} else {
				unsat = append(unsat, i)
			}
		}
		if len(sat) == 0 {
			for _, i := range left {
				alloc[i] = math.Max(lo, math.Min(share, hi))
			}
			break
		}
		for _, i := range sat {
			alloc[i] = math.Max(lo, math.Min(demands[i], hi))
			rest -= alloc[i]
		}
		left = unsat
	}
	return alloc
}

// belowMinimum reports the case waterfill resolves by giving everyone lo.
func belowMinimum(n int, budget, lo float64) bool {
	return n > 0 && budget <= lo*float64(n)
}

// sessionDemandKw is what a session is expected to take. A session without a
// recent reading, or one drawing close to its current limit, is held back by
// something we cannot see past and may take anything up to the ceiling; a
// session drawing clearly less than its limit is the car's choice, and gets its
// power plus headroom. "Close to its limit" is measured with KwPerAmpBound, what
// cars really take per ampere, not with the budget's KwPerAmp.
func sessionDemandKw(powerKw float64, known bool, limitAmps int, p SiteParams) float64 {
	hi := float64(p.MaxAmps) * p.KwPerAmp
	if !known {
		return hi
	}
	if limitAmps > 0 && powerKw >= p.LimitBoundShare*float64(limitAmps)*p.KwPerAmpBound {
		return hi
	}
	return math.Min(hi, powerKw*p.DemandHeadroom)
}

// ampsFor converts a session's share to the limit sent to the charge point,
// rounded down and kept within the per-session range.
func ampsFor(kw float64, p SiteParams) int {
	a := int(math.Floor(kw/p.KwPerAmp + 1e-9))
	if a < p.MinAmps {
		a = p.MinAmps
	}
	if a > p.MaxAmps {
		a = p.MaxAmps
	}
	return a
}

// nextLimit decides whether a session's limit changes: down at once when lower
// by StepDownAmps or more, up only when higher by StepUpAmps or more and the
// last change is at least UpEvery old. A session without a limit gets the
// target. lastChange is zero when unknown.
func nextLimit(current, target int, lastChange, now time.Time, p SiteParams) (int, bool) {
	switch {
	case current <= 0:
		return target, true
	case target < current:
		if current-target >= p.StepDownAmps {
			return target, true
		}
	case target > current:
		if target-current >= p.StepUpAmps && (lastChange.IsZero() || now.Sub(lastChange) >= p.UpEvery) {
			return target, true
		}
	}
	return current, false
}

// dischargeGate is the "discharge not allowed" flag. The battery's mode cannot
// be read over Modbus, so it is inferred from what the battery does: a battery
// that charges, or stands idle, while the site imports is not going to cover the
// sessions, and counting its SoC would let them push the import over the limit
// (12-02: charged from the grid at ~99 kW import; 12-02…12-04: held at ~98 %
// without discharging).
//
// The flag starts set: until the battery has been seen discharging, nothing says
// it will. It clears itself under load, since a battery allowed to discharge
// covers the 95 kW the sessions get without it.
//
// Charging while importing blocks after GateChargeHold, standing still after
// GateHold. The idle timer runs through charging frames too (neither is a
// discharge), but fires only on a frame that is not charging, so a charge is
// held to its own, longer timer.
type dischargeGate struct {
	blocked      bool
	lastSeen     time.Time
	idleSince    time.Time
	chargeSince  time.Time
	dischargeSin time.Time
}

func newDischargeGate() dischargeGate {
	return dischargeGate{blocked: true}
}

// update feeds a fresh reading. It returns whether the flag changed and why.
// A frame already seen is ignored.
func (g *dischargeGate) update(r *SiteReading, p SiteParams) (bool, string) {
	t := r.MeasuredAt
	if !g.lastSeen.IsZero() && !t.After(g.lastSeen) {
		return false, ""
	}
	if !g.lastSeen.IsZero() && t.Sub(g.lastSeen) > p.GateGap {
		g.idleSince, g.chargeSince, g.dischargeSin = time.Time{}, time.Time{}, time.Time{}
	}
	g.lastSeen = t

	importKw := r.GridImportW / 1000
	batteryKw := r.BatteryW / 1000
	importing := importKw > p.GateImportKw

	charging := importing && batteryKw < -p.GateBatteryKw
	idle := importing && batteryKw < p.GateBatteryKw && r.Soc > p.SocFloor
	discharging := batteryKw > p.GateBatteryKw

	if idle {
		if g.idleSince.IsZero() {
			g.idleSince = t
		}
	} else {
		g.idleSince = time.Time{}
	}
	if charging {
		if g.chargeSince.IsZero() {
			g.chargeSince = t
		}
	} else {
		g.chargeSince = time.Time{}
	}
	if discharging {
		if g.dischargeSin.IsZero() {
			g.dischargeSin = t
		}
	} else {
		g.dischargeSin = time.Time{}
	}

	if !g.blocked {
		if charging && t.Sub(g.chargeSince) >= p.GateChargeHold {
			g.blocked = true
			return true, "battery charging while importing"
		}
		if idle && !charging && t.Sub(g.idleSince) >= p.GateHold {
			g.blocked = true
			return true, "battery not discharging while importing"
		}
		return false, ""
	}
	if discharging && t.Sub(g.dischargeSin) >= p.GateHold {
		g.blocked = false
		return true, "battery discharging"
	}
	return false, ""
}

// outsideTracker smooths the uncontrolled load: a rise is taken at once, a
// fall only once the higher value is OutsideHold old.
type outsideTracker struct {
	samples []outsideSample
}

type outsideSample struct {
	at time.Time
	kw float64
}

func (o *outsideTracker) observe(at time.Time, kw float64, hold time.Duration) {
	o.samples = append(o.samples, outsideSample{at, kw})
	keep := o.samples[:0]
	for _, s := range o.samples {
		if at.Sub(s.at) <= hold {
			keep = append(keep, s)
		}
	}
	o.samples = keep
}

// value is the largest sample within hold of now; the last one known if all
// are older (used in safe mode), 0 if none.
func (o *outsideTracker) value(now time.Time, hold time.Duration) float64 {
	if len(o.samples) == 0 {
		return 0
	}
	v, found := 0.0, false
	for _, s := range o.samples {
		if now.Sub(s.at) <= hold && (!found || s.kw > v) {
			v, found = s.kw, true
		}
	}
	if !found {
		return o.samples[len(o.samples)-1].kw
	}
	return v
}
