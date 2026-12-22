package entity

import "time"

// ChargePointCredentials is the password a charge point connects with, as a hash. It has a
// collection of its own rather than a field in charge_points because ChargePoint is returned in
// JSON and read by evsys-back, which would carry the hash outside.
type ChargePointCredentials struct {
	ChargePointId string    `json:"-" bson:"charge_point_id"`
	PasswordHash  string    `json:"-" bson:"password_hash"`
	UpdatedAt     time.Time `json:"-" bson:"updated_at"`
}
