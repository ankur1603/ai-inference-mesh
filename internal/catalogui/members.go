package catalogui

import (
	"context"
	_ "embed"
	"html/template"
	"time"

	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/placement"
)

//go:embed members.html
var membersHTML string

//go:embed members.js
var memberDevicesJS string

var membersPage = template.Must(ParseDevicePage(template.New("members").Funcs(template.FuncMap{
	"memorySize": memorySize,
}), membersHTML))

type memberHistory struct {
	Entry enrollment.Entry
	Label string
}

// MemberDevices connects the owner's enrollment inventory to live worker reports.
type MemberDevices struct {
	Lookup       func(context.Context, []string) map[string]discovery.WorkerSnapshot
	Owner        MemberOwner
	Logs         bool
	WireGuard    bool
	ServingToken string
}

type MemberOwner struct {
	PeerID, Name, Platform, Address string
}

type memberDevice struct {
	enrollment.Entry
	PeerID                    string
	Owner, Checked, Reachable bool
	Offer                     *placement.WorkerOffer
}

func (d memberDevice) Budget() *placement.WorkerOffer {
	if d.RequesterTicket != "" {
		return nil
	}
	if d.Offer != nil {
		return d.Offer
	}
	if d.Owner {
		return nil
	}
	return &placement.WorkerOffer{WeightsMiB: d.Request.WeightsMiB, DiskMiB: d.Request.DiskMiB, CPUThreads: d.Request.CPUThreads}
}

type membersView struct {
	Tunnels                                                              enrollment.TunnelView
	Cluster, ClusterID, ClusterPage, JoinURL, Mode, Token, Error, Notice string
	Pending                                                              []enrollment.Entry
	Approved                                                             []memberDevice
	History                                                              []memberHistory
	Logs, WireGuard                                                      bool
	ServingToken                                                         string
	RequesterInvites                                                     []enrollment.RequesterInvite
	RequesterLink                                                        string
	ShowRequesterInvites                                                 bool
}

func (v membersView) DeviceIPLabel() string {
	if v.WireGuard {
		return "Tunnel IP"
	}
	return "IP at enrollment"
}

func (v *membersView) group(entries []enrollment.Entry, now time.Time) {
	seen := make(map[string]bool)
	for _, entry := range entries {
		switch entry.Status.State {
		case enrollment.Pending:
			if entry.RequestExpired(now) {
				v.History = append(v.History, memberHistory{entry, "Expired"})
			} else {
				v.Pending = append(v.Pending, entry)
			}
		case enrollment.Approved:
			id := entry.PeerID()
			if id != "" && seen[id] {
				continue
			}
			seen[id] = id != ""
			v.Approved = append(v.Approved, memberDevice{Entry: entry, PeerID: id})
		case enrollment.Rejected:
			v.History = append(v.History, memberHistory{entry, "Declined"})
		}
	}
}

func (v *membersView) checkDevices(ctx context.Context, source MemberDevices) {
	v.Logs = source.Logs
	v.WireGuard = source.WireGuard
	v.ServingToken = source.ServingToken
	if owner := source.Owner; owner.PeerID != "" {
		row := memberDevice{Owner: true, PeerID: owner.PeerID, Entry: enrollment.Entry{
			Request: enrollment.Request{Name: owner.Name, Platform: owner.Platform},
			Status:  enrollment.Status{IP: owner.Address},
		}}
		v.Approved = append([]memberDevice{row}, v.Approved...)
	}
	if source.Lookup == nil {
		return
	}
	ids := make([]string, 0, len(v.Approved))
	for _, device := range v.Approved {
		if device.PeerID != "" {
			ids = append(ids, device.PeerID)
		}
	}
	if len(ids) == 0 {
		return
	}
	snapshots := source.Lookup(ctx, ids)
	for i := range v.Approved {
		device := &v.Approved[i]
		if device.PeerID == "" {
			continue
		}
		snapshot, checked := snapshots[device.PeerID]
		device.Checked, device.Reachable, device.Offer = checked, snapshot.Reachable, snapshot.Offer
	}
}
