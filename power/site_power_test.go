package power

import (
	"evsys/internal/config"
	"math"
	"testing"
	"time"
)

func near(a, b, eps float64) bool { return math.Abs(a-b) <= eps }

var t0 = time.Date(2026, 11, 29, 16, 45, 0, 0, time.UTC)

// The expected values are replay.py's waterfill on the same input (wb
// projects/elp-energy/replay), lo = 10 A and hi = 150 A at 0.693 kW/A.
func TestWaterfillMatchesReplay(t *testing.T) {
	p := DefaultSiteParams()
	lo, hi := float64(p.MinAmps)*p.KwPerAmp, float64(p.MaxAmps)*p.KwPerAmp
	cases := []struct {
		name    string
		demands []float64
		budget  float64
		want    []float64
	}{
		{"one session over budget", []float64{101}, 60, []float64{60}},
		{"two equal", []float64{100, 100}, 90, []float64{45, 45}},
		{"small car leaves the rest", []float64{20, 100}, 90, []float64{20, 70}},
		{"minimum lifts a tiny demand", []float64{5, 30, 100}, 90, []float64{6.93, 30, 53.07}},
		{"below minimum: everyone lo", []float64{100, 100, 100}, 15, []float64{6.93, 6.93, 6.93}},
		{"exactly the minimum", []float64{100, 100, 100}, 20.79, []float64{6.93, 6.93, 6.93}},
		{"plenty: demand, not less than lo", []float64{3, 3}, 200, []float64{6.93, 6.93}},
		{"cascade", []float64{50, 60, 70}, 150, []float64{50, 50, 50}},
		{"no sessions", []float64{}, 50, []float64{}},
		{"four sessions", []float64{110, 40, 20, 8}, 95, []float64{33.5, 33.5, 20, 8}},
		{"ceiling", []float64{200}, 300, []float64{103.95}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := waterfill(c.demands, c.budget, lo, hi)
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range got {
				if !near(got[i], c.want[i], 1e-6) {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			}
		})
	}
}

func TestAvailableDischarge(t *testing.T) {
	p := DefaultSiteParams()
	cases := []struct {
		soc, horizonH, want float64
	}{
		{30, 1, 94.6}, // limits.md: ~95 kW at 30 %
		{15, 1, 30.1}, // ~30 kW at 15 %
		{8, 1, 0},     // floor
		{5, 1, 0},     // below the floor
		{100, 1, 280}, // inverter ceiling
		{30, 0.5, 189.2},
		{30, 2, 47.3},
	}
	for _, c := range cases {
		p.HorizonH = c.horizonH
		if got := availableDischargeKw(c.soc, p); !near(got, c.want, 1e-9) {
			t.Errorf("SoC %.0f horizon %.1f: got %.2f, want %.2f", c.soc, c.horizonH, got, c.want)
		}
	}
}

func freshReading(at time.Time) *SiteReading {
	return &SiteReading{MeasuredAt: at, Fresh: true}
}

func TestComputeBudget(t *testing.T) {
	p := DefaultSiteParams()
	cases := []struct {
		name string
		in   BudgetInput
		mode string
		kw   float64
	}{
		{
			// 29.11 16:45Z: SoC 5 %, PV 0, ~35 kW the sessions do not explain
			name: "29.11 empty battery",
			in: BudgetInput{Usable: true, OutsideKw: 35, Reading: &SiteReading{
				Soc: 5, LoadW: 136000, GridImportW: 136000, MeasuredAt: t0, Fresh: true}},
			mode: ModeNormal, kw: 60,
		},
		{
			name: "full battery, discharge allowed",
			in: BudgetInput{Usable: true, OutsideKw: 1, Reading: &SiteReading{
				Soc: 98, MeasuredAt: t0, Fresh: true}},
			mode: ModeNormal, kw: 95 + 280 - 1,
		},
		{
			// 12-02…12-04: SoC 98 % but the battery does not discharge
			name: "full battery, discharge not allowed",
			in: BudgetInput{Usable: true, DischargeBlocked: true, OutsideKw: 1, Reading: &SiteReading{
				Soc: 98, MeasuredAt: t0, Fresh: true}},
			mode: ModeNormal, kw: 94,
		},
		{
			name: "PV adds",
			in: BudgetInput{Usable: true, DischargeBlocked: true, Reading: &SiteReading{
				Soc: 50, PvW: 40000, MeasuredAt: t0, Fresh: true}},
			mode: ModeNormal, kw: 135,
		},
		{
			name: "safe mode: nothing known",
			in:   BudgetInput{},
			mode: ModeSafe, kw: 90,
		},
		{
			name: "safe mode keeps a larger last known outside load",
			in:   BudgetInput{OutsideKw: 12, Reading: &SiteReading{Soc: 90, PvW: 50000}},
			mode: ModeSafe, kw: 83,
		},
		{
			name: "safe mode ignores PV and SoC of a stale reading",
			in:   BudgetInput{OutsideKw: 2, Reading: &SiteReading{Soc: 90, PvW: 50000}},
			mode: ModeSafe, kw: 90,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := computeBudget(c.in, p)
			if b.Mode != c.mode || !near(b.Kw, c.kw, 1e-9) {
				t.Fatalf("got %s %.2f kW, want %s %.2f kW (%+v)", b.Mode, b.Kw, c.mode, c.kw, b)
			}
		})
	}
}

// P-162: the battery's charge from the grid is not in load_w and comes off the
// budget; charge from PV surplus does not.
func TestGridChargeDeducted(t *testing.T) {
	p := DefaultSiteParams()
	cases := []struct {
		name     string
		blocked  bool
		r        SiteReading
		outside  float64
		deducted float64
		kw       float64
	}{
		{
			// TOU 00–07 CET: the logger charges at ~60 kW, the gate blocks discharge
			name: "night TOU charge", blocked: true, outside: 1,
			r:        SiteReading{Soc: 40, BatteryW: -60000, PvW: 0},
			deducted: 60, kw: 95 - 1 - 60,
		},
		{
			name: "day: charge from PV surplus", blocked: true,
			r:        SiteReading{Soc: 40, BatteryW: -30000, PvW: 40000},
			deducted: 0, kw: 95 + 40,
		},
		{
			name: "PV covers part of the charge", blocked: true,
			r:        SiteReading{Soc: 40, BatteryW: -60000, PvW: 10000},
			deducted: 50, kw: 95 + 10 - 50,
		},
		{
			name: "discharging", outside: 1,
			r:        SiteReading{Soc: 8, BatteryW: 30000, PvW: 0},
			deducted: 0, kw: 95 - 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := c.r
			r.MeasuredAt, r.Fresh = t0, true
			b := computeBudget(BudgetInput{Usable: true, DischargeBlocked: c.blocked, OutsideKw: c.outside, Reading: &r}, p)
			if b.Mode != ModeNormal || !near(b.GridChargeKw, c.deducted, 1e-9) || !near(b.Kw, c.kw, 1e-9) {
				t.Fatalf("got %+v, want grid charge %.1f kW and budget %.1f kW", b, c.deducted, c.kw)
			}
		})
	}

	t.Run("safe mode does not deduct", func(t *testing.T) {
		b := computeBudget(BudgetInput{Reading: &SiteReading{BatteryW: -60000}}, p)
		if b.Mode != ModeSafe || b.GridChargeKw != 0 || !near(b.Kw, 90, 1e-9) {
			t.Fatalf("safe mode %+v", b)
		}
	})
}

// P-166: a battery charging from the grid counts no discharge on that very
// frame, whatever the flag says; a charge from PV does not stop it.
func TestGridChargeHoldsDischarge(t *testing.T) {
	p := DefaultSiteParams()
	soc40 := availableDischargeKw(40, p)
	cases := []struct {
		name      string
		r         SiteReading
		held      bool
		discharge float64
	}{
		{"night TOU charge, flag clear", SiteReading{Soc: 40, BatteryW: -60000, GridImportW: 61000}, true, 0},
		{"session start while charging from PV", SiteReading{Soc: 40, BatteryW: -15000, PvW: 17000, GridImportW: 12000}, false, soc40},
		{"grid charge at the threshold", SiteReading{Soc: 40, BatteryW: -13000, PvW: 10000, GridImportW: 5000}, false, soc40},
		{"grid charge over the threshold", SiteReading{Soc: 40, BatteryW: -13500, PvW: 10000, GridImportW: 5000}, true, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := c.r
			r.MeasuredAt, r.Fresh = t0, true
			b := computeBudget(BudgetInput{Usable: true, OutsideKw: 1, Reading: &r}, p)
			if b.GridChargeHeld != c.held || !near(b.DischargeKw, c.discharge, 1e-9) {
				t.Fatalf("held %v discharge %.1f, want %v %.1f", b.GridChargeHeld, b.DischargeKw, c.held, c.discharge)
			}
			if want := 95 + b.PvKw + c.discharge - 1 - b.GridChargeKw; !near(b.Kw, want, 1e-9) {
				t.Fatalf("budget %.1f, want %.1f", b.Kw, want)
			}
		})
	}
}

// The case that started P-128: one session of ~101 kW at 160 A with an empty
// battery and ~35 kW the sessions do not explain. The session is held to
// ~60 kW, which keeps the import at ~95 kW instead of 136.6 kW.
func Test2911SessionHeldToSixtyKw(t *testing.T) {
	p := DefaultSiteParams()
	r := &SiteReading{Soc: 5, PvW: 0, LoadW: 136000, GridImportW: 136000, MeasuredAt: t0, Fresh: true}
	managed := 101.0
	outside := outsideLoadKw(r.LoadW, managed)
	if !near(outside, 35, 1e-9) {
		t.Fatalf("outside load %.1f, want 35", outside)
	}
	b := computeBudget(BudgetInput{Reading: r, Usable: true, OutsideKw: outside}, p)
	demand := sessionDemandKw(managed, true, 160, p)
	share := waterfill([]float64{demand}, b.Kw, float64(p.MinAmps)*p.KwPerAmp, float64(p.MaxAmps)*p.KwPerAmp)[0]
	amps := ampsFor(share, p)
	kw := float64(amps) * p.KwPerAmp
	if amps != 86 || kw < 59 || kw > 60 {
		t.Fatalf("got %d A (%.1f kW), want 86 A (~60 kW)", amps, kw)
	}
}

func TestSafeModeLimits(t *testing.T) {
	p := DefaultSiteParams()
	b := computeBudget(BudgetInput{}, p)
	lo, hi := float64(p.MinAmps)*p.KwPerAmp, float64(p.MaxAmps)*p.KwPerAmp
	one := ampsFor(waterfill([]float64{hi}, b.Kw, lo, hi)[0], p)
	two := waterfill([]float64{hi, hi}, b.Kw, lo, hi)
	// limits.md «Безопасный режим»: one session ~130 A, two ~65 A
	if one != 129 || ampsFor(two[0], p) != 64 || ampsFor(two[1], p) != 64 {
		t.Fatalf("safe mode: one session %d A, two %d/%d A", one, ampsFor(two[0], p), ampsFor(two[1], p))
	}
}

func TestReadingUsable(t *testing.T) {
	p := DefaultSiteParams()
	now := t0
	cases := []struct {
		name       string
		r          *SiteReading
		receivedAt time.Time
		want       bool
	}{
		{"fresh", freshReading(now.Add(-10 * time.Second)), now, true},
		{"no reading", nil, now, false},
		{"gok-cs says not fresh", &SiteReading{MeasuredAt: now, Fresh: false}, now, false},
		{"frame older than 60 s", freshReading(now.Add(-61 * time.Second)), now, false},
		{"no answer for over 60 s", freshReading(now.Add(-61 * time.Second)), now.Add(-61 * time.Second), false},
		{"frame exactly 60 s", freshReading(now.Add(-60 * time.Second)), now, true},
	}
	for _, c := range cases {
		if got := c.r.usable(c.receivedAt, now, p); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestQuarterCorrection(t *testing.T) {
	p := DefaultSiteParams()
	q := time.Date(2026, 11, 29, 16, 45, 0, 0, time.UTC)
	cases := []struct {
		name string
		r    SiteReading
		want float64
	}{
		{"within limit", SiteReading{QuarterStart: q, MeasuredAt: q.Add(5 * time.Minute),
			GridImportQuarterWh: 7000, GridImportW: 90000}, 0},
		// 10 kWh in 5 min, 120 kW now: 10 + 20 = 30 kWh > 24.75 kWh; 5.25 kWh over 10 min = 31.5 kW
		{"heading over", SiteReading{QuarterStart: q, MeasuredAt: q.Add(5 * time.Minute),
			GridImportQuarterWh: 10000, GridImportW: 120000}, 31.5},
		// already over, last 30 s: spread over one minute
		{"last seconds", SiteReading{QuarterStart: q, MeasuredAt: q.Add(14*time.Minute + 30*time.Second),
			GridImportQuarterWh: 24800, GridImportW: 0}, 3},
		{"no window", SiteReading{MeasuredAt: q, GridImportQuarterWh: 50000, GridImportW: 120000}, 0},
		{"window of another quarter", SiteReading{QuarterStart: q, MeasuredAt: q.Add(16 * time.Minute),
			GridImportQuarterWh: 50000}, 0},
		{"export does not count", SiteReading{QuarterStart: q, MeasuredAt: q.Add(5 * time.Minute),
			GridImportQuarterWh: 1000, GridImportW: -50000}, 0},
	}
	for _, c := range cases {
		if got := quarterCorrectionKw(&c.r, p); !near(got, c.want, 1e-6) {
			t.Errorf("%s: got %.3f, want %.3f", c.name, got, c.want)
		}
	}

	r := &SiteReading{Soc: 5, QuarterStart: q, MeasuredAt: q.Add(5 * time.Minute),
		GridImportQuarterWh: 10000, GridImportW: 120000, Fresh: true}
	b := computeBudget(BudgetInput{Reading: r, Usable: true}, p)
	if b.Mode != ModeCorrected || !near(b.Kw, 95-31.5, 1e-6) {
		t.Fatalf("corrected budget: %+v", b)
	}
}

func TestBelowMinimum(t *testing.T) {
	p := DefaultSiteParams()
	lo := float64(p.MinAmps) * p.KwPerAmp
	cases := []struct {
		n      int
		budget float64
		want   bool
	}{
		{0, -10, false},
		{1, 6.9, true},
		{1, 7, false},
		{3, 20, true},
		{3, -5, true},
		{3, 21, false},
	}
	for _, c := range cases {
		if got := belowMinimum(c.n, c.budget, lo); got != c.want {
			t.Errorf("%d sessions, %.1f kW: got %v, want %v", c.n, c.budget, got, c.want)
		}
	}
	// and every session gets the minimum, never less, even on a negative budget
	for _, share := range waterfill([]float64{100, 50, 3}, -5, lo, 150*p.KwPerAmp) {
		if ampsFor(share, p) != p.MinAmps {
			t.Fatalf("share %.2f kW is not the minimum", share)
		}
	}
}

func TestSessionDemand(t *testing.T) {
	p := DefaultSiteParams()
	hi := float64(p.MaxAmps) * p.KwPerAmp
	cases := []struct {
		name   string
		power  float64
		known  bool
		limitA int
		want   float64
	}{
		{"no reading yet", 0, false, 0, hi},
		{"car takes less than its limit", 20, true, 150, 22},
		{"held by its limit", 59, true, 86, hi},
		{"no limit yet", 40, true, 0, 44},
		{"headroom capped at ceiling", 100, true, 0, hi},
		// P-198, 5533: at 12 A the car takes 0.60-0.62 kW/A, below 90 % of
		// 12 x 0.693 but held by the limit all the same
		{"5533: 7.2 kW at 12 A", 7.2, true, 12, hi},
		{"5533: 7.5 kW at 12 A", 7.5, true, 12, hi},
		{"just over the bound, 0.9 x 12 x 0.62 = 6.696", 6.7, true, 12, hi},
		{"clearly below a 12 A limit", 5, true, 12, 5.5},
		// the bound must not turn a car that takes little into an unknown one
		{"30 kW at 150 A stays known", 30, true, 150, 33},
		{"80 kW at 150 A stays known", 80, true, 150, 88},
	}
	for _, c := range cases {
		if got := sessionDemandKw(c.power, c.known, c.limitA, p); !near(got, c.want, 1e-9) {
			t.Errorf("%s: got %.2f, want %.2f", c.name, got, c.want)
		}
	}
}

func TestAmpsFor(t *testing.T) {
	p := DefaultSiteParams()
	cases := []struct {
		kw   float64
		want int
	}{
		{60, 86}, {6.93, 10}, {1, 10}, {-3, 10}, {103.95, 150}, {200, 150}, {45, 64},
	}
	for _, c := range cases {
		if got := ampsFor(c.kw, p); got != c.want {
			t.Errorf("%.2f kW: got %d A, want %d A", c.kw, got, c.want)
		}
	}
}

func TestNextLimitHysteresis(t *testing.T) {
	p := DefaultSiteParams()
	now := t0
	recent := now.Add(-30 * time.Second)
	old := now.Add(-2 * time.Minute)
	cases := []struct {
		name       string
		current    int
		target     int
		lastChange time.Time
		want       int
		change     bool
	}{
		{"new session gets the target", 0, 86, time.Time{}, 86, true},
		{"down by 5 at once", 100, 95, recent, 95, true},
		{"down by 4 ignored", 100, 96, recent, 100, false},
		{"down a lot right after a change", 150, 60, now, 60, true},
		{"up by 10 after 2 min", 60, 70, old, 70, true},
		{"up by 10 too soon", 60, 70, recent, 60, false},
		{"up by 9 after 2 min ignored", 60, 69, old, 60, false},
		{"up with unknown last change", 60, 150, time.Time{}, 150, true},
		{"unchanged", 86, 86, old, 86, false},
	}
	for _, c := range cases {
		got, change := nextLimit(c.current, c.target, c.lastChange, now, p)
		if got != c.want || change != c.change {
			t.Errorf("%s: got %d/%v, want %d/%v", c.name, got, change, c.want, c.change)
		}
	}
}

// feed runs readings every step through the gate and returns the time of each
// change of the flag.
func feed(g *dischargeGate, p SiteParams, from time.Time, step time.Duration, n int, r SiteReading) []time.Time {
	var changes []time.Time
	for i := 0; i < n; i++ {
		r.MeasuredAt = from.Add(time.Duration(i) * step)
		if changed, _ := g.update(&r, p); changed {
			changes = append(changes, r.MeasuredAt)
		}
	}
	return changes
}

// allowedGate is a gate that has seen the battery discharge for a minute.
func allowedGate(t *testing.T, p SiteParams, start time.Time) *dischargeGate {
	g := newDischargeGate()
	feed(&g, p, start, 10*time.Second, 7, SiteReading{Soc: 60, BatteryW: 50000, GridImportW: 0})
	if g.blocked {
		t.Fatal("gate still blocked after a minute of discharge")
	}
	return &g
}

func TestDischargeGate(t *testing.T) {
	p := DefaultSiteParams()
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("starts blocked and opens after 60 s of discharge", func(t *testing.T) {
		g := newDischargeGate()
		if !g.blocked {
			t.Fatal("a new gate must start blocked")
		}
		changes := feed(&g, p, start, 10*time.Second, 7, SiteReading{Soc: 60, BatteryW: 30000})
		if len(changes) != 1 || !changes[0].Equal(start.Add(60*time.Second)) || g.blocked {
			t.Fatalf("changes %v, blocked %v", changes, g.blocked)
		}
	})

	t.Run("short discharge does not open", func(t *testing.T) {
		g := newDischargeGate()
		feed(&g, p, start, 10*time.Second, 6, SiteReading{Soc: 60, BatteryW: 30000})
		if !g.blocked {
			t.Fatal("opened after 50 s")
		}
	})

	// 12-02 10:20–13:45Z: the battery charges from the grid at ~99 kW import
	t.Run("12-02 charging from the grid blocks after 90 s", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(2 * time.Minute)
		charge := SiteReading{Soc: 70, BatteryW: -88000, GridImportW: 99000}
		changes := feed(g, p, from, 10*time.Second, 9, charge) // 0..80 s
		if len(changes) != 0 || g.blocked {
			t.Fatal("blocked before 90 s of charging")
		}
		at := from.Add(90 * time.Second)
		changed, reason := g.update(&SiteReading{Soc: 70, BatteryW: -88000, GridImportW: 99000, MeasuredAt: at}, p)
		if !changed || !g.blocked || reason != "battery charging while importing" {
			t.Fatalf("charging from the grid did not block: %v %q", changed, reason)
		}
		b := computeBudget(BudgetInput{Usable: true, DischargeBlocked: g.blocked, OutsideKw: 1,
			Reading: &SiteReading{Soc: 70, Fresh: true, MeasuredAt: at}}, p)
		if b.DischargeKw != 0 {
			t.Fatalf("discharge %.1f kW counted while charging from the grid", b.DischargeKw)
		}
	})

	// P-166, 12-06: by day the logger sends the PV surplus into the battery
	// (~-15 kW). At a session start the site imports up to 12 kW for a few
	// seconds before the battery turns to discharge; that is not a block.
	t.Run("12-06 session start while charging from PV does not block", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		feed(g, p, from, 10*time.Second, 6, SiteReading{Soc: 60, BatteryW: -15000, PvW: 30000}) // no import
		feed(g, p, from.Add(60*time.Second), 10*time.Second, 2, SiteReading{Soc: 60, BatteryW: -15000, PvW: 30000, GridImportW: 12000})
		feed(g, p, from.Add(80*time.Second), 10*time.Second, 10, SiteReading{Soc: 60, BatteryW: 40000, PvW: 30000})
		if g.blocked {
			t.Fatal("a 20 s import at a session start blocked the discharge")
		}
	})

	t.Run("charging under 90 s, then discharging, does not block", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		changes := feed(g, p, from, 10*time.Second, 9, SiteReading{Soc: 60, BatteryW: -15000, GridImportW: 12000}) // 80 s
		changes = append(changes, feed(g, p, from.Add(90*time.Second), 10*time.Second, 10, SiteReading{Soc: 60, BatteryW: 40000})...)
		if len(changes) != 0 || g.blocked {
			t.Fatalf("blocked: %v", changes)
		}
	})

	t.Run("a break in the charge restarts its timer", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		charge := SiteReading{Soc: 60, BatteryW: -15000, GridImportW: 12000}
		feed(g, p, from, 10*time.Second, 8, charge) // 0..70 s
		feed(g, p, from.Add(80*time.Second), 10*time.Second, 1, SiteReading{Soc: 60, BatteryW: 20000})
		feed(g, p, from.Add(90*time.Second), 10*time.Second, 8, charge) // 90..160 s
		if g.blocked {
			t.Fatal("charge before the break was counted")
		}
		feed(g, p, from.Add(170*time.Second), 10*time.Second, 2, charge) // 170, 180 s
		if !g.blocked {
			t.Fatal("not blocked after 90 s of charging since the break")
		}
	})

	t.Run("charging at the SoC floor blocks too", func(t *testing.T) {
		g := allowedGate(t, p, start)
		changes := feed(g, p, start.Add(5*time.Minute), 10*time.Second, 10, SiteReading{Soc: 5, BatteryW: -60000, GridImportW: 61000})
		if len(changes) != 1 || !changes[0].Equal(start.Add(5*time.Minute+90*time.Second)) || !g.blocked {
			t.Fatalf("changes %v, blocked %v", changes, g.blocked)
		}
	})

	t.Run("charge time counts towards the idle hold", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		feed(g, p, from, 10*time.Second, 5, SiteReading{Soc: 60, BatteryW: -15000, GridImportW: 12000}) // 0..40 s
		changes := feed(g, p, from.Add(50*time.Second), 10*time.Second, 2, SiteReading{Soc: 60, GridImportW: 12000})
		if len(changes) != 1 || !changes[0].Equal(from.Add(60*time.Second)) || !g.blocked {
			t.Fatalf("changes %v: 60 s without discharge while importing must block", changes)
		}
	})

	// 12-02…12-04: SoC 98 %, the battery stands still while the site imports
	t.Run("12-02..12-04 idle at 98 % blocks after 60 s", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		idle := SiteReading{Soc: 98, BatteryW: 0, GridImportW: 79000}
		changes := feed(g, p, from, 10*time.Second, 6, idle) // 0..50 s
		if len(changes) != 0 || g.blocked {
			t.Fatal("blocked before 60 s")
		}
		changes = feed(g, p, from.Add(60*time.Second), 10*time.Second, 1, idle)
		if len(changes) != 1 || !g.blocked {
			t.Fatal("not blocked after 60 s of import without discharge")
		}
		b := computeBudget(BudgetInput{Usable: true, DischargeBlocked: g.blocked, OutsideKw: 1,
			Reading: &SiteReading{Soc: 98, Fresh: true, MeasuredAt: from}}, p)
		if b.DischargeKw != 0 || !near(b.Kw, 94, 1e-9) {
			t.Fatalf("budget %+v, want no discharge and 94 kW", b)
		}
	})

	t.Run("small import does not block", func(t *testing.T) {
		g := allowedGate(t, p, start)
		feed(g, p, start.Add(5*time.Minute), 10*time.Second, 20, SiteReading{Soc: 98, BatteryW: 0, GridImportW: 1200})
		if g.blocked {
			t.Fatal("blocked on 1.2 kW background import")
		}
	})

	t.Run("at the floor the battery may stand still", func(t *testing.T) {
		g := allowedGate(t, p, start)
		feed(g, p, start.Add(5*time.Minute), 10*time.Second, 20, SiteReading{Soc: 8, BatteryW: 0, GridImportW: 50000})
		if g.blocked {
			t.Fatal("blocked at the SoC floor")
		}
	})

	t.Run("a discharge interrupts the idle timer", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		feed(g, p, from, 10*time.Second, 5, SiteReading{Soc: 98, GridImportW: 50000})
		feed(g, p, from.Add(50*time.Second), 10*time.Second, 1, SiteReading{Soc: 98, BatteryW: 20000, GridImportW: 30000})
		feed(g, p, from.Add(60*time.Second), 10*time.Second, 5, SiteReading{Soc: 98, GridImportW: 50000})
		if g.blocked {
			t.Fatal("idle time before the discharge was counted")
		}
	})

	t.Run("a gap in frames restarts the timers", func(t *testing.T) {
		g := allowedGate(t, p, start)
		from := start.Add(5 * time.Minute)
		idle := SiteReading{Soc: 98, GridImportW: 50000}
		feed(g, p, from, 10*time.Second, 3, idle)                     // 0..20 s
		feed(g, p, from.Add(70*time.Second), 10*time.Second, 1, idle) // after a 50 s gap
		if g.blocked {
			t.Fatal("blocked across a gap in the data")
		}
	})

	t.Run("a repeated frame is ignored", func(t *testing.T) {
		g := newDischargeGate()
		r := SiteReading{Soc: 60, BatteryW: 30000, MeasuredAt: start}
		for i := 0; i < 10; i++ {
			g.update(&r, p)
		}
		if !g.blocked {
			t.Fatal("one frame read ten times counted as a minute")
		}
	})

	t.Run("blocked, then released after 60 s of discharge", func(t *testing.T) {
		g := allowedGate(t, p, start)
		feed(g, p, start.Add(2*time.Minute), 10*time.Second, 10, SiteReading{Soc: 70, BatteryW: -50000, GridImportW: 60000})
		if !g.blocked {
			t.Fatal("not blocked")
		}
		changes := feed(g, p, start.Add(3*time.Minute+40*time.Second), 10*time.Second, 7, SiteReading{Soc: 70, BatteryW: 40000})
		if len(changes) != 1 || g.blocked {
			t.Fatalf("not released: %v", changes)
		}
	})
}

func TestOutsideTracker(t *testing.T) {
	hold := 5 * time.Minute
	var o outsideTracker
	if o.value(t0, hold) != 0 {
		t.Fatal("empty tracker")
	}
	o.observe(t0, 10, hold)
	o.observe(t0.Add(30*time.Second), 35, hold)
	if v := o.value(t0.Add(30*time.Second), hold); v != 35 {
		t.Fatalf("rise not taken at once: %.1f", v)
	}
	o.observe(t0.Add(60*time.Second), 5, hold)
	if v := o.value(t0.Add(4*time.Minute), hold); v != 35 {
		t.Fatalf("fall taken before the hold: %.1f", v)
	}
	o.observe(t0.Add(5*time.Minute+31*time.Second), 5, hold)
	if v := o.value(t0.Add(5*time.Minute+31*time.Second), hold); v != 5 {
		t.Fatalf("fall not taken after the hold: %.1f", v)
	}
	// with nothing recent, the last one known (safe mode)
	if v := o.value(t0.Add(time.Hour), hold); v != 5 {
		t.Fatalf("last known: %.1f", v)
	}
}

func TestSiteParamsFrom(t *testing.T) {
	p := SiteParamsFrom(config.SitePower{MarginKw: 6, HorizonMin: 30, MinAmps: 16, IntervalS: 20})
	if p.MarginKw != 6 || p.HorizonH != 0.5 || p.MinAmps != 16 || p.Interval != 20*time.Second {
		t.Fatalf("configured values not applied: %+v", p)
	}
	if p.GridLimitKw != 99 || p.SocFloor != 8 || p.MaxAmps != 150 || p.KwPerAmp != 0.693 || p.Poll != 10*time.Second {
		t.Fatalf("defaults not kept: %+v", p)
	}
	if p.GateChargeHold != 90*time.Second || p.GateAlertDelay != 180*time.Second {
		t.Fatalf("gate defaults: %v %v", p.GateChargeHold, p.GateAlertDelay)
	}
	p = SiteParamsFrom(config.SitePower{GateChargeHoldS: 120, GateAlertDelayS: 300})
	if p.GateChargeHold != 120*time.Second || p.GateAlertDelay != 300*time.Second {
		t.Fatalf("gate values not applied: %v %v", p.GateChargeHold, p.GateAlertDelay)
	}
}

func TestValidateSitePower(t *testing.T) {
	ok := config.SitePower{LocationId: "ELP", GokUrl: "http://127.0.0.1", GokToken: "x", AgentId: "a"}
	if err := validateSitePower(ok); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.GokToken = ""
	if err := validateSitePower(bad); err == nil {
		t.Fatal("missing token accepted")
	}
	bad = ok
	bad.MinAmps, bad.MaxAmps = 50, 40
	if err := validateSitePower(bad); err == nil {
		t.Fatal("min above max accepted")
	}
}
