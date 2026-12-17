package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Source func(name string) (string, bool)

func MapSource(m map[string]string) Source {
	return func(name string) (string, bool) {
		v, ok := m[name]
		return v, ok
	}
}

func OSSource() Source { return os.LookupEnv }

type reader struct {
	src      Source
	missing  []string
	invalid  []string
	warnings []string
}

func (r *reader) raw(name string) (string, bool) {
	v, ok := r.src(name)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != ""
}

func (r *reader) str(name, def string) string {
	if v, ok := r.raw(name); ok {
		return v
	}
	return def
}

func (r *reader) required(name string, need bool) string {
	v, ok := r.raw(name)
	if !ok && need {
		r.missing = append(r.missing, name)
	}
	return v
}

func (r *reader) duration(name string, def time.Duration) time.Duration {
	v, ok := r.raw(name)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		r.invalid = append(r.invalid, name+" (a non-negative duration such as 30s)")
		return def
	}
	return d
}

// limit reads a duration that bounds or paces work. Zero is refused, because it would lift the bound or spin the work.
func (r *reader) limit(name string, def time.Duration) time.Duration {
	d := r.duration(name, def)
	if d == 0 {
		r.invalid = append(r.invalid, name+" (a duration above zero)")
		return def
	}
	return d
}

func (r *reader) integer(name string, def int64) int64 {
	v, ok := r.raw(name)
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		r.invalid = append(r.invalid, name+" (a non-negative integer)")
		return def
	}
	return n
}

// count reads a number of things the service cannot work with none of.
func (r *reader) count(name string, def int64) int64 {
	n := r.integer(name, def)
	if n == 0 {
		r.invalid = append(r.invalid, name+" (at least 1)")
		return def
	}
	return n
}

// conns reads a pool size, which the pool holds in 32 bits.
func (r *reader) conns(name string, def int64) int32 {
	n := r.integer(name, def)
	if n < 1 || n > math.MaxInt32 {
		r.invalid = append(r.invalid, fmt.Sprintf("%s (from 1 to %d)", name, math.MaxInt32))
		return int32(def)
	}
	return int32(n)
}

func (r *reader) float(name string, def float64) float64 {
	v, ok := r.raw(name)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		r.invalid = append(r.invalid, name+" (a non-negative number)")
		return def
	}
	return f
}

func (r *reader) boolean(name string, def bool) bool {
	v, ok := r.raw(name)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.invalid = append(r.invalid, name+" (true or false)")
		return def
	}
	return b
}

func (r *reader) port(name string, def int) int {
	n := r.integer(name, int64(def))
	if n < 1 || n > 65535 {
		r.invalid = append(r.invalid, name+" (a port from 1 to 65535)")
		return def
	}
	return int(n)
}

func (r *reader) err() error {
	var parts []string
	if len(r.missing) > 0 {
		sort.Strings(r.missing)
		parts = append(parts, "missing required variables: "+strings.Join(r.missing, ", "))
	}
	if len(r.invalid) > 0 {
		sort.Strings(r.invalid)
		parts = append(parts, "invalid variables: "+strings.Join(r.invalid, ", "))
	}
	if len(parts) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalid, strings.Join(parts, "; "))
}

var ErrInvalid = errors.New("configuration")
