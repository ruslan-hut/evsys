package internal

import (
	"evsys/entity"
	"testing"
	"time"
)

// P-198: the system handler's connector never learns the limit the load
// balancer set, so a StatusNotification of a running session carried a zero
// limit to the database, and the next rebalance saw no limit at all and sent a
// new one past the hysteresis (12 -> 11 A on Finishing, 12-10 06:39:14Z).
func TestUpdateConnectorKeepsBalancerLimit(t *testing.T) {
	db := testClient(t)
	stored := entity.NewConnector(2, "PE00001")
	stored.CurrentTransactionId, stored.CurrentPowerLimit, stored.Status = 5533, 12, "Charging"
	seedConnector(t, db, stored)

	read := func() *entity.Connector {
		t.Helper()
		c, err := db.GetConnector(2, "PE00001")
		if err != nil || c == nil {
			t.Fatalf("get connector: %v %v", c, err)
		}
		return c
	}
	update := func(tx, limit int, status string) {
		t.Helper()
		c := entity.NewConnector(2, "PE00001")
		c.CurrentTransactionId, c.CurrentPowerLimit, c.Status = tx, limit, status
		c.StatusTime = time.Date(2026, 12, 10, 6, 39, 12, 0, time.UTC)
		if err := db.UpdateConnector(c); err != nil {
			t.Fatalf("update connector: %v", err)
		}
	}

	// the same session, limit unknown in memory: the status changes, the limit stays
	update(5533, 0, "Finishing")
	if c := read(); c.Status != "Finishing" || c.CurrentPowerLimit != 12 || c.CurrentTransactionId != 5533 ||
		!c.StatusTime.Equal(time.Date(2026, 12, 10, 6, 39, 12, 0, time.UTC)) {
		t.Fatalf("after a status of the running session: %+v", c)
	}
	// a limit given explicitly is written
	update(5533, 20, "Charging")
	if c := read(); c.CurrentPowerLimit != 20 {
		t.Fatalf("explicit limit not written: %d", c.CurrentPowerLimit)
	}
	// released: cleared
	update(-1, 0, "Available")
	if c := read(); c.CurrentPowerLimit != 0 || c.CurrentTransactionId != -1 {
		t.Fatalf("released connector kept %d A, tx %d", c.CurrentPowerLimit, c.CurrentTransactionId)
	}
	// another transaction takes a connector with a limit left behind: cleared
	update(5534, 30, "Charging")
	update(5535, 0, "Charging")
	if c := read(); c.CurrentPowerLimit != 0 || c.CurrentTransactionId != 5535 {
		t.Fatalf("new transaction inherited %d A", c.CurrentPowerLimit)
	}
	// a value starting with $ is stored as text, not read as a field path
	c := read()
	c.Info = "$current_power_limit"
	if err := db.UpdateConnector(c); err != nil {
		t.Fatal(err)
	}
	if got := read().Info; got != "$current_power_limit" {
		t.Fatalf("info stored as %q", got)
	}
}
