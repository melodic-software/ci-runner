package scaleset

import (
	"context"
	"errors"
	"fmt"
)

type Definition struct {
	TargetID       string
	URL            string
	Scope          string
	ClientID       string
	InstallationID int64
	SecretID       string
	RunnerGroup    string
	ScaleSetName   string
	Labels         []string
}

type Identity struct {
	ScaleSetID int64
	ListenerID string
}

type Statistics struct {
	TotalAssignedJobs int
}

var ErrStatisticsStale = errors.New("no fresh statistics after an unacknowledged message")

type SecretMaterial struct{ value []byte }

func NewSecretMaterial(value []byte) SecretMaterial {
	return SecretMaterial{value: append([]byte(nil), value...)}
}
func (SecretMaterial) String() string   { return "[REDACTED SECRET]" }
func (SecretMaterial) GoString() string { return "[REDACTED SECRET]" }
func (s SecretMaterial) Reveal() []byte { return append([]byte(nil), s.value...) }
func (s SecretMaterial) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte(s.String()))
}

type SecretStore interface {
	PrivateKey(context.Context, string) (SecretMaterial, error)
}

type JobLookup interface {
	ActiveJob(poolID, runnerName string) (string, bool)
}

type JITConfig struct {
	encoded  []byte
	runnerID int64
}

func NewJITConfig(encoded []byte) JITConfig {
	return JITConfig{encoded: append([]byte(nil), encoded...)}
}

func NewRunnerJITConfig(encoded []byte, runnerID int64) JITConfig {
	return JITConfig{encoded: append([]byte(nil), encoded...), runnerID: runnerID}
}

func (JITConfig) String() string    { return "[REDACTED JIT CONFIG]" }
func (JITConfig) GoString() string  { return "[REDACTED JIT CONFIG]" }
func (j JITConfig) Reveal() []byte  { return append([]byte(nil), j.encoded...) }
func (j JITConfig) RunnerID() int64 { return j.runnerID }

type Client interface {
	Ensure(context.Context, Definition, *Identity) (Identity, error)
	Statistics(context.Context, Identity, int) (Statistics, error)
	CreateJITConfig(context.Context, Identity, string) (JITConfig, error)
	RunnerRegistered(context.Context, string, int64, string) (bool, error)
	RemoveRunner(context.Context, string, int64) error
}

type ErrorKind string

const (
	ErrorUnauthorized ErrorKind = "unauthorized"
	ErrorForbidden    ErrorKind = "forbidden"
	ErrorNotFound     ErrorKind = "not-found"
	ErrorConflict     ErrorKind = "conflict"
	ErrorRateLimited  ErrorKind = "rate-limited"
	ErrorServer       ErrorKind = "server"
	ErrorTransport    ErrorKind = "transport"
	ErrorInvalid      ErrorKind = "invalid-response"
)

type Error struct {
	Kind              ErrorKind
	Operation         string
	StatusCode        int
	RetryAfterSeconds int
	Err               error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Err != nil {
		return fmt.Sprintf("scale set %s: %s: %v", e.Operation, e.Kind, e.Err)
	}
	return fmt.Sprintf("scale set %s: %s", e.Operation, e.Kind)
}

func (e *Error) Unwrap() error { return e.Err }

func IsKind(err error, kind ErrorKind) bool {
	var target *Error
	return errors.As(err, &target) && target.Kind == kind
}

func Retryable(err error) bool {
	var target *Error
	if !errors.As(err, &target) {
		return false
	}
	switch target.Kind {
	case ErrorConflict, ErrorRateLimited, ErrorServer, ErrorTransport:
		return true
	default:
		return false
	}
}
