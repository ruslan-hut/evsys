package server

import (
	"encoding/json"
	"evsys/entity"
	"evsys/internal"
	"strings"
	"sync"
	"testing"
	"time"
)

type onlineStubDB struct {
	internal.Database
	mu      sync.Mutex
	updates []bool
}

func (s *onlineStubDB) UpdateOnlineStatus(_ string, isOnline bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates = append(s.updates, isOnline)
	return nil
}

func (s *onlineStubDB) OnlineCounter() (map[string]int, error) { return nil, nil }

type alertCollector struct {
	stubOcpi
	alerts chan *internal.EventMessage
}

func (c alertCollector) OnAlert(event *internal.EventMessage) { c.alerts <- event }

// The online/offline alert still reaches every listener - webhook subscribers
// rely on it - and is marked so that Telegram can leave it out. The database
// keeps the status as before.
func TestOnlineStatusAlertIsMarked(t *testing.T) {
	db := &onlineStubDB{}
	h := &SystemHandler{
		chargePoints: map[string]*ChargePointState{},
		lastMeter:    map[int]*entity.TransactionMeter{},
		database:     db,
		logger:       stopStubLogger{},
		location:     time.UTC,
	}
	h.chargePoints["CP1"] = newChargePointState(&entity.ChargePoint{Id: "CP1"})
	listener := alertCollector{alerts: make(chan *internal.EventMessage, 2)}
	h.AddEventListener(listener)

	for _, online := range []bool{true, false} {
		h.OnOnlineStatusChanged("CP1", online)
		select {
		case event := <-listener.alerts:
			if event.Kind != internal.KindOnlineStatus || event.ChargePointId != "CP1" {
				t.Fatalf("alert %+v", event)
			}
			// the mark is not part of what webhook subscribers receive
			payload, _ := json.Marshal(event)
			if strings.Contains(string(payload), internal.KindOnlineStatus) {
				t.Fatalf("kind serialized: %s", payload)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no alert for online=%v", online)
		}
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if len(db.updates) != 2 || !db.updates[0] || db.updates[1] {
		t.Fatalf("database updates %v", db.updates)
	}
}
