package pulseoutbox

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-x/redact"
)

var (
	redactor = redact.New()
	userInfo = regexp.MustCompile(`[^\s"'(=,/]+@`)
	nkeySeed = regexp.MustCompile(`\bS[ACNOUX][A-Z2-7]{50,}`)
	userJWT  = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
)

// scrub removes secrets from error text. A URL's user info is everything from "://" to the last "@" of the line, so
// that a password with spaces, slashes or commas goes too; it may take more than that, never less.
func scrub(msg string) string {
	lines := strings.Split(redactor.Text(msg), "\n")
	for i, line := range lines {
		parts := strings.Split(line, "://")
		for j := 1; j < len(parts); j++ {
			parts[j] = parts[j][strings.LastIndex(parts[j], "@")+1:]
		}
		lines[i] = strings.Join(parts, "://")
	}
	out := userInfo.ReplaceAllString(strings.Join(lines, "\n"), "")
	out = nkeySeed.ReplaceAllString(out, redact.Redacted)
	return userJWT.ReplaceAllString(out, redact.Redacted)
}

// clean reports whether neither err nor anything it wraps has a secret in its text.
func clean(err error) bool {
	if err == nil {
		return true
	}
	if scrub(err.Error()) != err.Error() {
		return false
	}
	switch e := err.(type) { //nolint:errorlint // walks the tree node by node
	case interface{ Unwrap() error }:
		return clean(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, w := range e.Unwrap() {
			if !clean(w) {
				return false
			}
		}
	}
	return true
}

// hiddenError stands for an error whose text holds, or may hold, a secret. It answers errors.Is like the original but
// gives no way to reach it: no Unwrap and no As. It keeps a function, not the error, so that %#v prints no secret.
type hiddenError struct {
	msg string
	is  func(error) bool
}

func (e *hiddenError) Error() string { return e.msg }

func (e *hiddenError) Is(target error) bool { return e.is(target) }

func hide(msg string, err error) error {
	return &hiddenError{msg: msg, is: func(target error) bool { return errors.Is(err, target) }}
}

// redactError returns err as it is when it holds no secret, and otherwise a redacted stand-in.
func redactError(err error) error {
	if clean(err) {
		return err
	}
	return hide(scrub(err.Error()), err)
}

// safeCauses are errors whose own text says enough and quotes nothing.
var safeCauses = []error{
	nats.ErrNoServers, nats.ErrAuthorization, nats.ErrAuthExpired, nats.ErrAuthRevoked, nats.ErrTimeout,
	context.DeadlineExceeded,
}

// connectError removes the server URL's secrets from an error of pulse.Connect. A URL that does not parse, or one
// with user info, can be quoted in part, in shapes no pattern recognizes, so then no text of the original is kept.
func connectError(serverURL string, err error) error {
	const prefix = "pulseoutbox: connect: "
	if _, ok := errors.AsType[*url.Error](err); ok {
		return hide(prefix+"invalid server URL", err)
	}
	if strings.Contains(serverURL, "@") {
		for _, cause := range safeCauses {
			if errors.Is(err, cause) {
				return hide(prefix+cause.Error(), err)
			}
		}
		return hide(prefix+"failed (details withheld: the server URL has user info)", err)
	}
	return redactError(fmt.Errorf(prefix+"%w", err))
}
