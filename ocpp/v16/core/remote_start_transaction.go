package core

import (
	"errors"
	"evsys/types"
)

const RemoteStartTransactionFeatureName = "RemoteStartTransaction"

type RemoteStartTransactionRequest struct {
	ConnectorId     *int                   `json:"connectorId,omitempty" validate:"omitempty,gt=0"`
	IdTag           string                 `json:"idTag" validate:"required,max=20"`
	ChargingProfile *types.ChargingProfile `json:"chargingProfile,omitempty"`
}

type RemoteStartTransactionResponse struct {
	Status types.RemoteStartStopStatus `json:"status" validate:"required,remoteStartStopStatus"`
}

func (r RemoteStartTransactionRequest) GetFeatureName() string {
	return RemoteStartTransactionFeatureName
}

func NewRemoteStartTransactionRequest(idTag string) *RemoteStartTransactionRequest {
	return &RemoteStartTransactionRequest{IdTag: idTag}
}

// Validate checks the request against the RemoteStartTransactionRequest schema
// before it is sent: idTag is a required CiString20. The charge point would
// reject a malformed request anyway, but what it does with an empty idTag
// depends on its firmware, and a start that goes through on "" is a session
// with no user behind it (P-244).
func (r RemoteStartTransactionRequest) Validate() error {
	if r.IdTag == "" {
		return errors.New("idTag is required")
	}
	if len(r.IdTag) > 20 {
		return errors.New("idTag exceeds 20 characters")
	}
	if r.ConnectorId != nil && *r.ConnectorId <= 0 {
		return errors.New("connectorId must be greater than 0")
	}
	return nil
}
