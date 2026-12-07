// Package convert translates names and record contents between the PowerDNS
// presentation format and the Servers.com DNS API format.
package convert

import (
	"fmt"
	"strings"
)

// NameFormat controls how record names are sent to Servers.com.
type NameFormat int

const (
	// NameRelative sends names relative to the zone ("www", "@" for the apex).
	NameRelative NameFormat = iota
	// NameFQDN sends fully qualified names without the trailing dot ("www.example.com").
	NameFQDN
)

// ParseNameFormat parses "relative" or "fqdn".
func ParseNameFormat(s string) (NameFormat, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "relative":
		return NameRelative, nil
	case "fqdn":
		return NameFQDN, nil
	}
	return 0, fmt.Errorf("unknown record name format %q (want relative or fqdn)", s)
}

// ZoneName normalizes a zone name to lower case with a trailing dot.
// It is lenient: a missing trailing dot is added.
func ZoneName(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "." {
		return "", fmt.Errorf("zone name is empty")
	}
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	if err := validateName(s, false); err != nil {
		return "", err
	}
	return s, nil
}

// RRSetName normalizes an rrset name. As in PowerDNS, it must be absolute
// (end with a dot) and must be the zone apex or below it.
func RRSetName(s, zone string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !strings.HasSuffix(s, ".") {
		return "", fmt.Errorf("name %q is not canonical (must end with a dot)", s)
	}
	if err := validateName(s, true); err != nil {
		return "", err
	}
	if !InZone(s, zone) {
		return "", fmt.Errorf("name %q is out of zone %q", s, zone)
	}
	return s, nil
}

// InZone reports whether the absolute name is the zone apex or below it.
func InZone(name, zone string) bool {
	return name == zone || strings.HasSuffix(name, "."+zone)
}

// ToUpstreamName converts an absolute in-zone name to the Servers.com form.
func ToUpstreamName(name, zone string, f NameFormat) string {
	if f == NameFQDN {
		return strings.TrimSuffix(name, ".")
	}
	if name == zone {
		return "@"
	}
	return strings.TrimSuffix(name, "."+zone)
}

// FromUpstreamName converts a Servers.com record name to an absolute name.
// Both relative ("www", "@") and fully qualified forms are accepted.
func FromUpstreamName(name, zone string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" || n == "@" {
		return zone
	}
	if strings.HasSuffix(n, ".") {
		return n
	}
	bare := strings.TrimSuffix(zone, ".")
	if n == bare || strings.HasSuffix(n, "."+bare) {
		return n + "."
	}
	return n + "." + zone
}

func validateName(s string, allowWildcard bool) error {
	if len(s) > 254 {
		return fmt.Errorf("name %q is too long", s)
	}
	labels := strings.Split(strings.TrimSuffix(s, "."), ".")
	for i, l := range labels {
		if l == "" {
			return fmt.Errorf("name %q has an empty label", s)
		}
		if len(l) > 63 {
			return fmt.Errorf("name %q has a label longer than 63 characters", s)
		}
		if l == "*" {
			if !allowWildcard || i != 0 {
				return fmt.Errorf("name %q: wildcard is only allowed as the leftmost label", s)
			}
			continue
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return fmt.Errorf("name %q contains an invalid character %q", s, c)
			}
		}
	}
	return nil
}

// EncodeZoneID encodes a zone name to a PowerDNS zone id: characters other
// than letters, digits, '.', '-' and '_' are written as =XX.
func EncodeZoneID(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "=%02X", c)
		}
	}
	return b.String()
}

// DecodeZoneID reverses EncodeZoneID.
func DecodeZoneID(id string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		if id[i] != '=' {
			b.WriteByte(id[i])
			continue
		}
		if i+2 >= len(id) {
			return "", fmt.Errorf("invalid zone id %q", id)
		}
		var c byte
		if _, err := fmt.Sscanf(id[i+1:i+3], "%02X", &c); err != nil {
			return "", fmt.Errorf("invalid zone id %q", id)
		}
		b.WriteByte(c)
		i += 2
	}
	return b.String(), nil
}

// EmailToRName converts admin@example.com to admin.example.com.
func EmailToRName(email string) string {
	email = strings.TrimSpace(email)
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return Absolute(email)
	}
	local := strings.ReplaceAll(email[:at], ".", `\.`)
	return Absolute(local + "." + email[at+1:])
}

// RNameToEmail converts admin.example.com. to admin@example.com.
func RNameToEmail(rname string) string {
	rname = strings.TrimSuffix(strings.TrimSpace(rname), ".")
	for i := 0; i < len(rname); i++ {
		if rname[i] == '\\' {
			i++
			continue
		}
		if rname[i] == '.' {
			return strings.ReplaceAll(rname[:i], `\.`, ".") + "@" + rname[i+1:]
		}
	}
	return rname
}

// Absolute appends a trailing dot when missing.
func Absolute(s string) string {
	if s == "" || strings.HasSuffix(s, ".") {
		if s == "" {
			return "."
		}
		return s
	}
	return s + "."
}
