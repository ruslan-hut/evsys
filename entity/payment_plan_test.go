package entity

import (
	"testing"
	"time"
)

func TestPaymentPlanIsCurrentTimeRange(t *testing.T) {
	at := func(hm string) time.Time {
		tm, _ := time.Parse("15:04", hm)
		return time.Date(2026, 12, 18, tm.Hour(), tm.Minute(), 0, 0, time.UTC)
	}
	tests := []struct {
		name       string
		start, end string
		now        string
		want       bool
	}{
		{"no window", "", "", "03:00", true},
		{"only start", "08:00", "", "09:00", false},
		{"only end", "", "18:00", "09:00", false},
		{"inside", "08:00", "18:00", "12:30", true},
		{"at start", "08:00", "18:00", "08:00", true},
		{"at end", "08:00", "18:00", "18:00", true},
		{"before", "08:00", "18:00", "07:59", false},
		{"after", "08:00", "18:00", "18:01", false},
		{"past midnight, late", "22:00", "06:00", "23:30", true},
		{"past midnight, early", "22:00", "06:00", "05:00", true},
		{"past midnight, day", "22:00", "06:00", "12:00", false},
		{"bad time", "8am", "18:00", "12:00", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &PaymentPlan{StartTime: tt.start, EndTime: tt.end}
			if got := p.IsCurrentTimeRange(at(tt.now)); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
