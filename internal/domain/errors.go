// Package domain holds the entities and rules of meters-lite, free of HTTP
// and SQL. Storage and handlers translate their own errors to the ones here.
package domain

import (
	"errors"
	"fmt"
)

// Sentinel errors; check them with errors.Is.
var (
	// ErrNotFound: the entity does not exist (or is not visible to the caller).
	ErrNotFound = errors.New("not found")
	// ErrConflict: a unique value (login, code) is already taken.
	ErrConflict = errors.New("already exists")
	// ErrInvalid: the input breaks a rule; the error text says which.
	ErrInvalid = errors.New("invalid input")
	// ErrGatewayBlocked: the gateway key is valid, but the admin blocked it.
	ErrGatewayBlocked = errors.New("gateway is blocked")
	// ErrWrongStatus: the action is not allowed in the entity's current
	// status (approving a blocked device); the error text says why (409).
	ErrWrongStatus = errors.New("wrong status")
	// ErrBadReference: the input names an entity that does not exist or does
	// not fit (an unknown subtype, an owner who is not a customer); the error
	// text says which (422). Unlike ErrNotFound, the entity addressed by the
	// request itself exists.
	ErrBadReference = errors.New("bad reference")
)

// ReasonError is an ErrWrongStatus or ErrBadReference with a message safe to
// show to the client, however deeply it is wrapped: handlers take it with
// errors.As, as they do InvalidError.
type ReasonError struct {
	kind error
	msg  string
}

func (e *ReasonError) Error() string { return e.msg }
func (e *ReasonError) Unwrap() error { return e.kind }

// BadReferencef builds an ErrBadReference with a message for the client.
func BadReferencef(format string, args ...any) error {
	return &ReasonError{kind: ErrBadReference, msg: fmt.Sprintf(format, args...)}
}

// WrongStatusf builds an ErrWrongStatus with a message for the client.
func WrongStatusf(format string, args ...any) error {
	return &ReasonError{kind: ErrWrongStatus, msg: fmt.Sprintf(format, args...)}
}

// InvalidError explains why the input was rejected. Its message is safe to
// show to the client; errors.Is(err, ErrInvalid) is true.
type InvalidError struct {
	msg string
}

func (e *InvalidError) Error() string { return e.msg }
func (e *InvalidError) Unwrap() error { return ErrInvalid }

// Invalidf builds an InvalidError.
func Invalidf(format string, args ...any) error {
	return &InvalidError{msg: fmt.Sprintf(format, args...)}
}
