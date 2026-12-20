package server

import (
	"evsys/entity"
	"evsys/internal"
	"evsys/ocpp/v16/remotetrigger"
	"fmt"
	"sync"
	"time"
)

const featureNameTrigger = "Trigger"

type Trigger struct {
	// connectors is written by listen and read by the ticker and by UnregisterConnector on a charge
	// point's read goroutine; guarded by mu. A concurrent map write is a fatal error that recover
	// cannot catch, so one slip here takes the whole central system down.
	connectors map[int]*entity.Connector
	mu         sync.Mutex
	Register   chan *entity.Connector
	Unregister chan int
	server     *Server
	logger     internal.LogHandler
	interval   time.Duration
}

func NewTrigger(server *Server, logger internal.LogHandler) *Trigger {
	return &Trigger{
		connectors: make(map[int]*entity.Connector),
		Register:   make(chan *entity.Connector),
		Unregister: make(chan int),
		server:     server,
		logger:     logger,
		interval:   20 * time.Second,
	}
}

func (t *Trigger) Start() {
	go t.listen()
	go t.triggerMeterValues()
}

// watched returns the watched connectors as a snapshot, so requests to charge points are sent
// without holding mu.
func (t *Trigger) watched() []*entity.Connector {
	t.mu.Lock()
	defer t.mu.Unlock()
	list := make([]*entity.Connector, 0, len(t.connectors))
	for _, c := range t.connectors {
		list = append(list, c)
	}
	return list
}

func (t *Trigger) triggerMeterValues() {
	message := "MeterValues"
	interval := t.interval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		for _, connector := range t.watched() {
			request := remotetrigger.NewTriggerMessageRequest(remotetrigger.MessageTrigger(message), connector.Id)
			_, err := t.server.SendRequest(connector.ChargePointId, request)
			if err != nil {
				t.logger.FeatureEvent(featureNameTrigger, connector.ChargePointId, fmt.Sprintf("error sending request: %v", err))
			}
		}
	}
}

func (t *Trigger) listen() {
	for {
		select {
		case connector := <-t.Register:
			t.logger.FeatureEvent(featureNameTrigger, connector.ChargePointId, fmt.Sprintf("start watching on connector: %v transaction: %v", connector.Id, connector.CurrentTransactionId))
			t.mu.Lock()
			t.connectors[connector.CurrentTransactionId] = connector
			t.mu.Unlock()
		case transactionId := <-t.Unregister:
			t.mu.Lock()
			connector, ok := t.connectors[transactionId]
			delete(t.connectors, transactionId)
			t.mu.Unlock()
			if ok {
				t.logger.FeatureEvent(featureNameTrigger, connector.ChargePointId, fmt.Sprintf("stop watching on transaction: %v", transactionId))
			}
		}
	}
}

func (t *Trigger) UnregisterConnector(connector *entity.Connector) {
	t.mu.Lock()
	var ids []int
	for id, c := range t.connectors {
		if c == connector {
			ids = append(ids, id)
		}
	}
	t.mu.Unlock()
	// sent after unlocking: listen takes mu to handle each of them
	for _, id := range ids {
		t.Unregister <- id
	}
}
