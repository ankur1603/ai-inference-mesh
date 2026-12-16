package catalogui

import (
	_ "embed"
	"html/template"
	"time"

	"ai-inference-mesh/internal/enrollment"
)

//go:embed members.html
var membersHTML string

var membersPage = template.Must(ParseDevicePage(template.New("members").Funcs(template.FuncMap{
	"memorySize": memorySize,
}), membersHTML))

type memberHistory struct {
	Entry enrollment.Entry
	Label string
}

type membersView struct {
	Cluster, ClusterID, ClusterPage, JoinURL, Mode, Token, Error, Notice string
	Pending, Approved                                                    []enrollment.Entry
	History                                                              []memberHistory
}

func (v *membersView) group(entries []enrollment.Entry, now time.Time) {
	for _, entry := range entries {
		switch entry.Status.State {
		case enrollment.Pending:
			if entry.RequestExpired(now) {
				v.History = append(v.History, memberHistory{entry, "Expired"})
			} else {
				v.Pending = append(v.Pending, entry)
			}
		case enrollment.Approved:
			v.Approved = append(v.Approved, entry)
		case enrollment.Rejected:
			v.History = append(v.History, memberHistory{entry, "Declined"})
		}
	}
}
