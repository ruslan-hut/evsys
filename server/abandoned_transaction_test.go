package server

import (
	"strings"
	"sync"
	"testing"
	"time"

	"evsys/entity"
	"evsys/internal"
	"evsys/metrics/counters"

	"github.com/prometheus/client_golang/prometheus"
)

// capturingLogger records Warn messages so a test can assert on them. Warn is called synchronously
// inside finishAbandonedTransaction, so no waiting is needed; the mutex only guards -race.
type capturingLogger struct {
	mu    sync.Mutex
	warns []string
}

func (l *capturingLogger) FeatureEvent(_, _, _ string) {}
func (l *capturingLogger) RawDataEvent(_, _ string)    {}
func (l *capturingLogger) Debug(_ string)              {}
func (l *capturingLogger) Error(_ string, _ error)     {}
func (l *capturingLogger) Warn(m string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, m)
}
func (l *capturingLogger) has(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.warns {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}

// abandonedStubDB stubs what finishAbandonedTransaction touches. The embedded interface is nil, so
// any other call panics. The samples disappear on DeleteTransactionMeterValues, the same way they
// do in the real collection - a read placed after the delete would come back empty.
type abandonedStubDB struct {
	internal.Database
	samples []entity.TransactionMeter
	// savedMeterValues captures transaction.MeterValues at UpdateTransaction time, which is what
	// actually lands in the document
	savedMeterValues []entity.TransactionMeter
	deleted          bool
}

func (s *abandonedStubDB) ReadTransactionMeterValue(int) (*entity.TransactionMeter, error) {
	if len(s.samples) == 0 {
		return nil, nil
	}
	last := s.samples[len(s.samples)-1]
	return &last, nil
}

func (s *abandonedStubDB) ReadAllTransactionMeterValues(int) ([]entity.TransactionMeter, error) {
	return s.samples, nil
}

// GetTransaction serves the re-read finishAbandonedTransaction makes before closing: the
// transaction is still open.
func (s *abandonedStubDB) GetTransaction(id int) (*entity.Transaction, error) {
	return &entity.Transaction{Id: id}, nil
}

func (s *abandonedStubDB) FinishOpenTransaction(t *entity.Transaction) (bool, error) {
	s.savedMeterValues = t.MeterValues
	return true, nil
}

func (s *abandonedStubDB) DeleteTransactionMeterValues(int) error {
	s.deleted = true
	s.samples = nil
	return nil
}

func (s *abandonedStubDB) UpdateConnector(*entity.Connector) error { return nil }

/*
TestFinishAbandonedTransactionKeepsMeterValues pins the meter value samples onto the transaction
the sweeper closes. The sweep path used to read only the last sample and then delete the whole
set, so every system-stopped transaction lost its consumption curve permanently, while a normal
OnStopTransaction stores it in the document before deleting.
*/
func TestFinishAbandonedTransactionKeepsMeterValues(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := &abandonedStubDB{
		samples: []entity.TransactionMeter{
			{Id: 1, Value: 100, Time: now.Add(-40 * time.Minute)},
			{Id: 1, Value: 200, Time: now.Add(-30 * time.Minute)},
			{Id: 1, Value: 300, Time: now.Add(-25 * time.Minute)},
		},
	}
	h := newStopHandler(t, db, 1)

	transaction := &entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1",
		MeterStart: 0, TimeStart: now.Add(-time.Hour),
	}
	h.finishAbandonedTransaction(transaction)

	if !transaction.IsFinished || transaction.Reason != "stopped by system" {
		t.Errorf("transaction should be finished as stopped by system, got finished=%v reason=%q",
			transaction.IsFinished, transaction.Reason)
	}
	if transaction.MeterStop != 300 || !transaction.TimeStop.Equal(now.Add(-25*time.Minute)) {
		t.Errorf("meter stop should come from the newest sample, got value=%d time=%v",
			transaction.MeterStop, transaction.TimeStop)
	}
	if len(db.savedMeterValues) != 3 {
		t.Errorf("all %d samples should be saved on the transaction before deletion, got %d",
			3, len(db.savedMeterValues))
	}
	if !db.deleted {
		t.Error("meter value samples should be deleted once the transaction is saved")
	}
}

// TestFinishAbandonedTransactionTracesActiveSession asserts the trace fires when the sweep closes a
// transaction whose connector still reports an active charging status: the session is likely live on
// the charger and its connector is being freed underneath a car that is still drawing power.
func TestFinishAbandonedTransactionTracesActiveSession(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	for _, tc := range []struct {
		status    string
		wantTrace bool
	}{
		{"Charging", true},
		{"SuspendedEV", true},
		{"SuspendedEVSE", true},
		{"Available", false},
		{"Finishing", false},
		{"Preparing", false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			db := &abandonedStubDB{}
			h := newStopHandler(t, db, 1)
			logger := &capturingLogger{}
			h.logger = logger
			h.chargePoints["CP1"].connectors[1].Status = tc.status

			h.finishAbandonedTransaction(&entity.Transaction{
				Id: 1, ConnectorId: 1, ChargePointId: "CP1",
				TimeStart: now.Add(-time.Hour),
			})

			got := logger.has("still reports " + tc.status)
			if got != tc.wantTrace {
				t.Errorf("status %s: trace logged = %v, want %v", tc.status, got, tc.wantTrace)
			}
		})
	}
}

// bootReconcileStubDB serves the open transactions of a charge point and lets a test close one
// while the post-boot reconcile is still waiting, the way a queued StopTransaction does.
type bootReconcileStubDB struct {
	internal.Database
	mu      sync.Mutex
	open    []*entity.Transaction
	queried bool
	updated bool
}

func (s *bootReconcileStubDB) GetUnfinishedTransactionsForChargePoint(string) ([]*entity.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queried = true
	return s.open, nil
}

func (s *bootReconcileStubDB) ReadTransactionMeterValue(int) (*entity.TransactionMeter, error) {
	return nil, nil
}

func (s *bootReconcileStubDB) ReadAllTransactionMeterValues(int) ([]entity.TransactionMeter, error) {
	return nil, nil
}

func (s *bootReconcileStubDB) GetTransaction(id int) (*entity.Transaction, error) {
	return &entity.Transaction{Id: id}, nil
}

func (s *bootReconcileStubDB) FinishOpenTransaction(*entity.Transaction) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updated = true
	return true, nil
}

func (s *bootReconcileStubDB) DeleteTransactionMeterValues(int) error { return nil }
func (s *bootReconcileStubDB) UpdateConnector(*entity.Connector) error {
	return nil
}
func (s *bootReconcileStubDB) GetTodayConsumedEnergy() ([]*entity.ConsumedEnergy, error) {
	return nil, nil
}

// stopArrives clears the open transactions, standing in for the StopTransaction the charge point
// flushes once the boot handshake is accepted.
func (s *bootReconcileStubDB) stopArrives() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = nil
}

func (s *bootReconcileStubDB) state() (queried, updated bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queried, s.updated
}

/*
TestReconcileAfterBootWaitsForQueuedStop covers the race behind the premature closes: an OCPP 1.6
charge point flushes the messages it buffered while offline only after its BootNotification is
accepted, so its own StopTransaction for a session lost to a power cut lands seconds behind the
boot. Reconciling immediately closed that session as "stopped by system" first. The reconcile must
read the open transactions only once the delay has elapsed, by which time the real stop has closed
this one.
*/
func TestReconcileAfterBootWaitsForQueuedStop(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := &bootReconcileStubDB{
		open: []*entity.Transaction{{
			Id: 1, ConnectorId: 1, ChargePointId: "CP1",
			MeterStart: 20000, TimeStart: now.Add(-time.Hour),
		}},
	}
	h := newStopHandler(t, db, 1)
	h.bootReconcileDelay = 200 * time.Millisecond

	done := make(chan struct{})
	go func() {
		h.reconcileAfterBoot("CP1", 2)
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	if queried, _ := db.state(); queried {
		t.Fatal("the reconcile read the open transactions before the charge point could flush its queued messages")
	}
	db.stopArrives()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile did not run")
	}

	queried, updated := db.state()
	if !queried {
		t.Error("the reconcile should still run once the delay elapses")
	}
	if updated {
		t.Error("a transaction closed by the charger's own stop during the delay must not be closed again by the reconcile")
	}
}

/*
TestReconcileAfterBootLeavesSessionsStartedAfterTheBoot covers the other half of that race, seen in
production on Wallbox3: the charger rebooted, a driver started a new session 49s later, and the
reconcile - still waiting out its delay - read that session as one of the charge point's open
transactions and closed it as "aborted by system" 11s into the charge. A session started after the
boot has no meter value yet, so the still-reporting check cannot save it; it has to be recognised by
its id being at or above the watermark taken when the BootNotification arrived.
*/
func TestReconcileAfterBootLeavesSessionsStartedAfterTheBoot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := &bootReconcileStubDB{}
	h := newStopHandler(t, db, 1)
	h.bootReconcileDelay = 200 * time.Millisecond
	logger := &capturingLogger{}
	h.logger = logger

	// the boot happens with nothing open; the watermark is the next id the server will hand out
	watermark := 4652

	done := make(chan struct{})
	go func() {
		h.reconcileAfterBoot("CP1", watermark)
		close(done)
	}()

	// a driver starts a new session while the reconcile is still waiting. Its TimeStart is ahead
	// of the boot, but the charger's clock is behind the server's, so the timestamp alone would
	// place it before the boot - only the id watermark identifies it correctly.
	db.mu.Lock()
	db.open = []*entity.Transaction{{
		Id: watermark, ConnectorId: 1, ChargePointId: "CP1",
		MeterStart: 270000, TimeStart: now.Add(-5 * time.Minute),
	}}
	db.mu.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile did not run")
	}

	if _, updated := db.state(); updated {
		t.Error("the reconcile closed a session that started after the boot")
	}
	if logger.has("was left open by a reboot") {
		t.Error("a session started after the boot must not be reported as left open by the reboot")
	}
	if !logger.has("started after the boot, left open") {
		t.Error("the reconcile should record why it skipped the session")
	}
}

// TestReconcileAfterBootClosesSessionsFromBeforeTheBoot is the counterpart: an id below the
// watermark predates the boot and must still be closed, or the watermark would disable the
// reconcile entirely.
func TestReconcileAfterBootClosesSessionsFromBeforeTheBoot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := &bootReconcileStubDB{
		open: []*entity.Transaction{{
			Id: 4651, ConnectorId: 1, ChargePointId: "CP1",
			MeterStart: 20000, TimeStart: now.Add(-time.Hour),
		}},
	}
	h := newStopHandler(t, db, 1)
	h.bootReconcileDelay = 0
	logger := &capturingLogger{}
	h.logger = logger

	h.reconcileAfterBoot("CP1", 4652)

	if _, updated := db.state(); !updated {
		t.Error("a session open from before the boot should have been closed")
	}
	if !logger.has("was left open by a reboot") {
		t.Error("closing a pre-boot session should be reported")
	}
}

func TestIsActiveChargingStatus(t *testing.T) {
	active := []string{"Charging", "SuspendedEV", "SuspendedEVSE"}
	inactive := []string{"Available", "Preparing", "Finishing", "Faulted", "Unavailable", "Reserved", ""}
	for _, s := range active {
		if !isActiveChargingStatus(s) {
			t.Errorf("isActiveChargingStatus(%q) = false, want true", s)
		}
	}
	for _, s := range inactive {
		if isActiveChargingStatus(s) {
			t.Errorf("isActiveChargingStatus(%q) = true, want false", s)
		}
	}
}

// powerRateValue reads the ocpp_current_power_rate gauge for one label set from the default
// prometheus registry, which is where promauto registers it.
func powerRateValue(t *testing.T, location, chargePointId, connectorId string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "ocpp_current_power_rate" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["location"] == location && labels["charge_point_id"] == chargePointId && labels["connector_id"] == connectorId {
				return metric.GetGauge().GetValue()
			}
		}
	}
	t.Fatal("ocpp_current_power_rate metric not found")
	return 0
}

// counterValue reads a counter metric for one label set from the default prometheus registry.
// A series that has never been incremented does not exist yet and reads as 0.
func counterValue(t *testing.T, name string, wantLabels map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
	metric:
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			for k, v := range wantLabels {
				if labels[k] != v {
					continue metric
				}
			}
			return metric.GetCounter().GetValue()
		}
	}
	return 0
}

/*
TestFinishAbandonedTransactionCountsConsumedEnergy pins the consumed-energy counter. A session
closed by the sweep never reaches OnStopTransaction, the only other place this counter grows, so
a charge point that went silent would have its delivered energy missing from the
ocpp_consumed_today series.
*/
func TestFinishAbandonedTransactionCountsConsumedEnergy(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	labels := map[string]string{"location": "loc-counted", "charge_point_id": "CP1"}
	db := &abandonedStubDB{
		samples: []entity.TransactionMeter{{Id: 1, Value: 33975, Time: now.Add(-25 * time.Minute)}},
	}
	h := newStopHandler(t, db, 1)
	h.chargePoints["CP1"].model.LocationId = "loc-counted"

	consumedBefore := counterValue(t, "ocpp_consumed_today", labels)

	h.finishAbandonedTransaction(&entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1",
		MeterStart: 5000, TimeStart: now.Add(-time.Hour),
	})

	if got := counterValue(t, "ocpp_consumed_today", labels) - consumedBefore; got != 28975 {
		t.Errorf("consumed energy should grow by 28975, grew by %v", got)
	}
}

// TestFinishAbandonedTransactionWithoutEnergyIsNotCounted keeps aborted transactions out of the
// energy counter: no meter value means nothing was delivered, so there is nothing to add.
func TestFinishAbandonedTransactionWithoutEnergyIsNotCounted(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	labels := map[string]string{"location": "loc-aborted", "charge_point_id": "CP1"}
	db := &abandonedStubDB{}
	h := newStopHandler(t, db, 1)
	h.chargePoints["CP1"].model.LocationId = "loc-aborted"

	consumedBefore := counterValue(t, "ocpp_consumed_today", labels)

	h.finishAbandonedTransaction(&entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1",
		TimeStart: now.Add(-time.Hour),
	})

	if got := counterValue(t, "ocpp_consumed_today", labels) - consumedBefore; got != 0 {
		t.Errorf("an aborted transaction delivered nothing, consumed grew by %v", got)
	}
}

/*
TestFinishAbandonedTransactionResetsPowerRateGauge pins the gauge reset. A charge point that goes
silent mid-session sends neither the StopTransaction nor the StatusNotification that normally zero
ocpp_current_power_rate, so without a reset in the sweep path the graph stays stuck on the last
observed power until the next session on that connector.
*/
func TestFinishAbandonedTransactionResetsPowerRateGauge(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := &abandonedStubDB{
		samples: []entity.TransactionMeter{{Id: 1, Value: 300, Time: now.Add(-25 * time.Minute)}},
	}
	h := newStopHandler(t, db, 1)
	h.chargePoints["CP1"].model.LocationId = "loc1"

	counters.ObservePowerRate("loc1", "CP1", "1", 84000)

	h.finishAbandonedTransaction(&entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1",
		TimeStart: now.Add(-time.Hour),
	})

	if got := powerRateValue(t, "loc1", "CP1", "1"); got != 0 {
		t.Errorf("power rate gauge should be reset to 0, still reads %v", got)
	}
}

// TestFinishAbandonedTransactionWithoutMeterValues covers the aborted branch: no sample ever
// arrived, so nothing can be attributed and the stop lands on the start time.
func TestFinishAbandonedTransactionWithoutMeterValues(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	db := &abandonedStubDB{}
	h := newStopHandler(t, db, 1)

	transaction := &entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1",
		MeterStart: 0, TimeStart: now.Add(-time.Hour),
	}
	h.finishAbandonedTransaction(transaction)

	if transaction.Reason != "aborted by system" {
		t.Errorf("reason = %q, want aborted by system", transaction.Reason)
	}
	if !transaction.TimeStop.Equal(transaction.TimeStart) {
		t.Errorf("time stop should equal time start, got %v", transaction.TimeStop)
	}
	if db.savedMeterValues != nil {
		t.Errorf("no meter values should be saved, got %v", db.savedMeterValues)
	}
}
