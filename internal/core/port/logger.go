// Package port holds the interfaces the core uses to reach the outside: the
// logger here, and each module's repositories and peers in its own package.
package port

// Logger is the structured logger. The platform HTTP library's logger
// satisfies it; nothing else writes logs (§13.2).
type Logger interface {
	Debug(msg string, fields map[string]any)
	Info(msg string, fields map[string]any)
	Warn(msg string, fields map[string]any)
	Error(msg string, fields map[string]any)
}
