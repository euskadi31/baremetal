// Package resources models host capacity, per-runner resource requirements
// and the reservation ledger used to guarantee that hard reservations are
// never oversubscribed.
package resources

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Bytes is a size in bytes.
type Bytes int64

// Binary and decimal size multipliers.
const (
	KiB Bytes = 1 << 10
	MiB       = KiB << 10
	GiB       = MiB << 10
	TiB       = GiB << 10
)

// ErrInvalidUnit is returned when a size or CPU quantity cannot be parsed.
var ErrInvalidUnit = errors.New("invalid resource quantity")

var byteSuffixes = []struct {
	suffix string
	mult   float64
}{
	// Longest suffixes first so "GiB" is not matched by "B".
	{"tib", float64(TiB)}, {"gib", float64(GiB)}, {"mib", float64(MiB)}, {"kib", float64(KiB)},
	{"tb", 1e12}, {"gb", 1e9}, {"mb", 1e6}, {"kb", 1e3},
	{"ti", float64(TiB)}, {"gi", float64(GiB)}, {"mi", float64(MiB)}, {"ki", float64(KiB)},
	{"t", float64(TiB)}, {"g", float64(GiB)}, {"m", float64(MiB)}, {"k", float64(KiB)},
	{"b", 1},
}

// ParseBytes parses a human size such as "512MiB", "8GiB", "16G" or "1024".
// Single-letter and "Xi" suffixes are binary (1G == 1GiB); "XB" suffixes
// such as "GB" are decimal. A bare number is a number of bytes.
func ParseBytes(s string) (Bytes, error) {
	in := strings.ToLower(strings.TrimSpace(s))
	if in == "" {
		return 0, fmt.Errorf("%w: empty size", ErrInvalidUnit)
	}

	mult := 1.0
	num := in

	for _, sfx := range byteSuffixes {
		if strings.HasSuffix(in, sfx.suffix) {
			mult = sfx.mult
			num = strings.TrimSpace(strings.TrimSuffix(in, sfx.suffix))

			break
		}
	}

	v, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%w: %q", ErrInvalidUnit, s)
	}

	if v < 0 {
		return 0, fmt.Errorf("%w: %q is negative", ErrInvalidUnit, s)
	}

	total := v * mult
	if total >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%w: %q overflows", ErrInvalidUnit, s)
	}

	return Bytes(total), nil
}

// String renders the value using the largest exact-ish binary unit.
func (b Bytes) String() string {
	switch {
	case b >= TiB && b%TiB == 0:
		return fmt.Sprintf("%dTiB", b/TiB)
	case b >= GiB && b%GiB == 0:
		return fmt.Sprintf("%dGiB", b/GiB)
	case b >= MiB && b%MiB == 0:
		return fmt.Sprintf("%dMiB", b/MiB)
	case b >= KiB && b%KiB == 0:
		return fmt.Sprintf("%dKiB", b/KiB)
	default:
		return fmt.Sprintf("%dB", int64(b))
	}
}

// Human renders an approximate size for people ("30.2GiB"); String stays
// exact because it is also the configuration encoding.
func (b Bytes) Human() string {
	units := []struct {
		name string
		size Bytes
	}{{"TiB", TiB}, {"GiB", GiB}, {"MiB", MiB}, {"KiB", KiB}}

	for _, u := range units {
		if b >= u.size {
			if b%u.size == 0 {
				return strconv.FormatInt(int64(b/u.size), 10) + u.name
			}

			return strconv.FormatFloat(float64(b)/float64(u.size), 'f', 1, 64) + u.name
		}
	}

	return fmt.Sprintf("%dB", int64(b))
}

// MarshalText implements encoding.TextMarshaler.
func (b Bytes) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (b *Bytes) UnmarshalText(text []byte) error {
	v, err := ParseBytes(string(text))
	if err != nil {
		return err
	}

	*b = v

	return nil
}

// MilliCPU is a CPU quantity in thousandths of a logical core.
type MilliCPU int64

// Cores returns a whole-core quantity.
func Cores(n int) MilliCPU { return MilliCPU(n) * 1000 }

// ParseCPU parses "2", "0.5" or "500m" into millicores.
func ParseCPU(s string) (MilliCPU, error) {
	in := strings.ToLower(strings.TrimSpace(s))
	if in == "" {
		return 0, fmt.Errorf("%w: empty cpu", ErrInvalidUnit)
	}

	if num, ok := strings.CutSuffix(in, "m"); ok {
		v, err := strconv.ParseInt(num, 10, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("%w: %q", ErrInvalidUnit, s)
		}

		return MilliCPU(v), nil
	}

	v, err := strconv.ParseFloat(in, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) || v > 1e6 {
		return 0, fmt.Errorf("%w: %q", ErrInvalidUnit, s)
	}

	return MilliCPU(math.Round(v * 1000)), nil
}

// String renders whole cores as "N" and fractions as "Nm".
func (c MilliCPU) String() string {
	if c%1000 == 0 {
		return strconv.FormatInt(int64(c/1000), 10)
	}

	return strconv.FormatInt(int64(c), 10) + "m"
}

// MarshalText implements encoding.TextMarshaler.
func (c MilliCPU) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (c *MilliCPU) UnmarshalText(text []byte) error {
	v, err := ParseCPU(string(text))
	if err != nil {
		return err
	}

	*c = v

	return nil
}

// Spec is a bundle of the three hard-reserved resources.
type Spec struct {
	CPU    MilliCPU `yaml:"cpu" json:"cpu"`
	Memory Bytes    `yaml:"memory" json:"memory"`
	Disk   Bytes    `yaml:"disk" json:"disk"`
}

// Add returns s+o.
func (s Spec) Add(o Spec) Spec {
	return Spec{CPU: s.CPU + o.CPU, Memory: s.Memory + o.Memory, Disk: s.Disk + o.Disk}
}

// Sub returns s-o. Components may go negative; use Fits to compare.
func (s Spec) Sub(o Spec) Spec {
	return Spec{CPU: s.CPU - o.CPU, Memory: s.Memory - o.Memory, Disk: s.Disk - o.Disk}
}

// Fits reports whether o fits entirely within s.
func (s Spec) Fits(o Spec) bool {
	return o.CPU <= s.CPU && o.Memory <= s.Memory && o.Disk <= s.Disk
}

// Human renders the spec for people: "cpu=3 memory=7GiB disk=12.6GiB".
func (s Spec) Human() string {
	return "cpu=" + s.CPU.String() + " memory=" + s.Memory.Human() + " disk=" + s.Disk.Human()
}

// IsZero reports whether every component is zero.
func (s Spec) IsZero() bool { return s == Spec{} }

// Scale multiplies the CPU component, used for explicit CPU overcommit.
func (s Spec) ScaleCPU(factor float64) Spec {
	s.CPU = MilliCPU(math.Floor(float64(s.CPU) * factor))

	return s
}
