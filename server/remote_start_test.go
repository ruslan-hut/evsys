package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"evsys/internal/config"
	"evsys/ocpp"
	"evsys/utility"

	"github.com/gorilla/websocket"
	"github.com/julienschmidt/httprouter"
)

/*
Tests for P-244: a remote start whose idTag breaks the schema (empty, or longer than CiString20 in
1.6 / IdTokenType's 36 in 2.0.1) is refused by the API and never reaches the charge point.

They run the whole API path - handleApiRequest, the handler, the pool and a real websocket - because
"nothing was sent" is a claim about the socket, not about a handler's return value. A refused request
is followed by a valid one: the first frame the charge point receives must be the valid one, which
proves the refused one never went out without having to wait for a silence.
*/

// remoteStartRig is a central system with one charge point connected over a websocket. The charge
// point answers every CALL with Accepted and hands the frame it received to frames.
type remoteStartRig struct {
	cs     *CentralSystem
	logger *eventLogger
	frames chan []interface{}
}

func newRemoteStartRig(t *testing.T, subprotocol string) *remoteStartRig {
	t.Helper()

	logger := &eventLogger{}
	s := NewServer(&config.Config{}, logger)
	s.SetWatchdog(&statusRecorder{})
	s.SetMessageHandler(func(_ ocpp.WebSocket, data []byte) error {
		message, err := utility.ParseJson(data)
		if err != nil || len(message) != 3 {
			return err
		}
		uniqueId, _ := message[1].(string)
		payload, _ := json.Marshal(message[2])
		s.ResolveResponse(uniqueId, string(payload))
		return nil
	})

	router := httprouter.New()
	s.Register(router)
	ts := httptest.NewServer(router)
	t.Cleanup(func() {
		ts.Close()
		s.pool.Stop()
	})

	handler := NewSystemHandler(time.UTC)
	handler.SetLogger(logger)
	handler.chargePoints["CP1"] = &ChargePointState{}

	rig := &remoteStartRig{
		cs: &CentralSystem{
			server:       s,
			logger:       logger,
			coreHandler:  handler,
			v201Handlers: NewV201Handlers(handler, logger),
		},
		logger: logger,
		frames: make(chan []interface{}, 8),
	}

	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/CP1"
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Sec-WebSocket-Protocol": []string{subprotocol}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frame, err := utility.ParseJson(data)
			if err != nil || len(frame) != 4 {
				continue
			}
			rig.frames <- frame
			answer, _ := json.Marshal([]interface{}{3, frame[1], map[string]string{"status": "Accepted"}})
			if err := conn.WriteMessage(websocket.TextMessage, answer); err != nil {
				return
			}
		}
	}()

	// The pool logs the registration after adding the client, under the logger's mutex; seeing it
	// here orders the pool's write before the API's read of the client map.
	if !waitUntil(t, func() bool { return logger.has("registered new connection") }) {
		t.Fatal("charge point never registered")
	}
	return rig
}

func (r *remoteStartRig) call(feature, protocol, idTag string) (string, error) {
	recorder := httptest.NewRecorder()
	err := r.cs.handleApiRequest(recorder, CentralSystemCommand{
		ChargePointId:   "CP1",
		ConnectorId:     1,
		FeatureName:     feature,
		Payload:         idTag,
		ProtocolVersion: protocol,
	})
	return recorder.Body.String(), err
}

// nextFrame returns the next CALL the charge point received.
func (r *remoteStartRig) nextFrame(t *testing.T) []interface{} {
	t.Helper()
	select {
	case frame := <-r.frames:
		return frame
	case <-time.After(5 * time.Second):
		t.Fatal("charge point received nothing")
		return nil
	}
}

func TestRemoteStartRefusesInvalidIdTag(t *testing.T) {
	cases := []struct {
		name        string
		subprotocol string
		protocol    string
		feature     string
		valid       string // a tag that must go through, sent after every refusal
		invalid     []string
		idField     func(payload map[string]interface{}) string
	}{
		{
			name:        "ocpp1.6",
			subprotocol: "ocpp1.6",
			protocol:    "1.6",
			feature:     "RemoteStartTransaction",
			valid:       strings.Repeat("a", 20),
			invalid:     []string{"", strings.Repeat("a", 21)},
			idField: func(p map[string]interface{}) string {
				s, _ := p["idTag"].(string)
				return s
			},
		},
		{
			name:        "ocpp2.0.1",
			subprotocol: "ocpp2.0.1",
			protocol:    "2.0.1",
			feature:     "RequestStartTransaction",
			valid:       strings.Repeat("a", 36),
			invalid: []string{
				"",
				strings.Repeat("a", 37),
				`{"idToken":"","type":"ISO14443"}`,
				`{"idToken":"` + strings.Repeat("a", 37) + `","type":"ISO14443"}`,
			},
			idField: func(p map[string]interface{}) string {
				token, _ := p["idToken"].(map[string]interface{})
				s, _ := token["idToken"].(string)
				return s
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRemoteStartRig(t, tc.subprotocol)

			for _, idTag := range tc.invalid {
				logged := rig.logger.count(tc.feature)
				body, err := rig.call(tc.feature, tc.protocol, idTag)
				if err == nil {
					t.Fatalf("idTag %q (%d chars): accepted, want an error", idTag, len(idTag))
				}
				if !strings.Contains(err.Error(), "invalid request") {
					t.Errorf("idTag %q: error %q, want it to name the invalid request", idTag, err)
				}
				if body != "" {
					t.Errorf("idTag %q: handler wrote %q, want the error left to the API layer", idTag, body)
				}
				if n := rig.logger.count(tc.feature) - logged; n != 0 {
					t.Errorf("idTag %q: %d %s feature events logged, want none", idTag, n, tc.feature)
				}

				// The valid start right after must be the first thing the charge point sees.
				if _, err := rig.call(tc.feature, tc.protocol, tc.valid); err != nil {
					t.Fatalf("valid idTag %q: %v", tc.valid, err)
				}
				frame := rig.nextFrame(t)
				if frame[2] != tc.feature {
					t.Fatalf("charge point received %v, want %s", frame[2], tc.feature)
				}
				payload, _ := frame[3].(map[string]interface{})
				if got := tc.idField(payload); got != tc.valid {
					t.Fatalf("after refusing %q the charge point received idTag %q, want only the valid %q", idTag, got, tc.valid)
				}
			}

			// A normal tag: sent, answered, and logged.
			body, err := rig.call(tc.feature, tc.protocol, "04A2B3C4D5")
			if err != nil {
				t.Fatalf("normal tag: %v", err)
			}
			if !strings.Contains(body, "Accepted") {
				t.Errorf("normal tag: API body %q, want the charge point's answer", body)
			}
			payload, _ := rig.nextFrame(t)[3].(map[string]interface{})
			if got := tc.idField(payload); got != "04A2B3C4D5" {
				t.Errorf("normal tag: charge point received %q", got)
			}
			if n := rig.logger.count(tc.feature); n != len(tc.invalid)+1 {
				t.Errorf("%d %s feature events, want %d (one per request actually sent)", n, tc.feature, len(tc.invalid)+1)
			}
			select {
			case frame := <-rig.frames:
				t.Errorf("unexpected extra frame %v", frame)
			default:
			}
		})
	}
}
