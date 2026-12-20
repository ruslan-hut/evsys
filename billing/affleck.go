package billing

import (
	"evsys/entity"
	"evsys/internal"
	"fmt"
	"time"
)

type Database interface {
	GetDefaultPaymentPlan() (*entity.PaymentPlan, error)
	GetUserPaymentPlan(username string) (*entity.PaymentPlan, error)
	GetPaymentMethod(userId string) (*entity.PaymentMethod, error)
}

type Affleck struct {
	database Database
	logger   internal.LogHandler
	location *time.Location
	now      func() time.Time
}

// NewAffleck returns the billing service; plan time windows are read in location.
func NewAffleck(location *time.Location) *Affleck {
	return &Affleck{location: location, now: time.Now}
}

func (a *Affleck) SetDatabase(database Database) {
	a.database = database
}

func (a *Affleck) SetLogger(logger internal.LogHandler) {
	a.logger = logger
}

// OnTransactionStart set payment plan for transaction
// Works with both OCPP 1.6J and 2.0.1 transactions
func (a *Affleck) OnTransactionStart(transaction *entity.Transaction) error {
	return a.choosePaymentPlan(transaction)
}

// OnTransactionFinished calculates final payment amount for transaction
// Handles both OCPP 1.6J and 2.0.1 protocol versions
func (a *Affleck) OnTransactionFinished(transaction *entity.Transaction) error {
	if transaction.Plan == nil {
		return nil
	}
	transaction.PaymentAmount = price(transaction.Plan,
		transaction.TimeStop.Sub(transaction.TimeStart),
		transaction.MeterStop-transaction.MeterStart)
	return nil
}

// OnMeterValue calculates running price for a meter value sample
// Handles both OCPP 1.6J and 2.0.1 meter value formats
func (a *Affleck) OnMeterValue(transaction *entity.Transaction, meterValue *entity.TransactionMeter) error {
	if transaction.Plan == nil {
		return nil
	}
	meterValue.Price = price(transaction.Plan,
		meterValue.Time.Sub(transaction.TimeStart),
		meterValue.Value-transaction.MeterStart)
	return nil
}

// price returns the cost in cents of a session that has run for elapsed and
// consumed consumedWh. The first hour is free of the hourly part; whole minutes
// past it cost price_per_hour/60 each, energy costs price_per_kwh per 1000 Wh.
// Both parts are rounded down.
func price(plan *entity.PaymentPlan, elapsed time.Duration, consumedWh int) int {
	if plan == nil {
		return 0
	}
	amount := 0
	if minutes := elapsed.Minutes() - 60; minutes > 0 {
		amount = int(minutes) * plan.PricePerHour / 60
	}
	if consumedWh > 0 {
		amount += consumedWh * plan.PricePerKwh / 1000
	}
	return amount
}

func (a *Affleck) choosePaymentPlan(transaction *entity.Transaction) error {
	if a.database == nil {
		return nil
	}
	if transaction == nil {
		return nil
	}
	if transaction.Username == "" {
		return nil
	}
	plan, _ := a.database.GetUserPaymentPlan(transaction.Username)
	if plan != nil && plan.IsCurrentTimeRange(a.now().In(a.location)) {
		transaction.Plan = plan
		return nil
	}
	transaction.Plan, _ = a.database.GetDefaultPaymentPlan()
	if transaction.Plan == nil {
		return fmt.Errorf("no payment plan for %s", transaction.Username)
	}
	return nil
}
