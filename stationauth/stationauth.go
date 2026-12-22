// Package stationauth checks the credentials a charge point presents when it connects (OCPP
// Security Profiles 1 and 2: HTTP Basic auth, user name = charge point id). It only reports the
// outcome: no connection is refused on it (P-274, stage 1).
package stationauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"evsys/entity"
	"evsys/internal"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	// Feature is the sys log category of everything this package reports.
	Feature = "StationAuth"

	ModeOff = "off"
	ModeLog = "log"

	// MinPasswordLength is what makes an unsalted fast hash acceptable: the passwords are random
	// and long, and a slow hash on an open port would let empty connections load the processor.
	MinPasswordLength = 16

	refreshInterval = time.Minute
	maxLoggedId     = 64
)

// Result is the outcome of a credentials check.
type Result string

const (
	ResultNone          Result = "none"           // no usable Basic auth header
	ResultNoStored      Result = "no_stored"      // a password came, none is set for this charge point
	ResultOk            Result = "ok"             //
	ResultWrongUser     Result = "wrong_user"     // the user name is not the id in the URL
	ResultWrongPassword Result = "wrong_password" //
)

// Repository is the part of the database the checker reads.
type Repository interface {
	GetChargePointCredentials() ([]entity.ChargePointCredentials, error)
}

// Checker compares presented credentials with hashes held in memory. A nil Checker is valid and
// reports nothing, which is how mode "off" works.
type Checker struct {
	repo   Repository
	logger internal.LogHandler
	hashes atomic.Pointer[map[string]string]
	// failing is touched by the refreshing goroutine only
	failing bool
}

// ValidateMode rejects a mode this version does not implement, so a typo or a premature "enforce"
// stops the start instead of silently checking nothing.
func ValidateMode(mode string) error {
	switch mode {
	case ModeOff, ModeLog:
		return nil
	}
	return fmt.Errorf("station_auth.mode %q: expected %q or %q", mode, ModeOff, ModeLog)
}

// New returns the checker for the mode, nil when it is off. repo may be nil when the system runs
// without a database: every password is then reported as no_stored.
func New(mode string, repo Repository, logger internal.LogHandler) (*Checker, error) {
	if err := ValidateMode(mode); err != nil {
		return nil, err
	}
	if mode == ModeOff {
		return nil, nil
	}
	c := &Checker{repo: repo, logger: logger}
	c.hashes.Store(&map[string]string{})
	return c, nil
}

// Start loads the hashes and keeps them fresh for the life of the process. A failed load is not an
// error for the caller: charge points connect as usual.
func (c *Checker) Start() {
	if c == nil || c.repo == nil {
		return
	}
	c.refresh()
	go func() {
		for range time.Tick(refreshInterval) {
			c.refresh()
		}
	}()
}

// refresh replaces the hashes, or keeps the last loaded ones when the database does not answer.
// Only the change of state is logged, not every failed minute.
func (c *Checker) refresh() {
	list, err := c.repo.GetChargePointCredentials()
	if err != nil {
		if !c.failing {
			c.logger.Error("station auth: loading credentials, last loaded ones stay in use", err)
		}
		c.failing = true
		return
	}
	if c.failing {
		c.logger.FeatureEvent(Feature, "", "credentials are loaded again")
	}
	c.failing = false
	hashes := make(map[string]string, len(list))
	for _, item := range list {
		hashes[item.ChargePointId] = item.PasswordHash
	}
	c.hashes.Store(&hashes)
}

// Check inspects the upgrade request of the charge point id and returns the log text. The text
// never carries the password, the header, the user name or the hash.
func (c *Checker) Check(id string, r *http.Request) string {
	if c == nil {
		return ""
	}
	via, addr := origin(r)
	return fmt.Sprintf("result=%s via=%s addr=%s", c.verify(id, r), via, addr)
}

// Report writes the text Check returned.
func (c *Checker) Report(id, text string) {
	if c == nil {
		return
	}
	c.logger.FeatureEvent(Feature, safeId(id), text)
}

func (c *Checker) verify(id string, r *http.Request) Result {
	user, password, ok := r.BasicAuth()
	if !ok {
		return ResultNone
	}
	stored, found := (*c.hashes.Load())[id]
	if !found {
		return ResultNoStored
	}
	if user != id {
		return ResultWrongUser
	}
	if subtle.ConstantTimeCompare([]byte(HashPassword(password)), []byte(stored)) != 1 {
		return ResultWrongPassword
	}
	return ResultOk
}

// origin tells a connection proxied by the local nginx from one made straight to the open port.
// X-Forwarded-For is believed only from loopback, since anybody can send it to the open port, and
// only its last entry: that one nginx appended itself.
func origin(r *http.Request) (via, addr string) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "direct", "unknown"
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "direct", host
	}
	forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	client := net.ParseIP(strings.TrimSpace(forwarded[len(forwarded)-1]))
	if client == nil {
		return "nginx", "unknown"
	}
	return "nginx", client.String()
}

// safeId makes an id taken from the URL fit for a log line.
func safeId(id string) string {
	clean := []rune(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, id))
	if len(clean) > maxLoggedId {
		clean = append(clean[:maxLoggedId], '…')
	}
	return string(clean)
}

// HashPassword is the stored form of a password: hex of its SHA-256.
func HashPassword(password string) string {
	sum := sha256.Sum256([]byte(password))
	return hex.EncodeToString(sum[:])
}

// ValidatePassword accepts letters and digits with at least one letter outside a-f. OCPP describes
// AuthorizationKey as a hex string, and a charge point may send the decoded bytes of one; a
// password that is not hex can only be sent as it is.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordLength {
		return fmt.Errorf("password is shorter than %d characters", MinPasswordLength)
	}
	hexOnly := true
	for _, r := range password {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		case r >= 'g' && r <= 'z', r >= 'G' && r <= 'Z':
			hexOnly = false
		default:
			return errors.New("password must consist of latin letters and digits")
		}
	}
	if hexOnly {
		return errors.New("password must contain a letter outside a-f")
	}
	return nil
}
