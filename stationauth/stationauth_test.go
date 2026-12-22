package stationauth

import (
	"errors"
	"evsys/entity"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

const testPassword = "Zq7Zq7Zq7Zq7Zq7Zq7Zq"

type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *recorder) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
}
func (l *recorder) FeatureEvent(feature, id, text string) { l.add(feature + "|" + id + "|" + text) }
func (l *recorder) RawDataEvent(_, _ string)              {}
func (l *recorder) Debug(text string)                     { l.add(text) }
func (l *recorder) Warn(text string)                      { l.add(text) }
func (l *recorder) Error(text string, err error)          { l.add(fmt.Sprintf("%s: %v", text, err)) }

type stubRepo struct {
	list []entity.ChargePointCredentials
	err  error
}

func (r *stubRepo) GetChargePointCredentials() ([]entity.ChargePointCredentials, error) {
	return r.list, r.err
}

func credentials(id, password string) entity.ChargePointCredentials {
	return entity.ChargePointCredentials{ChargePointId: id, PasswordHash: HashPassword(password)}
}

func newChecker(t *testing.T, repo *stubRepo) (*Checker, *recorder) {
	t.Helper()
	logger := &recorder{}
	c, err := New(ModeLog, repo, logger)
	if err != nil {
		t.Fatal(err)
	}
	c.refresh()
	return c, logger
}

func request(remote string) *http.Request {
	return &http.Request{Header: http.Header{}, RemoteAddr: remote}
}

func TestVerify(t *testing.T) {
	c, _ := newChecker(t, &stubRepo{list: []entity.ChargePointCredentials{
		credentials("CP1", testPassword), credentials("CP3", "with:colon:inside")}})

	basic := func(user, password string) func(*http.Request) {
		return func(r *http.Request) { r.SetBasicAuth(user, password) }
	}
	header := func(value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", value) }
	}
	for name, tc := range map[string]struct {
		id   string
		auth func(*http.Request)
		want Result
	}{
		"no header":        {"CP1", func(*http.Request) {}, ResultNone},
		"broken base64":    {"CP1", header("Basic %%%"), ResultNone},
		"other scheme":     {"CP1", header("Bearer abc"), ResultNone},
		"no stored":        {"CP2", basic("CP2", testPassword), ResultNoStored},
		"ok":               {"CP1", basic("CP1", testPassword), ResultOk},
		"colon":            {"CP3", basic("CP3", "with:colon:inside"), ResultOk},
		"wrong user":       {"CP1", basic("CP3", testPassword), ResultWrongUser},
		"wrong password":   {"CP1", basic("CP1", testPassword+"x"), ResultWrongPassword},
		"empty password":   {"CP1", basic("CP1", ""), ResultWrongPassword},
		"hash as password": {"CP1", basic("CP1", HashPassword(testPassword)), ResultWrongPassword},
	} {
		r := request("192.0.2.1:1000")
		tc.auth(r)
		if got := c.verify(tc.id, r); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

func TestOrigin(t *testing.T) {
	for name, tc := range map[string]struct {
		remote    string
		forwarded []string
		via, addr string
	}{
		"direct":                 {"192.0.2.1:1000", nil, "direct", "192.0.2.1"},
		"direct forged header":   {"192.0.2.1:1000", []string{"203.0.113.9"}, "direct", "192.0.2.1"},
		"nginx":                  {"127.0.0.1:1000", []string{"203.0.113.9"}, "nginx", "203.0.113.9"},
		"nginx ipv6":             {"[::1]:1000", []string{"2001:db8::1"}, "nginx", "2001:db8::1"},
		"nginx appended":         {"127.0.0.1:1000", []string{"10.0.0.1, 203.0.113.9"}, "nginx", "203.0.113.9"},
		"nginx repeated header":  {"127.0.0.1:1000", []string{"10.0.0.1", "203.0.113.9"}, "nginx", "203.0.113.9"},
		"nginx no header":        {"127.0.0.1:1000", nil, "nginx", "unknown"},
		"nginx not an address":   {"127.0.0.1:1000", []string{"x\nresult=ok"}, "nginx", "unknown"},
		"unparsable remote addr": {"@", []string{"203.0.113.9"}, "direct", "unknown"},
	} {
		r := request(tc.remote)
		for _, f := range tc.forwarded {
			r.Header.Add("X-Forwarded-For", f)
		}
		if via, addr := origin(r); via != tc.via || addr != tc.addr {
			t.Errorf("%s: %s %s, want %s %s", name, via, addr, tc.via, tc.addr)
		}
	}
}

func TestRefresh(t *testing.T) {
	repo := &stubRepo{}
	c, logger := newChecker(t, repo)
	r := request("192.0.2.1:1000")
	r.SetBasicAuth("CP1", testPassword)
	expect := func(step string, want Result) {
		t.Helper()
		if got := c.verify("CP1", r); got != want {
			t.Errorf("%s: %s, want %s", step, got, want)
		}
	}
	expect("empty", ResultNoStored)

	repo.list = []entity.ChargePointCredentials{credentials("CP1", testPassword)}
	c.refresh()
	expect("password set", ResultOk)

	repo.list, repo.err = nil, errors.New("no reachable servers")
	c.refresh()
	c.refresh()
	expect("database down", ResultOk)
	if len(logger.lines) != 1 {
		t.Errorf("an outage must be logged once, got %q", logger.lines)
	}

	repo.err = nil
	c.refresh()
	expect("password removed", ResultNoStored)
	if len(logger.lines) != 2 {
		t.Errorf("recovery must be logged, got %q", logger.lines)
	}
}

func TestReportCleansId(t *testing.T) {
	c, logger := newChecker(t, &stubRepo{})
	c.Report("CP1\r\nfake\x1b[0m"+strings.Repeat("я", 200), "result=none")
	line := logger.lines[0]
	if strings.ContainsAny(line, "\r\n\x1b") {
		t.Errorf("control characters in the log: %q", line)
	}
	if n := len([]rune(line)); n > maxLoggedId+40 {
		t.Errorf("id is not cut: %d runes", n)
	}
}

func TestModes(t *testing.T) {
	c, err := New(ModeOff, nil, &recorder{})
	if err != nil || c != nil {
		t.Fatalf("off: %v %v", c, err)
	}
	c.Start() // a nil checker is usable
	c.Report("CP1", c.Check("CP1", request("192.0.2.1:1000")))

	for _, mode := range []string{"", "enforce", "false"} {
		if _, err = New(mode, nil, &recorder{}); err == nil {
			t.Errorf("mode %q accepted", mode)
		}
	}
}

type stubStore struct {
	saved *entity.ChargePointCredentials
}

func (s *stubStore) GetChargePoint(id string) (*entity.ChargePoint, error) {
	if id != "CP1" {
		return nil, errors.New("not found")
	}
	return &entity.ChargePoint{Id: id}, nil
}
func (s *stubStore) SaveChargePointCredentials(c *entity.ChargePointCredentials) error {
	s.saved = c
	return nil
}

func TestSetPassword(t *testing.T) {
	for name, tc := range map[string]struct {
		id, input string
		ok        bool
	}{
		"ok":            {"CP1", testPassword, true},
		"line end":      {"CP1", testPassword + "\r\n", true},
		"16 characters": {"CP1", "z234567890123456", true},
		"15 characters": {"CP1", "z23456789012345", false},
		"empty":         {"CP1", "", false},
		"hex":           {"CP1", "0123456789abcdefABCD", false},
		"punctuation":   {"CP1", testPassword + ":", false},
		"too long":      {"CP1", strings.Repeat("z", maxPasswordInput+1), false},
		"unknown":       {"CP9", testPassword, false},
		"no id":         {"", testPassword, false},
	} {
		store := &stubStore{}
		err := SetPassword(store, tc.id, strings.NewReader(tc.input))
		if (err == nil) != tc.ok || (store.saved != nil) != tc.ok {
			t.Errorf("%s: err %v, saved %v", name, err, store.saved != nil)
		}
		if err != nil && tc.input != "" && strings.Contains(err.Error(), tc.input) {
			t.Errorf("%s: the password is in the error", name)
		}
		if tc.ok && store.saved.PasswordHash != HashPassword(strings.TrimSpace(tc.input)) {
			t.Errorf("%s: wrong hash", name)
		}
	}
}
