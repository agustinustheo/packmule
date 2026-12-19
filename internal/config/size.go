package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Size is a byte count written like "8GiB", "512MiB" or "60G".
type Size int64

const (
	KiB Size = 1 << 10
	MiB Size = 1 << 20
	GiB Size = 1 << 30
)

// ParseSize reads sizes such as "8GiB", "8G", "512MiB" or a plain byte count.
func ParseSize(s string) (Size, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, fmt.Errorf("size is empty")
	}
	i := 0
	for i < len(raw) && (raw[i] == '.' || (raw[i] >= '0' && raw[i] <= '9')) {
		i++
	}
	value, err := strconv.ParseFloat(raw[:i], 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("size %q is not a number followed by a unit such as GiB", s)
	}
	var mult Size
	switch strings.ToLower(strings.TrimSpace(raw[i:])) {
	case "", "b":
		mult = 1
	case "k", "kb", "kib":
		mult = KiB
	case "m", "mb", "mib":
		mult = MiB
	case "g", "gb", "gib":
		mult = GiB
	case "t", "tb", "tib":
		mult = GiB * 1024
	default:
		return 0, fmt.Errorf("size %q has an unknown unit %q", s, strings.TrimSpace(raw[i:]))
	}
	return Size(value * float64(mult)), nil
}

// ParseBytesSI parses byte sizes honoring both IEC (KiB/MiB/GiB/TiB) and SI
// (kB/KB/MB/GB/TB) units, as returned by Incus APIs.
func ParseBytesSI(s string) int64 {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n
	}
	for _, u := range []struct {
		sfx string
		m   int64
	}{
		{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"kB", 1e3}, {"B", 1},
	} {
		if num, ok := strings.CutSuffix(raw, u.sfx); ok {
			num = strings.TrimSpace(num)
			if n, err := strconv.ParseInt(num, 10, 64); err == nil {
				return n * u.m
			}
			if f, err := strconv.ParseFloat(num, 64); err == nil {
				return int64(f * float64(u.m))
			}
		}
	}
	return 0
}

func (s Size) GiBFloat() float64 { return float64(s) / float64(GiB) }
func (s Size) MiB() int64        { return int64(s / MiB) }

func (s Size) String() string {
	switch {
	case s == 0:
		return "0"
	case s%GiB == 0:
		return fmt.Sprintf("%dGiB", s/GiB)
	case s%MiB == 0:
		return fmt.Sprintf("%dMiB", s/MiB)
	default:
		return fmt.Sprintf("%.1fGiB", s.GiBFloat())
	}
}

// HumanBytes formats bytes in GiB (whole or 1 decimal) or whole MiB below 1 GiB.
func HumanBytes(v int64) string {
	switch {
	case v%int64(GiB) == 0:
		return strconv.FormatInt(v/int64(GiB), 10) + "GiB"
	case v >= int64(GiB):
		return strconv.FormatFloat(float64(v)/float64(GiB), 'f', 1, 64) + "GiB"
	default:
		return strconv.FormatInt(v/int64(MiB), 10) + "MiB"
	}
}

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	var raw string
	if err := n.Decode(&raw); err != nil {
		return err
	}
	v, err := ParseSize(raw)
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// Duration is a time.Duration written like "10m" or "30s".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var raw string
	if err := n.Decode(&raw); err != nil {
		return err
	}
	v, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("duration %q is not valid, use a value such as 30s or 10m", raw)
	}
	*d = Duration(v)
	return nil
}

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }
