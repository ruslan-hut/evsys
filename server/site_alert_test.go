package server

import (
	"evsys/internal"
	"testing"
	"time"
)

type alertListener struct {
	stubOcpi
	alerts chan *internal.EventMessage
}

func (l alertListener) OnAlert(event *internal.EventMessage) { l.alerts <- event }

// Site power alerts take the path every other alert takes, so Telegram and the
// webhooks get them without knowing about the balancer.
func TestSiteAlertReachesEventListeners(t *testing.T) {
	h := NewSystemHandler(time.UTC)
	listener := alertListener{alerts: make(chan *internal.EventMessage, 1)}
	h.AddEventListener(listener)

	h.SiteAlert("ELP", "Site power: SAFE MODE")

	select {
	case event := <-listener.alerts:
		if event.ChargePointId != "ELP" || event.LocationId != "ELP" || event.Info != "Site power: SAFE MODE" {
			t.Fatalf("alert %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("alert did not reach the listener")
	}
}
