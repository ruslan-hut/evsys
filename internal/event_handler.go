package internal

import "time"

type Event string

const (
	StatusNotification Event = "StatusNotification"
	TransactionStart   Event = "TransactionStart"
	TransactionStop    Event = "TransactionStop"
	Authorize          Event = "Authorize"
	TransactionEvent   Event = "TransactionEvent"
	Alert              Event = "Alert"
	Information        Event = "Info"
)

type EventHandler interface {
	OnStatusNotification(event *EventMessage)
	OnTransactionStart(event *EventMessage)
	OnTransactionStop(event *EventMessage)
	OnAuthorize(event *EventMessage)
	OnTransactionEvent(event *EventMessage)
	OnAlert(event *EventMessage)
	OnInfo(event *EventMessage)
}

type EventMessage struct {
	Type          string      `json:"type,omitempty" bson:"type"`
	ChargePointId string      `json:"charge_point_id,omitempty" bson:"charge_point_id"`
	ConnectorId   int         `json:"connector_id,omitempty" bson:"connector_id"`
	LocationId    string      `json:"location_id,omitempty" bson:"location_id"`
	Evse          string      `json:"evse,omitempty" bson:"evse"`
	Time          time.Time   `json:"time,omitempty" bson:"time"`
	Username      string      `json:"username,omitempty" bson:"username"`
	IdTag         string      `json:"id_tag,omitempty" bson:"id_tag"`
	TransactionId int         `json:"transaction_id,omitempty" bson:"transaction_id"`
	Consumed      int         `json:"consumed,omitempty" bson:"consumed"`
	Status        string      `json:"status,omitempty" bson:"status"`
	Info          string      `json:"info,omitempty" bson:"info"`
	Payload       interface{} `json:"payload,omitempty" bson:"payload"`
	// Kind tells listeners apart events of the same type that some of them
	// handle differently. Not serialized: webhook payloads and the outbox do not
	// change.
	Kind string `json:"-" bson:"-"`
}

// KindOnlineStatus marks the alert sent when a charge point comes online or
// goes offline. Telegram skips it; webhooks still get it.
const KindOnlineStatus = "online_status"
