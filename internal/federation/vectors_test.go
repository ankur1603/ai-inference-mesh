package federation

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"
)

// Public, reproducible test keys only. Never use these identities on a host.
func seed(label string) []byte {
	sum := sha256.Sum256([]byte("synthetic-mesh-fixture/" + label))
	return sum[:]
}
func key(label string) ed25519.PrivateKey { return ed25519.NewKeyFromSeed(seed(label)) }
func pub(label string) []byte             { return key(label).Public().(ed25519.PublicKey) }
func device(mesh, name, ip string) Device {
	tunnel, err := ecdh.X25519().NewPrivateKey(seed("wire/" + name))
	if err != nil {
		panic(err)
	}
	return Device{pub(mesh + "/" + name), tunnel.PublicKey().Bytes(), ip}
}
func sign[T any](kind string, body T, key ed25519.PrivateKey) Signed[T] {
	return Signed[T]{body, ed25519.Sign(key, message(kind, body))}
}

const start int64 = 1800000000

type sample struct {
	Trust Trust
	Proof Proof
}

func fixture(mesh, name, ip string, serial uint64) sample {
	owner := key(mesh)
	id := fingerprint(pub(mesh))
	authority := pub(mesh + "/vpn")
	b := Binding{1, id, authority, "https://directory.example", 1, start, start + 172800}
	q := Pair{1, id, fingerprint(authority), 1, serial, device(mesh, "local", "10.77.0.1"), device(mesh, name, ip), "inference-tcp", 8443, start, start + 86400}
	udp := "192.0.2.2:51820"
	if name == "third" {
		udp = "192.0.2.3:51820"
	}
	e := Endpoint{1, id, 1, serial, udp, start + 30}
	t := Trust{Owner: pub(mesh), Authority: authority, Origin: b.Origin, Epoch: 1, Serial: serial, From: q.From, To: q.To, Service: q.Service, Port: q.Port, Until: b.Expires, AllowedUDP: udp}
	return sample{t, Proof{sign("binding", b, owner), sign("pair", q, owner), sign("endpoint", e, key(mesh+"/"+name))}}
}

type vector struct {
	Name               string
	Inputs             []string
	Now                int64
	Blocked            []netip.Prefix
	Allow              bool
	Peers, Permissions int
}
type corpus struct {
	Samples map[string]sample
	Vectors []vector
}

func synthetic() corpus {
	a := fixture("A", "shared", "10.77.0.2", 1)
	b := fixture("B", "shared", "10.77.0.2", 1)
	third := fixture("B", "third", "10.77.0.3", 2)
	overlap := fixture("B", "third", "10.77.0.2", 2)
	revoked := a
	revoked.Trust.Revoked = true
	replay := a
	replay.Trust.Serial++
	epoch := a
	epoch.Trust.Epoch++
	wrong := a
	wrong.Proof.Pair = sign("pair", a.Proof.Pair.Body, key("B"))
	old := a
	old.Trust.LastEndpoint = a.Proof.Endpoint.Body
	old.Trust.LastEndpoint.Issued++
	expired := a
	e := a.Proof.Endpoint.Body
	e.Issued = start + 86200
	expired.Proof.Endpoint = sign("endpoint", e, key("A/shared"))
	s := map[string]sample{"A": a, "B": b, "third": third, "overlap": overlap, "revoked": revoked, "oldSerial": replay, "oldEpoch": epoch, "wrongOwner": wrong, "oldEndpoint": old, "late": expired}
	now := start + 60
	return corpus{s, []vector{
		{"one", []string{"A"}, now, nil, true, 1, 1},
		{"same peer two owners", []string{"A", "B"}, now, nil, true, 1, 2},
		{"duplicate", []string{"A", "A"}, now, nil, true, 1, 1},
		{"two peers", []string{"A", "third"}, now, nil, true, 2, 2},
		{"B survives withdrawal of A", []string{"B"}, now, nil, true, 1, 1},
		{"different keys same address", []string{"A", "overlap"}, now, nil, false, 0, 0},
		{"revocation", []string{"revoked"}, now, nil, false, 0, 0},
		{"old serial", []string{"oldSerial"}, now, nil, false, 0, 0},
		{"old epoch", []string{"oldEpoch"}, now, nil, false, 0, 0},
		{"owner B impersonates A", []string{"wrongOwner"}, now, nil, false, 0, 0},
		{"endpoint rollback", []string{"oldEndpoint"}, now, nil, false, 0, 0},
		{"endpoint deadline", []string{"A"}, start + 1710, nil, false, 0, 0},
		{"before pair deadline", []string{"late"}, start + 86279, nil, true, 1, 1},
		{"pair deadline", []string{"late"}, start + 86280, nil, false, 0, 0},
		{"LAN conflict", []string{"A"}, now, []netip.Prefix{netip.MustParsePrefix("10.77.0.0/16")}, false, 0, 0},
	}}
}
func encode(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

var ready = Capabilities{true, true, true, true, true}

func TestPublishedVectors(t *testing.T) {
	const path = "testdata/v1.json"
	expected := append(encode(synthetic()), '\n')
	if os.Getenv("MESH_WRITE_TEST_VECTORS") == "1" {
		if err := os.WriteFile(path, expected, 0644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, expected) {
		t.Fatal("fixture drift", err)
	}
	var suite corpus
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatal(err)
	}
	for _, v := range suite.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			var in []Candidate
			for _, name := range v.Inputs {
				s, ok := suite.Samples[name]
				if !ok {
					t.Fatal("unknown sample")
				}
				in = append(in, Candidate{encode(s.Proof), s.Trust})
			}
			now := time.Unix(v.Now, 0)
			got, err := Plan(ready, v.Blocked, in, now)
			if (err == nil) != v.Allow || len(got) != v.Peers {
				t.Fatal("unexpected verdict", err)
			}
			n := 0
			for _, p := range got {
				if p.Host.Bits() != 32 {
					t.Fatal("non-host route")
				}
				n += len(p.Permissions)
			}
			if n != v.Permissions {
				t.Fatal("lost or added authorization")
			}
			slices.Reverse(in)
			again, err := Plan(ready, v.Blocked, in, now)
			if (err == nil) != v.Allow || !reflect.DeepEqual(got, again) {
				t.Fatal("order dependent")
			}
		})
	}
}
