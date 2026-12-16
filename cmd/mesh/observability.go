package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	"ai-inference-mesh/internal/telemetry"
)

func openObservability(ctx context.Context, listen, metricsHost string, sampleHost bool, routes *http.ServeMux) (context.Context, *telemetry.Runtime, string, func(), error) {
	observer, err := telemetry.Open(ctx, os.Stderr)
	if err != nil {
		return ctx, nil, "", nil, fmt.Errorf("configure telemetry: %w", err)
	}
	ctx, cancel := context.WithCancel(observer.Context(ctx))
	stopMetrics := func() {}
	closeObserver := func() {
		cancel()
		stopMetrics()
		observer.Close()
	}
	var url string
	if listen != "" {
		bound, stop, err := observer.ListenMetrics(listen, metricsHost, routes)
		if err != nil {
			closeObserver()
			return ctx, nil, "", nil, err
		}
		stopMetrics = stop
		url = "http://" + bound
		log.Printf("metrics at %s/metrics", url)
	}
	if sampleHost {
		go observer.SampleHost(ctx)
	}
	return ctx, observer, url, closeObserver, nil
}
