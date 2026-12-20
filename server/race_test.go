package server

import (
	"evsys/entity"
	"evsys/internal"
	"evsys/ocpp"
	"evsys/ocpp/v16/remotetrigger"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

/*
Tests for the maps shared between goroutines. Go aborts the whole process on a concurrent map write,
and recover cannot catch it, so one unguarded access takes every charge point off the central
system until systemd restarts it. These are meant to be run with -race: without it they may pass on
a broken build, with it each one fails as soon as its lock is taken out.
*/

// hammer runs each function in a loop on its own goroutine for the given time.
func hammer(d time.Duration, fns ...func(i int)) {
	stop := time.After(d)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func(fn func(int)) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				fn(i)
			}
		}(fn)
	}
	<-stop
	close(done)
	wg.Wait()
}

// The ticker ranges over the watched connectors while listen adds and removes them and a charge
// point's read goroutine looks one up to unregister it.
func TestTriggerConcurrentAccess(t *testing.T) {
	s, _, _, _ := keepaliveServer(t, time.Hour, time.Hour, time.Hour)
	trigger := NewTrigger(s, &eventLogger{})
	trigger.interval = time.Millisecond
	trigger.Start()

	connectors := make([]*entity.Connector, 8)
	for i := range connectors {
		connectors[i] = entity.NewConnector(1, fmt.Sprintf("CP%d", i))
		connectors[i].CurrentTransactionId = i
	}

	hammer(300*time.Millisecond,
		func(i int) { trigger.Register <- connectors[i%len(connectors)] },
		func(i int) { trigger.Unregister <- i % len(connectors) },
		func(i int) { trigger.UnregisterConnector(connectors[(i+3)%len(connectors)]) },
	)
}

// A charge point that reconnects replaces its own pool entry while the API, the trigger and the
// balancer look it up to send it requests.
func TestPoolReconnectWhileSending(t *testing.T) {
	s, _, _, url := keepaliveServer(t, time.Hour, time.Hour, time.Hour)
	request := remotetrigger.NewTriggerMessageRequest(remotetrigger.MessageTrigger("MeterValues"), 1)

	hammer(300*time.Millisecond,
		func(int) {
			conn, _, err := websocket.DefaultDialer.Dial(url, nil)
			if err == nil {
				readUntilClosed(conn)
				time.Sleep(5 * time.Millisecond)
				_ = conn.Close()
			}
		},
		func(int) { _, _ = s.SendRequest("CP1", request) },
		func(int) { _ = s.GetStatus() },
	)
}

// The first message from a charge point the handler has not seen, or for a connector id it has
// not seen, adds to the state maps without h.mux, while other handlers range over them.
func TestStateMapsConcurrentAccess(t *testing.T) {
	h := &SystemHandler{
		chargePoints: map[string]*ChargePointState{},
		lastMeter:    map[int]*entity.TransactionMeter{},
		logger:       stopStubLogger{},
		location:     time.UTC,
		acceptPoints: true,
	}
	evse := 1

	hammer(300*time.Millisecond,
		func(i int) { _, _ = h.OnHeartbeat(fmt.Sprintf("CP%d", i%50), nil) },
		func(i int) {
			if state, ok := h.getChargePoint(fmt.Sprintf("CP%d", i%50)); ok {
				h.getConnector(state, i%7)
			}
		},
		func(int) { h.updateActiveTransactionsCounter() },
		func(i int) {
			if state, ok := h.getChargePoint(fmt.Sprintf("CP%d", i%50)); ok {
				h.getConnectorByEvseAndConnectorId(state, &evse, i%7)
			}
		},
	)
}

// A charge point that reconnects keeps its new connection when the old socket closes behind it,
// and is never reported offline in between.
func TestReconnectKeepsNewConnection(t *testing.T) {
	s, _, watchdog, url := keepaliveServer(t, time.Hour, time.Hour, time.Hour)

	oldConn := dial(t, url)
	oldClosed := readUntilClosed(oldConn)
	waitFor(t, "the first connection to register", time.Second, func() bool { return registered(s, "CP1") })
	s.pool.mutex.Lock()
	old := s.pool.clients["CP1"]
	s.pool.mutex.Unlock()

	newConn := dial(t, url)
	newClosed := readUntilClosed(newConn)
	waitFor(t, "the new connection to replace the old one", time.Second, func() bool {
		s.pool.mutex.Lock()
		defer s.pool.mutex.Unlock()
		c, ok := s.pool.clients["CP1"]
		return ok && c != old
	})

	select {
	case <-oldClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("the replaced connection was left open")
	}
	waitFor(t, "the old socket to close", time.Second, old.IsClosed)
	// the old connection's unregister travels through the pool goroutine; give it time to land
	time.Sleep(100 * time.Millisecond)

	if !registered(s, "CP1") {
		t.Fatal("closing the old socket removed the new connection from the pool")
	}
	if watchdog.wentOffline() {
		t.Fatal("charge point reported offline while its new connection is up")
	}
	request := remotetrigger.NewTriggerMessageRequest(remotetrigger.MessageTrigger("MeterValues"), 1)
	if _, err := s.SendRequest("CP1", request); err != nil {
		t.Fatalf("send to the reconnected charge point: %v", err)
	}
	select {
	case <-newClosed:
		t.Fatal("the new connection was closed")
	default:
	}
}

// A handler that panics on one message costs that charge point its connection, not the process
// and every other charge point with it.
func TestPanicInHandlerClosesOnlyThatConnection(t *testing.T) {
	s, logger, watchdog, url := keepaliveServer(t, time.Hour, time.Hour, time.Hour)
	s.SetMessageHandler(func(ws ocpp.WebSocket, data []byte) error {
		if string(data) == "boom" {
			var db internal.Database
			_, _ = db.GetChargePoint(ws.ID()) // nil database, as OnStopTransaction with the database off
		}
		return nil
	})

	conn := dial(t, url)
	closed := readUntilClosed(conn)
	waitFor(t, "the connection to register", time.Second, func() bool { return registered(s, "CP1") })
	if err := conn.WriteMessage(websocket.TextMessage, []byte("boom")); err != nil {
		t.Fatalf("write: %v", err)
	}

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connection left open after its handler panicked")
	}
	waitFor(t, "the panic to be logged", time.Second, func() bool { return logger.has("panic handling message from CP1") })
	waitFor(t, "the charge point to be reported offline", time.Second, watchdog.wentOffline)

	// the server still takes connections
	conn = dial(t, url)
	readUntilClosed(conn)
	waitFor(t, "a new connection to register", time.Second, func() bool { return registered(s, "CP1") })
}

type panickingListener struct{ stubOcpi }

func (panickingListener) OnAlert(*internal.EventMessage) { panic("listener fault") }

// Event listeners run on goroutines of their own; a panic there has no read pump to stop it.
func TestPanicInEventListenerIsContained(t *testing.T) {
	logger := &eventLogger{}
	h := &SystemHandler{logger: logger}
	collector := alertCollector{alerts: make(chan *internal.EventMessage, 1)}
	h.AddEventListener(panickingListener{})
	h.AddEventListener(collector)

	h.notifyEventListeners(internal.Alert, &internal.EventMessage{Info: "test"})

	if !logger.has("panic in event listener") {
		t.Fatal("listener panic not logged")
	}
	select {
	case <-collector.alerts:
	default:
		t.Fatal("a listener after the panicking one was skipped")
	}
}

// A connection the pool dropped for a full send buffer may still deliver a frame it read just
// before; registering it again would put a closed send channel back in the pool, and the next send
// to the charge point would panic the pool goroutine.
func TestDroppedConnectionIsNotRegisteredAgain(t *testing.T) {
	s, _, _, _ := keepaliveServer(t, time.Hour, time.Hour, time.Hour)
	// no pumps and no socket: nothing closes it behind the test's back, so only the dropped flag
	// can keep it out
	client := &WebSocket{id: "CP1", send: make(chan []byte, 1), pool: s.pool}
	s.pool.checkAddClient(client)
	if !registered(s, "CP1") {
		t.Fatal("connection not registered")
	}

	s.pool.mutex.Lock()
	s.pool.dropLocked(client)
	s.pool.mutex.Unlock()

	s.pool.checkAddClient(client)
	if registered(s, "CP1") {
		t.Fatal("dropped connection registered again")
	}
	request := remotetrigger.NewTriggerMessageRequest(remotetrigger.MessageTrigger("MeterValues"), 1)
	if _, err := s.SendRequest("CP1", request); err == nil {
		t.Fatal("request accepted for a charge point with no live connection")
	}
}
