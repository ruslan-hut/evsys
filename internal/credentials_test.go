package internal

import (
	"testing"

	"evsys/entity"

	"go.mongodb.org/mongo-driver/mongo"
)

func TestMigrationCredentialsKey(t *testing.T) {
	db := testClient(t)
	insert := func(collection *mongo.Collection) error {
		_, err := collection.InsertOne(db.ctx, entity.ChargePointCredentials{ChargePointId: "CP1"})
		return err
	}
	withCollection(t, db, collectionChargePointCredentials, func(collection *mongo.Collection) {
		for i := 0; i < 2; i++ { // a second run changes nothing
			if err := migrationCredentialsKeyUp(db.ctx, collection.Database()); err != nil {
				t.Fatalf("up: %v", err)
			}
		}
		if err := insert(collection); err != nil {
			t.Fatal(err)
		}
		if err := insert(collection); !mongo.IsDuplicateKeyError(err) {
			t.Fatalf("second password for one charge point: %v", err)
		}
		if err := migrationCredentialsKeyDown(db.ctx, collection.Database()); err != nil {
			t.Fatalf("down: %v", err)
		}
		if err := insert(collection); err != nil {
			t.Errorf("rollback left the index: %v", err)
		}
	})
}
