package catalogui

import (
	"context"
	_ "embed"
	"net/url"
)

//go:embed access.html
var accessHTML string

// AccessConfig lists the local operator's configured observability endpoints.
type AccessConfig struct {
	Setup, ClusterURL, Grafana, Prometheus, Tempo, OTLP, Metrics string
	webSearch                                                    bool
}

func (config AccessConfig) Normalized() AccessConfig {
	config.Setup = baseURL(config.Setup)
	config.ClusterURL = clusterPageURL(config.Setup, config.ClusterURL)
	config.Grafana = baseURL(config.Grafana)
	config.Prometheus = baseURL(config.Prometheus)
	config.Tempo = baseURL(config.Tempo)
	config.OTLP = baseURL(config.OTLP)
	config.Metrics = baseURL(config.Metrics)
	return config
}

func (config AccessConfig) GrafanaDashboard() string {
	if config.Grafana == "" {
		return ""
	}
	return config.Grafana + "/d/mlx-mesh/mlx-mesh"
}

type accessKey struct{}

type accessLink struct {
	Label, URL string
}

type accessView struct {
	API   string
	Links []accessLink
}

func accessInfo(ctx context.Context, host string) accessView {
	base := (&url.URL{Scheme: "http", Host: host}).String()
	config := accessConfig(ctx)
	view := accessView{API: base + "/v1", Links: []accessLink{
		{"Mesh status", base + "/catalog/status"},
		{"Models endpoint (JSON)", base + "/v1/models"},
	}}
	if dashboard := config.GrafanaDashboard(); dashboard != "" {
		view.Links = append(view.Links, accessLink{"Grafana dashboard", dashboard})
	}
	if config.Prometheus != "" {
		view.Links = append(view.Links, accessLink{"Prometheus", config.Prometheus},
			accessLink{"Prometheus scrape targets", config.Prometheus + "/targets"})
	}
	if config.Tempo != "" {
		view.Links = append(view.Links, accessLink{"Tempo health", config.Tempo + "/ready"})
	}
	if config.OTLP != "" {
		view.Links = append(view.Links, accessLink{"OTLP trace receiver (POST)", config.OTLP + "/v1/traces"})
	}
	if config.Metrics != "" {
		view.Links = append(view.Links, accessLink{"Requester metrics", config.Metrics + "/metrics"})
	}
	return view
}

func accessConfig(ctx context.Context) AccessConfig {
	config, _ := ctx.Value(accessKey{}).(AccessConfig)
	return config
}

func baseURL(value string) string {
	target, err := url.Parse(value)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" ||
		target.User != nil || (target.Path != "" && target.Path != "/") || target.RawQuery != "" || target.Fragment != "" {
		return ""
	}
	target.Path = ""
	return target.String()
}

// clusterPageURL binds the details link to the configured setup portal.
func clusterPageURL(setup, value string) string {
	target, err := url.Parse(value)
	if setup == "" || err != nil || target.Path != "/cluster" || target.User != nil || target.Fragment != "" ||
		baseURL((&url.URL{Scheme: target.Scheme, Host: target.Host}).String()) != setup {
		return ""
	}
	return target.String()
}
