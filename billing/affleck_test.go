package billing

import (
	"evsys/entity"
	"testing"
	"time"
)

func TestPrice(t *testing.T) {
	kwhOnly := &entity.PaymentPlan{PricePerKwh: 49}
	hourOnly := &entity.PaymentPlan{PricePerHour: 120}
	both := &entity.PaymentPlan{PricePerKwh: 49, PricePerHour: 120}
	min := func(m, s int) time.Duration { return time.Duration(m)*time.Minute + time.Duration(s)*time.Second }

	tests := []struct {
		name     string
		plan     *entity.PaymentPlan
		elapsed  time.Duration
		consumed int
		want     int
	}{
		{"nil plan", nil, min(150, 0), 10000, 0},
		{"exactly 60 min", hourOnly, min(60, 0), 0, 0},
		{"59:59", hourOnly, min(59, 59), 0, 0},
		{"61 min", hourOnly, min(61, 0), 0, 2},
		{"61:59 counts one minute", hourOnly, min(61, 59), 0, 2},
		{"hour only", hourOnly, min(150, 0), 10000, 180},
		{"hourly part rounds down", &entity.PaymentPlan{PricePerHour: 49}, min(61, 0), 0, 0},
		{"zero Wh", kwhOnly, min(30, 0), 0, 0},
		{"negative meter difference", kwhOnly, min(30, 0), -500, 0},
		{"kWh only", kwhOnly, min(150, 0), 10000, 490},
		{"1 Wh x 49", kwhOnly, min(10, 0), 1, 0},
		{"21 Wh x 49", kwhOnly, min(10, 0), 21, 1},
		{"both", both, min(150, 0), 10000, 670},
		{"both, first hour", both, min(60, 0), 10000, 490},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := price(tt.plan, tt.elapsed, tt.consumed); got != tt.want {
				t.Errorf("price = %d, want %d", got, tt.want)
			}

			start := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
			tx := &entity.Transaction{Plan: tt.plan, TimeStart: start, TimeStop: start.Add(tt.elapsed),
				MeterStart: 1000, MeterStop: 1000 + tt.consumed, PaymentAmount: 77}
			mv := &entity.TransactionMeter{Time: tx.TimeStop, Value: tx.MeterStop, Price: 77}
			a := NewAffleck(time.UTC)
			_ = a.OnTransactionFinished(tx)
			_ = a.OnMeterValue(tx, mv)
			want := tt.want
			if tt.plan == nil {
				want = 77
			}
			if tx.PaymentAmount != want || mv.Price != want {
				t.Errorf("PaymentAmount = %d, meter Price = %d, want %d", tx.PaymentAmount, mv.Price, want)
			}
		})
	}
}

type planDB struct {
	user, def *entity.PaymentPlan
	defReads  int
}

func (d *planDB) GetDefaultPaymentPlan() (*entity.PaymentPlan, error) {
	d.defReads++
	return d.def, nil
}

func (d *planDB) GetUserPaymentPlan(string) (*entity.PaymentPlan, error) { return d.user, nil }

func (d *planDB) GetPaymentMethod(string) (*entity.PaymentMethod, error) { return nil, nil }

// The same instants are in evsys-back impl/core/free_plan_start_test.go
// (TestStartsFreeMadridWindow): both services must pick the same plan.
func TestChoosePaymentPlanMadridWindow(t *testing.T) {
	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Fatal(err)
	}
	day := &entity.PaymentPlan{PlanId: "test", StartTime: "12:00", EndTime: "21:00"}
	night := &entity.PaymentPlan{PlanId: "night", StartTime: "22:00", EndTime: "06:00"}
	def := &entity.PaymentPlan{PlanId: "default", PricePerKwh: 49}
	utc := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}

	tests := []struct {
		name string
		plan *entity.PaymentPlan
		now  string
		want string
	}{
		{"winter 11:30 UTC is 12:30 Madrid", day, "2026-12-18T11:30:00Z", "test"},
		{"winter 10:59 UTC is 11:59 Madrid", day, "2026-12-18T10:59:00Z", "default"},
		{"winter 20:00 UTC is 21:00 Madrid, end inclusive", day, "2026-12-18T20:00:00Z", "test"},
		{"winter 20:30 UTC is 21:30 Madrid", day, "2026-12-18T20:30:00Z", "default"},
		{"summer 10:30 UTC is 12:30 Madrid", day, "2026-07-15T10:30:00Z", "test"},
		{"summer 19:30 UTC is 21:30 Madrid", day, "2026-07-15T19:30:00Z", "default"},
		{"past midnight, 22:30 UTC is 23:30 Madrid", night, "2026-12-18T22:30:00Z", "night"},
		{"past midnight, 05:30 UTC is 06:30 Madrid", night, "2026-12-18T05:30:00Z", "default"},
		{"past midnight, 04:30 UTC is 05:30 Madrid", night, "2026-12-18T04:30:00Z", "night"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewAffleck(madrid)
			a.now = func() time.Time { return utc(tt.now) }
			a.SetDatabase(&planDB{user: tt.plan, def: def})
			tx := &entity.Transaction{Username: "u"}
			if err := a.OnTransactionStart(tx); err != nil {
				t.Fatal(err)
			}
			if tx.Plan.PlanId != tt.want {
				t.Errorf("plan = %s, want %s", tx.Plan.PlanId, tt.want)
			}
		})
	}
}

func TestChoosePaymentPlanReadsDefaultEachStart(t *testing.T) {
	db := &planDB{
		user: &entity.PaymentPlan{PlanId: "test", StartTime: "12:00", EndTime: "21:00"},
		def:  &entity.PaymentPlan{PlanId: "default", PricePerKwh: 49},
	}
	a := NewAffleck(time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC) }
	a.SetDatabase(db)

	first := &entity.Transaction{Username: "u"}
	_ = a.OnTransactionStart(first)
	db.def = &entity.PaymentPlan{PlanId: "default-2", PricePerKwh: 55}
	second := &entity.Transaction{Username: "u"}
	_ = a.OnTransactionStart(second)

	if first.Plan.PlanId != "default" || second.Plan.PlanId != "default-2" {
		t.Errorf("plans = %s, %s; want default, default-2", first.Plan.PlanId, second.Plan.PlanId)
	}
}

func TestChoosePaymentPlanNoUsername(t *testing.T) {
	a := NewAffleck(time.UTC)
	a.SetDatabase(&planDB{def: &entity.PaymentPlan{PlanId: "default"}})
	tx := &entity.Transaction{}
	if err := a.OnTransactionStart(tx); err != nil || tx.Plan != nil {
		t.Errorf("plan = %v, err = %v; want none", tx.Plan, err)
	}
}
