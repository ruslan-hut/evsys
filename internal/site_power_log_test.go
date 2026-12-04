package internal

import (
	"evsys/entity"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// The decision journal of the dynamic site limit (P-146) is read for the pilot
// report straight from the collection, so the field names are the contract.
func TestSaveSitePowerDecision(t *testing.T) {
	db := testClient(t)
	at := time.Date(2026, 11, 29, 16, 45, 0, 0, time.UTC)
	decision := &entity.SitePowerDecision{
		Time: at, LocationId: "ELP", Trigger: "timer", Mode: "normal",
		MeasuredAt: &at, Soc: 5, ImportKw: 136, LoadKw: 136, OutsideKw: 35, ManagedKw: 101, BudgetKw: 60,
		Sessions: []entity.SitePowerSession{{ChargePointId: "PE00001", ConnectorId: 1, TransactionId: 5432,
			PowerKw: 101, PowerKnown: true, ShareKw: 60, TargetAmps: 86, PreviousAmps: 137, Amps: 86, Changed: true}},
	}
	if err := db.SaveSitePowerDecision(decision); err != nil {
		t.Fatal(err)
	}
	withCollection(t, db, collectionSitePowerLog, func(c *mongo.Collection) {
		var got bson.M
		if err := c.FindOne(db.ctx, bson.M{"location_id": "ELP"}).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got["budget_kw"] != 60.0 || got["outside_kw"] != 35.0 || got["mode"] != "normal" {
			t.Fatalf("stored %v", got)
		}
		sessions := got["sessions"].(bson.A)
		s := sessions[0].(bson.M)
		if s["transaction_id"] != int32(5432) || s["amps"] != int32(86) || s["previous_amps"] != int32(137) {
			t.Fatalf("stored session %v", s)
		}
	})
}
