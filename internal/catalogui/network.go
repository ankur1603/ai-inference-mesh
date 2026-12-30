package catalogui

import (
	_ "embed"
	"html/template"
	"time"

	"ai-inference-mesh/internal/wgservice"
)

//go:embed network.html
var networkHTML string

var networkPage = template.Must(ParseDevicePage(template.New("network"), networkHTML))

type NetworkHealth struct {
	OwnerExpiry int64
	Peers       map[string]wgservice.PeerHealth
}

type networkView struct {
	membersView
	Health NetworkHealth
	Now    time.Time
}

type networkReading struct {
	Handshake, Recovery, Expiry string
	Expired                     bool
}

func (v networkView) Reading(d memberDevice) networkReading {
	r := networkReading{Handshake: "Unavailable", Recovery: "Unavailable", Expiry: "Unknown"}
	expiry := d.Status.GrantExpires
	if d.Owner {
		expiry = v.Health.OwnerExpiry
		r.Handshake, r.Recovery = "Local device", "—"
	} else if sample, ok := v.Health.Peers[d.Status.IP]; ok {
		if age := v.Now.Sub(sample.Checked); age < 0 || age > time.Minute {
			r.Recovery = "Report stale"
		} else {
			r.Recovery = "Monitoring"
			if sample.Recovering {
				r.Recovery = "Retrying endpoint"
			}
			r.Handshake = "None yet"
			if sample.Handshake != nil {
				r.Handshake = sample.Handshake.Local().Format("02 Jan 15:04:05 MST")
			}
		}
	}
	if expiry > 0 {
		r.Expiry = time.Unix(expiry, 0).Format("02 Jan 2006 15:04 MST")
		r.Expired = expiry <= v.Now.Unix()
	}
	return r
}
