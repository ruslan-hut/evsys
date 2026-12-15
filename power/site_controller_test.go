package power

import (
	"context"
	"encoding/json"
	"evsys/entity"
	"evsys/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "test-token"

// fakeGok is a stand-in for gok-cs GET /api/site-power.
type fakeGok struct {
	mutex   sync.Mutex
	reading SiteReading
	status  int
	calls   int
	lastReq *http.Request
	srv     *httptest.Server
}

func newFakeGok(t *testing.T) *fakeGok {
	g := &fakeGok{status: http.StatusOK}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mutex.Lock()
		defer g.mutex.Unlock()
		g.calls++
		g.lastReq = r.Clone(context.Background())
		if r.URL.Path != "/api/site-power" || r.Header.Get("Authorization") != "Token "+testToken {
			http.NotFound(w, r)
			return
		}
		if g.status != http.StatusOK {
			w.WriteHeader(g.status)
			return
		}
		_ = json.NewEncoder(w).Encode(g.reading)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGok) set(r SiteReading) {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	g.reading = r
	g.status = http.StatusOK
}

func (g *fakeGok) fail(status int) {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	g.status = status
}

func (g *fakeGok) requests() int {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	return g.calls
}

type fakeClock struct {
	mutex sync.Mutex
	t     time.Time
}

func (c *fakeClock) now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.t = c.t.Add(d)
}

type fakeMeter struct {
	mutex sync.Mutex
	power map[int]int
	at    map[int]time.Time
}

func (m *fakeMeter) set(tx, watts int, at time.Time) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.power == nil {
		m.power, m.at = map[int]int{}, map[int]time.Time{}
	}
	m.power[tx], m.at[tx] = watts, at
}

func (m *fakeMeter) SessionPower(tx int) (int, time.Time, bool) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	w, ok := m.power[tx]
	return w, m.at[tx], ok
}

// warnLog captures warnings (the alerts) next to the feature events.
type warnLog struct {
	stubLog
	wmutex sync.Mutex
	warns  []string
}

func (w *warnLog) Warn(text string) {
	w.wmutex.Lock()
	defer w.wmutex.Unlock()
	w.warns = append(w.warns, text)
}

func (w *warnLog) hasWarn(sub string) bool {
	w.wmutex.Lock()
	defer w.wmutex.Unlock()
	for _, s := range w.warns {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

type fakeAlerter struct {
	mutex  sync.Mutex
	alerts []string
}

func (a *fakeAlerter) SiteAlert(locationId, text string) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.alerts = append(a.alerts, locationId+": "+text)
}

func (a *fakeAlerter) all() []string {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return append([]string{}, a.alerts...)
}

// count returns how many alerts contain sub.
func (a *fakeAlerter) count(sub string) int {
	n := 0
	for _, s := range a.all() {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

type journalRepo struct {
	stubRepo
	jmutex    sync.Mutex
	decisions []*entity.SitePowerDecision
}

func (j *journalRepo) SaveSitePowerDecision(d *entity.SitePowerDecision) error {
	j.jmutex.Lock()
	defer j.jmutex.Unlock()
	j.decisions = append(j.decisions, d)
	return nil
}

func (j *journalRepo) journaled() []*entity.SitePowerDecision {
	j.jmutex.Lock()
	defer j.jmutex.Unlock()
	return append([]*entity.SitePowerDecision{}, j.decisions...)
}

type siteFixture struct {
	lb         *LoadBalancer
	site       *siteController
	connectors []*entity.Connector
	server     *stubServer
	repo       *journalRepo
	log        *warnLog
	gok        *fakeGok
	clock      *fakeClock
	meter      *fakeMeter
	alerts     *fakeAlerter
}

func newSiteFixture(t *testing.T, connectorCount int) *siteFixture {
	connectors := make([]*entity.Connector, connectorCount)
	for i := range connectors {
		connectors[i] = entity.NewConnector(i+1, "chp1")
	}
	chp := &entity.ChargePoint{Id: "chp1", LocationId: "loc1", SmartCharging: true, Connectors: connectors}
	location := &entity.Location{Id: "loc1", Evses: []*entity.ChargePoint{chp}}
	repo := &journalRepo{stubRepo: stubRepo{chargePoint: chp, location: location}}
	server := &stubServer{}
	log := &warnLog{}
	lb := NewLoadBalancer(repo, server, log)
	gok := newFakeGok(t)
	clock := &fakeClock{t: time.Date(2026, 11, 29, 16, 45, 0, 0, time.UTC)}
	meter := &fakeMeter{}
	site := newSiteController("loc1", DefaultSiteParams(),
		newGokClient(gok.srv.URL, testToken, "agent", "ess"), clock.now)
	alerts := &fakeAlerter{}
	lb.addSite(site, meter, alerts)
	t.Cleanup(lb.StopSitePower)
	return &siteFixture{lb, site, connectors, server, repo, log, gok, clock, meter, alerts}
}

// reading returns a fresh frame measured now.
func (f *siteFixture) reading(r SiteReading) {
	r.MeasuredAt = f.clock.now()
	r.Fresh = true
	f.gok.set(r)
	f.lb.pollSite(f.site)
}

// gateOpen feeds a minute of battery discharge so the discharge counts.
func (f *siteFixture) gateOpen(soc float64) {
	for i := 0; i < 7; i++ {
		f.reading(SiteReading{Soc: soc, BatteryW: 20000, LoadW: 20000})
		f.clock.advance(10 * time.Second)
	}
}

func lastLimit(server *stubServer, tx int) int {
	limits := txProfileLimits(server, tx)
	if len(limits) == 0 {
		return 0
	}
	return limits[len(limits)-1]
}

func TestGokClient(t *testing.T) {
	g := newFakeGok(t)
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	g.set(SiteReading{Soc: 42.5, DischargeableWh: 40470, BatteryW: 12000, PvW: 3000, GridImportW: -500,
		LoadW: 14500, MeasuredAt: at, Fresh: true, QuarterStart: at, GridImportQuarterWh: 120, QuarterCoverage: 0.9})

	c := newGokClient(g.srv.URL+"/", testToken, "0ccc42b67c3cd0a4", "ess")
	r, err := c.fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Soc != 42.5 || r.BatteryW != 12000 || r.GridImportW != -500 || !r.MeasuredAt.Equal(at) || !r.Fresh ||
		r.QuarterCoverage != 0.9 || r.GridImportQuarterWh != 120 || r.DischargeableWh != 40470 {
		t.Fatalf("decoded %+v", r)
	}
	q := g.lastReq.URL.Query()
	if q.Get("agent_id") != "0ccc42b67c3cd0a4" || q.Get("battery") != "ess" {
		t.Fatalf("query %s", g.lastReq.URL.RawQuery)
	}

	if _, err := newGokClient(g.srv.URL, "wrong", "a", "ess").fetch(context.Background()); err == nil {
		t.Fatal("wrong token accepted")
	}
	g.fail(http.StatusInternalServerError)
	if _, err := c.fetch(context.Background()); err == nil {
		t.Fatal("status 500 accepted")
	}
	g.set(SiteReading{Soc: 1}) // no measured_at
	if _, err := c.fetch(context.Background()); err == nil {
		t.Fatal("answer without measured_at accepted")
	}
}

// With the feature off - not configured, disabled, or enabled for another
// location - the slots are assigned exactly as before.
func TestSitePowerOffKeepsSlots(t *testing.T) {
	gok := newFakeGok(t)
	configs := map[string][]config.SitePower{
		"not configured":   nil,
		"disabled":         {{LocationId: "loc1", Enabled: false, GokUrl: gok.srv.URL, GokToken: testToken, AgentId: "a"}},
		"another location": {{LocationId: "other", Enabled: true, GokUrl: gok.srv.URL, GokToken: testToken, AgentId: "a"}},
		"incomplete":       {{LocationId: "loc1", Enabled: true, GokUrl: gok.srv.URL}},
		// evsys.yml after deploy with SITE_POWER_GOK_TOKEN unset
		"enabled, empty token": {{LocationId: "loc1", Enabled: true, GokUrl: gok.srv.URL, GokToken: "",
			AgentId: "0ccc42b67c3cd0a4", Battery: "ess"}},
	}
	for name, conf := range configs {
		t.Run(name, func(t *testing.T) {
			lb, connectors := newTestBalancer(5)
			lb.EnableSitePower(conf, &fakeMeter{}, &fakeAlerter{})
			defer lb.StopSitePower()
			if lb.sites["loc1"] != nil {
				t.Fatal("loc1 under the dynamic limit")
			}
			want := append(append([]int{}, powerSlots...), baseLimit, baseLimit)
			for i, w := range want {
				connectors[i].CurrentTransactionId = i
				lb.CheckPowerLimit("chp1")
				if got := connectors[i].CurrentPowerLimit; got != w {
					t.Fatalf("connector %d: %d A, want %d A", i+1, got, w)
				}
			}
		})
	}
}

// 29.11 16:45Z end to end: the session starts while its power is unknown and
// gets the whole budget; once its reading explains 101 of the 136 kW the site
// draws, the remaining 35 kW is uncontrolled load and the session goes down to
// 86 A (~60 kW) at once.
func TestSitePower2911EndToEnd(t *testing.T) {
	f := newSiteFixture(t, 2)
	at2911 := SiteReading{Soc: 5, PvW: 0, LoadW: 136000, GridImportW: 136000, BatteryW: 0}
	f.reading(at2911)

	f.connectors[0].CurrentTransactionId = 5432
	f.lb.CheckPowerLimit("chp1")
	if got := lastLimit(f.server, 5432); got != 137 { // 95 kW, nothing known about the outside load yet
		t.Fatalf("first limit %d A, want 137 A", got)
	}

	f.clock.advance(30 * time.Second)
	f.meter.set(5432, 101000, f.clock.now())
	f.reading(at2911)
	f.lb.rebalanceSiteById(f.site, "timer")
	if got := lastLimit(f.server, 5432); got != 86 {
		t.Fatalf("limit %d A, want 86 A (~60 kW)", got)
	}
	if got := f.repo.txLimits[5432]; got != 86 {
		t.Fatalf("transaction recorded %d A", got)
	}
	// journal: normal mode, 35 kW outside, 60 kW budget
	var d *entity.SitePowerDecision
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j := f.repo.journaled(); len(j) > 0 && j[len(j)-1].BudgetKw < 61 {
			d = j[len(j)-1]
			break
		}
		time.Sleep(time.Millisecond)
	}
	if d == nil || d.Mode != ModeNormal || !near(d.OutsideKw, 35, 1e-6) || !near(d.BudgetKw, 60, 1e-6) ||
		len(d.Sessions) != 1 || d.Sessions[0].Amps != 86 || !d.Sessions[0].Changed {
		t.Fatalf("journal entry %+v", d)
	}
}

func TestSitePowerSafeMode(t *testing.T) {
	f := newSiteFixture(t, 2)
	f.gok.fail(http.StatusServiceUnavailable)
	f.lb.pollSite(f.site)

	f.connectors[0].CurrentTransactionId = 1
	f.lb.CheckPowerLimit("chp1")
	if got := lastLimit(f.server, 1); got != 129 {
		t.Fatalf("one session in safe mode: %d A, want 129 A", got)
	}
	if !f.log.hasWarn("SAFE MODE") {
		t.Fatal("safe mode not alerted")
	}
	f.connectors[1].CurrentTransactionId = 2
	f.lb.CheckPowerLimit("chp1")
	if a, b := lastLimit(f.server, 1), lastLimit(f.server, 2); a != 64 || b != 64 {
		t.Fatalf("two sessions in safe mode: %d/%d A, want 64/64 A", a, b)
	}

	// a stale frame is no better than none
	f.gok.set(SiteReading{Soc: 90, PvW: 80000, MeasuredAt: f.clock.now().Add(-2 * time.Minute), Fresh: true})
	f.lb.pollSite(f.site)
	f.clock.advance(3 * time.Minute)
	f.lb.rebalanceSiteById(f.site, "timer")
	if a := lastLimit(f.server, 1); a != 64 {
		t.Fatalf("stale frame raised the limit to %d A", a)
	}
}

func TestSitePowerBelowMinimum(t *testing.T) {
	f := newSiteFixture(t, 3)
	// empty battery, 93 kW of uncontrolled load: 2 kW for three sessions
	f.reading(SiteReading{Soc: 5, LoadW: 93000, GridImportW: 93000})
	for i := range f.connectors {
		f.connectors[i].CurrentTransactionId = 10 + i
		f.meter.set(10+i, 0, f.clock.now())
	}
	f.lb.rebalanceSiteById(f.site, "timer") // sessions just started: load not yet attributed
	f.clock.advance(30 * time.Second)
	for i := range f.connectors {
		f.meter.set(10+i, 0, f.clock.now())
	}
	f.reading(SiteReading{Soc: 5, LoadW: 93000, GridImportW: 93000})
	f.lb.rebalanceSiteById(f.site, "timer")
	for i := range f.connectors {
		if got := lastLimit(f.server, 10+i); got != 10 {
			t.Fatalf("session %d: %d A, want the minimum 10 A", i, got)
		}
	}
	if !f.log.hasWarn("below the minimum") {
		t.Fatal("not alerted")
	}
}

// Down at once, up only after 2 minutes and by at least 10 A. The car draws
// 100 kW throughout, so it is always held by its limit; 1 kW is outside load.
func TestSitePowerHysteresis(t *testing.T) {
	f := newSiteFixture(t, 1)
	f.gateOpen(30)
	f.connectors[0].CurrentTransactionId = 7
	step := func(advance time.Duration, soc, pvKw float64) int {
		f.clock.advance(advance)
		f.meter.set(7, 100000, f.clock.now())
		f.reading(SiteReading{Soc: soc, PvW: pvKw * 1000, LoadW: 101000, GridImportW: 101000 - pvKw*1000})
		f.lb.rebalanceSiteById(f.site, "timer")
		return lastLimit(f.server, 7)
	}
	if got := step(0, 30, 0); got != 150 { // 95 + 94.6 discharge
		t.Fatalf("start: %d A, want 150 A", got)
	}
	// the battery reaches the floor: 94 kW, down at once
	if got := step(30*time.Second, 8, 0); got != 135 {
		t.Fatalf("down: %d A, want 135 A", got)
	}
	// PV 40 kW 30 s later: 134 kW would allow 150 A, but not yet
	if got := step(30*time.Second, 8, 40); got != 135 {
		t.Fatalf("raised within 2 minutes: %d A", got)
	}
	// 2 minutes after the last change: up
	if got := step(2*time.Minute, 8, 40); got != 150 {
		t.Fatalf("not raised after 2 minutes: %d A", got)
	}
	// PV 9 kW: 103 kW, 148 A - less than 5 A down, ignored
	sent := len(txProfileLimits(f.server, 7))
	if got := step(30*time.Second, 8, 9); got != 150 || len(txProfileLimits(f.server, 7)) != sent {
		t.Fatalf("small drop sent: %v", txProfileLimits(f.server, 7))
	}
	// PV 7 kW: 101 kW, 145 A - 5 A down, sent at once
	if got := step(10*time.Second, 8, 7); got != 145 {
		t.Fatalf("5 A drop: %d A, want 145 A", got)
	}
	// up by less than 10 A after 2 minutes: ignored
	if got := step(3*time.Minute, 8, 9); got != 145 {
		t.Fatalf("3 A rise sent: %d A", got)
	}
}

// 12-02…12-04: SoC 98 % and the battery does not discharge. Two fast sessions
// get 150 A each while the discharge is counted; a minute of import without
// discharge drops it, and both go down at once to share 94 kW.
func TestSitePowerDischargeNotAllowed(t *testing.T) {
	f := newSiteFixture(t, 2)
	f.gateOpen(98)
	frame := SiteReading{Soc: 98, LoadW: 201000, GridImportW: 201000}
	f.connectors[0].CurrentTransactionId = 5443
	f.connectors[1].CurrentTransactionId = 5444
	f.meter.set(5443, 100000, f.clock.now())
	f.meter.set(5444, 100000, f.clock.now())
	f.reading(frame)
	f.lb.CheckPowerLimit("chp1")
	if a, b := lastLimit(f.server, 5443), lastLimit(f.server, 5444); a != 150 || b != 150 {
		t.Fatalf("start: %d/%d A, want 150/150 A", a, b)
	}
	for i := 0; i < 6; i++ {
		f.clock.advance(10 * time.Second)
		f.meter.set(5443, 100000, f.clock.now())
		f.meter.set(5444, 100000, f.clock.now())
		f.reading(frame)
	}
	if !f.site.blocked() {
		t.Fatal("discharge still counted after 60 s of import without discharge")
	}
	if !f.log.hasWarn("discharge NOT allowed") {
		t.Fatal("flag change not alerted")
	}
	if a, b := lastLimit(f.server, 5443), lastLimit(f.server, 5444); a != 67 || b != 67 {
		t.Fatalf("after the flag: %d/%d A, want 67/67 A (47 kW each)", a, b)
	}
}

// P-162, night TOU: the logger charges the battery from the grid at 60 kW while
// 1 kW of the site is not the sessions. One session gets 95 - 1 - 60 = 34 kW,
// 49 A; without the deduction it would get 94 kW, 135 A, and the import would
// reach ~155 kW.
func TestSitePowerNightGridCharge(t *testing.T) {
	f := newSiteFixture(t, 1)
	night := func(sessionKw float64) SiteReading {
		load := 1000 + sessionKw*1000
		return SiteReading{Soc: 40, BatteryW: -60000, PvW: 0, LoadW: load, GridImportW: load + 60000}
	}
	// no sessions yet: the 1 kW outside load is learned once the set settles
	f.reading(night(0))
	f.lb.rebalanceSiteById(f.site, "timer")
	f.clock.advance(30 * time.Second)
	f.reading(night(0))
	f.lb.rebalanceSiteById(f.site, "timer")
	if !f.site.blocked() {
		t.Fatal("discharge counted while charging from the grid")
	}

	f.connectors[0].CurrentTransactionId = 6200
	f.lb.CheckPowerLimit("chp1")
	if got := lastLimit(f.server, 6200); got != 49 {
		t.Fatalf("limit %d A, want 49 A (34 kW)", got)
	}

	// the session takes its 34 kW: nothing changes
	f.clock.advance(30 * time.Second)
	f.meter.set(6200, 33957, f.clock.now())
	f.reading(night(33.957))
	f.lb.rebalanceSiteById(f.site, "timer")
	if got := lastLimit(f.server, 6200); got != 49 {
		t.Fatalf("limit %d A after the reading, want 49 A", got)
	}

	var d *entity.SitePowerDecision
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j := f.repo.journaled(); len(j) > 0 {
			d = j[len(j)-1]
			break
		}
		time.Sleep(time.Millisecond)
	}
	if d == nil || !near(d.GridChargeKw, 60, 1e-6) || !near(d.BudgetKw, 34, 1e-6) || d.Mode != ModeNormal {
		t.Fatalf("journal entry %+v", d)
	}
	f.log.waitForEvent(t, "grid charge 60.0")
}

// The timer drives polling and recalculation without any session event.
func TestSitePowerLoop(t *testing.T) {
	f := newSiteFixture(t, 1)
	f.site.params.Poll = 5 * time.Millisecond
	f.site.params.Interval = 10 * time.Millisecond
	f.site.now = time.Now
	f.gok.set(SiteReading{Soc: 5, LoadW: 1000, MeasuredAt: time.Now(), Fresh: true})
	f.connectors[0].CurrentTransactionId = 3
	f.connectors[0].CurrentPowerLimit = 160 // a slot from before the switch
	go f.lb.runSite(f.site)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if lastLimit(f.server, 3) == 137 && f.gok.requests() >= 2 {
			break
		}
		f.gok.set(SiteReading{Soc: 5, LoadW: 1000, MeasuredAt: time.Now(), Fresh: true})
		time.Sleep(5 * time.Millisecond)
	}
	f.lb.StopSitePower()
	if got := lastLimit(f.server, 3); got != 137 {
		t.Fatalf("timer did not lower the slot: %d A", got)
	}
}

// Alerts go out once when a state begins and once when it ends, not on every
// recalculation.
func TestSiteAlertsOncePerState(t *testing.T) {
	t.Run("safe mode", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.connectors[0].CurrentTransactionId = 1
		f.gok.fail(http.StatusServiceUnavailable)
		for i := 0; i < 5; i++ {
			f.lb.pollSite(f.site)
			f.lb.rebalanceSiteById(f.site, "timer")
			f.clock.advance(30 * time.Second)
		}
		if n := f.alerts.count("SAFE MODE"); n != 1 {
			t.Fatalf("%d safe mode alerts: %v", n, f.alerts.all())
		}
		for i := 0; i < 3; i++ {
			f.reading(SiteReading{Soc: 50, LoadW: 1000})
			f.lb.rebalanceSiteById(f.site, "timer")
			f.clock.advance(30 * time.Second)
		}
		if n := f.alerts.count("Restored: site data back"); n != 1 {
			t.Fatalf("%d recovery alerts: %v", n, f.alerts.all())
		}
		if !strings.HasPrefix(f.alerts.all()[0], "loc1: Site power: SAFE MODE") {
			t.Fatalf("alert text %q", f.alerts.all()[0])
		}
	})

	t.Run("budget below the minimum", func(t *testing.T) {
		f := newSiteFixture(t, 3)
		short := SiteReading{Soc: 5, LoadW: 93000, GridImportW: 93000}
		for i := range f.connectors {
			f.connectors[i].CurrentTransactionId = 10 + i
		}
		for i := 0; i < 5; i++ {
			for j := range f.connectors {
				f.meter.set(10+j, 0, f.clock.now())
			}
			f.reading(short)
			f.lb.rebalanceSiteById(f.site, "timer")
			f.clock.advance(30 * time.Second)
		}
		if n := f.alerts.count("below the minimum"); n != 1 {
			t.Fatalf("%d alerts: %v", n, f.alerts.all())
		}
		// the uncontrolled load is gone; it is let go after the 5-minute hold
		for i := 0; i < 14; i++ {
			for j := range f.connectors {
				f.meter.set(10+j, 0, f.clock.now())
			}
			f.reading(SiteReading{Soc: 5, LoadW: 1000, GridImportW: 1000})
			f.lb.rebalanceSiteById(f.site, "timer")
			f.clock.advance(30 * time.Second)
		}
		if n := f.alerts.count("Restored: budget"); n != 1 {
			t.Fatalf("%d recovery alerts: %v", n, f.alerts.all())
		}
	})

	t.Run("discharge not allowed", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(98) // the release after a restart is not news
		if n := len(f.alerts.all()); n != 0 {
			t.Fatalf("alerted the first release: %v", f.alerts.all())
		}
		for i := 0; i < 30; i++ { // five minutes of import without discharge
			f.clock.advance(10 * time.Second)
			f.reading(SiteReading{Soc: 98, LoadW: 50000, GridImportW: 50000})
		}
		if n := f.alerts.count("discharge NOT allowed"); n != 1 {
			t.Fatalf("%d alerts: %v", n, f.alerts.all())
		}
		for i := 0; i < 12; i++ {
			f.clock.advance(10 * time.Second)
			f.reading(SiteReading{Soc: 98, LoadW: 50000, BatteryW: 50000})
		}
		if n := f.alerts.count("Restored: battery discharging"); n != 1 {
			t.Fatalf("%d recovery alerts: %v", n, f.alerts.all())
		}
	})
}

// P-166: a block is alerted only once it is GateAlertDelay (180 s) old; one
// released sooner is in the log, not in Telegram. The flag itself and the
// recalculation are not delayed.
func TestSiteGateAlertDelay(t *testing.T) {
	charge := SiteReading{Soc: 60, BatteryW: -15000, LoadW: 20000, GridImportW: 12000}
	discharge := SiteReading{Soc: 60, BatteryW: 40000, LoadW: 40000}

	t.Run("a session start while charging from PV is not news", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(60)
		for i := 0; i < 3; i++ { // 20 s of import while the battery still charges
			f.clock.advance(10 * time.Second)
			f.reading(charge)
		}
		for i := 0; i < 20; i++ {
			f.clock.advance(10 * time.Second)
			f.reading(discharge)
		}
		if f.site.blocked() || f.log.hasWarn("discharge NOT allowed") {
			t.Fatal("a 20 s charge at a session start blocked the discharge")
		}
		if n := len(f.alerts.all()); n != 0 {
			t.Fatalf("alerts: %v", f.alerts.all())
		}
	})

	t.Run("a short block is logged, not alerted", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(60)
		for i := 0; i < 10; i++ { // blocks at 90 s
			f.clock.advance(10 * time.Second)
			f.reading(charge)
		}
		if !f.site.blocked() || !f.log.hasWarn("discharge NOT allowed (battery charging while importing)") {
			t.Fatal("90 s of charging while importing did not block")
		}
		for i := 0; i < 12; i++ { // released 60 s later, well within 180 s
			f.clock.advance(10 * time.Second)
			f.reading(discharge)
		}
		if f.site.blocked() || !f.log.hasWarn("discharge allowed (battery discharging)") {
			t.Fatal("not released")
		}
		if n := len(f.alerts.all()); n != 0 {
			t.Fatalf("alerts: %v", f.alerts.all())
		}
	})

	t.Run("a long block is alerted once, then restored", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(60)
		var blockedAt time.Time
		for i := 0; i < 40; i++ {
			f.clock.advance(10 * time.Second)
			f.reading(charge)
			if blockedAt.IsZero() && f.site.blocked() {
				blockedAt = f.clock.now()
			}
			if n := f.alerts.count("discharge NOT allowed"); n > 0 && f.clock.now().Sub(blockedAt) < 180*time.Second {
				t.Fatalf("alerted %v after the block", f.clock.now().Sub(blockedAt))
			}
		}
		if n := f.alerts.count("Battery discharge NOT allowed: battery charging while importing"); n != 1 {
			t.Fatalf("%d alerts: %v", n, f.alerts.all())
		}
		for i := 0; i < 12; i++ {
			f.clock.advance(10 * time.Second)
			f.reading(discharge)
		}
		if n := f.alerts.count("Restored: battery discharging"); n != 1 || len(f.alerts.all()) != 2 {
			t.Fatalf("alerts: %v", f.alerts.all())
		}
	})

	t.Run("the block a restart begins with is not alerted", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		for i := 0; i < 40; i++ {
			f.clock.advance(10 * time.Second)
			f.reading(SiteReading{Soc: 40, BatteryW: -60000, LoadW: 1000, GridImportW: 61000})
		}
		if !f.site.blocked() || len(f.alerts.all()) != 0 {
			t.Fatalf("blocked %v, alerts %v", f.site.blocked(), f.alerts.all())
		}
	})

	t.Run("night grid charge after a day of discharge blocks and is alerted", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(40)
		night := SiteReading{Soc: 40, BatteryW: -60000, LoadW: 1000, GridImportW: 61000}
		for i := 0; i < 9; i++ { // 0..80 s: still counted
			f.clock.advance(10 * time.Second)
			f.reading(night)
		}
		if f.site.blocked() {
			t.Fatal("blocked before 90 s")
		}
		f.clock.advance(10 * time.Second)
		f.reading(night)
		if !f.site.blocked() {
			t.Fatal("night charge from the grid not blocked after 90 s")
		}
		for i := 0; i < 18; i++ {
			f.clock.advance(10 * time.Second)
			f.reading(night)
		}
		if n := f.alerts.count("discharge NOT allowed"); n != 1 {
			t.Fatalf("%d alerts: %v", n, f.alerts.all())
		}
	})
}


// P-166: the first night frame with the flag clear already counts no
// discharge, and the journal says why; a session start while the battery
// charges from PV keeps the discharge.
func TestSitePowerGridChargeHeld(t *testing.T) {
	lastDecision := func(t *testing.T, f *siteFixture, n int) *entity.SitePowerDecision {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if j := f.repo.journaled(); len(j) >= n {
				return j[len(j)-1]
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("no journal entry")
		return nil
	}

	t.Run("night charge with the flag clear", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(40)
		f.connectors[0].CurrentTransactionId = 6300
		f.clock.advance(10 * time.Second)
		f.reading(SiteReading{Soc: 40, BatteryW: -60000, LoadW: 1000, GridImportW: 61000})
		f.lb.rebalanceSiteById(f.site, "timer")
		if f.site.blocked() {
			t.Fatal("the flag is not to be set on the first frame")
		}
		d := lastDecision(t, f, 1)
		if d.DischargeKw != 0 || !d.GridChargeHeld || d.DischargeBlocked {
			t.Fatalf("journal entry %+v", d)
		}
		f.log.waitForEvent(t, "discharge 0.0 (grid charge)")
		if got := lastLimit(f.server, 6300); got > 50 {
			t.Fatalf("limit %d A with the battery charging from the grid", got)
		}
	})

	t.Run("session start while charging from PV", func(t *testing.T) {
		f := newSiteFixture(t, 1)
		f.gateOpen(40)
		f.connectors[0].CurrentTransactionId = 6301
		f.clock.advance(10 * time.Second)
		f.reading(SiteReading{Soc: 40, BatteryW: -15000, PvW: 17000, LoadW: 14000, GridImportW: 12000})
		f.lb.rebalanceSiteById(f.site, "timer")
		d := lastDecision(t, f, 1)
		if d.GridChargeHeld || !near(d.DischargeKw, availableDischargeKw(40, f.site.params), 1e-9) {
			t.Fatalf("journal entry %+v", d)
		}
	})
}

// p198Step advances the clock, reports the session's power and a site frame
// with plenty of battery, and runs the timer recalculation.
func (f *siteFixture) p198Step(advance time.Duration, tx int, watts int) int {
	f.clock.advance(advance)
	f.meter.set(tx, watts, f.clock.now())
	f.reading(SiteReading{Soc: 94.5, BatteryW: float64(watts), LoadW: float64(watts)})
	f.lb.rebalanceSiteById(f.site, "timer")
	return lastLimit(f.server, tx)
}

// P-198, 5533 (PE00001 B, 12-10): the car dropped to 7.8 kW and got 12 A; under
// 12 A it took 7.2-7.5 kW, short of 90 % of 12 x 0.693, so its demand stayed
// "known" and the limit never rose. With the bound at 0.62 kW/A it is held by
// its limit and is raised after UpEvery.
func TestSitePowerHeldAtLowLimitIsRaised(t *testing.T) {
	f := newSiteFixture(t, 1)
	f.gateOpen(94.5)
	c := f.connectors[0]
	c.CurrentTransactionId, c.CurrentPowerLimit, c.Status = 5533, 12, "Charging"
	f.site.lastChange[5533] = f.clock.now()

	if got := f.p198Step(30*time.Second, 5533, 7200); got != 0 {
		t.Fatalf("limit changed within UpEvery: %v", txProfileLimits(f.server, 5533))
	}
	if got := f.p198Step(90*time.Second, 5533, 7200); got != 150 {
		t.Fatalf("limit %d A after UpEvery, want 150 A: %v", got, txProfileLimits(f.server, 5533))
	}
}

// A session the car keeps below its limit by choice is given its share on
// trial once it has been below it TrialUpAfter; a car that does not take more
// goes back down once TrialHold is over, and is not tried again before
// TrialUpAfter has passed since the trial.
func TestSitePowerTrialRaise(t *testing.T) {
	f := newSiteFixture(t, 1)
	f.gateOpen(94.5)
	c := f.connectors[0]
	c.CurrentTransactionId, c.CurrentPowerLimit, c.Status = 9, 12, "Charging"
	f.site.lastChange[9] = f.clock.now()

	// 5 kW under 12 A: the car's choice, 5.5 kW -> 10 A, less than 5 A down;
	// first seen below its share at the first step, 5 minutes from there
	for i := 0; i < 10; i++ {
		if got := f.p198Step(30*time.Second, 9, 5000); got != 0 {
			t.Fatalf("step %d: limit sent before TrialUpAfter: %v", i, txProfileLimits(f.server, 9))
		}
	}
	got := f.p198Step(30*time.Second, 9, 5000)
	if got != 150 {
		t.Fatalf("no trial raise after TrialUpAfter: %v", txProfileLimits(f.server, 9))
	}
	f.log.waitForEvent(t, "trial raise to 150 A")
	trial := f.clock.now()
	// held for TrialHold even though the car still takes 5 kW
	if got := f.p198Step(90*time.Second, 9, 5000); got != 150 {
		t.Fatalf("trial dropped within TrialHold: %v", txProfileLimits(f.server, 9))
	}
	// the car did not take more: down by the usual rule
	if got := f.p198Step(30*time.Second, 9, 5000); got != 10 {
		t.Fatalf("limit %d A after a failed trial, want 10 A: %v", got, txProfileLimits(f.server, 9))
	}
	sent := len(txProfileLimits(f.server, 9))
	for f.clock.now().Sub(trial) < 5*time.Minute-30*time.Second {
		f.p198Step(30*time.Second, 9, 5000)
	}
	if n := len(txProfileLimits(f.server, 9)); n != sent {
		t.Fatalf("tried again within TrialUpAfter: %v", txProfileLimits(f.server, 9))
	}
	// below its share since the drop, five minutes later it is tried again
	for i := 0; i < 12 && lastLimit(f.server, 9) == 10; i++ {
		f.p198Step(30*time.Second, 9, 5000)
	}
	if got := lastLimit(f.server, 9); got != 150 {
		t.Fatalf("no second trial: %v", txProfileLimits(f.server, 9))
	}
}

// A trial the car takes up stays: 60 kW at 150 A is known demand of 66 kW,
// 95 A, and the next trial waits for the session to fall below its share again.
func TestSitePowerTrialTaken(t *testing.T) {
	f := newSiteFixture(t, 1)
	f.gateOpen(94.5)
	c := f.connectors[0]
	c.CurrentTransactionId, c.CurrentPowerLimit, c.Status = 9, 12, "Charging"
	f.site.lastChange[9] = f.clock.now()
	for i := 0; i < 11; i++ {
		f.p198Step(30*time.Second, 9, 5000)
	}
	if got := lastLimit(f.server, 9); got != 150 {
		t.Fatalf("no trial raise: %v", txProfileLimits(f.server, 9))
	}
	for i := 0; i < 5; i++ {
		f.p198Step(30*time.Second, 9, 60000)
	}
	if got := lastLimit(f.server, 9); got != 95 {
		t.Fatalf("limit %d A after the car took 60 kW, want 95 A: %v", got, txProfileLimits(f.server, 9))
	}
}

// No trial when the budget has no room: the share is the minimum anyway.
func TestSitePowerNoTrialWithoutBudget(t *testing.T) {
	f := newSiteFixture(t, 1)
	c := f.connectors[0]
	c.CurrentTransactionId, c.CurrentPowerLimit, c.Status = 9, 12, "Charging"
	f.site.lastChange[9] = f.clock.now()
	for i := 0; i < 30; i++ { // 15 minutes
		f.clock.advance(30 * time.Second)
		f.meter.set(9, 5000, f.clock.now())
		// floor SoC, no discharge; 92 kW the sessions do not explain
		f.reading(SiteReading{Soc: 8, LoadW: 97000, GridImportW: 97000})
		f.lb.rebalanceSiteById(f.site, "timer")
	}
	if limits := txProfileLimits(f.server, 9); len(limits) != 0 {
		t.Fatalf("limits sent without room in the budget: %v", limits)
	}
	if len(f.site.trialAt) != 0 {
		t.Fatalf("trial without room in the budget: %v", f.site.trialAt)
	}
}

// 12-10 06:39:14Z: the session was Finishing, its StopTransaction 3 s away, and
// the timer sent it 11 A, which the charge point refused. A connector whose
// session has ended gets no profile.
func TestSitePowerSkipsEndedSession(t *testing.T) {
	for _, status := range []string{"Finishing", "Available", "Faulted"} {
		t.Run(status, func(t *testing.T) {
			f := newSiteFixture(t, 2)
			f.gateOpen(94.5)
			ended, running := f.connectors[0], f.connectors[1]
			ended.CurrentTransactionId, ended.CurrentPowerLimit, ended.Status = 5533, 12, status
			running.CurrentTransactionId, running.Status = 5534, "Charging"
			f.meter.set(5533, 7500, f.clock.now())
			f.lb.rebalanceSiteById(f.site, "timer")
			if limits := txProfileLimits(f.server, 5533); len(limits) != 0 {
				t.Fatalf("profile sent to a %s connector: %v", status, limits)
			}
			if got := lastLimit(f.server, 5534); got != 150 {
				t.Fatalf("running session got %d A, want 150 A", got)
			}
			if ended.CurrentPowerLimit != 12 {
				t.Fatalf("ended connector's limit changed to %d", ended.CurrentPowerLimit)
			}
		})
	}
}
