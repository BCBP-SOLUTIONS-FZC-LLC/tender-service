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

type Code struct {
	name      string
	status    int
	retryable bool
}

func (c Code) Name() string { return c.name }

func (c Code) Status() int { return c.status }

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

func All() []Code {
	out := make([]Code, 0, len(registry))
	for _, c := range registry {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func Lookup(name string) (Code, bool) {
	c, ok := registry[name]
	return c, ok
}

type FieldError struct {
	Field   string
	Message string
}

type Error struct {
	Code       Code
	Detail     string
	Extensions map[string]any
	Fields     []FieldError
	RetryAfter time.Duration
	Cause      error
}

func New(code Code, detail string) *Error {
	return &Error{Code: code, Detail: detail}
}

func Wrap(code Code, detail string, cause error) *Error {
	return &Error{Code: code, Detail: detail, Cause: cause}
}

func (e *Error) With(name string, value any) *Error {
	if e.Extensions == nil {
		e.Extensions = map[string]any{}
	}
	e.Extensions[name] = value
	return e
}

func (e *Error) WithRetryAfter(d time.Duration) *Error {
	e.RetryAfter = d
	return e
}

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

func (e *Error) Is(target error) bool {
	var t *Error
	if errors.As(target, &t) {
		return t.Code.name == e.Code.name
	}
	return false
}

func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
