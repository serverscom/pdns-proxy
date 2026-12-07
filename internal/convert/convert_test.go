package convert

import (
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func intp(v int) *int { return &v }

func TestNames(t *testing.T) {
	g := NewGomegaWithT(t)
	zone := "example.com."

	g.Expect(ToUpstreamName("example.com.", zone, NameRelative)).To(Equal("@"))
	g.Expect(ToUpstreamName("www.example.com.", zone, NameRelative)).To(Equal("www"))
	g.Expect(ToUpstreamName("*.dev.example.com.", zone, NameRelative)).To(Equal("*.dev"))
	g.Expect(ToUpstreamName("www.example.com.", zone, NameFQDN)).To(Equal("www.example.com"))

	g.Expect(FromUpstreamName("@", zone)).To(Equal("example.com."))
	g.Expect(FromUpstreamName("www", zone)).To(Equal("www.example.com."))
	g.Expect(FromUpstreamName("WWW.example.com", zone)).To(Equal("www.example.com."))
	g.Expect(FromUpstreamName("example.com", zone)).To(Equal("example.com."))

	_, err := RRSetName("www.example.com", zone)
	g.Expect(err).To(HaveOccurred())
	_, err = RRSetName("www.notexample.com.", zone)
	g.Expect(err).To(HaveOccurred())
	_, err = RRSetName("a.*.example.com.", zone)
	g.Expect(err).To(HaveOccurred())
	n, err := RRSetName("_ACME-challenge.Example.com.", zone)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(n).To(Equal("_acme-challenge.example.com."))
}

func TestZoneID(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(EncodeZoneID("0/24.2.0.192.in-addr.arpa.")).To(Equal("0=2F24.2.0.192.in-addr.arpa."))
	d, err := DecodeZoneID("0=2F24.2.0.192.in-addr.arpa.")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(d).To(Equal("0/24.2.0.192.in-addr.arpa."))
}

func TestEmail(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(EmailToRName("john.doe@example.com")).To(Equal(`john\.doe.example.com.`))
	g.Expect(RNameToEmail(`john\.doe.example.com.`)).To(Equal("john.doe@example.com"))
	g.Expect(RNameToEmail("hostmaster.example.com.")).To(Equal("hostmaster@example.com"))
}

func TestToUpstream(t *testing.T) {
	g := NewGomegaWithT(t)
	cases := []struct {
		typ, content string
		want         Upstream
	}{
		{"A", "192.0.2.1", Upstream{Data: "192.0.2.1"}},
		{"AAAA", "2001:DB8:0::1", Upstream{Data: "2001:db8::1"}},
		{"CNAME", "Target.Example.net.", Upstream{Data: "target.example.net"}},
		{"MX", "10 mail.example.com.", Upstream{Data: "mail.example.com", Priority: intp(10)}},
		{"SRV", "10 5 5060 sip.example.com.", Upstream{Data: "10 5 5060 sip.example.com", Priority: intp(10)}},
		{"TXT", `"v=spf1 include:_spf.example.com -all"`, Upstream{Data: "v=spf1 include:_spf.example.com -all"}},
		{"TXT", `"abc" "def"`, Upstream{Data: "abcdef"}},
		{"TXT", `"say \"hi\"\\ \226\130\172"`, Upstream{Data: "say \"hi\"\\ €"}},
		{"CAA", `0 issue "letsencrypt.org"`, Upstream{Data: `0 issue "letsencrypt.org"`}},
		{"CAA", `128 ISSUEWILD letsencrypt.org`, Upstream{Data: `128 issuewild "letsencrypt.org"`}},
	}
	for _, c := range cases {
		got, err := ToUpstream(c.typ, c.content)
		g.Expect(err).NotTo(HaveOccurred(), c.typ+" "+c.content)
		g.Expect(got).To(Equal(c.want), c.typ+" "+c.content)
	}

	for _, bad := range [][2]string{
		{"A", "2001:db8::1"}, {"AAAA", "192.0.2.1"}, {"MX", "mail.example.com."},
		{"MX", "70000 mail.example.com."}, {"SRV", "1 2 mail."}, {"TXT", `"unterminated`},
		{"CAA", "0 issue"}, {"SOA", "a. b. 1 2 3 4 5"}, {"DS", "1 2 3 abc"}, {"CNAME", "bad host."},
	} {
		_, err := ToUpstream(bad[0], bad[1])
		g.Expect(err).To(HaveOccurred(), bad[0]+" "+bad[1])
	}
}

func TestFromUpstream(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(FromUpstream("MX", "mail.example.com", intp(10))).To(Equal("10 mail.example.com."))
	g.Expect(FromUpstream("MX", "10 mail.example.com.", nil)).To(Equal("10 mail.example.com."))
	g.Expect(FromUpstream("SRV", "10 5 5060 sip.example.com", intp(10))).To(Equal("10 5 5060 sip.example.com."))
	g.Expect(FromUpstream("SRV", "5 5060 sip.example.com", intp(10))).To(Equal("10 5 5060 sip.example.com."))
	g.Expect(FromUpstream("TXT", `say "hi"`, nil)).To(Equal(`"say \"hi\""`))
	g.Expect(FromUpstream("TXT", "", nil)).To(Equal(`""`))
	g.Expect(FromUpstream("NS", "ns1.example.net", nil)).To(Equal("ns1.example.net."))
	g.Expect(FromUpstream("SOA", "ns1.example.net hostmaster.example.com 1 2 3 4 5", nil)).
		To(Equal("ns1.example.net. hostmaster.example.com. 1 2 3 4 5"))

	long := strings.Repeat("a", 300)
	g.Expect(FromUpstream("TXT", long, nil)).To(Equal(`"` + strings.Repeat("a", 255) + `" "` + strings.Repeat("a", 45) + `"`))
}

func TestCanonicalRoundTrip(t *testing.T) {
	g := NewGomegaWithT(t)
	for _, c := range [][2]string{
		{"A", "192.0.2.1"}, {"AAAA", "2001:db8::1"}, {"CNAME", "a.example.net."},
		{"MX", "0 ."}, {"MX", "10 mail.example.com."}, {"SRV", "0 0 443 web.example.com."},
		{"TXT", `"hello world"`}, {"TXT", `"` + strings.Repeat("x", 255) + `" "y"`},
		{"CAA", `0 iodef "mailto:security@example.com"`}, {"ALIAS", "lb.example.net."},
	} {
		got, err := Canonical(c[0], c[1])
		g.Expect(err).NotTo(HaveOccurred(), c[1])
		g.Expect(got).To(Equal(c[1]))
	}
}
