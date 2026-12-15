package entity

import "time"

// SitePowerDecision is one entry of the dynamic site limit's decision journal
// (collection site_power_log): what the balancer knew about the site, the
// budget it computed and the limits it gave the sessions. Written by evsys only;
// evsys-back does not read it.
type SitePowerDecision struct {
	Time       time.Time `json:"time" bson:"time"`
	LocationId string    `json:"location_id" bson:"location_id"`
	// Trigger is what ran the calculation: timer, session event, gate change.
	Trigger string `json:"trigger" bson:"trigger"`
	// Mode is normal, safe or corrected.
	Mode   string `json:"mode" bson:"mode"`
	Reason string `json:"reason,omitempty" bson:"reason,omitempty"`

	MeasuredAt      *time.Time `json:"measured_at,omitempty" bson:"measured_at,omitempty"`
	Soc             float64    `json:"soc" bson:"soc"`
	PvKw            float64    `json:"pv_kw" bson:"pv_kw"`
	BatteryKw       float64    `json:"battery_kw" bson:"battery_kw"`
	ImportKw        float64    `json:"import_kw" bson:"import_kw"`
	LoadKw          float64    `json:"load_kw" bson:"load_kw"`
	QuarterStart    *time.Time `json:"quarter_start,omitempty" bson:"quarter_start,omitempty"`
	QuarterWh       float64    `json:"quarter_wh" bson:"quarter_wh"`
	QuarterCoverage float64    `json:"quarter_coverage" bson:"quarter_coverage"`

	DischargeBlocked bool    `json:"discharge_blocked" bson:"discharge_blocked"`
	DischargeKw      float64 `json:"discharge_kw" bson:"discharge_kw"`
	OutsideKw        float64 `json:"outside_kw" bson:"outside_kw"`
	ManagedKw        float64 `json:"managed_kw" bson:"managed_kw"`
	GridChargeKw     float64 `json:"grid_charge_kw" bson:"grid_charge_kw"` // battery charge from the grid, taken off the budget (P-162)
	CorrectionKw     float64 `json:"correction_kw" bson:"correction_kw"`
	BudgetKw         float64 `json:"budget_kw" bson:"budget_kw"`
	BelowMinimum     bool    `json:"below_minimum" bson:"below_minimum"`
	GridChargeHeld   bool    `json:"grid_charge_held,omitempty" bson:"grid_charge_held,omitempty"` // no discharge counted: the battery charged from the grid on this frame (P-166)

	Sessions []SitePowerSession `json:"sessions" bson:"sessions"`
}

type SitePowerSession struct {
	ChargePointId string  `json:"charge_point_id" bson:"charge_point_id"`
	ConnectorId   int     `json:"connector_id" bson:"connector_id"`
	TransactionId int     `json:"transaction_id" bson:"transaction_id"`
	PowerKw       float64 `json:"power_kw" bson:"power_kw"`
	PowerKnown    bool    `json:"power_known" bson:"power_known"`
	DemandKw      float64 `json:"demand_kw" bson:"demand_kw"`
	ShareKw       float64 `json:"share_kw" bson:"share_kw"`
	TargetAmps    int     `json:"target_amps" bson:"target_amps"`
	PreviousAmps  int     `json:"previous_amps" bson:"previous_amps"`
	Amps          int     `json:"amps" bson:"amps"`
	Changed       bool    `json:"changed" bson:"changed"`
	// Trial: the session's demand is counted as unknown for a trial raise
	// (P-198).
	Trial bool `json:"trial,omitempty" bson:"trial,omitempty"`
}
