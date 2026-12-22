package stationauth

import (
	"bufio"
	"errors"
	"evsys/entity"
	"fmt"
	"io"
	"strings"
	"time"
)

// maxPasswordInput bounds what is read from stdin.
const maxPasswordInput = 1024

// Store is the part of the database the password command uses.
type Store interface {
	GetChargePoint(id string) (*entity.ChargePoint, error)
	SaveChargePointCredentials(credentials *entity.ChargePointCredentials) error
}

// SetPassword reads a password from the first line of in and stores its hash for the charge point.
func SetPassword(store Store, chargePointId string, in io.Reader) error {
	line, err := bufio.NewReader(io.LimitReader(in, maxPasswordInput+1)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("reading password: %w", err)
	}
	if len(line) > maxPasswordInput {
		return fmt.Errorf("password is longer than %d characters", maxPasswordInput)
	}
	password := strings.TrimRight(line, "\r\n")
	if err = ValidatePassword(password); err != nil {
		return err
	}
	if _, err = store.GetChargePoint(chargePointId); err != nil {
		return fmt.Errorf("charge point %q: %w", chargePointId, err)
	}
	return store.SaveChargePointCredentials(&entity.ChargePointCredentials{
		ChargePointId: chargePointId,
		PasswordHash:  HashPassword(password),
		UpdatedAt:     time.Now().UTC(),
	})
}
