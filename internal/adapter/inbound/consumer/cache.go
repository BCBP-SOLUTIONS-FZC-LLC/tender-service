package consumer

import "context"

// Invalidate is the handler of an event that changes no row and deletes cache keys after the commit
// (§6.2.1.31, §6.2.2.15).
func Invalidate(keys func(Event) []string) Handler {
	return Handler{Apply: func(_ context.Context, ev Event, _ any) ([]string, error) { return keys(ev), nil }}
}

// Acknowledge is the handler of an event the service records in the inbox and otherwise ignores (§6.3.1).
func Acknowledge() Handler {
	return Handler{Apply: func(context.Context, Event, any) ([]string, error) { return nil, nil }}
}
