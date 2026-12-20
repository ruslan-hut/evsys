package server

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"evsys/entity"
	"evsys/internal"
	"evsys/ocpp/v16/core"
	"evsys/types"

	"go.mongodb.org/mongo-driver/mongo"
)

// countingBilling counts the closes it bills, which is what a system close that lost the race to a
// StopTransaction must not do.
type countingBilling struct {
	mu       sync.Mutex
	finished int
}

func (b *countingBilling) OnTransactionStart(*entity.Transaction) error { return nil }
func (b *countingBilling) OnTransactionFinished(*entity.Transaction) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finished++
	return nil
}
func (b *countingBilling) OnMeterValue(*entity.Transaction, *entity.TransactionMeter) error {
	return nil
}
func (b *countingBilling) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.finished
}

// alertRecorder records the events a handler sends, synchronously or not.
type alertRecorder struct {
	mu     sync.Mutex
	alerts []string
}

func (r *alertRecorder) OnStatusNotification(*internal.EventMessage) {}
func (r *alertRecorder) OnTransactionStart(*internal.EventMessage)   {}
func (r *alertRecorder) OnTransactionStop(*internal.EventMessage)    {}
func (r *alertRecorder) OnAuthorize(*internal.EventMessage)          {}
func (r *alertRecorder) OnTransactionEvent(*internal.EventMessage)   {}
func (r *alertRecorder) OnInfo(*internal.EventMessage)               {}
func (r *alertRecorder) OnAlert(e *internal.EventMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, e.Info)
}
func (r *alertRecorder) has(substr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.alerts {
		if strings.Contains(a, substr) {
			return true
		}
	}
	return false
}

// raceStubDB stands for the database in the window between the sweep's read and its write: the
// charger's StopTransaction has finished the transaction either before the re-read (stoppedFirst)
// or between the re-read and the conditional write (FinishOpenTransaction finds it closed).
type raceStubDB struct {
	internal.Database
	mu            sync.Mutex
	stoppedFirst  bool
	closeAttempts int
	connFreed     bool
	samplesGone   bool
}

func (s *raceStubDB) GetTransaction(id int) (*entity.Transaction, error) {
	if s.stoppedFirst {
		return &entity.Transaction{Id: id, IsFinished: true, Reason: "EVDisconnected"}, nil
	}
	return &entity.Transaction{Id: id}, nil
}
func (s *raceStubDB) ReadTransactionMeterValue(id int) (*entity.TransactionMeter, error) {
	return &entity.TransactionMeter{Id: id, Value: 5000, Time: time.Now().Add(-30 * time.Minute)}, nil
}
func (s *raceStubDB) ReadAllTransactionMeterValues(int) ([]entity.TransactionMeter, error) {
	return nil, nil
}
func (s *raceStubDB) FinishOpenTransaction(*entity.Transaction) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeAttempts++
	return false, nil
}
func (s *raceStubDB) UpdateConnector(c *entity.Connector) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.CurrentTransactionId == -1 {
		s.connFreed = true
	}
	return nil
}
func (s *raceStubDB) DeleteTransactionMeterValues(int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samplesGone = true
	return nil
}

/*
TestFinishAbandonedTransactionYieldsToStop covers a StopTransaction landing between the sweep's
selection and its write. The sweep worked from a copy that still showed the transaction open, and
used to write its close over the charger's stop: reason, meter_stop and time_stop replaced by the
system's figures, the connector released and a close alert sent. The charger's stop stands; the
system bills nothing, frees nothing and announces nothing.
*/
func TestFinishAbandonedTransactionYieldsToStop(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stoppedFirst bool
		wantAttempts int
	}{
		{"stop before the re-read", true, 0},
		{"stop between re-read and write", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &raceStubDB{stoppedFirst: tc.stoppedFirst}
			h := newStopHandler(t, db, 1)
			billing := &countingBilling{}
			h.billing = billing
			alerts := &alertRecorder{}
			h.eventListeners = []internal.EventHandler{alerts}

			h.finishAbandonedTransaction(&entity.Transaction{
				Id: 1, ConnectorId: 1, ChargePointId: "CP1", MeterStart: 1000, TimeStart: time.Now().Add(-2 * time.Hour),
			})
			time.Sleep(50 * time.Millisecond) // alerts go out on a goroutine

			if tc.stoppedFirst && billing.count() != 0 {
				t.Errorf("a transaction the charger stopped was billed by the system close %d time(s)", billing.count())
			}
			if db.closeAttempts != tc.wantAttempts {
				t.Errorf("close writes = %d, want %d", db.closeAttempts, tc.wantAttempts)
			}
			if db.connFreed {
				t.Error("the connector was released a second time")
			}
			if db.samplesGone {
				t.Error("meter values were deleted by a close that did not happen")
			}
			if alerts.has("transaction was") {
				t.Errorf("a close alert was sent for a close that did not happen: %v", alerts.alerts)
			}
			if _, registered := h.chargePoints["CP1"].transactions[1]; !registered {
				t.Error("the system close unregistered a transaction it did not close")
			}
		})
	}
}

// startStubDB serves OnStartTransaction: the open transaction on the connector, the last stored id
// and the inserts. The embedded interface is nil, so any other call panics.
type startStubDB struct {
	internal.Database
	mu         sync.Mutex
	open       *entity.Transaction
	lastId     int
	lastErr    error
	addErr     error
	added      []*entity.Transaction
	closed     []*entity.Transaction
	connectors []int
	samples    []entity.TransactionMeter
}

func (s *startStubDB) GetTransaction(id int) (*entity.Transaction, error) {
	if s.open != nil && s.open.Id == id {
		copied := &entity.Transaction{
			Id: s.open.Id, ConnectorId: s.open.ConnectorId, ChargePointId: s.open.ChargePointId,
			IdTag: s.open.IdTag, MeterStart: s.open.MeterStart, TimeStart: s.open.TimeStart,
			IsFinished: s.open.IsFinished,
		}
		return copied, nil
	}
	return nil, mongo.ErrNoDocuments
}
func (s *startStubDB) GetLastTransaction() (*entity.Transaction, error) {
	if s.lastErr != nil {
		return nil, s.lastErr
	}
	if s.lastId == 0 {
		return nil, mongo.ErrNoDocuments
	}
	return &entity.Transaction{Id: s.lastId}, nil
}
func (s *startStubDB) AddTransaction(t *entity.Transaction) error {
	if s.addErr != nil {
		return s.addErr
	}
	s.added = append(s.added, t)
	s.lastId = t.Id
	return nil
}
func (s *startStubDB) FinishOpenTransaction(t *entity.Transaction) (bool, error) {
	s.closed = append(s.closed, t)
	s.open.IsFinished = true
	return true, nil
}
func (s *startStubDB) ReadTransactionMeterValue(int) (*entity.TransactionMeter, error) {
	if len(s.samples) == 0 {
		return nil, nil
	}
	last := s.samples[len(s.samples)-1]
	return &last, nil
}
func (s *startStubDB) ReadAllTransactionMeterValues(int) ([]entity.TransactionMeter, error) {
	return s.samples, nil
}
func (s *startStubDB) DeleteTransactionMeterValues(int) error { return nil }
func (s *startStubDB) UpdateConnector(c *entity.Connector) error {
	s.connectors = append(s.connectors, c.CurrentTransactionId)
	return nil
}
func (s *startStubDB) GetUserTag(string) (*entity.UserTag, error) { return nil, nil }
func (s *startStubDB) AddUserTag(*entity.UserTag) error           { return nil }
func (s *startStubDB) UpdateTagLastSeen(*entity.UserTag) error    { return nil }

func startRequest(idTag string, meterStart int, at time.Time) *core.StartTransactionRequest {
	return &core.StartTransactionRequest{
		ConnectorId: 1,
		IdTag:       idTag,
		MeterStart:  meterStart,
		Timestamp:   types.NewDateTime(at),
	}
}

// newStartHandler builds a handler whose connector 1 holds transaction openId (or is free when
// openId is -1), with the id counter not yet read, as after a restart.
func newStartHandler(t *testing.T, db internal.Database, openId int) *SystemHandler {
	t.Helper()
	h := newStopHandler(t, db, openId)
	if openId < 0 {
		h.chargePoints["CP1"].unregisterTransaction(openId)
	}
	h.chargePoints["CP1"].triggerMessage = false
	return h
}

/*
TestOnStartTransactionOnOpenConnector covers a StartTransaction for a connector whose transaction
is still open. A resend of the start that opened it - same id tag, meter and time - is answered
with the same id and stores nothing. Any other start means the charger lost the stop of the open
one: it used to be answered with the old id as well, merging a new session, often another driver's,
into the old one. The open one is now closed by the system on its last sample and a new one started.
*/
func TestOnStartTransactionOnOpenConnector(t *testing.T) {
	started := time.Date(2026, 12, 20, 9, 0, 0, 123_000_000, time.UTC)
	tests := []struct {
		name    string
		request *core.StartTransactionRequest
		resend  bool
	}{
		{"resend of the same start", startRequest("tag1", 1000, started), true},
		{"resend, id tag in other case", startRequest("TAG1", 1000, started), true},
		{"another id tag", startRequest("TAG2", 1000, started.Add(3*time.Hour)), false},
		{"another meter start", startRequest("TAG1", 4000, started), false},
		{"another time", startRequest("TAG1", 1000, started.Add(time.Hour)), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := &startStubDB{
				open: &entity.Transaction{
					Id: 7, ConnectorId: 1, ChargePointId: "CP1", IdTag: "TAG1", MeterStart: 1000, TimeStart: started,
				},
				lastId:  7,
				samples: []entity.TransactionMeter{{Id: 7, Value: 3500, Time: started.Add(2 * time.Hour)}},
			}
			h := newStartHandler(t, db, 7)

			response, err := h.OnStartTransaction("CP1", tc.request)
			if err != nil {
				t.Fatalf("OnStartTransaction: %v", err)
			}
			if response.IdTagInfo.Status != types.AuthorizationStatusAccepted {
				t.Fatalf("status = %s, want Accepted", response.IdTagInfo.Status)
			}
			connector := h.chargePoints["CP1"].connectors[1]

			if tc.resend {
				if response.TransactionId != 7 || len(db.added) != 0 || len(db.closed) != 0 {
					t.Errorf("resend: id %d, added %d, closed %d; want id 7 and nothing written",
						response.TransactionId, len(db.added), len(db.closed))
				}
				return
			}

			if len(db.closed) != 1 {
				t.Fatalf("the open transaction should be closed once, closed %d", len(db.closed))
			}
			old := db.closed[0]
			if old.Id != 7 || old.Reason != reasonStoppedBySystem || old.MeterStop != 3500 {
				t.Errorf("old transaction closed as id=%d reason=%q meter_stop=%d, want 7, %q, 3500",
					old.Id, old.Reason, old.MeterStop, reasonStoppedBySystem)
			}
			if response.TransactionId != 8 || len(db.added) != 1 || db.added[0].Id != 8 {
				t.Fatalf("a new transaction #8 should be stored and returned, got id %d, added %d", response.TransactionId, len(db.added))
			}
			if db.added[0].MeterStart != tc.request.MeterStart {
				t.Errorf("new transaction meter start = %d, want %d", db.added[0].MeterStart, tc.request.MeterStart)
			}
			if connector.CurrentTransactionId != 8 {
				t.Errorf("connector points at %d, want 8", connector.CurrentTransactionId)
			}
			if _, still := h.chargePoints["CP1"].transactions[7]; still {
				t.Error("the closed transaction is still registered on the charge point")
			}
		})
	}
}

// TestOnStartTransactionIdUnknown covers a failed read of the last stored id. The counter used to
// fall back to 1 and hand out ids that were taken. The start is refused while the id is unknown, and
// once the read succeeds numbering continues from the stored id.
func TestOnStartTransactionIdUnknown(t *testing.T) {
	db := &startStubDB{lastId: 5600, lastErr: errors.New("server selection timeout")}
	h := newStartHandler(t, db, -1)
	h.mux.Lock()
	if err := h.loadTransactionId(); err == nil {
		t.Error("a failed read should be reported")
	}
	h.mux.Unlock()

	response, err := h.OnStartTransaction("CP1", startRequest("TAG1", 0, time.Now()))
	if err != nil {
		t.Fatalf("OnStartTransaction: %v", err)
	}
	if response.IdTagInfo.Status != types.AuthorizationStatusBlocked || len(db.added) != 0 {
		t.Fatalf("start with an unknown id: status %s, added %d; want Blocked and nothing stored",
			response.IdTagInfo.Status, len(db.added))
	}

	db.lastErr = nil
	response, _ = h.OnStartTransaction("CP1", startRequest("TAG1", 0, time.Now()))
	if response.TransactionId != 5601 {
		t.Errorf("id after the read recovered = %d, want 5601", response.TransactionId)
	}

	// an empty collection is a fact, not a failure: numbering starts at 1
	empty := &startStubDB{}
	h = newStartHandler(t, empty, -1)
	response, _ = h.OnStartTransaction("CP1", startRequest("TAG1", 0, time.Now()))
	if response.IdTagInfo.Status != types.AuthorizationStatusAccepted || response.TransactionId != 1 {
		t.Errorf("first transaction on an empty database: status %s id %d, want Accepted 1",
			response.IdTagInfo.Status, response.TransactionId)
	}
}

// TestOnStartTransactionInsertFails covers a transaction the database refused, a duplicate id
// among other causes. The session used to go on under an id the database did not hold, which no
// StopTransaction could find. The start is refused, the connector stays free, and the next start
// reads the id again.
func TestOnStartTransactionInsertFails(t *testing.T) {
	db := &startStubDB{lastId: 10, addErr: errors.New("E11000 duplicate key error")}
	h := newStartHandler(t, db, -1)

	response, err := h.OnStartTransaction("CP1", startRequest("TAG1", 0, time.Now()))
	if err != nil {
		t.Fatalf("OnStartTransaction: %v", err)
	}
	if response.IdTagInfo.Status != types.AuthorizationStatusBlocked {
		t.Errorf("status = %s, want Blocked", response.IdTagInfo.Status)
	}
	connector := h.chargePoints["CP1"].connectors[1]
	if connector.CurrentTransactionId != -1 {
		t.Errorf("connector points at %d after a refused start, want -1", connector.CurrentTransactionId)
	}
	if len(h.chargePoints["CP1"].transactions) != 0 {
		t.Errorf("a refused start registered transactions %v", h.chargePoints["CP1"].transactions)
	}

	// another instance stored 11 meanwhile; the counter must pick that up rather than retry 11
	db.addErr = nil
	db.lastId = 11
	response, _ = h.OnStartTransaction("CP1", startRequest("TAG1", 0, time.Now()))
	if response.TransactionId != 12 {
		t.Errorf("id after a failed insert = %d, want 12 (read again from the database)", response.TransactionId)
	}
}

// TestOnStartTransactionResendWithoutTimestamp covers a start sent without a timestamp: it was
// stored with its arrival time, which a resend cannot reproduce, so the id tag and meter decide.
func TestOnStartTransactionResendWithoutTimestamp(t *testing.T) {
	db := &startStubDB{
		open: &entity.Transaction{
			Id: 7, ConnectorId: 1, ChargePointId: "CP1", IdTag: "TAG1", MeterStart: 1000,
			TimeStart: time.Now().Add(-time.Minute),
		},
		lastId: 7,
	}
	h := newStartHandler(t, db, 7)

	response, err := h.OnStartTransaction("CP1", &core.StartTransactionRequest{ConnectorId: 1, IdTag: "TAG1", MeterStart: 1000})
	if err != nil {
		t.Fatalf("OnStartTransaction: %v", err)
	}
	if response.TransactionId != 7 || len(db.added) != 0 || len(db.closed) != 0 {
		t.Errorf("resend without timestamp: id %d, added %d, closed %d; want id 7 and nothing written",
			response.TransactionId, len(db.added), len(db.closed))
	}
}

/*
TestOnStopTransactionLateStopKeepsNewSession covers the stop of a transaction the system closed
when a new start displaced it, arriving after that new session began. The stop still replaces the
system's figures on the old transaction, but the connector belongs to the new session now: clearing
its pointer would leave a running session that no stop, sweep or balancer can find.
*/
func TestOnStopTransactionLateStopKeepsNewSession(t *testing.T) {
	start := time.Now().UTC().Add(-3 * time.Hour)
	db := &stopStubDB{
		transaction: &entity.Transaction{
			Id: 7, ConnectorId: 1, ChargePointId: "CP1", MeterStart: 1000, MeterStop: 3500,
			TimeStart: start, TimeStop: start.Add(time.Hour), IsFinished: true, Reason: reasonStoppedBySystem,
		},
	}
	h := newStopHandler(t, db, 8)

	_, err := h.OnStopTransaction("CP1", &core.StopTransactionRequest{
		TransactionId: 7,
		MeterStop:     3600,
		Timestamp:     types.NewDateTime(start.Add(2 * time.Hour)),
		Reason:        core.ReasonEVDisconnected,
	})
	if err != nil {
		t.Fatalf("OnStopTransaction: %v", err)
	}
	if got := h.chargePoints["CP1"].connectors[1].CurrentTransactionId; got != 8 {
		t.Errorf("connector points at %d after a late stop of #7, want the new session 8", got)
	}
	for _, write := range db.writes {
		if write == "connector" {
			t.Error("the connector of the new session was written by the late stop of the old one")
		}
	}
}

// bootStubDB fails the read of the last transaction id and records whether the boot reconcile ran.
type bootStubDB struct {
	internal.Database
	mu         sync.Mutex
	lastErr    error
	reconciled bool
}

func (s *bootStubDB) GetLastTransaction() (*entity.Transaction, error) {
	if s.lastErr != nil {
		return nil, s.lastErr
	}
	return &entity.Transaction{Id: 10}, nil
}
func (s *bootStubDB) GetUnfinishedTransactionsForChargePoint(string) ([]*entity.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconciled = true
	return nil, nil
}
func (s *bootStubDB) wasReconciled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reconciled
}

// TestBootReconcileNeedsTheIdWatermark covers a boot while the last transaction id is unknown.
// The reconcile tells a leftover of the boot from a session started during its delay by the id
// watermark; without one it would close a fresh session live, so it is left to the sweep.
func TestBootReconcileNeedsTheIdWatermark(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lastErr error
		want    bool
	}{
		{"id unknown", errors.New("server selection timeout"), false},
		{"id known", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &bootStubDB{lastErr: tc.lastErr}
			h := newStartHandler(t, db, -1)
			h.bootReconcileDelay = 0

			if _, err := h.OnBootNotification("CP1", &core.BootNotificationRequest{}); err != nil {
				t.Fatalf("OnBootNotification: %v", err)
			}
			got := waitUntil(t, db.wasReconciled)
			if got != tc.want {
				t.Errorf("reconcile ran = %v, want %v", got, tc.want)
			}
		})
	}
}

// startupStubDB serves what OnStart reads before it needs the trigger.
type startupStubDB struct {
	internal.Database
}

func (startupStubDB) ResetOnlineStatus() error                        { return nil }
func (startupStubDB) GetChargePoints() ([]*entity.ChargePoint, error) { return nil, nil }
func (startupStubDB) GetLastTransaction() (*entity.Transaction, error) {
	return &entity.Transaction{Id: 5600}, nil
}
func (startupStubDB) ReadLastMeterValues() ([]*entity.TransactionMeter, error) { return nil, nil }

// TestOnStartReadsTransactionId runs OnStart itself. It holds h.mux throughout, and reading the
// last id under a second Lock hung the process on startup in production, before any charge point
// could connect. The trigger is left unset so OnStart stops right after the reads.
func TestOnStartReadsTransactionId(t *testing.T) {
	h := newStopHandler(t, startupStubDB{}, -1)
	h.trigger = nil

	done := make(chan error, 1)
	go func() { done <- h.OnStart() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("OnStart did not return: it deadlocks")
	}
	h.mux.Lock()
	defer h.mux.Unlock()
	if h.nextTransactionId != 5601 {
		t.Errorf("next transaction id after start = %d, want 5601", h.nextTransactionId)
	}
}
