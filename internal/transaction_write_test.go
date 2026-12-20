package internal

import (
	"evsys/entity"
	"evsys/entity/tariff"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// paymentFieldsByBack are the transaction fields evsys-back writes (UpdateTransactionPayment,
// ReopenFailedPayment in evsys-back impl/database/mongo.go). evsys must never write them back.
var paymentFieldsByBack = []string{"payment_order", "payment_billed", "payment_error", "payment_orders", "payment_method"}

// seedPaidTransaction stores a transaction the way it looks after evsys-back has processed its
// payment: refund_amount, refund_time and debt inside payment_orders are fields evsys does not even
// decode, so a write-back of what evsys read would drop them.
func seedPaidTransaction(t *testing.T, db *MongoDB, id int, finished bool, reason string) {
	t.Helper()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	doc := bson.D{
		{Key: "transaction_id", Value: id},
		{Key: "is_finished", Value: finished},
		{Key: "connector_id", Value: 1},
		{Key: "charge_point_id", Value: "CP1"},
		{Key: "id_tag", Value: "TAG1"},
		{Key: "meter_start", Value: 1000},
		{Key: "meter_stop", Value: 9000},
		{Key: "time_start", Value: start},
		{Key: "time_stop", Value: start.Add(2 * time.Hour)},
		{Key: "reason", Value: reason},
		{Key: "payment_amount", Value: 2855},
		{Key: "payment_billed", Value: 2855},
		{Key: "payment_order", Value: 77},
		{Key: "payment_error", Value: "card declined once"},
		{Key: "payment_method", Value: bson.D{{Key: "identifier", Value: "pm-1"}, {Key: "user_id", Value: "u-1"}}},
		{Key: "payment_orders", Value: bson.A{
			bson.D{
				{Key: "order", Value: 77},
				{Key: "transaction_id", Value: id},
				{Key: "amount", Value: 2855},
				{Key: "refund_amount", Value: 500},
				{Key: "refund_time", Value: start.Add(24 * time.Hour)},
				{Key: "debt", Value: 120},
			},
		}},
	}
	withCollection(t, db, collectionTransactions, func(c *mongo.Collection) {
		if _, err := c.InsertOne(db.ctx, doc); err != nil {
			t.Fatalf("seed transaction: %v", err)
		}
	})
}

func readRaw(t *testing.T, db *MongoDB, id int) bson.M {
	t.Helper()
	var raw bson.M
	withCollection(t, db, collectionTransactions, func(c *mongo.Collection) {
		if err := c.FindOne(db.ctx, bson.M{"transaction_id": id}).Decode(&raw); err != nil {
			t.Fatalf("read transaction %d: %v", id, err)
		}
	})
	return raw
}

func paymentFields(raw bson.M) bson.M {
	out := bson.M{}
	for _, key := range paymentFieldsByBack {
		out[key] = raw[key]
	}
	return out
}

// TestUpdateTransactionKeepsPaymentFields covers both writes that close a transaction: the
// StopTransaction path (UpdateTransaction) and the system close (FinishOpenTransaction). Each reads
// the transaction, changes the stop and writes it back; the payment fields evsys-back stored in the
// meantime, refunds and debt included, must come out of that untouched.
func TestUpdateTransactionKeepsPaymentFields(t *testing.T) {
	db := testClient(t)

	tests := []struct {
		name     string
		finished bool
		write    func(*entity.Transaction) error
	}{
		{"stop", true, db.UpdateTransaction},
		{"system close", false, func(tr *entity.Transaction) error {
			open, err := db.FinishOpenTransaction(tr)
			if err == nil && !open {
				t.Fatal("the transaction was open, the system close should have matched it")
			}
			return err
		}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id := 100 + i
			seedPaidTransaction(t, db, id, tc.finished, "Local")
			want := paymentFields(readRaw(t, db, id))

			transaction, err := db.GetTransaction(id)
			if err != nil {
				t.Fatalf("get transaction: %v", err)
			}
			transaction.IsFinished = true
			transaction.MeterStop = 9500
			transaction.Reason = "EVDisconnected"
			transaction.PaymentAmount = 3000
			// a stale copy of what evsys-back owns, as evsys would hold after reading early
			transaction.PaymentBilled = 0
			transaction.PaymentOrders = nil
			transaction.PaymentMethod = nil
			if err = tc.write(transaction); err != nil {
				t.Fatalf("write: %v", err)
			}

			raw := readRaw(t, db, id)
			if got := paymentFields(raw); !reflect.DeepEqual(got, want) {
				t.Errorf("payment fields changed by an evsys write:\n got  %v\n want %v", got, want)
			}
			if raw["meter_stop"] != int32(9500) || raw["reason"] != "EVDisconnected" || raw["payment_amount"] != int32(3000) {
				t.Errorf("evsys fields not written: meter_stop=%v reason=%v payment_amount=%v",
					raw["meter_stop"], raw["reason"], raw["payment_amount"])
			}
		})
	}
}

// TestFinishOpenTransactionKeepsStop covers the race between the sweep and a real StopTransaction:
// the sweep read the transaction open, the charger's stop landed, then the sweep writes its close.
// The stop must survive with its reason, meter and time; the open case must still be written.
func TestFinishOpenTransactionKeepsStop(t *testing.T) {
	db := testClient(t)
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stopTime := start.Add(3 * time.Hour)

	seedTransaction(t, db, &entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1", MeterStart: 1000, TimeStart: start,
	})
	swept, err := db.GetTransaction(1)
	if err != nil {
		t.Fatalf("get transaction: %v", err)
	}

	// the charger's StopTransaction lands after the sweep's read
	stopped := &entity.Transaction{
		Id: 1, ConnectorId: 1, ChargePointId: "CP1", MeterStart: 1000, TimeStart: start,
		IsFinished: true, MeterStop: 8000, TimeStop: stopTime, Reason: "EVDisconnected",
	}
	if err = db.UpdateTransaction(stopped); err != nil {
		t.Fatalf("stop: %v", err)
	}

	swept.IsFinished = true
	swept.MeterStop = 6000
	swept.TimeStop = start.Add(time.Hour)
	swept.Reason = "stopped by system"
	open, err := db.FinishOpenTransaction(swept)
	if err != nil {
		t.Fatalf("system close: %v", err)
	}
	if open {
		t.Error("the system close matched a transaction the charger had already stopped")
	}
	got, err := db.GetTransaction(1)
	if err != nil {
		t.Fatalf("get transaction: %v", err)
	}
	if got.Reason != "EVDisconnected" || got.MeterStop != 8000 || !got.TimeStop.Equal(stopTime) {
		t.Errorf("the stop was overwritten: reason=%q meter_stop=%d time_stop=%v", got.Reason, got.MeterStop, got.TimeStop)
	}

	// without a stop in between the close goes through
	seedTransaction(t, db, &entity.Transaction{
		Id: 2, ConnectorId: 2, ChargePointId: "CP1", MeterStart: 1000, TimeStart: start,
	})
	openOne, _ := db.GetTransaction(2)
	openOne.IsFinished = true
	openOne.Reason = "stopped by system"
	if open, err = db.FinishOpenTransaction(openOne); err != nil || !open {
		t.Fatalf("closing an open transaction: open=%v err=%v", open, err)
	}
	if got, _ = db.GetTransaction(2); !got.IsFinished || got.Reason != "stopped by system" {
		t.Errorf("open transaction not closed: finished=%v reason=%q", got.IsFinished, got.Reason)
	}
}

// TestTransactionOwnFieldsCoverEntity keeps the explicit $set in step with the entity: a field
// added to entity.Transaction and not to transactionOwnFields would never be written, silently.
// Every stored field is either written by evsys, owned by evsys-back, or the key.
func TestTransactionOwnFieldsCoverEntity(t *testing.T) {
	evseId := 1
	full := &entity.Transaction{
		Plan:            &entity.PaymentPlan{},
		Tariff:          &tariff.Tariff{},
		ProtocolVersion: "ocpp1.6",
		EvseId:          &evseId,
		Metadata:        map[string]any{"k": "v"},
	}
	written := map[string]bool{}
	for _, field := range transactionOwnFields(full) {
		written[field.Key] = true
	}
	back := map[string]bool{}
	for _, key := range paymentFieldsByBack {
		back[key] = true
		if written[key] {
			t.Errorf("evsys writes %s, which belongs to evsys-back", key)
		}
	}

	typ := reflect.TypeFor[entity.Transaction]()
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("bson")
		if tag == "" || tag == "-" {
			continue
		}
		key, _, _ := strings.Cut(tag, ",")
		if key == "transaction_id" || back[key] {
			continue
		}
		if !written[key] {
			t.Errorf("entity field %s (bson %q) is not in transactionOwnFields and would never be written", typ.Field(i).Name, key)
		}
	}
}

// TestMigrationTransactionIdKey covers both databases the migration meets: a fresh one, where it
// creates the index, and production, where the same index was created by hand and the migration
// must succeed without changing it. A duplicate id must then fail the insert.
func TestMigrationTransactionIdKey(t *testing.T) {
	db := testClient(t)

	connection, err := db.connect()
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer db.disconnect(connection)
	database := connection.Database(db.database)
	transactions := database.Collection(collectionTransactions)

	index := func() bson.M {
		cursor, e := transactions.Indexes().List(db.ctx)
		if e != nil {
			t.Fatalf("list indexes: %v", e)
		}
		var specs []bson.M
		if e = cursor.All(db.ctx, &specs); e != nil {
			t.Fatalf("decode indexes: %v", e)
		}
		for _, spec := range specs {
			if spec["name"] == transactionIdIndex {
				return spec
			}
		}
		return nil
	}

	seedTransaction(t, db, &entity.Transaction{Id: 1, ChargePointId: "CP1"})
	if err = migrationTransactionIdKeyUp(db.ctx, database); err != nil {
		t.Fatalf("fresh database: %v", err)
	}
	created := index()
	if created == nil || created["unique"] != true {
		t.Fatalf("unique index not created: %v", created)
	}

	// production: the index is already there; running again must be a no-op
	if err = migrationTransactionIdKeyUp(db.ctx, database); err != nil {
		t.Fatalf("index already present: %v", err)
	}
	if again := index(); !reflect.DeepEqual(again, created) {
		t.Errorf("index changed on the second run:\n before %v\n after  %v", created, again)
	}

	if err = db.AddTransaction(&entity.Transaction{Id: 1, ChargePointId: "CP2"}); err == nil {
		t.Error("a duplicate transaction id was stored")
	}

	if err = migrationTransactionIdKeyDown(db.ctx, database); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if index() == nil {
		t.Error("rollback dropped the index, which predates the migration")
	}
}
