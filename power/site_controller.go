package power

import (
	"context"
	"evsys/entity"
	"evsys/internal/config"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const siteFeatureName = "SitePower"

// SessionMeter gives the last known power of a running session; the system
// handler's lastMeter is behind it.
type SessionMeter interface {
	SessionPower(transactionId int) (watts int, at time.Time, ok bool)
}

// SitePowerJournal stores the decision journal. Optional: a repository that
// does not implement it leaves the journal in the feature log only.
type SitePowerJournal interface {
	SaveSitePowerDecision(decision *entity.SitePowerDecision) error
}

// SiteAlerter delivers site power alerts to the operators: the system handler
// passes them to the event listeners (Telegram, webhooks) as Alert events.
// One alert per change of state, and one when the state is over.
type SiteAlerter interface {
	SiteAlert(locationId, text string)
}

type siteFetcher interface {
	fetch(ctx context.Context) (*SiteReading, error)
}

// siteController holds the state of one location under the dynamic limit.
type siteController struct {
	locationId string
	params     SiteParams
	client     siteFetcher
	now        func() time.Time

	// mu guards the reading and what is derived from it; the poll loop writes
	// them while a rebalance reads them.
	mu         sync.Mutex
	reading    *SiteReading
	receivedAt time.Time
	fetchErr   error
	gate       dischargeGate
	outside    outsideTracker
	// gateAlerted: a "discharge not allowed" alert went out, so its release
	// is worth one too. The flag starts set without an alert, and its first
	// release after a restart is not news.
	gateAlerted bool
	// blockedSince and blockReason: when and why the flag was last set. Zero
	// for the block a controller starts with.
	blockedSince time.Time
	blockReason  string

	// The rest is only touched by rebalanceSite, under the balancer lock.
	lastChange map[int]time.Time // transaction id -> last limit sent
	// belowSince: since when a session has been kept below its fair share
	// with room in the budget; trialAt: when it was last raised on trial.
	belowSince   map[int]time.Time
	trialAt      map[int]time.Time
	lastMode     string
	lastBelowMin bool
	sessionsKey  string
	settleUntil  time.Time
}

func newSiteController(locationId string, params SiteParams, client siteFetcher, now func() time.Time) *siteController {
	return &siteController{
		locationId: locationId,
		params:     params,
		client:     client,
		now:        now,
		gate:       newDischargeGate(),
		lastChange: make(map[int]time.Time),
		belowSince: make(map[int]time.Time),
		trialAt:    make(map[int]time.Time),
	}
}

// validateSitePower reports why a location's configuration cannot be used.
func validateSitePower(c config.SitePower) error {
	var missing []string
	if c.LocationId == "" {
		missing = append(missing, "location_id")
	}
	if c.GokUrl == "" {
		missing = append(missing, "gok_url")
	}
	if c.GokToken == "" {
		missing = append(missing, "gok_token")
	}
	if c.AgentId == "" {
		missing = append(missing, "agent_id")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	p := SiteParamsFrom(c)
	if p.MinAmps > p.MaxAmps {
		return fmt.Errorf("min_amps %d above max_amps %d", p.MinAmps, p.MaxAmps)
	}
	return nil
}

// EnableSitePower switches the listed locations to the dynamic site limit and
// starts polling gok-cs for them. Locations with enabled false, or with an
// incomplete configuration, stay on the fixed slots. Call once, before the
// balancer gets its first session event.
func (lb *LoadBalancer) EnableSitePower(configs []config.SitePower, meter SessionMeter, alerts SiteAlerter) {
	for _, c := range configs {
		if !c.Enabled {
			continue
		}
		if lb.database == nil {
			lb.log.FeatureEvent(siteFeatureName, c.LocationId, "dynamic site limit needs the database; fixed slots stay")
			continue
		}
		if err := validateSitePower(c); err != nil {
			lb.log.Warn(fmt.Sprintf("site power for %s not enabled: %s; fixed slots stay", c.LocationId, err))
			continue
		}
		params := SiteParamsFrom(c)
		site := newSiteController(c.LocationId, params, newGokClient(c.GokUrl, c.GokToken, c.AgentId, c.Battery), time.Now)
		lb.addSite(site, meter, alerts)
		lb.log.FeatureEvent(siteFeatureName, c.LocationId, fmt.Sprintf(
			"dynamic site limit enabled: grid %.0f kW, margin %.0f kW, SoC floor %.0f %%, horizon %.1f h, %d-%d A",
			params.GridLimitKw, params.MarginKw, params.SocFloor, params.HorizonH, params.MinAmps, params.MaxAmps))
		go lb.runSite(site)
	}
}

func (lb *LoadBalancer) addSite(site *siteController, meter SessionMeter, alerts SiteAlerter) {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()
	if lb.sites == nil {
		lb.sites = make(map[string]*siteController)
	}
	if lb.stopSites == nil {
		lb.stopSites = make(chan struct{})
	}
	lb.sites[site.locationId] = site
	lb.meter = meter
	lb.alerts = alerts
}

// StopSitePower ends the poll and recalculation loops.
func (lb *LoadBalancer) StopSitePower() {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()
	if lb.stopSites != nil {
		close(lb.stopSites)
		lb.stopSites = nil
	}
}

func (lb *LoadBalancer) runSite(site *siteController) {
	lb.mutex.Lock()
	stop := lb.stopSites
	lb.mutex.Unlock()
	if stop == nil {
		return
	}
	poll := time.NewTicker(site.params.Poll)
	defer poll.Stop()
	recalc := time.NewTicker(site.params.Interval)
	defer recalc.Stop()
	lb.pollSite(site)
	for {
		select {
		case <-stop:
			return
		case <-poll.C:
			lb.pollSite(site)
		case <-recalc.C:
			lb.rebalanceSiteById(site, "timer")
		}
	}
}

// pollSite reads gok-cs once and feeds the discharge detector. A change of the
// "discharge not allowed" flag is journaled and recalculated at once; a block is
// alerted only once it is GateAlertDelay old, so it may be on a later poll.
func (lb *LoadBalancer) pollSite(site *siteController) {
	ctx, cancel := context.WithTimeout(context.Background(), gokRequestTimeout)
	defer cancel()
	reading, err := site.client.fetch(ctx)
	changed, reason := site.observe(reading, err)
	if err != nil {
		lb.log.Debug(fmt.Sprintf("site power %s: %s", site.locationId, err))
	}
	if changed {
		blocked := site.blocked()
		text := fmt.Sprintf("discharge %s (%s)", allowedText(!blocked), reason)
		lb.log.Warn(fmt.Sprintf("site power %s: %s", site.locationId, text))
	}
	switch alert, why := site.takeGateAlert(); alert {
	case gateAlertBlocked:
		lb.siteAlert(site.locationId, "Battery discharge NOT allowed: "+why+
			". Budget without the battery; sessions limited")
	case gateAlertRestored:
		lb.siteAlert(site.locationId, "Restored: battery discharging again, discharge counted")
	}
	if changed {
		lb.rebalanceSiteById(site, "discharge flag: "+reason)
	}
}

type gateAlert int

const (
	gateAlertNone gateAlert = iota
	gateAlertBlocked
	gateAlertRestored
)

// takeGateAlert reports which alert of the flag is due now, with the reason of
// the block: a block once it is GateAlertDelay old, and a release only of a
// block that was alerted. The block a controller starts with is never alerted.
func (s *siteController) takeGateAlert() (gateAlert, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gate.blocked {
		if !s.gateAlerted && !s.blockedSince.IsZero() && s.now().Sub(s.blockedSince) >= s.params.GateAlertDelay {
			s.gateAlerted = true
			return gateAlertBlocked, s.blockReason
		}
		return gateAlertNone, ""
	}
	if s.gateAlerted {
		s.gateAlerted = false
		return gateAlertRestored, ""
	}
	return gateAlertNone, ""
}

// siteAlert goes to the operators; the feature log already has the details.
func (lb *LoadBalancer) siteAlert(locationId, text string) {
	if lb.alerts != nil {
		lb.alerts.SiteAlert(locationId, "Site power: "+text)
	}
}

func allowedText(allowed bool) string {
	if allowed {
		return "allowed"
	}
	return "NOT allowed"
}

func (s *siteController) observe(reading *SiteReading, err error) (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.fetchErr = err
	if err != nil {
		return false, ""
	}
	s.reading = reading
	s.receivedAt = now
	if !reading.usable(now, now, s.params) {
		return false, ""
	}
	changed, reason := s.gate.update(reading, s.params)
	if changed {
		if s.gate.blocked {
			s.blockedSince, s.blockReason = now, reason
		} else {
			s.blockedSince, s.blockReason = time.Time{}, ""
		}
	}
	return changed, reason
}

func (s *siteController) blocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gate.blocked
}

// budgetInput takes a consistent view of the site. observeOutside is false
// while the session readings cannot explain the site load (a session without a
// reading, or one just started or stopped), so a transient does not get held as
// uncontrolled load for OutsideHold.
func (s *siteController) budgetInput(now time.Time, managedKw float64, observeOutside bool) (BudgetInput, *SiteReading, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := BudgetInput{DischargeBlocked: s.gate.blocked}
	var copied *SiteReading
	if s.reading != nil {
		r := *s.reading
		copied = &r
	}
	in.Usable = copied.usable(s.receivedAt, now, s.params)
	if in.Usable {
		in.Reading = copied
		if observeOutside {
			s.outside.observe(copied.MeasuredAt, outsideLoadKw(copied.LoadW, managedKw), s.params.OutsideHold)
		}
	}
	in.OutsideKw = s.outside.value(now, s.params.OutsideHold)
	return in, copied, s.fetchErr
}

func (lb *LoadBalancer) rebalanceSiteById(site *siteController, trigger string) {
	if lb.database == nil {
		return
	}
	lb.mutex.Lock()
	defer lb.mutex.Unlock()
	location, err := lb.database.GetLocation(site.locationId)
	if err != nil || location == nil {
		lb.log.FeatureEvent(siteFeatureName, site.locationId, fmt.Sprintf("location unavailable: %v", err))
		return
	}
	lb.rebalanceSite(site, location, trigger)
}

type siteSession struct {
	connector *entity.Connector
	powerKw   float64
	known     bool
	trial     bool
}

// sessionEnded reports a connector whose session the charge point has already
// ended, while its StopTransaction is still on the way: a profile sent there is
// refused (12-10, Finishing, 11 A Rejected) and the car draws nothing more.
// Statuses not listed, the 2.0.1 Occupied and a status not yet known included,
// still get their limit.
func sessionEnded(status string) bool {
	switch status {
	case "Finishing", "Available", "Unavailable", "Faulted", "Reserved":
		return true
	}
	return false
}

// rebalanceSite replaces the slot assignment for a location under the dynamic
// limit. Must be called with lb.mutex held.
func (lb *LoadBalancer) rebalanceSite(site *siteController, location *entity.Location, trigger string) {
	p := site.params
	now := site.now()

	var sessions []siteSession
	allKnown := true
	managedKw := 0.0
	for _, chp := range location.Evses {
		if !chp.SmartCharging {
			continue
		}
		for _, connector := range chp.Connectors {
			if connector.CurrentTransactionId < 0 {
				if connector.CurrentPowerLimit > 0 {
					if err := lb.updateConnectorPower(0, connector); err != nil {
						lb.log.FeatureEvent(featureName, chp.Id, fmt.Sprintf("error updating connector: %s", err))
					}
				}
				continue
			}
			if sessionEnded(connector.Status) {
				continue
			}
			s := siteSession{connector: connector}
			if lb.meter != nil {
				if w, at, ok := lb.meter.SessionPower(connector.CurrentTransactionId); ok && now.Sub(at) <= p.MeterMaxAge {
					s.powerKw, s.known = float64(w)/1000, true
				}
			}
			if s.known {
				managedKw += s.powerKw
			} else {
				allKnown = false
			}
			sessions = append(sessions, s)
		}
	}

	// A change in the set of sessions makes the next frames disagree with the
	// session readings for a while; keep that out of the uncontrolled load.
	ids := make([]int, 0, len(sessions))
	for _, s := range sessions {
		ids = append(ids, s.connector.CurrentTransactionId)
	}
	sort.Ints(ids)
	key := fmt.Sprint(ids)
	if key != site.sessionsKey {
		site.sessionsKey = key
		site.settleUntil = now.Add(2 * p.Poll)
	}
	for _, m := range []map[int]time.Time{site.lastChange, site.belowSince, site.trialAt} {
		for tx := range m {
			if !containsInt(ids, tx) {
				delete(m, tx)
			}
		}
	}

	in, reading, fetchErr := site.budgetInput(now, managedKw, allKnown && !now.Before(site.settleUntil))
	budget := computeBudget(in, p)

	if budget.Mode != site.lastMode {
		if budget.Mode == ModeSafe {
			reason := "no fresh site data"
			if fetchErr != nil {
				reason = fetchErr.Error()
			} else if reading != nil && !reading.Fresh {
				reason = "gok-cs reports the frame as not fresh"
			} else if reading != nil {
				reason = fmt.Sprintf("frame from %s", reading.MeasuredAt.UTC().Format(time.RFC3339))
			}
			lb.log.Warn(fmt.Sprintf("site power %s: SAFE MODE, %s", site.locationId, reason))
			lb.siteAlert(site.locationId, fmt.Sprintf(
				"SAFE MODE, no fresh site data (%s). Budget %.0f kW without PV and battery", reason, budget.Kw))
		} else if site.lastMode == ModeSafe {
			lb.log.Warn(fmt.Sprintf("site power %s: site data back, %s mode", site.locationId, budget.Mode))
			lb.siteAlert(site.locationId, "Restored: site data back, safe mode over")
		}
	}

	if len(sessions) == 0 {
		site.lastMode = budget.Mode
		if site.lastBelowMin {
			lb.siteAlert(site.locationId, "Restored: no sessions, budget shortage over")
		}
		site.lastBelowMin = false
		return
	}

	lo := float64(p.MinAmps) * p.KwPerAmp
	hi := float64(p.MaxAmps) * p.KwPerAmp
	demands := make([]float64, len(sessions))
	for i, s := range sessions {
		demands[i] = sessionDemandKw(s.powerKw, s.known, s.connector.CurrentPowerLimit, p)
	}
	site.trialUp(sessions, demands, budget.Kw, now)
	shares := waterfill(demands, budget.Kw, lo, hi)
	belowMin := belowMinimum(len(sessions), budget.Kw, lo)

	decision := &entity.SitePowerDecision{
		Time:             now,
		LocationId:       site.locationId,
		Trigger:          trigger,
		Mode:             budget.Mode,
		DischargeBlocked: in.DischargeBlocked,
		DischargeKw:      budget.DischargeKw,
		OutsideKw:        budget.OutsideKw,
		ManagedKw:        managedKw,
		GridChargeKw:     budget.GridChargeKw,
		GridChargeHeld:   budget.GridChargeHeld,
		CorrectionKw:     budget.CorrectionKw,
		BudgetKw:         budget.Kw,
		PvKw:             budget.PvKw,
		BelowMinimum:     belowMin,
	}
	if reading != nil {
		measured := reading.MeasuredAt
		decision.MeasuredAt = &measured
		decision.Soc = reading.Soc
		decision.BatteryKw = reading.BatteryW / 1000
		decision.ImportKw = reading.GridImportW / 1000
		decision.LoadKw = reading.LoadW / 1000
		decision.QuarterWh = reading.GridImportQuarterWh
		decision.QuarterCoverage = reading.QuarterCoverage
		if !reading.QuarterStart.IsZero() {
			qs := reading.QuarterStart
			decision.QuarterStart = &qs
		}
	}

	changes := 0
	for i, s := range sessions {
		connector := s.connector
		tx := connector.CurrentTransactionId
		target := ampsFor(shares[i], p)
		current := connector.CurrentPowerLimit
		next, change := nextLimit(current, target, site.lastChange[tx], now, p)
		if !change && connector.LimitRefused() {
			// the limit on record is not in force; send it again, but not on
			// every timer tick for a charge point that does not answer
			if last := site.lastChange[tx]; last.IsZero() || now.Sub(last) >= p.UpEvery {
				lb.log.FeatureEvent(featureName, connector.ChargePointId, fmt.Sprintf(
					"connector %d has no limit in force: %dA answered with %s; reinstalling",
					connector.Id, current, connector.LastProfile.Answer()))
				change = true
			}
		}
		decision.Sessions = append(decision.Sessions, entity.SitePowerSession{
			ChargePointId: connector.ChargePointId,
			ConnectorId:   connector.Id,
			TransactionId: tx,
			PowerKw:       s.powerKw,
			PowerKnown:    s.known,
			DemandKw:      demands[i],
			ShareKw:       shares[i],
			TargetAmps:    target,
			PreviousAmps:  current,
			Amps:          next,
			Changed:       change,
			Trial:         s.trial,
		})
		if !change {
			continue
		}
		if s.trial && next > current {
			lb.log.FeatureEvent(featureName, connector.ChargePointId, fmt.Sprintf(
				"connector %d below its share for %s at %d A, %.1f kW: trial raise to %d A",
				connector.Id, p.TrialUpAfter, current, s.powerKw, next))
		}
		changes++
		site.lastChange[tx] = now
		if err := lb.updateConnectorPower(next, connector); err != nil {
			lb.log.FeatureEvent(featureName, connector.ChargePointId, fmt.Sprintf("error updating connector: %s", err))
		}
	}

	if belowMin && !site.lastBelowMin {
		text := fmt.Sprintf("budget %.1f kW below the minimum for %d sessions; all at %d A, the grid limit may be exceeded",
			budget.Kw, len(sessions), p.MinAmps)
		lb.log.Warn(fmt.Sprintf("site power %s: %s", site.locationId, text))
		lb.siteAlert(site.locationId, "Budget below the minimum: "+text)
	} else if !belowMin && site.lastBelowMin {
		lb.log.Warn(fmt.Sprintf("site power %s: budget %.1f kW covers the minimum again", site.locationId, budget.Kw))
		lb.siteAlert(site.locationId, fmt.Sprintf("Restored: budget %.1f kW covers the minimum for %d sessions", budget.Kw, len(sessions)))
	}
	journal := changes > 0 || budget.Mode != site.lastMode || belowMin != site.lastBelowMin ||
		strings.HasPrefix(trigger, "discharge flag")
	site.lastMode = budget.Mode
	site.lastBelowMin = belowMin
	if journal {
		lb.journal(decision)
	}
}

// trialUp gives its fair share, on trial, to a session the budget would allow
// more but whose own reading keeps it low (P-198). A car that dropped its power
// once is limited to that power plus headroom, and under the lower limit may
// never show it wants more. Kept below its share for TrialUpAfter, its demand
// is counted as unknown for TrialHold, so it is raised by the usual rules; if
// it does not take more, its reading brings the limit back down after that,
// and TrialUpAfter below its share starts over. Demands of sessions on trial are
// set to the ceiling in place.
func (s *siteController) trialUp(sessions []siteSession, demands []float64, budgetKw float64, now time.Time) {
	p := s.params
	lo := float64(p.MinAmps) * p.KwPerAmp
	hi := float64(p.MaxAmps) * p.KwPerAmp
	for i := range sessions {
		tx := sessions[i].connector.CurrentTransactionId
		if at, ok := s.trialAt[tx]; ok && now.Sub(at) < p.TrialHold {
			demands[i] = hi
			sessions[i].trial = true
		}
	}
	for i := range sessions {
		ss := &sessions[i]
		tx := ss.connector.CurrentTransactionId
		current := ss.connector.CurrentPowerLimit
		if ss.trial || demands[i] >= hi || current <= 0 {
			delete(s.belowSince, tx)
			continue
		}
		// the share this session would get if it wanted everything
		probe := append([]float64(nil), demands...)
		probe[i] = hi
		fair := ampsFor(waterfill(probe, budgetKw, lo, hi)[i], p)
		if fair-current < p.StepUpAmps {
			delete(s.belowSince, tx)
			continue
		}
		since, ok := s.belowSince[tx]
		if !ok {
			s.belowSince[tx] = now
			continue
		}
		// belowSince is dropped at a trial and while it holds, so the next
		// trial is at least TrialHold + TrialUpAfter later
		if now.Sub(since) < p.TrialUpAfter {
			continue
		}
		s.trialAt[tx] = now
		delete(s.belowSince, tx)
		demands[i] = hi
		ss.trial = true
	}
}

func (lb *LoadBalancer) journal(d *entity.SitePowerDecision) {
	parts := make([]string, 0, len(d.Sessions))
	for _, s := range d.Sessions {
		mark := ""
		if s.Changed {
			mark = "*"
		}
		if s.Trial {
			mark += "~"
		}
		parts = append(parts, fmt.Sprintf("%s/%d %.1fkW→%dA%s", s.ChargePointId, s.ConnectorId, s.PowerKw, s.Amps, mark))
	}
	lb.log.FeatureEvent(siteFeatureName, d.LocationId, fmt.Sprintf(
		"%s [%s]: SoC %.1f%% PV %.1f import %.1f outside %.1f discharge %.1f%s grid charge %.1f correction %.1f -> budget %.1f kW; %s",
		d.Mode, d.Trigger, d.Soc, d.PvKw, d.ImportKw, d.OutsideKw, d.DischargeKw, dischargeMark(d.DischargeBlocked, d.GridChargeHeld),
		d.GridChargeKw, d.CorrectionKw, d.BudgetKw, strings.Join(parts, ", ")))
	if j, ok := lb.database.(SitePowerJournal); ok {
		go func() {
			if err := j.SaveSitePowerDecision(d); err != nil {
				lb.log.FeatureEvent(siteFeatureName, d.LocationId, fmt.Sprintf("journal write failed: %s", err))
			}
		}()
	}
}

func dischargeMark(blocked, gridCharge bool) string {
	switch {
	case blocked && gridCharge:
		return " (not allowed, grid charge)"
	case blocked:
		return " (not allowed)"
	case gridCharge:
		return " (grid charge)"
	}
	return ""
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
