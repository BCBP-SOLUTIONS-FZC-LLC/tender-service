// Package errcode holds the error codes of LLD Appendix A and the domain error
// that carries one. The HTTP adapter renders an Error as the platform's RFC 9457
// problem (LLD §9.1); the domain never builds a response itself.
package errcode

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Code is one errorCode of Appendix A with its HTTP status and retry class.
type Code struct {
	name      string
	status    int
	retryable bool
}

// Name is the UPPER_SNAKE errorCode a caller branches on.
func (c Code) Name() string { return c.name }

// Status is the HTTP status Appendix A fixes for the code.
func (c Code) Status() int { return c.status }

// Retryable reports whether Appendix A marks the code retryable in any form.
func (c Code) Retryable() bool { return c.retryable }

var registry = map[string]Code{}

func register(name string, status int, retryable bool) Code {
	if _, dup := registry[name]; dup {
		panic("errcode: duplicate code " + name)
	}
	c := Code{name: name, status: status, retryable: retryable}
	registry[name] = c
	return c
}

// All returns every code, sorted by name.
func All() []Code {
	out := make([]Code, 0, len(registry))
	for _, c := range registry {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// Lookup returns the code with the given name.
func Lookup(name string) (Code, bool) {
	c, ok := registry[name]
	return c, ok
}

// FieldError is one refused field: its JSON path and a fixed reason token
// such as too_long or not_a_uuid. It never carries the refused value (§9.1 rule 7).
type FieldError struct {
	Field   string
	Message string
}

// Error is a domain error with one code. Detail is the fixed sentence the
// service writes for the code and reason; it never holds protected text,
// names, file names or a peer's message (§9.1 rule 5).
type Error struct {
	Code       Code
	Detail     string
	Extensions map[string]any
	Fields     []FieldError
	RetryAfter time.Duration
	Cause      error
}

// New returns an Error of code with the given detail sentence.
func New(code Code, detail string) *Error {
	return &Error{Code: code, Detail: detail}
}

// Wrap returns an Error of code that keeps cause for logs and errors.Is.
// The cause never reaches the caller.
func Wrap(code Code, detail string, cause error) *Error {
	return &Error{Code: code, Detail: detail, Cause: cause}
}

// With adds an extension member (§9.1 rule 8). Values are strings, numbers or
// arrays of strings only (§17.1.1 rule 7).
func (e *Error) With(name string, value any) *Error {
	if e.Extensions == nil {
		e.Extensions = map[string]any{}
	}
	e.Extensions[name] = value
	return e
}

// WithRetryAfter sets the interval sent as Retry-After on a 429 or 503.
func (e *Error) WithRetryAfter(d time.Duration) *Error {
	e.RetryAfter = d
	return e
}

// WithFields sets the validationErrors entries.
func (e *Error) WithFields(fields ...FieldError) *Error {
	e.Fields = append(e.Fields, fields...)
	return e
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code.name, e.Detail, e.Cause)
	}
	return e.Code.name + ": " + e.Detail
}

func (e *Error) Unwrap() error { return e.Cause }

// Is reports whether target is an *Error of the same code.
func (e *Error) Is(target error) bool {
	var t *Error
	if errors.As(target, &t) {
		return t.Code.name == e.Code.name
	}
	return false
}

// As returns the *Error in err's chain, if any.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
