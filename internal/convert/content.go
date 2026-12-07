package convert

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// Writable lists record types Servers.com accepts through the records API.
var Writable = map[string]bool{
	"A": true, "AAAA": true, "CNAME": true, "MX": true, "TXT": true,
	"NS": true, "SRV": true, "CAA": true, "ALIAS": true,
}

// ReadOnly lists record types Servers.com returns but does not accept.
var ReadOnly = map[string]bool{"SOA": true, "PTR": true}

// Upstream is a record value in the Servers.com form.
type Upstream struct {
	Data     string
	Priority *int
}

// UsesPriority reports whether Servers.com keeps a separate priority for the type.
func UsesPriority(rtype string) bool { return rtype == "MX" || rtype == "SRV" }

// ToUpstream converts PowerDNS record content to Servers.com data/priority.
func ToUpstream(rtype, content string) (Upstream, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return Upstream{}, fmt.Errorf("empty content")
	}
	switch rtype {
	case "A":
		a, err := netip.ParseAddr(content)
		if err != nil || !a.Is4() {
			return Upstream{}, fmt.Errorf("invalid IPv4 address %q", content)
		}
		return Upstream{Data: a.String()}, nil
	case "AAAA":
		a, err := netip.ParseAddr(content)
		if err != nil || !a.Is6() || a.Zone() != "" {
			return Upstream{}, fmt.Errorf("invalid IPv6 address %q", content)
		}
		return Upstream{Data: a.String()}, nil
	case "CNAME", "NS", "ALIAS", "PTR":
		h, err := hostIn(content)
		if err != nil {
			return Upstream{}, err
		}
		return Upstream{Data: h}, nil
	case "MX":
		f := strings.Fields(content)
		if len(f) != 2 {
			return Upstream{}, fmt.Errorf("MX content must be 'preference exchange', got %q", content)
		}
		prio, err := uint16Field("preference", f[0])
		if err != nil {
			return Upstream{}, err
		}
		h, err := hostIn(f[1])
		if err != nil {
			return Upstream{}, err
		}
		return Upstream{Data: h, Priority: &prio}, nil
	case "SRV":
		f := strings.Fields(content)
		if len(f) != 4 {
			return Upstream{}, fmt.Errorf("SRV content must be 'priority weight port target', got %q", content)
		}
		var n [3]int
		for i, name := range []string{"priority", "weight", "port"} {
			v, err := uint16Field(name, f[i])
			if err != nil {
				return Upstream{}, err
			}
			n[i] = v
		}
		h, err := hostIn(f[3])
		if err != nil {
			return Upstream{}, err
		}
		prio := n[0]
		return Upstream{Data: fmt.Sprintf("%d %d %d %s", n[0], n[1], n[2], h), Priority: &prio}, nil
	case "TXT":
		v, err := ParseCharacterStrings(content)
		if err != nil {
			return Upstream{}, err
		}
		return Upstream{Data: v}, nil
	case "CAA":
		flags, tag, value, err := parseCAA(content)
		if err != nil {
			return Upstream{}, err
		}
		return Upstream{Data: fmt.Sprintf("%d %s %s", flags, tag, quote(value))}, nil
	case "SOA":
		return Upstream{}, fmt.Errorf("SOA records are managed by Servers.com")
	}
	return Upstream{}, fmt.Errorf("record type %s is not supported by Servers.com", rtype)
}

// FromUpstream converts Servers.com data/priority to PowerDNS content.
// Data that cannot be parsed is returned unchanged.
func FromUpstream(rtype, data string, priority *int) string {
	data = strings.TrimSpace(data)
	prio := 0
	if priority != nil {
		prio = *priority
	}
	switch rtype {
	case "A", "AAAA":
		if a, err := netip.ParseAddr(data); err == nil {
			return a.String()
		}
	case "CNAME", "NS", "ALIAS", "PTR":
		return hostOut(data)
	case "MX":
		f := strings.Fields(data)
		if len(f) == 2 { // "10 mx.example.com" stored in data
			if p, err := strconv.Atoi(f[0]); err == nil {
				return fmt.Sprintf("%d %s", p, hostOut(f[1]))
			}
		}
		if len(f) == 1 {
			return fmt.Sprintf("%d %s", prio, hostOut(f[0]))
		}
	case "SRV":
		f := strings.Fields(data)
		switch len(f) {
		case 4:
			return fmt.Sprintf("%s %s %s %s", f[0], f[1], f[2], hostOut(f[3]))
		case 3: // priority kept separately
			return fmt.Sprintf("%d %s %s %s", prio, f[0], f[1], hostOut(f[2]))
		}
	case "TXT":
		return RenderCharacterStrings(data)
	case "CAA":
		if flags, tag, value, err := parseCAA(data); err == nil {
			return fmt.Sprintf("%d %s %s", flags, tag, quote(value))
		}
	case "SOA":
		f := strings.Fields(data)
		if len(f) == 7 {
			f[0], f[1] = hostOut(f[0]), hostOut(f[1])
			return strings.Join(f, " ")
		}
	}
	return data
}

// Canonical returns the content as PowerDNS would print it. Used to compare
// requested records with existing ones.
func Canonical(rtype, content string) (string, error) {
	u, err := ToUpstream(rtype, content)
	if err != nil {
		return "", err
	}
	return FromUpstream(rtype, u.Data, u.Priority), nil
}

func uint16Field(name, s string) (int, error) {
	v, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", name, s)
	}
	return int(v), nil
}

// hostIn validates a hostname and strips the trailing dot. The root "." is kept.
func hostIn(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "." {
		return s, nil
	}
	if err := validateName(Absolute(s), true); err != nil {
		return "", err
	}
	return strings.TrimSuffix(s, "."), nil
}

func hostOut(s string) string {
	return Absolute(strings.ToLower(strings.TrimSpace(s)))
}

func parseCAA(s string) (int, string, string, error) {
	s = strings.TrimSpace(s)
	parts := strings.SplitN(s, " ", 3)
	if len(parts) != 3 {
		return 0, "", "", fmt.Errorf("CAA content must be 'flags tag value', got %q", s)
	}
	flags, err := strconv.ParseUint(parts[0], 10, 8)
	if err != nil {
		return 0, "", "", fmt.Errorf("invalid CAA flags %q", parts[0])
	}
	tag := strings.ToLower(parts[1])
	if tag == "" {
		return 0, "", "", fmt.Errorf("empty CAA tag")
	}
	for _, c := range tag {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return 0, "", "", fmt.Errorf("invalid CAA tag %q", parts[1])
		}
	}
	raw := strings.TrimSpace(parts[2])
	value := raw
	if strings.HasPrefix(raw, `"`) {
		v, err := ParseCharacterStrings(raw)
		if err != nil {
			return 0, "", "", err
		}
		value = v
	}
	return int(flags), tag, value, nil
}

// ParseCharacterStrings parses one or more quoted DNS character-strings
// (TXT presentation format) and joins them. Unquoted input is taken verbatim.
func ParseCharacterStrings(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, `"`) {
		return s, nil
	}
	var out []byte
	i := 0
	for i < len(s) {
		if s[i] == ' ' || s[i] == '\t' {
			i++
			continue
		}
		if s[i] != '"' {
			return "", fmt.Errorf("unexpected %q outside quotes in %q", s[i], s)
		}
		i++
		closed := false
		for i < len(s) {
			c := s[i]
			if c == '"' {
				closed = true
				i++
				break
			}
			if c == '\\' {
				if i+1 >= len(s) {
					return "", fmt.Errorf("dangling escape in %q", s)
				}
				if isDigit(s[i+1]) {
					if i+3 >= len(s) || !isDigit(s[i+2]) || !isDigit(s[i+3]) {
						return "", fmt.Errorf("invalid \\DDD escape in %q", s)
					}
					v, _ := strconv.Atoi(s[i+1 : i+4])
					if v > 255 {
						return "", fmt.Errorf("invalid \\DDD escape in %q", s)
					}
					out = append(out, byte(v))
					i += 4
					continue
				}
				out = append(out, s[i+1])
				i += 2
				continue
			}
			out = append(out, c)
			i++
		}
		if !closed {
			return "", fmt.Errorf("unterminated quoted string in %q", s)
		}
	}
	return string(out), nil
}

// RenderCharacterStrings renders a value as quoted character-strings, split
// into chunks of at most 255 bytes, the way PowerDNS prints TXT records.
func RenderCharacterStrings(v string) string {
	if v == "" {
		return `""`
	}
	var chunks []string
	for len(v) > 255 {
		chunks = append(chunks, quote(v[:255]))
		v = v[255:]
	}
	chunks = append(chunks, quote(v))
	return strings.Join(chunks, " ")
}

func quote(v string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, "\\%03d", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
