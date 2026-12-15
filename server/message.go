package server

import (
	"encoding/json"
	"evsys/ocpp"
	"evsys/ocpp/common"
	"evsys/ocpp/v16/core"
	"evsys/ocpp/v16/firmware"
	"evsys/utility"
	"fmt"
	"log"
	"reflect"
)

type Message struct {
	Fields []interface{}
}

type CallType int

const (
	CallTypeRequest CallType = 2
	CallTypeResult  CallType = 3
	CallTypeError   CallType = 4
)

// CallResult An OCPP-J CallResult message, containing an OCPP Response.
type CallResult struct {
	TypeId   CallType
	UniqueId string
	Payload  ocpp.Response
}

type CallResultUnchecked struct {
	TypeId   CallType
	UniqueId string
	Payload  string
}

func (callResult *CallResult) MarshalJSON() ([]byte, error) {
	fields := make([]interface{}, 3)
	fields[0] = int(callResult.TypeId)
	fields[1] = callResult.UniqueId
	fields[2] = callResult.Payload
	return json.Marshal(fields)
}

func CreateCallResult(confirmation ocpp.Response, uniqueId string) (*CallResult, error) {
	callResult := CallResult{
		TypeId:   CallTypeResult,
		UniqueId: uniqueId,
		Payload:  confirmation,
	}
	return &callResult, nil
}

type CallRequest struct {
	TypeId   CallType
	UniqueId string
	feature  string
	Payload  ocpp.Request
}

// CreateCallRequest wraps an outgoing request into a CALL frame. It does not
// validate the request, on purpose (P-244):
//   - most outgoing 1.6 types have no Validate() at all, so a check here would
//     not cover them;
//   - some 2.0.1 Validate() methods are stricter than the schema, e.g.
//     SetVariablesRequest refuses an empty attributeValue, which the schema
//     allows and which is how a variable is cleared;
//   - the On* handlers write the FeatureEvent before the request gets here, so
//     a refusal at this point would still leave a log line for a request that
//     never went out.
//
// Requests whose content comes from an API caller are validated in their
// handler instead (OnRemoteStartTransaction, OnRequestStartTransaction).
func CreateCallRequest(request ocpp.Request) (CallRequest, error) {
	callRequest := CallRequest{
		TypeId:   CallTypeRequest,
		UniqueId: utility.NewUUID(),
		feature:  request.GetFeatureName(),
		Payload:  request,
	}
	return callRequest, nil
}

func (callRequest *CallRequest) GetFeatureName() string {
	return callRequest.feature
}

func (callRequest *CallRequest) MarshalJSON() ([]byte, error) {
	fields := make([]interface{}, 4)
	fields[0] = int(callRequest.TypeId)
	fields[1] = callRequest.UniqueId
	fields[2] = callRequest.feature
	fields[3] = callRequest.Payload
	return json.Marshal(fields)
}

func MessageType(data []interface{}) (CallType, error) {
	if len(data) == 0 {
		return 0, fmt.Errorf("invalid message format: no elements")
	}
	rawTypeId, ok := data[0].(float64)
	if !ok {
		return 0, fmt.Errorf("invalid message type")
	}
	typeId := CallType(rawTypeId)
	if typeId != CallTypeRequest && typeId != CallTypeResult && typeId != CallTypeError {
		return 0, fmt.Errorf("unsupported message type: %v", typeId)
	}
	return typeId, nil
}

func ParseRequest(data []interface{}) (*CallRequest, error) {
	typeId, err := MessageType(data)
	if err != nil {
		return nil, err
	}
	if typeId != CallTypeRequest {
		return nil, fmt.Errorf("invalid request type id: %v", typeId)
	}
	if len(data) != 4 {
		return nil, fmt.Errorf("unsupported request format; expected length: 4 elements")
	}
	uniqueId, ok := data[1].(string)
	if !ok {
		return nil, fmt.Errorf("invalid message unique id in request")
	}
	action := data[2].(string)
	requestType, err := getMessageType(action)
	if err != nil {
		return nil, err
	}
	request, err := ParseRawJsonRequest(data[3], requestType)
	if err != nil {
		return nil, err
	}
	callRequest := CallRequest{
		TypeId:   typeId,
		UniqueId: uniqueId,
		feature:  action,
		Payload:  request,
	}
	return &callRequest, nil
}

func ParseResultUnchecked(data []interface{}) (*CallResultUnchecked, error) {
	typeId, err := MessageType(data)
	if err != nil {
		return nil, err
	}
	if typeId != CallTypeResult {
		return nil, fmt.Errorf("invalid message type id: %v", typeId)
	}
	if len(data) != 3 {
		return nil, fmt.Errorf("unsupported result format; expected length: 3 elements")
	}
	uniqueId, ok := data[1].(string)
	if !ok {
		return nil, fmt.Errorf("invalid message unique id in request")
	}
	payload, err := json.Marshal(data[2])
	if err != nil {
		return nil, fmt.Errorf("invalid message payload in request")
	}
	callResult := CallResultUnchecked{
		TypeId:   typeId,
		UniqueId: uniqueId,
		Payload:  string(payload),
	}
	return &callResult, nil
}

func getMessageType(action string) (requestType reflect.Type, err error) {
	switch action {
	case core.BootNotificationFeatureName:
		requestType = reflect.TypeOf(core.BootNotificationRequest{})
	case core.AuthorizeFeatureName:
		requestType = reflect.TypeOf(core.AuthorizeRequest{})
	case core.HeartbeatFeatureName:
		requestType = reflect.TypeOf(core.HeartbeatRequest{})
	case core.StartTransactionFeatureName:
		requestType = reflect.TypeOf(core.StartTransactionRequest{})
	case core.StopTransactionFeatureName:
		requestType = reflect.TypeOf(core.StopTransactionRequest{})
	case core.MeterValuesFeatureName:
		requestType = reflect.TypeOf(core.MeterValuesRequest{})
	case core.StatusNotificationFeatureName:
		requestType = reflect.TypeOf(core.StatusNotificationRequest{})
	case core.DataTransferFeatureName:
		requestType = reflect.TypeOf(core.DataTransferRequest{})
	case firmware.DiagnosticsStatusNotificationFeatureName:
		requestType = reflect.TypeOf(firmware.DiagnosticsStatusNotificationRequest{})
	case firmware.StatusNotificationFeatureName:
		requestType = reflect.TypeOf(firmware.StatusNotificationRequest{})
	default:
		return nil, fmt.Errorf("unsupported action requested: %s", action)
	}
	return requestType, nil
}

func ParseRawJsonRequest(raw interface{}, requestType reflect.Type) (ocpp.Request, error) {
	if raw == nil {
		raw = &struct{}{}
	}
	bytes, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	request := reflect.New(requestType).Interface()
	err = json.Unmarshal(bytes, &request)
	if err != nil {
		log.Printf("bytes: %v", string(bytes))
		return nil, err
	}
	result := request.(ocpp.Request)

	// Schema validation: reject malformed payloads before they reach the handlers
	if v, ok := result.(interface{ Validate() error }); ok {
		if err = v.Validate(); err != nil {
			return nil, fmt.Errorf("validation failed: %w", err)
		}
	}

	return result, nil
}

// ParseRequestVersionAware parses an OCPP request using the version-aware feature registry
// This function replaces the hardcoded getMessageType() with dynamic type lookup
func ParseRequestVersionAware(data []interface{}, protocol common.ProtocolVersion, registry common.FeatureRegistry) (*CallRequest, error) {
	typeId, err := MessageType(data)
	if err != nil {
		return nil, err
	}
	if typeId != CallTypeRequest {
		return nil, fmt.Errorf("invalid request type id: %v", typeId)
	}
	if len(data) != 4 {
		return nil, fmt.Errorf("unsupported request format; expected length: 4 elements")
	}
	uniqueId, ok := data[1].(string)
	if !ok {
		return nil, fmt.Errorf("invalid message unique id in request")
	}
	action, ok := data[2].(string)
	if !ok {
		return nil, fmt.Errorf("invalid action in request")
	}

	// Use the registry to get the request type for this protocol version and action
	requestType, _, err := registry.GetTypes(protocol, action)
	if err != nil {
		return nil, fmt.Errorf("feature %s not supported for protocol %s: %w", action, protocol, err)
	}

	// Parse the payload using the dynamically retrieved type
	request, err := ParseRawJsonRequest(data[3], requestType)
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s request: %w", action, err)
	}

	callRequest := CallRequest{
		TypeId:   typeId,
		UniqueId: uniqueId,
		feature:  action,
		Payload:  request,
	}
	return &callRequest, nil
}
