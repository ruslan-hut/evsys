package entity

import "time"

type PaymentPlan struct {
	PlanId       string `json:"plan_id" bson:"plan_id"`
	Description  string `json:"description" bson:"description"`
	IsDefault    bool   `json:"is_default" bson:"is_default"` // global default, for all users
	IsActive     bool   `json:"is_active" bson:"is_active"`
	PricePerKwh  int    `json:"price_per_kwh" bson:"price_per_kwh"`
	PricePerHour int    `json:"price_per_hour" bson:"price_per_hour"`
	StartTime    string `json:"start_time" bson:"start_time"`
	EndTime      string `json:"end_time" bson:"end_time"`
}

// IsCurrentTimeRange reports whether the plan applies at now: no start and
// end time - always; only one of them - never; a window may run past midnight.
// The window is wall-clock time in now's location, so the caller passes now in
// the plan time zone (time_zone in the config, Europe/Madrid on prod).
func (p *PaymentPlan) IsCurrentTimeRange(now time.Time) bool {
	// if start and end time are not specified, then the plan is always active
	if p.StartTime == "" && p.EndTime == "" {
		return true
	}
	// if one of the times is not specified, then the plan is not valid
	if p.StartTime == "" || p.EndTime == "" {
		return false
	}
	current := now.Hour()*60 + now.Minute()

	start, e1 := time.Parse("15:04", p.StartTime)
	end, e2 := time.Parse("15:04", p.EndTime)
	if e1 != nil || e2 != nil {
		return false
	}

	startMinute := start.Hour()*60 + start.Minute()
	endMinute := end.Hour()*60 + end.Minute()

	if startMinute <= endMinute {
		return startMinute <= current && current <= endMinute
	}
	// range is after midnight
	return startMinute <= current || current <= endMinute
}
