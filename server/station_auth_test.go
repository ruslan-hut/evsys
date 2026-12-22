package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"evsys/entity"
	"evsys/internal/config"
	"evsys/ocpp/v16/core"
	"evsys/stationauth"
	"evsys/types"

	"github.com/gorilla/websocket"
	"github.com/ilyakaznacheev/cleanenv"
)

const stationPassword = "Zq7Zq7Zq7Zq7Zq7Zq7Zq"

type credentialsStub struct{}

func (credentialsStub) GetChargePointCredentials() ([]entity.ChargePointCredentials, error) {
	return []entity.ChargePointCredentials{{ChargePointId: "CP1", PasswordHash: stationauth.HashPassword(stationPassword)}}, nil
}

// stationAuthSystem is a whole central system without a database, so a connection goes through the
// real upgrade, pool and routing.
func stationAuthSystem(t *testing.T, mode string) (*eventLogger, string) {
	t.Helper()
	conf := &config.Config{TimeZone: "UTC", AcceptUnknownChp: true}
	conf.StationAuth.Mode = mode
	cs, err := NewCentralSystem(conf)
	if err != nil {
		t.Fatalf("NewCentralSystem: %v", err)
	}
	cs.EnableVersionAwareRouting()

	logger := &eventLogger{}
	checker, err := stationauth.New(mode, credentialsStub{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	checker.Start()
	cs.server.SetStationAuth(checker)

	ts := httptest.NewServer(cs.server.httpServer.Handler)
	t.Cleanup(func() {
		ts.Close()
		cs.server.pool.Stop()
	})
	return logger, "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/"
}

func bootAccepted(t *testing.T, url, authorization string) {
	t.Helper()
	header := http.Header{"Sec-WebSocket-Protocol": []string{"ocpp1.6"}}
	if authorization != "" {
		header.Set("Authorization", authorization)
	}
	conn, response, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		t.Fatalf("connection refused: %v", err)
	}
	defer conn.Close()
	if got := response.Header.Get("Sec-WebSocket-Protocol"); got != "ocpp1.6" {
		t.Errorf("subprotocol %q", got)
	}
	boot := `[2,"boot-1","BootNotification",{"chargePointVendor":"V","chargePointModel":"M"}]`
	if err = conn.WriteMessage(websocket.TextMessage, []byte(boot)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("no answer to BootNotification: %v", err)
		}
		var message []json.RawMessage
		if json.Unmarshal(data, &message) == nil && len(message) == 3 && string(message[1]) == `"boot-1"` {
			if !strings.Contains(string(message[2]), `"Accepted"`) {
				t.Errorf("boot answer %s", message[2])
			}
			return
		}
	}
}

// TestStationAuthRefusesNobody: whatever a charge point presents, it connects and boots, and the
// log holds the outcome without the password.
func TestStationAuthRefusesNobody(t *testing.T) {
	logger, url := stationAuthSystem(t, stationauth.ModeLog)
	basic := func(pair string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(pair)) }

	for _, tc := range []struct{ id, authorization, want string }{
		{"CP1", "", "none"},
		{"CP1", "Basic %%%", "none"},
		{"CP2", basic("CP2:" + stationPassword), "no_stored"},
		{"CP1", basic("CP1:" + stationPassword), "ok"},
		{"CP1", basic("CP2:" + stationPassword), "wrong_user"},
		{"CP1", basic("CP1:wrong:" + stationPassword), "wrong_password"},
		{"CP1", basic("CP1:"), "wrong_password"},
	} {
		line := "StationAuth " + tc.id + " result=" + tc.want + " via=nginx"
		before := logger.count(line)
		bootAccepted(t, url+tc.id, tc.authorization)
		deadline := time.Now().Add(2 * time.Second)
		for logger.count(line) != before+1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if logger.count(line) != before+1 {
			t.Errorf("%q: no line %q in %q", tc.authorization, line, logger.events)
		}
	}
	for _, secret := range []string{stationPassword, stationauth.HashPassword(stationPassword), "Basic"} {
		if logger.has(secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
}

func TestStationAuthOff(t *testing.T) {
	logger, url := stationAuthSystem(t, stationauth.ModeOff)
	bootAccepted(t, url+"CP1", "")
	time.Sleep(50 * time.Millisecond)
	if logger.has(stationauth.Feature) {
		t.Errorf("mode off wrote %q", logger.events)
	}
}

// TestStationAuthModeConfig: "off" is a boolean in YAML 1.1, and rolling back depends on it being
// read as the word; an unknown mode must stop the start.
func TestStationAuthModeConfig(t *testing.T) {
	for text, want := range map[string]string{
		"is_debug: false\n":              stationauth.ModeOff,
		"station_auth:\n  mode: off\n":   stationauth.ModeOff,
		"station_auth:\n  mode: log\n":   stationauth.ModeLog,
		"station_auth:\n  mode: enforce": "",
	} {
		path := filepath.Join(t.TempDir(), "config.yml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		conf := &config.Config{}
		if err := cleanenv.ReadConfig(path, conf); err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if _, err := NewCentralSystem(conf); err == nil {
				t.Errorf("%q: the system started", text)
			}
			continue
		}
		if conf.StationAuth.Mode != want {
			t.Errorf("%q: mode %q, want %q", text, conf.StationAuth.Mode, want)
		}
	}
}

// foreignStubDB adds what OnMeterValues writes to the stop stub.
type foreignStubDB struct {
	stopStubDB
	meters int
}

func (s *foreignStubDB) AddTransactionMeterValue(*entity.TransactionMeter) error {
	s.meters++
	return nil
}
func (s *foreignStubDB) AddSampleMeterValue(*entity.TransactionMeter) error  { return nil }
func (s *foreignStubDB) UpdateConnectorCurrentPower(*entity.Connector) error { return nil }

// TestForeignTransactionIsReportedAndProcessed: a message about another charge point's transaction
// gives a warning, and the data is stored as before.
func TestForeignTransactionIsReportedAndProcessed(t *testing.T) {
	for owner, warnings := range map[string]int{"CP1": 0, "CP2": 1} {
		db := &foreignStubDB{stopStubDB: stopStubDB{transaction: &entity.Transaction{
			Id: 1, ConnectorId: 1, ChargePointId: owner, MeterStart: 1000, TimeStart: time.Now().UTC().Add(-time.Hour),
		}}}
		h := newStopHandler(t, db, 1)
		logger := &eventLogger{}
		h.logger = logger

		id := 1
		_, err := h.OnMeterValues("CP1", &core.MeterValuesRequest{ConnectorId: 1, TransactionId: &id, MeterValue: []types.MeterValue{{
			Timestamp:    types.NewDateTime(time.Now().UTC()),
			SampledValue: []types.SampledValue{{Value: "1500", Measurand: types.MeasurandEnergyActiveImportRegister}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if db.meters != 1 {
			t.Errorf("owner %s: %d meter values stored, want 1", owner, db.meters)
		}
		if got := logger.count("StationAuth CP1 warning: MeterValues for transaction #1"); got != warnings {
			t.Errorf("owner %s: %d MeterValues warnings, want %d", owner, got, warnings)
		}

		if _, err = h.OnStopTransaction("CP1", &core.StopTransactionRequest{
			TransactionId: 1, MeterStop: 2500, Timestamp: types.NewDateTime(time.Now().UTC()), Reason: core.ReasonLocal,
		}); err != nil {
			t.Fatal(err)
		}
		if !db.transaction.IsFinished || db.transaction.MeterStop != 2500 {
			t.Errorf("owner %s: the stop was not stored", owner)
		}
		if got := logger.count("StationAuth CP1 warning: StopTransaction for transaction #1"); got != warnings {
			t.Errorf("owner %s: %d StopTransaction warnings, want %d", owner, got, warnings)
		}
	}
}
