package internal

import (
	"context"
	"errors"
	"evsys/entity"
	"evsys/internal/config"
	"evsys/ocpp/v16/core"
	"fmt"
	"log"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	collectionLog             = "sys_log"
	collectionUserTags        = "user_tags"
	collectionUsers           = "users"
	collectionLocations       = "locations"
	collectionChargePoints    = "charge_points"
	collectionConnectors      = "connectors"
	collectionTransactions    = "transactions"
	collectionSubscriptions   = "subscriptions"
	collectionMeterValues     = "meter_values"
	collectionPaymentMethods  = "payment_methods"
	collectionPaymentOrders   = "payment_orders"
	collectionPaymentPlans    = "payment_plans"
	collectionStopTransaction = "ocpp_stop_transaction"
	collectionErrors          = "errors_log"

	collectionWebhookSubscribers = "webhook_subscribers"
	collectionWebhookOutbox      = "webhook_outbox"

	collectionChargePointCredentials = "charge_point_credentials"

	// collectionSitePowerLog is the dynamic site limit's decision journal (P-146)
	collectionSitePowerLog = "site_power_log"
)

type MongoDB struct {
	ctx           context.Context
	clientOptions *options.ClientOptions
	database      string
}

func NewMongoClient(conf *config.Config) (*MongoDB, error) {
	if !conf.Mongo.Enabled {
		return nil, nil
	}
	connectionUri := fmt.Sprintf("mongodb://%s:%s", conf.Mongo.Host, conf.Mongo.Port)
	clientOptions := options.Client().ApplyURI(connectionUri)
	if conf.Mongo.User != "" {
		clientOptions.SetAuth(options.Credential{
			Username:   conf.Mongo.User,
			Password:   conf.Mongo.Password,
			AuthSource: conf.Mongo.Database,
		})
	}
	client := &MongoDB{
		ctx:           context.Background(),
		clientOptions: clientOptions,
		database:      conf.Mongo.Database,
	}
	return client, nil
}

func (m *MongoDB) connect() (*mongo.Client, error) {
	connection, err := mongo.Connect(m.ctx, m.clientOptions)
	if err != nil {
		return nil, err
	}
	return connection, nil
}

func (m *MongoDB) disconnect(connection *mongo.Client) {
	err := connection.Disconnect(m.ctx)
	if err != nil {
		log.Println("mongodb disconnect error;", err)
	}
}

func (m *MongoDB) Write(table string, data Data) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)
	collection := connection.Database(m.database).Collection(table)
	_, err = collection.InsertOne(m.ctx, data)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) WriteLogMessage(data Data) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)
	collection := connection.Database(m.database).Collection(collectionLog)
	_, err = collection.InsertOne(m.ctx, data)
	if err != nil {
		return err
	}
	return nil
}

// SaveSitePowerDecision appends an entry to the dynamic site limit's decision journal.
func (m *MongoDB) SaveSitePowerDecision(decision *entity.SitePowerDecision) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)
	collection := connection.Database(m.database).Collection(collectionSitePowerLog)
	_, err = collection.InsertOne(m.ctx, decision)
	return err
}

func (m *MongoDB) ReadLog() (interface{}, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	var logMessages []FeatureLogMessage
	collection := connection.Database(m.database).Collection(collectionLog)
	filter := bson.D{}
	opts := options.Find().SetSort(bson.D{{"time", -1}}).SetLimit(1000)
	cursor, err := collection.Find(m.ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	if err = cursor.All(m.ctx, &logMessages); err != nil {
		return nil, err
	}
	return logMessages, nil
}

// GetChargePoints returns data of all charge points with all nested connectors
func (m *MongoDB) GetChargePoints() ([]*entity.ChargePoint, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	pipeline := bson.A{
		bson.D{
			{"$lookup",
				bson.D{
					{"from", collectionConnectors},
					{"localField", "charge_point_id"},
					{"foreignField", "charge_point_id"},
					{"as", "connectors"},
				},
			},
		},
	}

	var chargePoints []*entity.ChargePoint
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	if err = cursor.All(m.ctx, &chargePoints); err != nil {
		return nil, err
	}
	return chargePoints, nil
}

// GetLocation get location data with all nested charge points and connectors
func (m *MongoDB) GetLocation(locationId string) (*entity.Location, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	pipeline := bson.A{
		bson.D{{"$match", bson.D{{"id", locationId}}}},
		bson.D{
			{"$lookup",
				bson.D{
					{"from", collectionChargePoints},
					{"localField", "id"},
					{"foreignField", "location_id"},
					{"as", "evses"},
				},
			},
		},
		bson.D{{"$unwind", bson.D{{"path", "$evses"}}}},
		bson.D{
			{"$lookup",
				bson.D{
					{"from", collectionConnectors},
					{"localField", "evses.charge_point_id"},
					{"foreignField", "charge_point_id"},
					{"as", "evses.connectors"},
				},
			},
		},
		bson.D{
			{"$group",
				bson.D{
					{"_id", "$id"},
					{"root", bson.D{{"$mergeObjects", "$$ROOT"}}},
					{"evses", bson.D{{"$push", "$evses"}}},
				},
			},
		},
		bson.D{
			{"$replaceRoot",
				bson.D{
					{"newRoot",
						bson.D{
							{"$mergeObjects",
								bson.A{
									"$root",
									bson.D{{"evses", "$evses"}},
								},
							},
						},
					},
				},
			},
		},
	}
	collection := connection.Database(m.database).Collection(collectionLocations)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var locations []*entity.Location
	if err = cursor.All(m.ctx, &locations); err != nil {
		return nil, err
	}
	if len(locations) == 0 {
		return nil, fmt.Errorf("not found")
	}
	return locations[0], nil
}

// GetLocations get all locations with all nested charge points and connectors
func (m *MongoDB) GetLocations() ([]*entity.Location, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	pipeline := bson.A{
		bson.D{
			{"$lookup",
				bson.D{
					{"from", collectionChargePoints},
					{"localField", "id"},
					{"foreignField", "location_id"},
					{"as", "evses"},
				},
			},
		},
		bson.D{{"$unwind", bson.D{{"path", "$evses"}}}},
		bson.D{
			{"$lookup",
				bson.D{
					{"from", collectionConnectors},
					{"localField", "evses.charge_point_id"},
					{"foreignField", "charge_point_id"},
					{"as", "evses.connectors"},
				},
			},
		},
		bson.D{
			{"$group",
				bson.D{
					{"_id", "$id"},
					{"root", bson.D{{"$mergeObjects", "$$ROOT"}}},
					{"evses", bson.D{{"$push", "$evses"}}},
				},
			},
		},
		bson.D{
			{"$replaceRoot",
				bson.D{
					{"newRoot",
						bson.D{
							{"$mergeObjects",
								bson.A{
									"$root",
									bson.D{{"evses", "$evses"}},
								},
							},
						},
					},
				},
			},
		},
	}
	collection := connection.Database(m.database).Collection(collectionLocations)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var locations []*entity.Location
	if err = cursor.All(m.ctx, &locations); err != nil {
		return nil, err
	}
	return locations, nil
}

func (m *MongoDB) GetConnectors() ([]*entity.Connector, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	var connectors []*entity.Connector
	collection := connection.Database(m.database).Collection(collectionConnectors)
	filter := bson.D{}
	cursor, err := collection.Find(m.ctx, filter)
	if err != nil {
		return nil, err
	}
	if err = cursor.All(m.ctx, &connectors); err != nil {
		return nil, err
	}
	return connectors, nil
}

func (m *MongoDB) UpdateChargePoint(chargePoint *entity.ChargePoint) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"charge_point_id", chargePoint.Id}}
	update := bson.M{"$set": bson.M{"serial_number": chargePoint.SerialNumber, "firmware_version": chargePoint.FirmwareVersion, "model": chargePoint.Model, "vendor": chargePoint.Vendor}}
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) UpdateChargePointStatus(chargePoint *entity.ChargePoint) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"charge_point_id", chargePoint.Id}}
	update := bson.M{"$set": bson.M{"status": chargePoint.Status, "status_time": chargePoint.StatusTime, "info": chargePoint.Info}}
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) UpdateOnlineStatus(chargePointId string, isOnline bool) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"charge_point_id", chargePointId}}
	update := bson.M{"$set": bson.M{"is_online": isOnline, "event_time": time.Now()}}
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

// ResetOnlineStatus reset online status for all charge points on server start
func (m *MongoDB) ResetOnlineStatus() error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{}
	update := bson.M{"$set": bson.M{"is_online": false, "event_time": time.Now()}}
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	_, err = collection.UpdateMany(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) AddChargePoint(chargePoint *entity.ChargePoint) error {
	existedChargePoint, _ := m.GetChargePoint(chargePoint.Id)
	if existedChargePoint != nil {
		return fmt.Errorf("charge point with id %s already exists", chargePoint.Id)
	}

	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionChargePoints)
	_, err = collection.InsertOne(m.ctx, chargePoint)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) GetChargePoint(id string) (*entity.ChargePoint, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	pipeline := bson.A{
		bson.D{{"$match", bson.D{{"charge_point_id", id}}}},
		bson.D{
			{"$lookup",
				bson.D{
					{"from", collectionConnectors},
					{"localField", "charge_point_id"},
					{"foreignField", "charge_point_id"},
					{"as", "connectors"},
				},
			},
		},
	}
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	var chargePoints []*entity.ChargePoint
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	if err = cursor.All(m.ctx, &chargePoints); err != nil {
		return nil, err
	}
	if len(chargePoints) == 0 {
		return nil, fmt.Errorf("not found")
	}
	return chargePoints[0], nil
}

func (m *MongoDB) UpdateConnector(connector *entity.Connector) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"connector_id", connector.Id}, {"charge_point_id", connector.ChargePointId}}
	lit := func(v interface{}) bson.M { return bson.M{"$literal": v} }
	// The connector the system handler holds in memory never learns the limit
	// the load balancer sets: the balancer writes current_power_limit on its
	// own copy, read from the database. A zero here for the transaction that
	// is already on record is that stale value, not a clearing, and writing it
	// made every StatusNotification of a running session erase its limit, so
	// the next rebalance sent a new one past the hysteresis (P-198, 12 -> 11 A
	// on Finishing). The limit is cleared when the connector is released or
	// takes another transaction, and set by UpdateConnectorCurrentPower.
	keepLimit := connector.CurrentPowerLimit == 0 && connector.CurrentTransactionId >= 0
	powerLimit := interface{}(lit(connector.CurrentPowerLimit))
	if keepLimit {
		powerLimit = bson.M{"$cond": bson.A{
			bson.M{"$eq": bson.A{"$current_transaction_id", lit(connector.CurrentTransactionId)}},
			bson.M{"$ifNull": bson.A{"$current_power_limit", 0}},
			0,
		}}
	}
	update := mongo.Pipeline{{{"$set", bson.M{
		"status":                 lit(connector.Status),
		"status_time":            lit(connector.StatusTime),
		"state":                  lit(connector.State),
		"info":                   lit(connector.Info),
		"error_code":             lit(connector.ErrorCode),
		"vendor_id":              lit(connector.VendorId),
		"current_transaction_id": lit(connector.CurrentTransactionId),
		"current_power_limit":    powerLimit,
	}}}}
	collection := connection.Database(m.database).Collection(collectionConnectors)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) UpdateConnectorCurrentPower(connector *entity.Connector) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"connector_id", connector.Id}, {"charge_point_id", connector.ChargePointId}}
	update := bson.M{"$set": bson.M{"current_power_limit": connector.CurrentPowerLimit}}
	collection := connection.Database(m.database).Collection(collectionConnectors)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) UpdateTransactionPowerLimit(transactionId, limit int) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"transaction_id", transactionId}}
	update := bson.M{"$set": bson.M{"power_limit": limit}}
	collection := connection.Database(m.database).Collection(collectionTransactions)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	return err
}

func (m *MongoDB) AddConnector(connector *entity.Connector) error {
	existedConnector, _ := m.GetConnector(connector.Id, connector.ChargePointId)
	if existedConnector != nil {
		return fmt.Errorf("connector with id %v@%s already exists", existedConnector.Id, existedConnector.ChargePointId)
	}
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionConnectors)
	_, err = collection.InsertOne(m.ctx, connector)
	return err
}

func (m *MongoDB) GetConnector(id int, chargePointId string) (*entity.Connector, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"connector_id", id}, {"charge_point_id", chargePointId}}
	collection := connection.Database(m.database).Collection(collectionConnectors)
	var connector entity.Connector
	err = collection.FindOne(m.ctx, filter).Decode(&connector)
	if err != nil {
		return nil, err
	}
	return &connector, nil
}

func (m *MongoDB) getUser(username string) (*entity.User, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"username", username}}
	collection := connection.Database(m.database).Collection(collectionUsers)
	var user entity.User
	err = collection.FindOne(m.ctx, filter).Decode(&user)
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// GetUserPaymentPlan returns payment plan for user or default plan if user has no plan set
func (m *MongoDB) GetUserPaymentPlan(username string) (*entity.PaymentPlan, error) {
	user, err := m.getUser(username)
	if user == nil {
		return nil, err
	}
	if user.PaymentPlan == "" {
		return m.GetDefaultPaymentPlan()
	}

	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"plan_id", user.PaymentPlan}, {"is_active", true}}
	collection := connection.Database(m.database).Collection(collectionPaymentPlans)
	var plan entity.PaymentPlan
	err = collection.FindOne(m.ctx, filter).Decode(&plan)
	if err != nil {
		return m.GetDefaultPaymentPlan()
	}
	return &plan, nil
}

func (m *MongoDB) GetDefaultPaymentPlan() (*entity.PaymentPlan, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"is_default", true}, {"is_active", true}}
	collection := connection.Database(m.database).Collection(collectionPaymentPlans)
	var plan entity.PaymentPlan
	err = collection.FindOne(m.ctx, filter).Decode(&plan)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

func (m *MongoDB) GetUserTag(id string) (*entity.UserTag, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"id_tag", id}}
	collection := connection.Database(m.database).Collection(collectionUserTags)
	var userTag entity.UserTag
	err = collection.FindOne(m.ctx, filter).Decode(&userTag)
	if err != nil {
		return nil, err
	}
	return &userTag, nil
}

func (m *MongoDB) AddUserTag(userTag *entity.UserTag) error {
	existedTag, _ := m.GetUserTag(userTag.IdTag)
	if existedTag != nil {
		return fmt.Errorf("ID tag %s is already registered", existedTag.IdTag)
	}
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionUserTags)
	_, err = collection.InsertOne(m.ctx, userTag)
	return err
}

// UpdateTagLastSeen updates last seen time for user tag
func (m *MongoDB) UpdateTagLastSeen(userTag *entity.UserTag) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionUserTags)
	filter := bson.D{{"id_tag", userTag.IdTag}}
	update := bson.M{"$set": bson.D{
		{"last_seen", time.Now()},
	}}
	_, err = collection.UpdateOne(m.ctx, filter, update)
	return err
}

// UpdateTag updates an existing user tag in the MongoDB collection based on the provided ID.
// It returns an error if the operation fails.
func (m *MongoDB) UpdateTag(userTag *entity.UserTag) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionUserTags)
	filter := bson.D{{"id_tag", userTag.IdTag}}
	update := bson.M{"$set": bson.D{
		{"note", userTag.Note},
		{"source", userTag.Source},
		{"username", userTag.Username},
		{"user_id", userTag.UserId},
		{"is_enabled", userTag.IsEnabled},
		{"local", userTag.Local},
	}}
	_, err = collection.UpdateOne(m.ctx, filter, update)
	return err
}

func (m *MongoDB) GetActiveUserTags(chargePointId string, listVersion int) ([]entity.UserTag, error) {
	chargePoint, err := m.GetChargePoint(chargePointId)
	if err != nil {
		return nil, fmt.Errorf("charge point with id %s not found: %v", chargePointId, err)
	}
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{
		{"$and", bson.A{
			bson.D{{"is_active", true}},
			bson.D{{"local", true}},
		}},
	}
	collection := connection.Database(m.database).Collection(collectionUserTags)
	cursor, err := collection.Find(m.ctx, filter)
	if err != nil {
		return nil, err
	}
	var userTags []entity.UserTag
	if err = cursor.All(m.ctx, &userTags); err != nil {
		return nil, err
	}
	// current list version has to be saved in charge point
	chargePoint.LocalAuthVersion = listVersion
	err = m.UpdateChargePoint(chargePoint)
	if err != nil {
		return nil, err
	}
	return userTags, nil
}

func (m *MongoDB) GetLastTransaction() (*entity.Transaction, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{}
	collection := connection.Database(m.database).Collection(collectionTransactions)
	opts := options.FindOne().SetSort(bson.D{{"transaction_id", -1}})
	var transaction entity.Transaction
	err = collection.FindOne(m.ctx, filter, opts).Decode(&transaction)
	if err != nil {
		return nil, err
	}
	return &transaction, nil
}

// IsNotFound reports whether err means the document does not exist, rather than the query having
// failed. Callers that repair state have to tell those apart: an absent document is a fact they can
// act on, a failed query says nothing at all.
func IsNotFound(err error) bool {
	return errors.Is(err, mongo.ErrNoDocuments)
}

func (m *MongoDB) GetTransaction(id int) (*entity.Transaction, error) {
	var transaction entity.Transaction
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"transaction_id", id}}
	collection := connection.Database(m.database).Collection(collectionTransactions)
	err = collection.FindOne(m.ctx, filter).Decode(&transaction)
	if err != nil {
		return nil, err
	}
	return &transaction, nil
}

// GetUnfinishedTransactionsForChargePoint retrieves every unfinished transaction of a single charge
// point, regardless of age. Used after a reboot, where every open transaction of that charge point
// is known to be dead.
func (m *MongoDB) GetUnfinishedTransactionsForChargePoint(chargePointId string) ([]*entity.Transaction, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{
		{"charge_point_id", chargePointId},
		{"is_finished", false},
	}
	collection := connection.Database(m.database).Collection(collectionTransactions)
	cursor, err := collection.Find(m.ctx, filter)
	if err != nil {
		return nil, err
	}
	var transactions []*entity.Transaction
	if err = cursor.All(m.ctx, &transactions); err != nil {
		return nil, err
	}
	return transactions, nil
}

/*
GetUnfinishedTransactions retrieves a list of transactions that have not been marked as finished.
A transaction is considered abandoned when it shows no activity since staleBefore, or when its
connector has already moved on and it has been idle since releasedBefore. Activity is the later of
the start time and the newest meter value.

Both branches require idleness, for different reasons. Relying on the connector pointer alone would
never release a transaction whose StopTransaction was lost, since that pointer is only cleared on a
normal stop. The pointer on its own is not proof either: a stop that fails to write the transaction
still releases the connector, leaving a row that looks abandoned but may yet be finished properly.
releasedBefore keeps the sweeper off those until the charge point has had a chance to report again.

suspendedBefore is the same staleness test with a longer fuse, applied to a session the charge point
describes as paused rather than dead: the connector still points at this transaction, it reports
SuspendedEV or SuspendedEVSE, and the charge point has been reachable recently. A car that has
finished charging sits there for hours, and chargers in this fleet stop sampling while it does, so
staleBefore alone reads a full battery as a dead charger and closes a session whose cable is still
in the car. Anything less than all three signals falls back to staleBefore, which keeps the fuse
short for the case the sweep exists for - a charge point that went silent mid-charge.

offlineBefore is what "reachable recently" means, and it exists because instantaneous reachability
is not a fact about the charge point on this fleet. Several chargers here answer keepalives and then
lose the link every couple of minutes; is_online is false for thirty seconds at a time, and the
sweep runs every five. Reading it as a bare flag closed two live sessions in six days - one of them
three seconds after the socket dropped and twenty-one after the last message arrived - and the
drivers were billed on a meter reading hours short of the real one. event_time is refreshed on
every message from an online charge point and pinned at the moment the drop was noticed, so it is
the time of last contact either way: a charge point online now, or gone more recently than
offlineBefore, keeps the long fuse. The exemption is still bounded, just by how long the charge
point has been unreachable rather than by whether it is unreachable this instant.

OCPP 2.0.1 chargers report Occupied without saying who paused, so they never take the long fuse.

Returns a slice of pointers to unfinished Transaction entities, or an error if the operation fails.
*/
func (m *MongoDB) GetUnfinishedTransactions(staleBefore, releasedBefore, suspendedBefore, offlineBefore time.Time) ([]*entity.SweptTransaction, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	pipeline := mongo.Pipeline{
		{
			{"$match", bson.D{{"is_finished", false}}},
		},
		{
			{"$lookup", bson.D{
				{"from", "connectors"},
				{"let", bson.D{
					{"tc", "$connector_id"},
					{"tp", "$charge_point_id"},
				}},
				{"pipeline", bson.A{
					bson.D{{"$match", bson.D{
						{"$expr", bson.D{
							{"$and", bson.A{
								bson.D{{"$eq", bson.A{"$charge_point_id", "$$tp"}}},
								bson.D{{"$eq", bson.A{"$connector_id", "$$tc"}}},
							}},
						}},
					}},
					}},
				},
				{"as", "connector"},
			},
			},
		},
		{
			{"$unwind", bson.D{
				{"path", "$connector"},
				{"preserveNullAndEmptyArrays", true},
			}},
		},
		{
			// is_online and event_time are wanted, and only to tell a paused session apart from a
			// charge point that stopped talking; a missing charge point document must not exempt
			// anything, so the projection leaves the fields absent rather than defaulting them here
			{"$lookup", bson.D{
				{"from", collectionChargePoints},
				{"let", bson.D{{"tp", "$charge_point_id"}}},
				{"pipeline", bson.A{
					bson.D{{"$match", bson.D{
						{"$expr", bson.D{{"$eq", bson.A{"$charge_point_id", "$$tp"}}}},
					}}},
					bson.D{{"$project", bson.D{{"_id", 0}, {"is_online", 1}, {"event_time", 1}}}},
				}},
				{"as", "charge_point"},
			}},
		},
		{
			{"$unwind", bson.D{
				{"path", "$charge_point"},
				{"preserveNullAndEmptyArrays", true},
			}},
		},
		{
			{"$lookup", bson.D{
				{"from", collectionMeterValues},
				{"let", bson.D{{"tid", "$transaction_id"}}},
				{"pipeline", bson.A{
					bson.D{{"$match", bson.D{
						{"$expr", bson.D{
							{"$eq", bson.A{"$transaction_id", "$$tid"}},
						}},
					}}},
					bson.D{{"$group", bson.D{
						{"_id", nil},
						{"last", bson.D{{"$max", "$time"}}},
					}}},
				}},
				{"as", "meter"},
			}},
		},
		{
			{"$addFields", bson.D{
				{"last_activity", bson.D{
					{"$max", bson.A{
						"$time_start",
						bson.D{{"$arrayElemAt", bson.A{"$meter.last", 0}}},
					}},
				}},
				// whether the charge point is describing this session as paused rather than dead,
				// which earns it the longer fuse. All three signals are required, and each defaults
				// to the answer that denies the exemption when its document or field is absent
				{"suspended", bson.D{
					{"$and", bson.A{
						bson.D{{"$eq", bson.A{
							"$transaction_id",
							bson.D{{"$ifNull", bson.A{"$connector.current_transaction_id", -1}}},
						}}},
						bson.D{{"$in", bson.A{
							bson.D{{"$ifNull", bson.A{"$connector.status", ""}}},
							bson.A{
								string(core.ChargePointStatusSuspendedEV),
								string(core.ChargePointStatusSuspendedEVSE),
							},
						}}},
						// reachable now, or unreachable for less time than the flapping on this
						// fleet routinely accounts for. A missing event_time is the zero time,
						// which is older than any cutoff, so an absent field denies the exemption
						// exactly as an absent charge point document does
						bson.D{{"$or", bson.A{
							bson.D{{"$eq", bson.A{
								bson.D{{"$ifNull", bson.A{"$charge_point.is_online", false}}},
								true,
							}}},
							bson.D{{"$gt", bson.A{
								bson.D{{"$ifNull", bson.A{"$charge_point.event_time", time.Time{}}}},
								offlineBefore,
							}}},
						}}},
					}},
				}},
			}},
		},
		{
			{"$match", bson.D{
				{"$expr", bson.D{
					{"$or", bson.A{
						bson.D{{"$and", bson.A{
							bson.D{{"$ne", bson.A{
								"$transaction_id",
								// a missing connector says nothing about whether the transaction
								// moved on, so fall through to the staleness check rather than
								// sweep at once
								bson.D{{"$ifNull", bson.A{"$connector.current_transaction_id", "$transaction_id"}}},
							}}},
							// a stop in progress looks identical to an abandoned connector until
							// UpdateTransaction lands, so give that write time to arrive
							bson.D{{"$lte", bson.A{"$last_activity", releasedBefore}}},
						}}},
						bson.D{{"$lte", bson.A{
							"$last_activity",
							bson.D{{"$cond", bson.A{"$suspended", suspendedBefore, staleBefore}}},
						}}},
					}},
				}},
			}},
		},
		{
			// classify why this row was selected, while the connector join is still
			// available: a connector that no longer points here means the session was
			// released without a stop landing, anything else means it just went silent
			{"$addFields", bson.D{
				{"sweep_cause", bson.D{
					{"$cond", bson.A{
						bson.D{{"$ne", bson.A{
							"$transaction_id",
							bson.D{{"$ifNull", bson.A{"$connector.current_transaction_id", "$transaction_id"}}},
						}}},
						"connector released without a stop",
						bson.D{{"$cond", bson.A{
							// a row that outlasted the long fuse is a different story from a
							// charger that went quiet mid-charge, and worth telling apart in the log
							"$suspended",
							"no activity from a suspended connector",
							"no activity from the charge point",
						}}},
					}},
				}},
			}},
		},
		{
			// last_activity and sweep_cause survive for the caller to log; they are not
			// stored, the caller writes back only the embedded transaction
			{"$unset", bson.A{"connector", "charge_point", "meter", "suspended"}},
		},
	}

	collection := connection.Database(m.database).Collection(collectionTransactions)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var transactions []*entity.SweptTransaction
	if err = cursor.All(m.ctx, &transactions); err != nil {
		return nil, err
	}
	return transactions, nil
}

func (m *MongoDB) AddTransaction(transaction *entity.Transaction) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionTransactions)
	_, err = collection.InsertOne(m.ctx, transaction)
	return err
}

// UpdateTransaction writes the fields evsys owns to the stored transaction, whatever state it is in.
// OnStopTransaction relies on that to replace a close the system made itself.
func (m *MongoDB) UpdateTransaction(transaction *entity.Transaction) error {
	_, err := m.updateTransaction(bson.D{{"transaction_id", transaction.Id}}, transaction)
	return err
}

// FinishOpenTransaction writes the fields evsys owns only while the stored transaction is still
// open, and reports whether it was. A system close works from a copy read earlier, and a
// StopTransaction landing in between must not be overwritten with the system's figures.
func (m *MongoDB) FinishOpenTransaction(transaction *entity.Transaction) (bool, error) {
	filter := bson.D{{"transaction_id", transaction.Id}, {"is_finished", false}}
	return m.updateTransaction(filter, transaction)
}

func (m *MongoDB) updateTransaction(filter bson.D, transaction *entity.Transaction) (bool, error) {
	connection, err := m.connect()
	if err != nil {
		return false, err
	}
	defer m.disconnect(connection)

	update := bson.D{{"$set", transactionOwnFields(transaction)}}
	collection := connection.Database(m.database).Collection(collectionTransactions)
	result, err := collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return false, err
	}
	return result.MatchedCount > 0, nil
}

// transactionOwnFields lists the transaction fields evsys writes. payment_order, payment_billed,
// payment_error, payment_orders and payment_method belong to evsys-back, which stores payment
// results there (refund_amount and debt among them, which evsys does not even decode); writing back
// the copy read here would wipe whatever evsys-back stored after the read. Fields tagged omitempty
// on the entity are left out when empty, as the whole-struct $set used to do.
func transactionOwnFields(t *entity.Transaction) bson.D {
	fields := bson.D{
		{"session_id", t.SessionId},
		{"is_finished", t.IsFinished},
		{"connector_id", t.ConnectorId},
		{"charge_point_id", t.ChargePointId},
		{"id_tag", t.IdTag},
		{"reservation_id", t.ReservationId},
		{"meter_start", t.MeterStart},
		{"meter_stop", t.MeterStop},
		{"time_start", t.TimeStart},
		{"time_stop", t.TimeStop},
		{"reason", t.Reason},
		{"id_tag_note", t.IdTagNote},
		{"username", t.Username},
		{"payment_amount", t.PaymentAmount},
		{"meter_values", t.MeterValues},
		{"user_tag", t.UserTag},
		{"power_limit", t.PowerLimit},
	}
	if t.Plan != nil {
		fields = append(fields, bson.E{"payment_plan", t.Plan})
	}
	if t.Tariff != nil {
		fields = append(fields, bson.E{"tariff", t.Tariff})
	}
	if t.ProtocolVersion != "" {
		fields = append(fields, bson.E{"protocol_version", t.ProtocolVersion})
	}
	if t.EvseId != nil {
		fields = append(fields, bson.E{"evse_id", t.EvseId})
	}
	if len(t.Metadata) > 0 {
		fields = append(fields, bson.E{"metadata", t.Metadata})
	}
	return fields
}

func (m *MongoDB) AddTransactionMeterValue(meterValue *entity.TransactionMeter) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionMeterValues)
	//_, err = collection.InsertOne(m.ctx, meterValue)
	filter := bson.D{
		{"transaction_id", meterValue.Id},
		{"measurand", meterValue.Measurand},
		{"minute", meterValue.Minute},
	}
	set := bson.M{"$set": meterValue}
	_, err = collection.UpdateOne(m.ctx, filter, set, options.Update().SetUpsert(true))
	return err
}

func (m *MongoDB) AddSampleMeterValue(meterValue *entity.TransactionMeter) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionMeterValues)
	filter := bson.D{
		{"transaction_id", meterValue.Id},
		{"measurand", meterValue.Measurand},
	}
	set := bson.M{"$set": meterValue}
	_, err = collection.UpdateOne(m.ctx, filter, set, options.Update().SetUpsert(true))
	return err
}

// ReadTransactionMeterValue read last transaction meter value sorted by time
func (m *MongoDB) ReadTransactionMeterValue(transactionId int) (*entity.TransactionMeter, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"transaction_id", transactionId}}
	collection := connection.Database(m.database).Collection(collectionMeterValues)
	opts := options.FindOne().SetSort(bson.D{{"time", -1}})
	var meterValue entity.TransactionMeter
	err = collection.FindOne(m.ctx, filter, opts).Decode(&meterValue)
	if err != nil {
		return nil, err
	}
	return &meterValue, nil
}

func (m *MongoDB) ReadAllTransactionMeterValues(transactionId int) ([]entity.TransactionMeter, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"transaction_id", transactionId}}
	collection := connection.Database(m.database).Collection(collectionMeterValues)
	opts := options.Find().SetSort(bson.D{{"time", 1}})
	cursor, err := collection.Find(m.ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	var meterValues []entity.TransactionMeter
	if err = cursor.All(m.ctx, &meterValues); err != nil {
		return nil, err
	}
	return meterValues, nil
}

// ReadLastMeterValues returns last meter values for all transactions
func (m *MongoDB) ReadLastMeterValues() ([]*entity.TransactionMeter, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	type result struct {
		TransactionId int `bson:"_id"`
		Latest        *entity.TransactionMeter
	}

	pipeline := bson.A{
		bson.D{{"$sort", bson.D{{"time", -1}}}},
		bson.D{
			{"$group",
				bson.D{
					{"_id", "$transaction_id"},
					{"latest", bson.D{{"$first", "$$ROOT"}}},
				},
			},
		},
	}
	collection := connection.Database(m.database).Collection(collectionMeterValues)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var results []result
	if err = cursor.All(m.ctx, &results); err != nil {
		return nil, err
	}
	var meterValues []*entity.TransactionMeter
	for _, res := range results {
		meterValues = append(meterValues, res.Latest)
	}
	return meterValues, nil
}

func (m *MongoDB) DeleteTransactionMeterValues(transactionId int) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"transaction_id", transactionId}}
	collection := connection.Database(m.database).Collection(collectionMeterValues)
	_, err = collection.DeleteMany(m.ctx, filter)
	if err != nil {
		return err
	}
	return nil
}

// SaveStopTransactionRequest save stop transaction request data as received from charge point
func (m *MongoDB) SaveStopTransactionRequest(stopTransaction *core.StopTransactionRequest) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionStopTransaction)
	_, err = collection.InsertOne(m.ctx, stopTransaction)
	return err
}

// GetSubscriptions returns all subscriptions
func (m *MongoDB) GetSubscriptions() ([]entity.UserSubscription, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{}
	collection := connection.Database(m.database).Collection(collectionSubscriptions)
	cursor, err := collection.Find(m.ctx, filter)
	if err != nil {
		return nil, err
	}
	var subscriptions []entity.UserSubscription
	if err = cursor.All(m.ctx, &subscriptions); err != nil {
		return nil, err
	}
	return subscriptions, nil
}

// GetSubscription returns a subscription by user id
func (m *MongoDB) GetSubscription(id int) (*entity.UserSubscription, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"user_id", id}}
	collection := connection.Database(m.database).Collection(collectionSubscriptions)
	var subscription entity.UserSubscription
	err = collection.FindOne(m.ctx, filter).Decode(&subscription)
	if err != nil {
		return nil, err
	}
	return &subscription, nil
}

// AddSubscription adds a new subscription
func (m *MongoDB) AddSubscription(subscription *entity.UserSubscription) error {
	existedSubscription, _ := m.GetSubscription(subscription.UserID)
	if existedSubscription != nil {
		return fmt.Errorf("user is already subscribed")
	}
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	if subscription.UserID == 0 || subscription.User == "" {
		return fmt.Errorf("wrong user id")
	}

	collection := connection.Database(m.database).Collection(collectionSubscriptions)
	_, err = collection.InsertOne(m.ctx, subscription)
	return err
}

// DeleteSubscription deletes a subscription
func (m *MongoDB) DeleteSubscription(subscription *entity.UserSubscription) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"user_id", subscription.UserID}}
	collection := connection.Database(m.database).Collection(collectionSubscriptions)
	_, err = collection.DeleteOne(m.ctx, filter)
	return err
}

// UpdateSubscription updates a subscription
func (m *MongoDB) UpdateSubscription(subscription *entity.UserSubscription) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"user_id", subscription.UserID}}
	update := bson.M{"$set": subscription}
	collection := connection.Database(m.database).Collection(collectionSubscriptions)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	return nil
}

// GetLastStatus returns the last status for all points and connectors
func (m *MongoDB) GetLastStatus() ([]entity.ChargePointStatus, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	var status []entity.ChargePointStatus
	pipeline := mongo.Pipeline{
		bson.D{{"$lookup", bson.D{
			{"from", "connectors"},
			{"localField", "charge_point_id"},
			{"foreignField", "charge_point_id"},
			{"as", "connectors"},
		}}},
	}
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate connectors states: %v", err)
	}
	if err = cursor.All(m.ctx, &status); err != nil {
		return nil, fmt.Errorf("decode connectors states: %v", err)
	}
	return status, nil
}

func (m *MongoDB) GetPaymentMethod(userId string) (*entity.PaymentMethod, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionPaymentMethods)
	filter := bson.D{{"user_id", userId}, {"is_default", true}}
	var paymentMethod *entity.PaymentMethod
	err = collection.FindOne(m.ctx, filter).Decode(&paymentMethod)
	if paymentMethod == nil {
		filter = bson.D{{"user_id", userId}}
		opt := options.FindOne().SetSort(bson.D{{"fail_count", 1}})
		err = collection.FindOne(m.ctx, filter, opt).Decode(&paymentMethod)
	}
	if err != nil {
		return nil, err
	}
	return paymentMethod, nil
}

func (m *MongoDB) GetLastOrder() (*entity.PaymentOrder, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionPaymentOrders)
	filter := bson.D{}
	var order entity.PaymentOrder
	if err = collection.FindOne(m.ctx, filter, options.FindOne().SetSort(bson.D{{"time_opened", -1}})).Decode(&order); err != nil {
		return nil, err
	}
	return &order, nil
}

func (m *MongoDB) GetPaymentOrderByTransaction(transactionId int) (*entity.PaymentOrder, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionPaymentOrders)
	filter := bson.D{{"transaction_id", transactionId}, {"is_completed", false}}
	var order entity.PaymentOrder
	if err = collection.FindOne(m.ctx, filter).Decode(&order); err != nil {
		return nil, err
	}
	return &order, nil
}

func (m *MongoDB) SavePaymentOrder(order *entity.PaymentOrder) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"order", order.Order}}
	set := bson.M{"$set": order}
	collection := connection.Database(m.database).Collection(collectionPaymentOrders)
	_, err = collection.UpdateOne(m.ctx, filter, set, options.Update().SetUpsert(true))
	if err != nil {
		return err
	}
	return nil
}

func (m *MongoDB) OnlineCounter() (map[string]int, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	type onlineCounter struct {
		LocationId string `bson:"_id"`
		Online     int    `bson:"online"`
	}

	pipeline := bson.A{
		bson.D{{"$match", bson.D{{"is_online", true}}}},
		bson.D{
			{"$group",
				bson.D{
					{"_id", "$location_id"},
					{"online", bson.D{{"$sum", 1}}},
				},
			},
		},
	}

	var result []*onlineCounter
	collection := connection.Database(m.database).Collection(collectionChargePoints)
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	if err = cursor.All(m.ctx, &result); err != nil {
		return nil, err
	}
	online := make(map[string]int)
	for _, r := range result {
		online[r.LocationId] = r.Online
	}
	return online, nil
}

func (m *MongoDB) WriteError(data *entity.ErrorData) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionErrors)
	_, err = collection.InsertOne(m.ctx, data)
	return err
}

/*
GetTodayConsumedEnergy sums the energy delivered by transactions finished since midnight UTC,
grouped by location and charge point - the value the ocpp_consumed_power gauge reports. The
location comes from the charge point document; a transaction whose charge point is unknown lands
in a group with an empty location, which the metrics layer drops. A transaction whose meter went
backwards contributes zero rather than a negative value.
*/
func (m *MongoDB) GetTodayConsumedEnergy() ([]*entity.ConsumedEnergy, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	now := time.Now().UTC()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	endOfDay := startOfDay.Add(24 * time.Hour)

	collection := connection.Database(m.database).Collection(collectionTransactions)
	pipeline := mongo.Pipeline{
		{{"$match", bson.D{
			{"is_finished", true},
			{"time_stop", bson.D{
				{"$gte", startOfDay},
				{"$lt", endOfDay},
			}},
		}}},
		{{"$lookup", bson.D{
			{"from", collectionChargePoints},
			{"localField", "charge_point_id"},
			{"foreignField", "charge_point_id"},
			{"as", "chp"},
		}}},
		{{"$unwind", bson.D{
			{"path", "$chp"},
			{"preserveNullAndEmptyArrays", true},
		}}},
		{{"$group", bson.D{
			{"_id", bson.D{
				{"location", bson.D{{"$ifNull", bson.A{"$chp.location_id", ""}}}},
				{"charge_point_id", "$charge_point_id"},
			}},
			{"consumed", bson.D{{"$sum", bson.D{
				{"$max", bson.A{0, bson.D{{"$subtract", bson.A{"$meter_stop", "$meter_start"}}}}},
			}}}},
			{"count", bson.D{{"$sum", 1}}},
		}}},
	}
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var result []*entity.ConsumedEnergy
	if err = cursor.All(m.ctx, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (m *MongoDB) GetTodayErrorCount() ([]*entity.ErrorCounter, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	now := time.Now().UTC()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	endOfDay := startOfDay.Add(24 * time.Hour)

	collection := connection.Database(m.database).Collection(collectionErrors)
	pipeline := mongo.Pipeline{
		{{"$match", bson.D{
			{"timestamp", bson.D{
				{"$gte", startOfDay},
				{"$lt", endOfDay},
			}},
		}}},
		{{"$group", bson.D{
			{"_id", bson.D{
				{"location", "$location"},
				{"charge_point_id", "$charge_point_id"},
				{"error_code", "$vendor_error_code"},
			}},
			{"count", bson.D{{"$sum", 1}}},
		}}},
	}
	cursor, err := collection.Aggregate(m.ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var result []*entity.ErrorCounter
	if err = cursor.All(m.ctx, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// ============================================================================
// DATABASE MIGRATIONS
// ============================================================================

// RunMigrations executes all pending database migrations
func (m *MongoDB) RunMigrations() error {
	connection, err := m.connect()
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	defer m.disconnect(connection)

	db := connection.Database(m.database)
	currentVersion, err := m.getSchemaVersionInternal(db)
	if err != nil {
		return fmt.Errorf("failed to get current schema version: %w", err)
	}

	migrations := GetMigrations()
	log.Printf("Current schema version: %d, Available migrations: %d", currentVersion, len(migrations))

	// Run all pending migrations
	for _, migration := range migrations {
		if migration.Version > currentVersion {
			log.Printf("Running migration %d: %s", migration.Version, migration.Description)
			if err := migration.Up(m.ctx, db); err != nil {
				return fmt.Errorf("migration %d failed: %w", migration.Version, err)
			}
			if err := m.updateSchemaVersionInternal(db, migration.Version); err != nil {
				return fmt.Errorf("failed to update schema version: %w", err)
			}
			log.Printf("Migration %d completed successfully", migration.Version)
		}
	}

	log.Println("All migrations completed")
	return nil
}

// GetSchemaVersion returns the current schema version
func (m *MongoDB) GetSchemaVersion() (int, error) {
	connection, err := m.connect()
	if err != nil {
		return 0, err
	}
	defer m.disconnect(connection)

	db := connection.Database(m.database)
	return m.getSchemaVersionInternal(db)
}

// UpdateSchemaVersion updates the schema version (used by migrations)
func (m *MongoDB) UpdateSchemaVersion(version int) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	db := connection.Database(m.database)
	return m.updateSchemaVersionInternal(db, version)
}

// getSchemaVersionInternal gets schema version using existing connection
func (m *MongoDB) getSchemaVersionInternal(db *mongo.Database) (int, error) {
	collection := db.Collection(collectionSchema)

	var schemaVersion SchemaVersion
	err := collection.FindOne(m.ctx, bson.M{}).Decode(&schemaVersion)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			// No schema version document exists, this is a fresh database
			return 0, nil
		}
		return 0, err
	}

	return schemaVersion.Version, nil
}

// updateSchemaVersionInternal updates schema version using existing connection
func (m *MongoDB) updateSchemaVersionInternal(db *mongo.Database, version int) error {
	collection := db.Collection(collectionSchema)

	schemaVersion := SchemaVersion{
		Version:   version,
		UpdatedAt: time.Now(),
	}

	_, err := collection.ReplaceOne(
		m.ctx,
		bson.M{},
		schemaVersion,
		options.Replace().SetUpsert(true),
	)
	return err
}

// UpdateConnectorProfileVerdict records what a charge point answered about the
// last charging profile installed on a connector. It is keyed by identity rather
// than taking a connector, because the answer arrives on a goroutine that no
// longer owns the connector it came from.
func (m *MongoDB) UpdateConnectorProfileVerdict(chargePointId string, connectorId int, verdict *entity.ProfileVerdict) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	filter := bson.D{{"connector_id", connectorId}, {"charge_point_id", chargePointId}}
	update := bson.M{"$set": bson.M{"last_profile": verdict}}
	collection := connection.Database(m.database).Collection(collectionConnectors)
	_, err = collection.UpdateOne(m.ctx, filter, update)
	return err
}

// GetChargePointCredentials returns the password hashes of all charge points that have one.
func (m *MongoDB) GetChargePointCredentials() ([]entity.ChargePointCredentials, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionChargePointCredentials)
	cursor, err := collection.Find(m.ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	var credentials []entity.ChargePointCredentials
	if err = cursor.All(m.ctx, &credentials); err != nil {
		return nil, err
	}
	return credentials, nil
}

// SaveChargePointCredentials sets or replaces the password hash of one charge point.
func (m *MongoDB) SaveChargePointCredentials(credentials *entity.ChargePointCredentials) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionChargePointCredentials)
	filter := bson.D{{"charge_point_id", credentials.ChargePointId}}
	_, err = collection.ReplaceOne(m.ctx, filter, credentials, options.Replace().SetUpsert(true))
	return err
}

// GetWebhookSubscribers returns all enabled webhook subscribers.
func (m *MongoDB) GetWebhookSubscribers() ([]entity.WebhookSubscriber, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionWebhookSubscribers)
	cursor, err := collection.Find(m.ctx, bson.M{"is_enabled": true})
	if err != nil {
		return nil, err
	}
	var subscribers []entity.WebhookSubscriber
	if err = cursor.All(m.ctx, &subscribers); err != nil {
		return nil, err
	}
	return subscribers, nil
}

// AddWebhookDeliveries inserts outbox documents, one per subscriber of an event.
func (m *MongoDB) AddWebhookDeliveries(deliveries []entity.WebhookDelivery) error {
	if len(deliveries) == 0 {
		return nil
	}
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	documents := make([]interface{}, len(deliveries))
	for i := range deliveries {
		documents[i] = deliveries[i]
	}
	collection := connection.Database(m.database).Collection(collectionWebhookOutbox)
	_, err = collection.InsertMany(m.ctx, documents)
	return err
}

// GetPendingWebhookDelivery returns the oldest pending delivery for a subscriber, or nil
// when there is none due. It looks only at the head of the queue: if the oldest pending
// delivery is not yet due for a retry, nothing is returned, so a newer event can never
// overtake an older one that is still being retried.
func (m *MongoDB) GetPendingWebhookDelivery(subscriber string, now time.Time) (*entity.WebhookDelivery, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionWebhookOutbox)
	filter := bson.M{"subscriber": subscriber, "status": entity.WebhookPending}
	opts := options.FindOne().SetSort(bson.D{{Key: "sequence", Value: 1}})

	var delivery entity.WebhookDelivery
	err = collection.FindOne(m.ctx, filter, opts).Decode(&delivery)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if delivery.NextAttempt.After(now) {
		return nil, nil
	}
	return &delivery, nil
}

// MarkWebhookDelivered closes an outbox document after a successful post.
func (m *MongoDB) MarkWebhookDelivered(eventId, subscriber string) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionWebhookOutbox)
	filter := bson.M{"event_id": eventId, "subscriber": subscriber}
	update := bson.M{"$set": bson.M{
		"status":       entity.WebhookDelivered,
		"delivered_at": time.Now(),
	}}
	result, err := collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 {
		return fmt.Errorf("delivery %s for %s not found", eventId, subscriber)
	}
	return nil
}

// MarkWebhookFailed records a failed attempt. With terminal false the delivery stays
// pending and becomes due again at nextAttempt; with terminal true it is abandoned.
func (m *MongoDB) MarkWebhookFailed(eventId, subscriber, lastError string, nextAttempt time.Time, terminal bool) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	status := entity.WebhookPending
	if terminal {
		status = entity.WebhookFailed
	}
	collection := connection.Database(m.database).Collection(collectionWebhookOutbox)
	filter := bson.M{"event_id": eventId, "subscriber": subscriber}
	update := bson.M{
		"$set": bson.M{
			"status":       status,
			"last_error":   lastError,
			"next_attempt": nextAttempt,
		},
		"$inc": bson.M{"attempts": 1},
	}
	result, err := collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 {
		return fmt.Errorf("delivery %s for %s not found", eventId, subscriber)
	}
	return nil
}

// GetMaxWebhookSequence returns the highest sequence number ever written to the outbox,
// so the in-memory counter survives restarts without going backwards.
func (m *MongoDB) GetMaxWebhookSequence() (int64, error) {
	connection, err := m.connect()
	if err != nil {
		return 0, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionWebhookOutbox)
	opts := options.FindOne().SetSort(bson.D{{Key: "sequence", Value: -1}})

	var delivery entity.WebhookDelivery
	err = collection.FindOne(m.ctx, bson.M{}, opts).Decode(&delivery)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return delivery.Sequence, nil
}
