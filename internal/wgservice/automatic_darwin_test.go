package wgservice

import (
	"os"
	"strings"
	"testing"
)

func TestScheduledServiceControlRequiresExplicitApproval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root already has service permissions")
	}
	ctx := Unattended(t.Context())
	helper := &Companion{binary: "/usr/bin/false"}
	setup := Setup{ClusterID: strings.Repeat("a", 64)}
	if err := helper.Renew(ctx, setup, []byte("{}")); err == nil || !strings.Contains(err.Error(), "local approval") {
		t.Fatalf("missing renewal socket did not report approval requirement: %v", err)
	}
	if err := helper.Control(ctx, setup, true); err == nil || !strings.Contains(err.Error(), "local approval") {
		t.Fatalf("unattended start reached elevation: %v", err)
	}
}
