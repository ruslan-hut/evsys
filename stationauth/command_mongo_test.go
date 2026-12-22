package stationauth

import (
	"context"
	"evsys/entity"
	"evsys/internal"
	"evsys/internal/config"
	"net/url"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// TestSetPasswordMongo runs the command against a real database: set, replace, unknown station.
func TestSetPasswordMongo(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if testing.Short() || uri == "" {
		t.Skip("MONGO_TEST_URI is not set")
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	conf := &config.Config{}
	conf.Mongo.Enabled = true
	conf.Mongo.Host, conf.Mongo.Port = parsed.Hostname(), parsed.Port()
	conf.Mongo.Database = "evsys_stationauth_test"

	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(ctx) }()
	if err = client.Database(conf.Mongo.Database).Drop(ctx); err != nil {
		t.Fatal(err)
	}

	db, err := internal.NewMongoClient(conf)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.RunMigrations(); err != nil {
		t.Fatal(err)
	}
	if err = db.AddChargePoint(&entity.ChargePoint{Id: "CP1"}); err != nil {
		t.Fatal(err)
	}
	for _, password := range []string{testPassword, "Yq7Yq7Yq7Yq7Yq7Yq7Yq"} {
		if err = SetPassword(db, "CP1", strings.NewReader(password+"\n")); err != nil {
			t.Fatal(err)
		}
		list, err := db.GetChargePointCredentials()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].ChargePointId != "CP1" || list[0].PasswordHash != HashPassword(password) || list[0].UpdatedAt.IsZero() {
			t.Fatalf("stored %+v", list)
		}
	}
	if err = SetPassword(db, "CP9", strings.NewReader(testPassword)); err == nil {
		t.Error("password stored for an unknown charge point")
	}
}
