package federation

import (
	"bytes"
	"net/netip"
	"testing"
	"time"
)

func TestRejectNonCanonical(t *testing.T) {
	s := synthetic().Samples["A"]
	raw := encode(s.Proof)
	for _, bad := range [][]byte{
		nil, raw[:len(raw)-1], append(bytes.Clone(raw), ' '),
		bytes.Replace(raw, []byte(`"Version":1`), []byte(`"Version":1,"Version":1`), 1),
		bytes.Replace(raw, []byte(`"Version":1`), []byte(`"version":1`), 1),
		bytes.Replace(raw, []byte(`"Version":1`), []byte(`"Extra":true,"Version":1`), 1),
		bytes.Repeat([]byte(" "), maxBytes+1),
	} {
		if _, err := Permit(bad, s.Trust, time.Unix(start+60, 0)); err == nil {
			t.Fatal("malformed proof accepted")
		}
	}
}

func TestRejectEvenWithValidSignatures(t *testing.T) {
	for name, mutate := range map[string]func(*sample){
		"version":                func(s *sample) { s.Proof.Pair.Body.Version++ },
		"other service":          func(s *sample) { s.Proof.Pair.Body.Service = "admin"; s.Trust.Service = "admin" },
		"wrong port":             func(s *sample) { s.Proof.Pair.Body.Port++ },
		"wrong target":           func(s *sample) { s.Proof.Pair.Body.To.Address = "10.77.0.4" },
		"wildcard":               func(s *sample) { s.Proof.Pair.Body.To.Address = "0.0.0.0/0"; s.Trust.To = s.Proof.Pair.Body.To },
		"swapped direction":      func(s *sample) { p := &s.Proof.Pair.Body; p.From, p.To = p.To, p.From },
		"unapproved tunnel":      func(s *sample) { s.Proof.Pair.Body.To.Tunnel = pub("other") },
		"other issuer":           func(s *sample) { s.Proof.Binding.Body.Authority = pub("B/vpn") },
		"origin substitution":    func(s *sample) { s.Proof.Binding.Body.Origin = "https://other.example" },
		"long lease":             func(s *sample) { s.Proof.Pair.Body.Expires++ },
		"expired binding":        func(s *sample) { s.Proof.Binding.Body.Expires = start + 30 },
		"earlier grant deadline": func(s *sample) { s.Trust.Until = start + 180 },
		"future endpoint":        func(s *sample) { s.Proof.Endpoint.Body.Issued = start + 121 },
		"endpoint fork": func(s *sample) {
			s.Trust.LastEndpoint = s.Proof.Endpoint.Body
			s.Trust.LastEndpoint.UDP = "192.0.2.3:1"
		},
		"unapproved egress": func(s *sample) { s.Proof.Endpoint.Body.UDP = "192.0.2.4:1" },
		"local egress": func(s *sample) {
			s.Proof.Endpoint.Body.UDP = "127.0.0.1:1"
			s.Trust.AllowedUDP = s.Proof.Endpoint.Body.UDP
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture("A", "shared", "10.77.0.2", 1)
			mutate(&s)
			p := &s.Proof
			p.Binding = sign("binding", p.Binding.Body, key("A"))
			p.Pair = sign("pair", p.Pair.Body, key("A"))
			p.Endpoint = sign("endpoint", p.Endpoint.Body, key("A/shared"))
			if _, err := Permit(encode(*p), s.Trust, time.Unix(start+60, 0)); err == nil {
				t.Fatal("invalid permission accepted")
			}
		})
	}
}

func TestPlanFailsClosed(t *testing.T) {
	candidate := func(s sample) Candidate { return Candidate{encode(s.Proof), s.Trust} }
	a := candidate(fixture("A", "shared", "10.77.0.2", 1))
	now := time.Unix(start+60, 0)
	for i := 0; i < 5; i++ {
		caps := ready
		flags := []*bool{&caps.ServiceFilter, &caps.BlockForwarding, &caps.BlockIPv6, &caps.Rollback, &caps.VerifiedRoutes}
		*flags[i] = false
		if result, err := Plan(caps, nil, []Candidate{a}, now); err == nil || result != nil {
			t.Fatal("missing capability", i)
		}
	}
	for _, network := range []string{"10.77.0.1/32", "10.77.0.2/32", "0.0.0.0/0"} {
		if _, err := Plan(ready, []netip.Prefix{netip.MustParsePrefix(network)}, []Candidate{a}, now); err == nil {
			t.Fatal(network)
		}
	}
	for _, other := range []sample{
		fixture("A", "third", "10.77.0.3", 1),  // serial collision
		fixture("B", "shared", "10.77.0.3", 1), // two host addresses for the same key
		fixture("B", "third", "10.77.0.2", 1),  // two keys for the same host
	} {
		if result, err := Plan(ready, nil, []Candidate{a, candidate(other)}, now); err == nil || result != nil {
			t.Fatal("partial or conflicting plan")
		}
	}
}
