package hubapi

import (
	"errors"
	"net/http"
)

// ErrorKind is what kind of failure a domain's error is; it picks the HTTP status the
// domain's handler answers with, so every domain maps the same kind the same way.
type ErrorKind int

const (
	// NotFound: what the request names does not exist (404).
	NotFound ErrorKind = iota + 1
	// Invalid: the request itself is wrong (400).
	Invalid
	// Conflict: the request clashes with the current state (409).
	Conflict
	// Unavailable: what the request needs is not available now (503).
	Unavailable
)

// Status is the HTTP status of an error of kind k.
func (k ErrorKind) Status() int {
	switch k {
	case NotFound:
		return http.StatusNotFound
	case Invalid:
		return http.StatusBadRequest
	case Conflict:
		return http.StatusConflict
	case Unavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// KindError is a domain's sentinel error of a kind (NewError); callers compare it with
// errors.Is like any sentinel, and WriteDomainError reads its kind.
type KindError struct {
	Kind ErrorKind
	msg  string
}

func (e *KindError) Error() string { return e.msg }

// NewError returns a sentinel error of kind k with message msg.
func NewError(k ErrorKind, msg string) error { return &KindError{Kind: k, msg: msg} }

// WriteDomainError writes {"error": err} with the status of the kind of the first
// KindError err wraps, or 500 when it wraps none.
func WriteDomainError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if ke, ok := errors.AsType[*KindError](err); ok {
		status = ke.Kind.Status()
	}
	WriteError(w, status, err.Error())
}
